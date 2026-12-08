package netguard

import "bytes"

// Traffic is the kind of a packet as far as rate limiting is concerned. The
// zero value is TrafficNew, the strictest kind, so anything not positively
// recognised is limited tightly.
type Traffic uint8

// Traffic kinds.
const (
	// TrafficNew is an out-of-dialog request (INVITE without a To tag,
	// OPTIONS, REGISTER, ...) or anything ClassifySIP does not recognise.
	// It takes from the tight per-IP bucket (Limits.Rate).
	TrafficNew Traffic = iota
	// TrafficDialog is an in-dialog or transaction-continuing request, or a
	// bare CRLF keep-alive. It takes from the large per-IP bucket
	// (Limits.DialogRate).
	TrafficDialog
	// TrafficResponse is a SIP response. It is never rate limited: it can
	// only complete a client transaction we started (sipgo drops unmatched
	// responses), and dropping a trunk's responses kills live calls.
	TrafficResponse
	// TrafficConn is a new TCP connection. It takes from the tight bucket.
	TrafficConn
)

// String returns a short name for the kind.
func (t Traffic) String() string {
	switch t {
	case TrafficNew:
		return "new"
	case TrafficDialog:
		return "dialog"
	case TrafficResponse:
		return "response"
	case TrafficConn:
		return "conn"
	}
	return "unknown"
}

// ClassifySIP sorts the raw bytes of a datagram before any parsing. When b
// holds more than one message framed by Content-Length (as a stream read
// may), it returns the strictest kind among them, so requests never hide
// behind a response. Use SIPStream to frame a TCP connection across reads.
// It never panics and allocates only for a folded Content-Length header.
//
// Each message is sorted as follows.
//
// Its rule is to err only towards TrafficNew: a message it is not sure
// about is limited tightly. It mirrors how sipgo tells requests from
// responses (a start line whose third part is one token starting with
// "sip" is a request, even if it begins with "SIP/2.0 "), and accepts only
// the exact "SIP/2.0 " prefix as a response. ACK and CANCEL are always
// TrafficDialog: they continue a transaction and never draw a response
// that could amplify. BYE, PRACK, UPDATE, INFO and INVITE are TrafficDialog
// only with a tag parameter on the first To header (RFC 3261 §12.2); a
// forged tag merely moves the request to the larger bucket and draws a 481.
func ClassifySIP(b []byte) Traffic {
	worst := classifyOne(b)
	for {
		b = skipCRLF(b)
		off, clen := 0, -1
		end, st := scanHeader(b, &off, &clen)
		if st != scanDone || clen < 0 || clen >= len(b)-end {
			return worst
		}
		b = b[end+clen:]
		if len(bytes.Trim(b, "\r\n")) == 0 {
			return worst // trailing keep-alive
		}
		worst = min(worst, classifyOne(b)) // TrafficNew < TrafficDialog < TrafficResponse
	}
}

func skipCRLF(b []byte) []byte {
	for len(b) >= 2 && b[0] == '\r' && b[1] == '\n' {
		b = b[2:]
	}
	return b
}

// classifyOne sorts the message at the start of b.
func classifyOne(b []byte) Traffic {
	// Leading CRLFs: stream keep-alives (RFC 3261 §7.5, RFC 5626 §4.4.1).
	for len(b) >= 2 && b[0] == '\r' && b[1] == '\n' {
		b = b[2:]
	}
	if len(b) == 0 {
		return TrafficDialog
	}
	line, rest := cutLine(b)
	p0, _, p2, ok := split3(line)
	if !ok {
		return TrafficNew
	}
	if isRequestTail(p2) {
		return classifyRequest(p0, rest)
	}
	if hasPrefix(line, "SIP/2.0 ") {
		return TrafficResponse
	}
	return TrafficNew
}

func classifyRequest(method, headers []byte) Traffic {
	switch {
	case equalFold(method, "ACK"), equalFold(method, "CANCEL"):
		return TrafficDialog
	case equalFold(method, "INVITE"), equalFold(method, "BYE"), equalFold(method, "PRACK"),
		equalFold(method, "UPDATE"), equalFold(method, "INFO"):
		if toHasTag(headers) {
			return TrafficDialog
		}
	}
	return TrafficNew
}

// cutLine splits b at its first CR, as sipgo does (a CR must start CRLF).
func cutLine(b []byte) (line, rest []byte) {
	for i, c := range b {
		if c == '\r' {
			if i+1 < len(b) && b[i+1] == '\n' {
				return b[:i], b[i+2:]
			}
			return b[:i], nil
		}
	}
	return b, nil
}

// split3 splits a start line at its first two spaces, as sipgo does.
func split3(line []byte) (p0, p1, p2 []byte, ok bool) {
	i := bytes.IndexByte(line, ' ')
	if i < 0 {
		return nil, nil, nil, false
	}
	p0, line = line[:i], line[i+1:]
	i = bytes.IndexByte(line, ' ')
	if i < 0 {
		return nil, nil, nil, false
	}
	return p0, line[:i], line[i+1:], true
}

// isRequestTail mirrors sipgo's request test on the third start-line part.
func isRequestTail(p2 []byte) bool {
	if len(p2) < 3 || bytes.IndexByte(p2, ' ') >= 0 {
		return false
	}
	return string(p2[:3]) == "sip" || string(p2[:3]) == "SIP"
}

// toHasTag reports whether the first To header in the header section h
// carries a tag parameter. Header lines end in CRLF; lines starting with SP
// or HT continue the previous header; an empty line ends the section.
func toHasTag(h []byte) bool {
	for len(h) > 0 {
		line, rest := cutLine(h)
		if len(line) == 0 {
			return false // end of headers
		}
		end := len(h) - len(rest) // header with its continuation lines
		for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
			_, rest = cutLine(rest)
			end = len(h) - len(rest)
		}
		if c := bytes.IndexByte(line, ':'); c > 0 {
			name := trimLWS(line[:c])
			if equalFold(name, "to") || equalFold(name, "t") {
				start := c + 1
				return hasTagParam(h[start:end])
			}
		}
		h = rest
	}
	return false
}

var tagEq = []byte("tag=")

// hasTagParam scans a name-addr or addr-spec header value for a ";tag="
// header parameter with a non-empty value. Parameters inside <...> belong
// to the URI and quoted strings are skipped. The match is as strict as
// sipgo's (lower-case "tag", no white space around ';' or '='), so a tag
// sipgo would not see never moves a request to the dialog bucket.
func hasTagParam(v []byte) bool {
	inQuote, inAngle := false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case inQuote:
			switch c {
			case '\\':
				i++
			case '"':
				inQuote = false
			}
		case inAngle:
			if c == '>' {
				inAngle = false
			}
		case c == '"':
			inQuote = true
		case c == '<':
			inAngle = true
		case c == ';':
			if bytes.HasPrefix(v[i+1:], tagEq) && isTagValue(v[i+5:]) {
				return true
			}
		}
	}
	return false
}

// isTagValue reports whether v starts with a non-empty token that ends the
// parameter: at the end, at ';' or at white space.
func isTagValue(v []byte) bool {
	n := 0
	for n < len(v) && isTokenChar(v[n]) {
		n++
	}
	if n == 0 {
		return false
	}
	return n == len(v) || v[n] == ';' || isLWS(v[n])
}

func isLWS(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

func trimLWS(v []byte) []byte {
	for len(v) > 0 && isLWS(v[0]) {
		v = v[1:]
	}
	for len(v) > 0 && isLWS(v[len(v)-1]) {
		v = v[:len(v)-1]
	}
	return v
}

// isTokenChar reports whether c may appear in an RFC 3261 token.
func isTokenChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	switch c {
	case '-', '.', '!', '%', '*', '_', '+', '`', '\'', '~':
		return true
	}
	return false
}

func hasPrefix(b []byte, p string) bool {
	return len(b) >= len(p) && string(b[:len(p)]) == p
}

// equalFold compares ASCII case-insensitively.
func equalFold(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range len(b) {
		x, y := b[i], s[i]
		if 'a' <= x && x <= 'z' {
			x -= 'a' - 'A'
		}
		if 'a' <= y && y <= 'z' {
			y -= 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
