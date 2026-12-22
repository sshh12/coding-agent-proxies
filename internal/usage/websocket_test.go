package usage

import (
	"encoding/binary"
	"testing"
)

// frame builds one RFC 6455 frame.
func frame(fin bool, op byte, payload []byte, mask bool) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	out := []byte{b0}
	m := byte(0)
	if mask {
		m = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		out = append(out, m|byte(n))
	case n < 1<<16:
		out = append(out, m|126, 0, 0)
		binary.BigEndian.PutUint16(out[len(out)-2:], uint16(n))
	default:
		out = append(out, m|127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(out[len(out)-8:], uint64(n))
	}
	p := append([]byte(nil), payload...)
	if mask {
		key := []byte{1, 2, 3, 4}
		out = append(out, key...)
		for i := range p {
			p[i] ^= key[i%4]
		}
	}
	return append(out, p...)
}

func TestWSParserMultipleResponses(t *testing.T) {
	var got []Usage
	p := NewWSParser("openai", func(u Usage) { got = append(got, u) })
	big := make([]byte, 70000) // forces the 64-bit length form via a padded delta
	for i := range big {
		big[i] = 'a'
	}
	completed := func(id string, in int) string {
		return `{"type":"response.completed","response":{"id":"` + id + `","model":"gpt-6-luna","usage":{"input_tokens":` +
			itoa(in) + `,"input_tokens_details":{"cached_tokens":10},"output_tokens":5}}}`
	}
	var stream []byte
	stream = append(stream, frame(true, 1, []byte(`{"type":"response.created","response":{"id":"r1","model":"gpt-6-luna"}}`), false)...)
	stream = append(stream, frame(true, 1, []byte(`{"type":"response.output_text.delta","delta":"`+string(big)+`"}`), false)...)
	stream = append(stream, frame(true, 9, []byte("ping"), false)...)
	// a fragmented, masked completion
	c1 := []byte(completed("r1", 100))
	stream = append(stream, frame(false, 1, c1[:20], true)...)
	stream = append(stream, frame(true, 0, c1[20:], true)...)
	stream = append(stream, frame(true, 1, []byte(completed("r2", 300)), false)...)
	for i := 0; i < len(stream); i += 777 { // arbitrary TCP-ish chunking
		p.Write(stream[i:min(i+777, len(stream))])
	}
	if len(got) != 2 || p.Broken() {
		t.Fatalf("want 2 usages, got %d (broken=%v): %+v", len(got), p.Broken(), got)
	}
	if got[0].ResponseID != "r1" || got[0].InputTokens != 90 || got[1].ResponseID != "r2" || got[1].InputTokens != 290 || !got[1].Complete {
		t.Fatalf("got %+v", got)
	}
}

func TestWSParserCompressedFrameStops(t *testing.T) {
	p := NewWSParser("openai", func(Usage) { t.Fatal("must not emit") })
	f := frame(true, 1, []byte(`{"type":"response.completed"}`), false)
	f[0] |= 0x40 // RSV1 = permessage-deflate
	p.Write(f)
	if !p.Broken() {
		t.Fatal("compressed frame should stop parsing")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
