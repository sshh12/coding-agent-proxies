// Package usage extracts billable token usage from provider responses as they stream
// through the proxy, without buffering or delaying the stream.
package usage

import (
	"bytes"
	"strings"
)

// Usage is provider-neutral. InputTokens excludes cache reads and cache writes, so
// cost = Σ(count × rate) with no double counting for either provider.
type Usage struct {
	Found    bool
	Complete bool // the response's terminal usage event was seen

	Model      string
	ResponseID string

	InputTokens        int64 // uncached input
	CacheReadTokens    int64
	CacheWrite5mTokens int64 // Anthropic 5m TTL / OpenAI 30m write
	CacheWrite1hTokens int64 // Anthropic 1h TTL / OpenAI 12h write
	OutputTokens       int64 // includes reasoning tokens
	ReasoningTokens    int64 // informational (already inside OutputTokens)
	WebSearchRequests  int64
	WebFetchRequests   int64

	ServiceTier  string
	Speed        string
	InferenceGeo string

	// Partial is roughly how many output tokens went by in a stream. It only matters when
	// the stream was cut off before the provider said how many there were.
	Partial int64

	Error string
	Raw   string // final provider usage object, for audit and re-derivation
}

// TotalInput is every prompt token billed on the request (used for long-context tiers).
func (u Usage) TotalInput() int64 {
	return u.InputTokens + u.CacheReadTokens + u.CacheWrite5mTokens + u.CacheWrite1hTokens
}

func (u Usage) TotalTokens() int64 { return u.TotalInput() + u.OutputTokens }

// Parser consumes a response body incrementally.
type Parser interface {
	Write(p []byte)
	Result() Usage
}

// handler is the provider-specific half of a parser.
type handler interface {
	wants(event string, data []byte) bool // cheap pre-filter before JSON decoding
	event(event string, data []byte)
	body(data []byte)
	result() Usage
}

// NewParser picks a parser from the provider and response content type.
func NewParser(provider, contentType string) Parser {
	var h handler
	switch provider {
	case "anthropic":
		h = &anthropicHandler{}
	case "openai":
		h = &openaiHandler{}
	default:
		return nopParser{}
	}
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "text/event-stream"):
		return &sseParser{h: h}
	case strings.Contains(ct, "json"):
		return &jsonParser{h: h}
	}
	return nopParser{}
}

type nopParser struct{}

func (nopParser) Write([]byte)  {}
func (nopParser) Result() Usage { return Usage{} }

const maxBuffered = 64 << 20

// jsonParser buffers a (non-streaming) JSON body and decodes it at the end.
type jsonParser struct {
	h        handler
	buf      bytes.Buffer
	overflow bool
}

func (p *jsonParser) Write(b []byte) {
	if p.overflow {
		return
	}
	if p.buf.Len()+len(b) > maxBuffered {
		p.overflow = true
		p.buf.Reset()
		return
	}
	p.buf.Write(b)
}

func (p *jsonParser) Result() Usage {
	if !p.overflow && p.buf.Len() > 0 {
		p.h.body(p.buf.Bytes())
	}
	u := p.h.result()
	u.Complete = u.Found
	return u
}

// sseParser implements just enough of the SSE wire format: `event:` and `data:`
// fields, multi-line data, blank-line dispatch, CRLF tolerance.
type sseParser struct {
	h         handler
	partial   []byte
	overflow  bool
	event     string
	data      []byte
	dataLines int
	seen      int64 // see Usage.Partial
}

func (p *sseParser) Write(b []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if !p.overflow && len(p.partial)+len(b) <= maxBuffered {
				p.partial = append(p.partial, b...)
			} else {
				p.overflow = true
			}
			return
		}
		seg := b[:i]
		b = b[i+1:]
		if len(p.partial) == 0 && !p.overflow {
			p.line(seg)
			continue
		}
		if !p.overflow && len(p.partial)+len(seg) <= maxBuffered {
			p.partial = append(p.partial, seg...)
			p.line(p.partial)
		}
		p.partial, p.overflow = p.partial[:0], false
	}
}

func (p *sseParser) line(l []byte) {
	l = bytes.TrimSuffix(l, []byte{'\r'})
	if len(l) == 0 {
		p.dispatch()
		return
	}
	if l[0] == ':' {
		return
	}
	field, val, _ := bytes.Cut(l, []byte{':'})
	val = bytes.TrimPrefix(val, []byte{' '})
	switch string(field) {
	case "event":
		p.event = string(val)
	case "data":
		if p.dataLines > 0 {
			p.data = append(p.data, '\n')
		}
		p.data = append(p.data, val...)
		p.dataLines++
	}
}

func (p *sseParser) dispatch() {
	if p.dataLines > 0 {
		switch start := p.data[:min(len(p.data), 80)]; { // not every stream names its events
		case bytes.Contains(start, []byte(`"content_block_delta"`)): // Claude: a few words, in about 100 bytes of wrapping
			p.seen += int64(max(1, (len(p.data)-100)/4))
		case bytes.Contains(start, []byte(`.delta"`)): // OpenAI: one token
			p.seen++
		}
		if p.h.wants(p.event, p.data) {
			p.h.event(p.event, p.data)
		}
	}
	p.event, p.data, p.dataLines = "", p.data[:0], 0
}

func (p *sseParser) Result() Usage {
	if len(p.partial) > 0 && !p.overflow {
		p.line(p.partial)
		p.partial = p.partial[:0]
	}
	p.dispatch()
	u := p.h.result()
	u.Partial = p.seen
	return u
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func nonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
