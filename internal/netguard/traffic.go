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
	// TrafficKnown is an in-dialog or transaction-continuing request (ACK,
	// CANCEL, or a To tag) whose Call-ID belongs to a dialog the edge knows
	// (live or being set up); see ClassifySIPKnown. Like a response it must
	// come from an allowed source but takes no token: forged in-dialog
	// requests cannot drain a bucket that the trunk's real requests need. A
	// request that could start a dialog never gets it.
	TrafficKnown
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
	case TrafficKnown:
		return "known_dialog"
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
func ClassifySIP(b []byte) Traffic { return ClassifySIPKnown(b, nil) }

// ClassifySIPKnown is ClassifySIP with a dialog lookup (ADR 0007, lead
// decision D4). When known is not nil, an in-dialog or transaction-continuing
// request (ACK, CANCEL, or any request whose first To header carries a tag)
// whose single Call-ID header (SIPCallID) known reports as a live or pending
// dialog is TrafficKnown, and any other request that ClassifySIP would put in
// the dialog bucket is TrafficNew: a spoofed source can then neither drain the
// bucket a trunk's real in-dialog requests take from, nor get in-dialog
// treatment for a dialog that does not exist. An out-of-dialog request (no To
// tag: a new INVITE, OPTIONS, REGISTER, ...) always takes the tight bucket,
// even with a live Call-ID: a source that knows one, or has just made one
// known with its own INVITE, cannot send new calls at any rate (audit
// VOIP-2). Responses and keep-alives are sorted as by ClassifySIP. known must
// not retain its argument.
func ClassifySIPKnown(b []byte, known func(callID []byte) bool) Traffic {
	worst := classifyKnown(b, known)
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
		worst = stricter(worst, classifyKnown(b, known))
	}
}

// rank orders kinds from the strictest (lowest) to the most lenient.
func rank(t Traffic) int {
	switch t {
	case TrafficDialog:
		return 1
	case TrafficKnown:
		return 2
	case TrafficResponse:
		return 3
	}
	return 0 // TrafficNew, TrafficConn
}

// stricter returns the stricter of two kinds.
func stricter(a, b Traffic) Traffic {
	if rank(b) < rank(a) {
		return b
	}
	return a
}

// classifyKnown sorts the message at the start of b, applying known as
// ClassifySIPKnown describes.
func classifyKnown(b []byte, known func([]byte) bool) Traffic {
	k := classifyOne(b)
	if known == nil || !isRequest(b) {
		return k // no lookup, a response, a keep-alive or garbage
	}
	// guard:M41 a live Call-ID exempts only in-dialog requests from the bucket.
	if id, ok := SIPCallID(b); ok && inDialog(b) && known(id) {
		return TrafficKnown
	}
	if k == TrafficDialog {
		return TrafficNew
	}
	return k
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
	p0, p2, ok := split3(line)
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

// isRequest reports whether the message at the start of b has a request
// start line, as classifyOne (and sipgo) tell one.
func isRequest(b []byte) bool {
	line, _ := cutLine(skipCRLF(b))
	_, p2, ok := split3(line)
	return ok && isRequestTail(p2)
}

// inDialog reports whether the request at the start of b continues a
// transaction (ACK, CANCEL) or names a dialog (a tag on its first To header,
// RFC 3261 §12.2). Anything else is out of dialog.
func inDialog(b []byte) bool {
	line, rest := cutLine(skipCRLF(b))
	method, _, ok := split3(line)
	if !ok {
		return false
	}
	return equalFold(method, "ACK") || equalFold(method, "CANCEL") || toHasTag(rest)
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

// split3 splits a start line at its first two spaces, as sipgo does, and
// returns the first and the third part.
func split3(line []byte) (p0, p2 []byte, ok bool) {
	i := bytes.IndexByte(line, ' ')
	if i < 0 {
		return nil, nil, false
	}
	p0, line = line[:i], line[i+1:]
	i = bytes.IndexByte(line, ' ')
	if i < 0 {
		return nil, nil, false
	}
	return p0, line[i+1:], true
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

// hasTagParam scans a name-addr or addr-spec header value for a "tag" header
// parameter with a non-empty value. Parameters inside <...> belong to the URI
// and quoted strings are skipped. The match is at least as strict as sipgo's:
// the name is lower-case "tag" right after ';' and right before '=' (sipgo
// does not see "TAG", "; tag" or "tag ="), and, as in sipgo, the last tag
// parameter wins, so "tag=abc;tag=" has no tag (threat model §7.2). A tag sipgo
// would not see never moves a request to the dialog bucket.
func hasTagParam(v []byte) bool {
	inQuote, inAngle := false, false
	found, ok := false, false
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
			rest := v[i+1:]
			if !bytes.HasPrefix(rest, tagName) || len(rest) > len(tagName) && isTokenChar(rest[len(tagName)]) {
				continue // another parameter, such as tagx
			}
			// A tag parameter; only "tag=<value>" can hold a tag, any other
			// spelling counts as an empty one.
			found = true
			ok = len(rest) > len(tagName) && rest[len(tagName)] == '=' && isTagValue(rest[len(tagName)+1:])
		}
	}
	return found && ok
}

var tagName = []byte("tag")

// isTagValue reports whether v starts with a non-empty token that ends the
// parameter: at the end, at ';', or at white space followed only by white
// space up to the next ';' or the end. sipgo keeps everything up to the next
// ';' as the value ("abc x" for "tag=abc x"); such a value is not taken as a
// tag here.
func isTagValue(v []byte) bool {
	n := 0
	for n < len(v) && isTokenChar(v[n]) {
		n++
	}
	if n == 0 {
		return false
	}
	for ; n < len(v); n++ {
		switch {
		case v[n] == ';':
			return true
		case !isLWS(v[n]):
			return false
		}
	}
	return true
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
