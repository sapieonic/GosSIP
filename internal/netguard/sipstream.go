package netguard

import "bytes"

// MaxSIPMessage is the largest SIP message, in bytes, a stream may carry: sipgo's default
// ParseMaxMessageLength. sipgo closes a connection whose message grows past it, and so
// does SIPStream.
const MaxSIPMessage = 65535

// SIPStream frames the bytes of one SIP stream connection (TCP) the way sipgo's stream
// parser does, so that every message in it meets the rate limit, however the peer packs
// messages into segments: a response followed by requests in one read, a message split
// across reads, keep-alives in between. The zero value is ready for a new connection. It
// is not safe for concurrent use; one goroutine reads a connection.
//
// Framing mirrors sipgo v1.7.5 (sip/parser_stream.go): CRLFs before a start line are
// skipped; lines end in CRLF; a header line is folded with the SP/HT-led lines after it
// that are already in the buffer when its CRLF arrives; the last Content-Length (or "l")
// header gives the body length. Everything sipgo refuses on a stream (a CR without LF, no
// or an invalid Content-Length, a message over MaxSIPMessage) makes the stream broken:
// sipgo closes such a connection, and Feed then refuses every later read so the caller
// closes it too. A message is charged when its header section is complete, before sipgo
// can act on it, because the read that completes it passes Feed first.
type SIPStream struct {
	// Known, when set, sorts every message as ClassifySIPKnown does: an
	// in-dialog request of a known dialog is charged as TrafficKnown, any other
	// in-dialog-looking request as TrafficNew. Set it before the first Feed.
	Known func(callID, toTag []byte) bool

	carry   []byte // the current message from its first byte (CRLFs skipped) while its header section is incomplete
	off     int    // offset in carry of the first header line not yet parsed (0: start line not parsed)
	clen    int    // Content-Length of the current message so far; -1 if none yet
	skipped int    // CRLF bytes skipped before the current message (count towards its size)
	body    int    // body bytes of the last message still to come
	msgs    uint64 // messages whose header section completed
	broken  bool
}

// Feed takes the next read of the connection and calls charge, in order, with the kind of
// every message whose header section completes in it. A read that completes no message is
// charged once as TrafficDialog (keep-alives, a slow header, a body). Feed stops and
// returns false as soon as charge returns false or the stream is broken; the caller must
// then close the connection. It never panics.
func (s *SIPStream) Feed(b []byte, charge func(Traffic) bool) bool {
	if s.broken {
		return false
	}
	charged := false
	ok := s.feed(b, func(k Traffic) bool {
		charged = true
		return charge(k)
	})
	if !ok {
		return false
	}
	if !charged {
		return charge(TrafficDialog)
	}
	return true
}

func (s *SIPStream) feed(b []byte, charge func(Traffic) bool) bool {
	// sipgo drops a short read of only CR and LF between messages as a keep-alive without
	// parsing it (transport_tcp.go), so it must not start a message here either.
	if len(b) <= 4 && s.body == 0 && len(s.carry) == 0 && len(bytes.Trim(b, "\r\n")) == 0 {
		return true
	}
	for len(b) > 0 {
		if s.body > 0 {
			n := min(s.body, len(b))
			s.body -= n
			b = b[n:]
			continue
		}
		buf := b
		if len(s.carry) > 0 {
			s.carry = append(s.carry, b...)
			buf = s.carry
		} else {
			s.off, s.clen = 0, -1
		}
		if s.off == 0 { // before the start line: skip CRLFs, as sipgo does
			for len(buf) >= 2 && buf[0] == '\r' && buf[1] == '\n' {
				buf = buf[2:]
				s.skipped += 2
			}
			if len(buf) == 0 {
				s.carry = s.carry[:0]
				return true
			}
		}
		end, st := scanHeader(buf, &s.off, &s.clen)
		switch st {
		case scanBroken:
			return s.breakStream()
		case scanMore:
			if s.skipped+len(buf) > MaxSIPMessage {
				return s.breakStream()
			}
			s.carry = append(s.carry[:0], buf...) // buf may alias carry; append copies like memmove
			return true
		}
		rest := len(buf) - end // the bytes after the header section, all at the end of b
		if s.clen < 0 || s.skipped+end+s.clen > MaxSIPMessage || rest > len(b) {
			return s.breakStream()
		}
		if !charge(classifyOne(buf[:end], s.Known)) { // never TrafficStray: see ClassifySIPDatagram
			return false
		}
		s.body, s.skipped = s.clen, 0
		s.msgs++
		b = b[len(b)-rest:]
		if cap(s.carry) > 4096 {
			s.carry = nil // do not hold a large buffer for an idle connection
		} else {
			s.carry = s.carry[:0]
		}
	}
	return true
}

func (s *SIPStream) breakStream() bool {
	s.broken = true
	s.carry = nil
	return false
}

type scanStatus uint8

const (
	scanDone   scanStatus = iota // the header section ends at the returned offset
	scanMore                     // more bytes are needed
	scanBroken                   // sipgo would refuse the stream
)

// scanHeader parses the header section of the message at the start of buf, from *off on
// (0: the start line is not parsed yet), as far as buf allows. It records the last
// Content-Length in *clen; an invalid one breaks the stream, as in sipgo. A header line is parsed only once
// its continuation lines present in buf are complete, and folded only with those, which
// is when and how sipgo parses it.
func scanHeader(buf []byte, off, clen *int) (end int, st scanStatus) {
	if *off == 0 {
		n, st := lineEnd(buf, 0)
		if st != scanDone {
			return 0, st
		}
		*off = n
	}
	for {
		pos := *off
		n, st := lineEnd(buf, pos)
		if st != scanDone {
			return 0, st
		}
		if n-pos == 2 { // empty line: end of the header section
			*off = n
			return n, scanDone
		}
		next := n
		for next < len(buf) && (buf[next] == ' ' || buf[next] == '\t') {
			m, st := lineEnd(buf, next)
			if st != scanDone {
				return 0, st
			}
			next = m
		}
		if !contentLength(buf[pos:next], clen) {
			return 0, scanBroken
		}
		*off = next
	}
}

// lineEnd returns the offset just past the CRLF that ends the line at pos.
func lineEnd(buf []byte, pos int) (int, scanStatus) {
	i := bytes.IndexByte(buf[pos:], '\r')
	if i < 0 || pos+i+1 >= len(buf) {
		return 0, scanMore
	}
	if buf[pos+i+1] != '\n' {
		return 0, scanBroken
	}
	return pos + i + 2, scanDone
}

// contentLength checks one header (its first line and continuation lines, each ending in
// CRLF) and records its value if it is Content-Length, as sipgo's ParseHeader would. It
// returns false for an invalid Content-Length, which sipgo refuses.
func contentLength(h []byte, clen *int) bool {
	line, rest := cutLine(h)
	if len(rest) > 0 {
		// Folded: build the line as sipgo does. Rare, so the allocation does not matter.
		folded := append([]byte(nil), line[:trimRightSPHT(line)]...)
		for len(rest) > 0 {
			var cont []byte
			cont, rest = cutLine(rest)
			for len(cont) > 0 && (cont[0] == ' ' || cont[0] == '\t') {
				cont = cont[1:]
			}
			folded = append(folded, ' ')
			folded = append(folded, cont[:trimRightSPHT(cont)]...)
		}
		line = folded
	}
	c := bytes.IndexByte(line, ':')
	if c < 0 {
		return true // sipgo refuses the header and closes the connection; nothing to frame
	}
	name := bytes.TrimSpace(line[:c])
	if !equalFold(name, "content-length") && !equalFold(name, "l") {
		return true
	}
	v, ok := parseUint32(bytes.TrimSpace(line[c+1:]))
	if ok {
		*clen = v
	}
	return ok
}

func trimRightSPHT(b []byte) int {
	n := len(b)
	for n > 0 && (b[n-1] == ' ' || b[n-1] == '\t') {
		n--
	}
	return n
}

// parseUint32 accepts what strconv.ParseUint(s, 10, 32) accepts.
func parseUint32(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		if v > 1<<32-1 {
			return 0, false
		}
	}
	return int(v), true
}

// Idle reports whether the stream is between messages: nothing carried over, no body
// pending and not broken. An idle SIPStream may be dropped and replaced by a zero one
// without changing how later reads are framed.
func (s *SIPStream) Idle() bool { return !s.broken && len(s.carry) == 0 && s.body == 0 }

// Messages returns how many messages have completed their header section so
// far. A connection whose count stays 0 has not yet sent a single message.
func (s *SIPStream) Messages() uint64 { return s.msgs }
