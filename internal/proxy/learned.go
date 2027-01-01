package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// Requests are forwarded byte for byte. The exceptions live here: things one credential
// is known to refuse because another one produced them, or because the two APIs differ.
//
// Both CLIs resend the whole conversation every turn, including parts only the
// organization that wrote them can read (encrypted reasoning, advisor results). After a
// session moves between a plan and an API key, the provider answers 400 to those parts on
// every later turn. apx removes them from a copy, retries once, and remembers, so later
// turns go through first time. The CLI's own history keeps them, and they are sent again
// when the session returns to the credential that can read them.

const maxRemembered = 50000

type digest [16]byte

type learned struct {
	mu       sync.Mutex
	foreign  map[string]map[digest]bool // target -> encrypted parts it can't read
	params   map[string]map[string]bool // target -> top-level fields it doesn't accept
	thinking map[string]map[digest]bool // target -> Claude blocks it refused
	strikes  map[string]strikes         // session, key and model -> rate limits in a row
}

type strikes struct {
	n    int
	last time.Time
}

func digestOf(b []byte) digest {
	h := sha256.Sum256(b)
	return digest(h[:16])
}

var (
	encryptedRe = regexp.MustCompile(`(?i)encrypted content.*(could not be (verified|decrypted)|did not match)`)
	paramRe     = regexp.MustCompile(`(?i)(?:unsupported|unknown|unrecognized) (?:parameter|request argument supplied)s?:? '?"?([a-z_]+)`)
	claudeRe    = regexp.MustCompile("(?i)advisor tool result content could not be processed|invalid `?signature`? in `?thinking|thinking.*(could not be (verified|decrypted)|signature)")
)

// removable are fields that only carry telemetry or ChatGPT-side options.
var removable = map[string]bool{"client_metadata": true, "access_programs": true, "stream_options": true, "prompt_cache_options": true}

// fix learns from a 400 to sent, a copy of body. It reports whether sending the request
// again can help. Another request may have learned the same thing in the meantime.
func (l *learned) fix(prov keystore.Provider, target string, body, sent []byte, f *failure) bool {
	l.mu.Lock()
	switch {
	case prov == keystore.OpenAI && f.encrypted():
		l.foreign = remember(l.foreign, target, encryptedParts(body, isReasoning))
	case prov == keystore.OpenAI:
		if m := paramRe.FindStringSubmatch(f.msg); m != nil && removable[m[1]] {
			if l.params == nil {
				l.params = map[string]map[string]bool{}
			}
			if l.params[target] == nil {
				l.params[target] = map[string]bool{}
			}
			l.params[target][m[1]] = true
		}
	case claudeRe.MatchString(f.msg):
		l.thinking = remember(l.thinking, target, claudeParts(body))
	}
	l.mu.Unlock()
	return !bytes.Equal(sent, l.apply(prov, target, body))
}

func remember(m map[string]map[digest]bool, target string, ds []digest) map[string]map[digest]bool {
	if m == nil {
		m = map[string]map[digest]bool{}
	}
	if m[target] == nil || len(m[target]) > maxRemembered {
		m[target] = map[digest]bool{}
	}
	for _, d := range ds {
		m[target][d] = true
	}
	return m
}

// apply removes what target is known to refuse. With nothing to remove it returns body
// itself.
func (l *learned) apply(prov keystore.Provider, target string, body []byte) []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if prov == keystore.Anthropic {
		if bad := l.thinking[target]; len(bad) > 0 {
			return dropClaudeParts(body, bad)
		}
		return body
	}
	bad, params := l.foreign[target], l.params[target]
	if len(bad) == 0 && len(params) == 0 {
		return body
	}
	fields, ok := objectFields(body)
	if !ok {
		return body
	}
	changed := false
	var out []field
	for _, f := range fields {
		if params[f.key] {
			changed = true
			continue
		}
		if f.key == "input" && len(bad) > 0 {
			if items, ok := arrayItems(f.val); ok {
				var keep [][]byte
				for _, it := range items {
					if isReasoning(it) && bad[digestOf(encrypted(it))] {
						changed = true
						continue
					}
					keep = append(keep, it)
				}
				f.val = joinArray(keep)
			}
		}
		out = append(out, f)
	}
	if !changed {
		return body
	}
	return joinObject(out)
}

type itemHead struct {
	Type      string `json:"type"`
	Encrypted string `json:"encrypted_content"`
}

func head(it []byte) itemHead {
	var h itemHead
	_ = json.Unmarshal(it, &h)
	return h
}

func encrypted(it []byte) []byte { return []byte(head(it).Encrypted) }

// isReasoning: only whole reasoning items are ever removed. A compaction item holds the
// earlier conversation, so losing it silently would be worse than an error.
func isReasoning(it []byte) bool { h := head(it); return h.Type == "reasoning" && h.Encrypted != "" }

func encryptedParts(body []byte, want func([]byte) bool) []digest {
	var out []digest
	fields, _ := objectFields(body)
	for _, f := range fields {
		if f.key != "input" {
			continue
		}
		items, _ := arrayItems(f.val)
		for _, it := range items {
			if want(it) {
				out = append(out, digestOf(encrypted(it)))
			}
		}
	}
	return out
}

var sealedRe = regexp.MustCompile(`"encrypted_content"\s*:\s*"[^"]`)

// hasSealed reports whether a Codex request carries encrypted parts that can't be left
// out: a compacted summary, or what subagents said.
func hasSealed(body []byte) bool {
	fields, _ := objectFields(body)
	for _, f := range fields {
		if f.key == "input" {
			items, _ := arrayItems(f.val)
			for _, it := range items {
				if !isReasoning(it) && sealedRe.Match(it) {
					return true
				}
			}
		}
	}
	return false
}

// strike counts rate limits in a row, at most one per gap.
func (l *learned) strike(k string, gap time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.strikes == nil || len(l.strikes) > maxRemembered {
		l.strikes = map[string]strikes{}
	}
	s := l.strikes[k]
	now := time.Now()
	if now.Sub(s.last) > 10*time.Minute {
		s = strikes{}
	}
	if now.Sub(s.last) >= gap {
		s = strikes{s.n + 1, now}
		l.strikes[k] = s
	}
	return s.n
}

func (l *learned) clear(k string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.strikes, k)
}

// ---- Claude content blocks ------------------------------------------------------------------

type block struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
	ID        string `json:"id"`
}

// bound blocks can only be read by the organization that produced them.
func bound(b block) bool {
	return b.Type == "thinking" || b.Type == "redacted_thinking" || strings.HasPrefix(b.Type, "advisor_") ||
		b.Type == "server_tool_use" && b.Name == "advisor"
}

func eachMessage(body []byte, fn func(content [][]byte)) {
	fields, _ := objectFields(body)
	for _, f := range fields {
		if f.key != "messages" {
			continue
		}
		msgs, _ := arrayItems(f.val)
		for _, m := range msgs {
			mf, _ := objectFields(m)
			for _, x := range mf {
				if x.key == "content" {
					if c, ok := arrayItems(x.val); ok {
						fn(c)
					}
				}
			}
		}
	}
}

func claudeParts(body []byte) []digest {
	var out []digest
	eachMessage(body, func(content [][]byte) {
		for _, c := range content {
			var b block
			if json.Unmarshal(c, &b) == nil && bound(b) {
				out = append(out, digestOf(c))
			}
		}
	})
	return out
}

func dropClaudeParts(body []byte, bad map[digest]bool) []byte {
	fields, ok := objectFields(body)
	if !ok {
		return body
	}
	changed := false
	for i, f := range fields {
		if f.key != "messages" {
			continue
		}
		msgs, ok := arrayItems(f.val)
		if !ok {
			return body
		}
		var keepMsgs [][]byte
		for _, m := range msgs {
			mf, ok := objectFields(m)
			empty := false
			for j, x := range mf {
				if x.key != "content" || !ok {
					continue
				}
				content, ok := arrayItems(x.val)
				if !ok {
					continue
				}
				var keep [][]byte
				for _, c := range content {
					if bad[digestOf(c)] {
						changed = true
						continue
					}
					keep = append(keep, c)
				}
				if len(keep) != len(content) {
					empty = len(keep) == 0
					mf[j].val = joinArray(keep)
					m = joinObject(mf)
				}
			}
			if !empty {
				keepMsgs = append(keepMsgs, m)
			}
		}
		fields[i].val = joinArray(keepMsgs)
	}
	if !changed {
		return body
	}
	return joinObject(fields)
}

// ---- JSON surgery that keeps every untouched byte ------------------------------------------------

type field struct {
	key string
	val []byte
}

func objectFields(b []byte) ([]field, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []field
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, false
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, field{k.(string), v})
	}
	return out, true
}

func arrayItems(b []byte) ([][]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return nil, false
	}
	var out [][]byte
	for dec.More() {
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, v)
	}
	return out, true
}

func joinObject(fs []field) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fs {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func joinArray(items [][]byte) []byte {
	return append(append([]byte{'['}, bytes.Join(items, []byte{','})...), ']')
}
