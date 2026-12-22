package usage

import "encoding/binary"

// WSParser reads the server-to-client half of a WebSocket (RFC 6455) and reports
// usage once per model response. The Responses API over WebSocket carries the same
// JSON events as its SSE stream, and one connection serves many turns.
//
// The proxy strips Sec-WebSocket-Extensions from the upgrade request, so frames
// arrive uncompressed. If a compressed (RSV1) or oversized frame shows up anyway,
// parsing stops but bytes keep flowing untouched.
type WSParser struct {
	provider string
	emit     func(Usage)
	h        handler
	buf      []byte
	msg      []byte
	msgOp    byte
	broken   bool
}

func NewWSParser(provider string, emit func(Usage)) *WSParser {
	p := &WSParser{provider: provider, emit: emit}
	p.reset()
	return p
}

func (p *WSParser) reset() {
	switch p.provider {
	case "anthropic":
		p.h = &anthropicHandler{}
	default:
		p.h = &openaiHandler{}
	}
}

// Broken reports whether parsing was abandoned (usage may be missing).
func (p *WSParser) Broken() bool { return p.broken }

func (p *WSParser) Write(b []byte) {
	if p.broken {
		return
	}
	p.buf = append(p.buf, b...)
	for {
		if len(p.buf) < 2 {
			return
		}
		b0, b1 := p.buf[0], p.buf[1]
		fin, rsv, op := b0&0x80 != 0, b0&0x70, b0&0x0f
		masked := b1&0x80 != 0
		n := uint64(b1 & 0x7f)
		off := 2
		switch n {
		case 126:
			if len(p.buf) < 4 {
				return
			}
			n, off = uint64(binary.BigEndian.Uint16(p.buf[2:4])), 4
		case 127:
			if len(p.buf) < 10 {
				return
			}
			n, off = binary.BigEndian.Uint64(p.buf[2:10]), 10
		}
		var mask []byte
		if masked {
			if len(p.buf) < off+4 {
				return
			}
			mask, off = p.buf[off:off+4], off+4
		}
		if n > maxBuffered || rsv != 0 {
			p.broken, p.buf, p.msg = true, nil, nil
			return
		}
		if uint64(len(p.buf)-off) < n {
			return // wait for the rest of the frame
		}
		payload := p.buf[off : off+int(n)]
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x1, 0x2:
			p.msgOp, p.msg = op, append(p.msg[:0], payload...)
		case 0x0:
			p.msg = append(p.msg, payload...)
		}
		if fin && op <= 0x2 && p.msgOp == 0x1 {
			p.message(p.msg)
		}
		p.buf = append(p.buf[:0], p.buf[off+int(n):]...)
	}
}

func (p *WSParser) message(m []byte) {
	if !p.h.wants("", m) {
		return
	}
	p.h.event("", m)
	u := p.h.result()
	if u.Complete || (u.Error != "" && !u.Found) {
		p.emit(u)
		p.reset()
	}
}
