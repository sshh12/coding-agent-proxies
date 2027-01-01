// Package history reads token counts from the conversation logs that Claude Code and Codex
// keep, so usage outside claude-auto and codex-auto shows up in the reports too. Only the
// answer's id, time, model, token counts and folder are taken. The text is skipped.
package history

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/store"
	"github.com/sshh12/coding-agent-proxies/internal/usage"
)

const (
	every   = time.Minute
	oldest  = 731 * 24 * time.Hour // include the previous calendar year, even after a leap day
	batch   = 400
	longest = 64 << 20 // a line longer than this holds no answer
	huge    = 1 << 30  // read after everything else, noting how far it got this often
)

// State says how complete the numbers are.
type State struct {
	State      string `json:"state"`      // reading (for the first time) | ready | off
	FilesLeft  int    `json:"files_left"` // still to be read
	Files      int    `json:"files"`
	Compressed int    `json:"compressed"` // older Codex logs that Codex has compressed: not readable
}

// Scanner keeps the history table up to date with the logs.
type Scanner struct {
	DB    *store.DB
	Subs  func() []keystore.Subscription
	Price func(*store.Record)

	checked      int64 // requests compared with the logs so far, by row id
	checkedRoots bool

	mu sync.Mutex
	st State
}

// State reports progress. A nil Scanner is switched off.
func (s *Scanner) State() State {
	if s == nil {
		return State{State: "off"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.State == "" {
		return State{State: "reading"}
	}
	return s.st
}

func (s *Scanner) set(f func(*State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.st)
}

// Run reads the logs until ctx ends: all of them once, then only what was added.
func (s *Scanner) Run(ctx context.Context) {
	for {
		if err := s.Scan(ctx); err != nil && ctx.Err() == nil {
			log.Printf("history: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

type job struct {
	store.LogFile
	sub  keystore.Subscription
	mod  time.Time
	size int64
}

type chunk struct {
	file store.LogFile
	rows []store.Record
	last bool // of this file
}

// Scan reads what is new in the logs.
func (s *Scanner) Scan(ctx context.Context) error {
	done, err := s.DB.LogFiles(ctx)
	if err != nil {
		return err
	}
	var jobs []job
	var roots []store.LogFile
	files, compressed := 0, 0
	for _, sub := range s.Subs() {
		for _, dir := range logDirs(sub) {
			_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
				if err != nil || e.IsDir() {
					return nil
				}
				zst := strings.HasSuffix(path, ".jsonl.zst")
				if !zst && !strings.HasSuffix(path, ".jsonl") {
					return nil
				}
				in, err := e.Info()
				if err != nil || time.Since(in.ModTime()) > oldest {
					return nil
				}
				if zst {
					if done[strings.TrimSuffix(path, ".zst")].Pos == 0 { // else it was read before
						compressed++
					}
					return nil
				}
				files++
				f := done[path]
				f.Path = path
				// Older versions kept only the leaf folder of each Claude answer.
				// Recover the main session's launch folder without replaying the log.
				if !s.checkedRoots && f.Pos > 0 && f.Project == "" && sub.Tool == keystore.ToolClaude && filepath.Dir(filepath.Dir(path)) == dir {
					if cwd := launchFolder(path); cwd != "" {
						f.Project = cwd
						roots = append(roots, f)
					}
				}
				if f.Pos > in.Size() { // rewritten
					f = store.LogFile{Path: path}
				}
				if f.Pos < in.Size() {
					jobs = append(jobs, job{f, sub, in.ModTime(), in.Size()})
				}
				return nil
			})
		}
	}
	for _, f := range roots {
		if err := s.DB.AddHistory(ctx, f, nil); err != nil {
			return err
		}
	}
	if len(roots) > 0 {
		s.DB.Forget()
	}
	s.checkedRoots = true
	// Oldest first: a conversation that moved to another account is in both logs, and what is
	// in both was used under the first.
	slices.SortStableFunc(jobs, func(a, b job) int {
		if x, y := a.size-a.Pos > huge, b.size-b.Pos > huge; x != y {
			if x {
				return 1
			}
			return -1
		}
		return a.mod.Compare(b.mod)
	})
	s.set(func(st *State) {
		if st.State != "ready" {
			st.State = "reading"
		}
		st.Files, st.FilesLeft, st.Compressed = files, len(jobs), compressed
	})

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ch := make(chan chunk, 4)
	go func() {
		defer close(ch)
		background() // the first time there can be tens of gigabytes
		for _, j := range jobs {
			if ctx.Err() != nil {
				return
			}
			send := func(c chunk) bool {
				select {
				case ch <- c:
					return true
				case <-ctx.Done():
					return false
				}
			}
			if err := read(j, send); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("history: %s: %v", filepath.Base(j.Path), err)
			}
		}
	}()
	for c := range ch {
		for i := range c.rows {
			s.Price(&c.rows[i])
		}
		if err := s.DB.AddHistory(ctx, c.file, c.rows); err != nil {
			return err
		}
		if c.last {
			s.set(func(st *State) { st.FilesLeft = max(0, st.FilesLeft-1) })
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.checked, err = s.DB.DropDoubles(ctx, s.checked); err != nil {
		return err
	}
	s.set(func(st *State) { st.State, st.FilesLeft = "ready", 0 })
	return nil
}

func launchFolder(path string) string {
	f, err := open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	lines := bufio.NewScanner(io.LimitReader(f, 1<<20))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var meta struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(lines.Bytes(), &meta) == nil && meta.Cwd != "" {
			return meta.Cwd
		}
	}
	return ""
}

func logDirs(sub keystore.Subscription) []string {
	if sub.Tool == keystore.ToolCodex {
		return []string{filepath.Join(sub.Dir, "sessions"), filepath.Join(sub.Dir, "archived_sessions")}
	}
	return []string{filepath.Join(sub.Dir, "projects")}
}

// read sends a log's new answers. A line that is still being written is left for later.
func read(j job, send func(chunk) bool) error {
	f, err := open(j.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if j.Pos > 0 && mark(f, j.Pos) != j.Mark { // rewritten, and grown since
		j.LogFile = store.LogFile{Path: j.Path}
	}
	if _, err := f.Seek(j.Pos, io.SeekStart); err != nil {
		return err
	}
	parse, wanted := parseClaude, claudeWanted
	if j.sub.Tool == keystore.ToolCodex {
		parse, wanted = parseCodex, codexWanted
	}
	at := j.LogFile
	c := chunk{file: at}
	byID := map[string]int{}
	r := bufio.NewReaderSize(f, 1<<20)
	var long []byte
	for {
		line, err := r.ReadSlice('\n')
		n := int64(len(line))
		if err == bufio.ErrBufferFull {
			keep := wanted(line[:512])
			long = append(long[:0], line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				n += int64(len(line))
				if keep = keep && n <= longest; keep {
					long = append(long, line...)
				}
			}
			line = long
			if !keep {
				line = nil
			}
		}
		if err != nil {
			break // at the end of the file, or unreadable: go on from here next time
		}
		at.Pos += n
		if line != nil && wanted(line[:min(len(line), 512)]) {
			if rec, ok := parse(line, &at); ok {
				rec.Account, rec.Billing = j.sub.ID, store.BillingPlan
				if i, dup := byID[rec.ResponseID]; !dup {
					byID[rec.ResponseID] = len(c.rows)
					c.rows = append(c.rows, rec)
				} else if rec.OutputTokens >= c.rows[i].OutputTokens {
					c.rows[i] = rec
				}
			}
		}
		if len(c.rows) >= batch || at.Pos-c.file.Pos > huge {
			c.file = at
			c.file.Mark = mark(f, at.Pos)
			if !send(c) {
				return nil
			}
			c = chunk{file: at}
			clear(byID)
		}
	}
	at.Mark = mark(f, at.Pos)
	c.file, c.last = at, true
	send(c)
	return nil
}

// mark identifies what a log holds right before pos. It doesn't move the file's position.
func mark(f io.ReaderAt, pos int64) string {
	b := make([]byte, min(pos, 256))
	if _, err := f.ReadAt(b, pos-int64(len(b))); err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// Claude Code: {"type":"assistant","timestamp":…,"cwd":…,"message":{"id":…,"model":…,"usage":{…}}}, in
// any order, so only lines that are clearly something else are passed over early.
func claudeWanted(start []byte) bool { return !bytes.Contains(start, []byte(`"type":"user"`)) }

func parseClaude(line []byte, f *store.LogFile) (store.Record, bool) {
	if !bytes.Contains(line, []byte(`"assistant"`)) || !bytes.Contains(line, []byte(`"usage":{`)) {
		return store.Record{}, false
	}
	var l struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Cwd       string    `json:"cwd"`
		Session   string    `json:"sessionId"`
		Message   struct {
			ID    string          `json:"id"`
			Model string          `json:"model"`
			Usage json.RawMessage `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "assistant" || l.Message.ID == "" || strings.HasPrefix(l.Message.Model, "<") {
		return store.Record{}, false
	}
	if f.Project == "" && filepath.Base(filepath.Dir(f.Path)) != "subagents" {
		f.Project = l.Cwd
	}
	body, _ := json.Marshal(map[string]any{"type": "message", "id": l.Message.ID, "model": l.Message.Model, "usage": l.Message.Usage})
	p := usage.NewParser(string(keystore.Anthropic), "application/json")
	p.Write(body)
	return record(p.Result(), l.Timestamp, keystore.Anthropic, "claude-code", l.Cwd, l.Session)
}

// Codex: {"timestamp":…,"type":"token_usage_record","payload":{"response_id":…,"model":…,"usage":{…}}}.
// Its session_meta line, the first one, says where the session runs.
func codexWanted(start []byte) bool {
	start = start[:min(len(start), 200)]
	return bytes.Contains(start, []byte(`"token_usage_record"`)) || bytes.Contains(start, []byte(`"session_meta"`))
}

func parseCodex(line []byte, f *store.LogFile) (store.Record, bool) {
	var l struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Cwd      string `json:"cwd"`
			Response string `json:"response_id"`
			Thread   string `json:"thread_id"`
			Model    string `json:"model"`
			Usage    struct {
				Input      int64 `json:"input_tokens"`
				Cached     int64 `json:"cached_input_tokens"`
				CacheWrite int64 `json:"cache_write_input_tokens"`
				Output     int64 `json:"output_tokens"`
				Reasoning  int64 `json:"reasoning_output_tokens"`
			} `json:"usage"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &l) != nil {
		return store.Record{}, false
	}
	p := l.Payload
	if l.Type == "session_meta" {
		if f.Project == "" { // a forked session repeats its parent's
			f.Project = p.Cwd
		}
		return store.Record{}, false
	}
	u := usage.Usage{Found: true, ResponseID: p.Response, Model: p.Model, CacheReadTokens: p.Usage.Cached, CacheWrite5mTokens: p.Usage.CacheWrite,
		InputTokens: max(0, p.Usage.Input-p.Usage.Cached-p.Usage.CacheWrite), OutputTokens: p.Usage.Output, ReasoningTokens: p.Usage.Reasoning}
	return record(u, l.Timestamp, keystore.OpenAI, "codex", f.Project, p.Thread)
}

func record(u usage.Usage, ts time.Time, prov keystore.Provider, client, cwd, session string) (store.Record, bool) {
	r := store.Record{
		TS: ts, Provider: string(prov), Client: client, SessionID: session, Model: u.Model, ResponseID: u.ResponseID,
		InputTokens: u.InputTokens, CacheReadTokens: u.CacheReadTokens, CacheWrite5mTokens: u.CacheWrite5mTokens, CacheWrite1hTokens: u.CacheWrite1hTokens,
		OutputTokens: u.OutputTokens, ReasoningTokens: u.ReasoningTokens, WebSearchRequests: u.WebSearchRequests,
		ServiceTier: u.ServiceTier, Speed: u.Speed, InferenceGeo: u.InferenceGeo,
	}
	if cwd != "" {
		r.Project = filepath.Base(cwd)
	}
	return r, r.ResponseID != "" && !ts.IsZero() && r.Billable()
}
