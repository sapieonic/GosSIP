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
	// TrafficKnown is an in-dialog request (ACK, BYE, re-INVITE, UPDATE,
	// INFO, PRACK, or an OPTIONS keep-alive, MESSAGE, REFER, NOTIFY or
	// SUBSCRIBE) whose Call-ID and To tag name a dialog the edge holds
	// (live or being set up, the To tag being the one the edge issued); see
	// ClassifySIPKnown. It takes from a per-IP bucket of its own
	// (Limits.KnownRate): a source that does not know the edge's tag cannot
	// put anything in it, so forged requests cannot drain the bucket the
	// trunk's real in-dialog requests need, and a source that does (the
	// carrier) still cannot send unbounded work. A request that could start
	// a dialog never gets it.
	TrafficKnown
	// TrafficStray is a response that cannot match a client transaction of
	// the edge: its first Via has no RFC 3261 branch (magic cookie
	// "z9hG4bK"). Every request the edge sends carries such a branch and a
	// response echoes it, so dropping a stray response never drops a real
	// one. It is always dropped (DropStray), before parsing. Only datagrams
	// get it: on a stream connection such a response is TrafficResponse
	// (SIPStream, ClassifySIPStreamKnown).
	TrafficStray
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
	case TrafficStray:
		return "stray_response"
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
// the exact "SIP/2.0 " prefix as a response; a response whose first Via
// carries no z9hG4bK branch is TrafficStray (it can match no transaction of
// the edge; on a stream connection see ClassifySIPStreamKnown). ACK and CANCEL are
// TrafficDialog: they continue a transaction and never draw a response
// that could amplify. BYE, PRACK, UPDATE, INFO and INVITE are TrafficDialog
// only with a tag parameter on their To header (RFC 3261 §12.2); a forged
// tag merely moves the request to the larger bucket and draws a 481. A
// request that repeats To, From, Call-ID or CSeq is always TrafficNew:
// sipgo keeps the last of them, so the classifier will not guess which one
// counts (the stack refuses such a request with 400).
func ClassifySIP(b []byte) Traffic { return ClassifySIPKnown(b, nil) }

// ClassifySIPKnown is ClassifySIP with a dialog lookup (ADR 0007, lead
// decision D4, amended by ADR 0042). known(callID, toTag) reports whether
// the edge holds a dialog with that Call-ID whose local tag is toTag; with an
// empty toTag, whether it holds any dialog with that Call-ID. When known is
// not nil:
//
//   - a request whose method may come inside a dialog (dialogMethod: ACK,
//     BYE, INVITE, UPDATE, INFO, PRACK, OPTIONS, MESSAGE, REFER, NOTIFY,
//     SUBSCRIBE) with a single Call-ID
//     (SIPCallID), a single To header whose tag known accepts, and no
//     repeated From or CSeq is TrafficKnown;
//   - a CANCEL, or an ACK without a To tag, whose Call-ID known accepts is
//     TrafficDialog (neither names a dialog by tag);
//   - any other request that ClassifySIP would put in the dialog bucket is
//     TrafficNew.
//
// A spoofed source that does not know the edge's tag can then neither drain
// the bucket a trunk's real in-dialog requests take from, nor get in-dialog
// treatment for a dialog that does not exist. An out-of-dialog request (no
// To tag: a new INVITE, OPTIONS, REGISTER, MESSAGE, NOTIFY, ...), or one
// whose To tag the edge did not issue, always takes the tight bucket, even
// with a live Call-ID (audits VOIP-2, DOS-1).
// Responses and keep-alives are sorted as by ClassifySIP. known must not
// retain its arguments.
func ClassifySIPKnown(b []byte, known func(callID, toTag []byte) bool) Traffic {
	return classifyMessages(b, known, classifyKnown)
}

// ClassifySIPStreamKnown is ClassifySIPKnown for bytes read from a stream
// connection (TCP), when they cannot be framed with SIPStream: a response
// without an RFC 3261 branch is TrafficResponse, not TrafficStray (see
// classifyStream).
func ClassifySIPStreamKnown(b []byte, known func(callID, toTag []byte) bool) Traffic {
	return classifyMessages(b, known, classifyStream)
}

// classifyStream sorts the message at the start of b as classifyKnown does,
// except that a stray response is TrafficResponse. The stray check guards
// against a source that forges a trunk's address on UDP; a TCP connection
// cannot be opened with a forged address, and a read filter cannot drop one
// message of a stream and keep it framed, so on a stream the check would
// only close the connection, and every dialog signalled on it, because the
// trunk sent one malformed or misrouted response (review D3, ADR 0042).
// sipgo parses such a response and drops it, as it matches no transaction.
func classifyStream(b []byte, known func(callID, toTag []byte) bool) Traffic {
	if k := classifyKnown(b, known); k != TrafficStray {
		return k
	}
	return TrafficResponse
}

func classifyMessages(b []byte, known func(callID, toTag []byte) bool, one func([]byte, func(callID, toTag []byte) bool) Traffic) Traffic {
	worst := one(b, known)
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
		worst = stricter(worst, one(b, known))
	}
}

// rank orders kinds from the strictest (lowest) to the most lenient. A stray
// response is the strictest: it drops the whole datagram.
func rank(t Traffic) int {
	switch t {
	case TrafficStray:
		return -1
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
func classifyKnown(b []byte, known func(callID, toTag []byte) bool) Traffic {
	k := classifyOne(b)
	if known == nil || !isRequest(b) {
		return k // no lookup, a response, a keep-alive or garbage
	}
	line, rest := cutLine(skipCRLF(b))
	method, _, _ := split3(line)
	tag, exact, single := dialogHeaders(rest)
	id, ok := SIPCallID(b)
	if ok && single { // a repeated To/From/Call-ID/CSeq is never in-dialog
		// guard:M41 a live Call-ID exempts only in-dialog requests from the bucket.
		if len(tag) > 0 && exact && dialogMethod(method) {
			// guard:M61 and only with the To tag the edge issued for that Call-ID.
			if known(id, tag) {
				return TrafficKnown
			}
		} else if (equalFold(method, "CANCEL") || equalFold(method, "ACK") && tag == nil) && known(id, nil) {
			return TrafficDialog
		}
	}
	if k == TrafficDialog {
		return TrafficNew
	}
	return k
}

// dialogMethod reports whether a peer may send a request with this method
// inside a dialog the edge holds: the methods the dialog layer handles (ACK,
// BYE, re-INVITE, UPDATE, INFO, PRACK) and those a carrier may send in a
// dialog although the edge answers them itself or refuses them (OPTIONS, the
// usual in-dialog keep-alive; MESSAGE, REFER, NOTIFY, SUBSCRIBE). Each still
// needs the To tag the edge issued to be TrafficKnown. CANCEL is handled
// apart; REGISTER and PUBLISH never belong to a dialog and are always
// limited tightly (review D1 of the audit, ADR 0042).
func dialogMethod(m []byte) bool {
	switch len(m) {
	case 3:
		return equalFold(m, "ACK") || equalFold(m, "BYE")
	case 4:
		return equalFold(m, "INFO")
	case 5:
		return equalFold(m, "PRACK") || equalFold(m, "REFER")
	case 6:
		return equalFold(m, "INVITE") || equalFold(m, "UPDATE") || equalFold(m, "NOTIFY")
	case 7:
		return equalFold(m, "OPTIONS") || equalFold(m, "MESSAGE")
	case 9:
		return equalFold(m, "SUBSCRIBE")
	}
	return false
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
		if !hasRFC3261Branch(rest) { // guard:M63 a response without our kind of branch is never parsed
			return TrafficStray
		}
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

// hasRFC3261Branch reports whether the first Via header (or "v") of the
// header section h carries, in its first hop, a branch parameter whose value
// starts with the RFC 3261 magic cookie "z9hG4bK". It is lenient about
// white space around ';' and '=' and about letter case, so a trunk that
// rewrites the spelling of our Via is never caught: it errs towards keeping
// a response. It does not allocate.
func hasRFC3261Branch(h []byte) bool {
	for len(h) > 0 {
		line, rest := cutLine(h)
		if len(line) == 0 {
			return false // end of headers: no Via
		}
		end := len(h) - len(rest)
		for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
			_, rest = cutLine(rest)
			end = len(h) - len(rest)
		}
		if c := bytes.IndexByte(line, ':'); c > 0 {
			if name := trimLWS(line[:c]); equalFold(name, "via") || equalFold(name, "v") {
				return hopHasBranch(h[c+1 : end])
			}
		}
		h = rest
	}
	return false
}

// hopHasBranch looks for ";branch=z9hG4bK" in the first hop of a Via value
// (up to the first comma).
func hopHasBranch(v []byte) bool {
	if i := bytes.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	for {
		i := bytes.IndexByte(v, ';')
		if i < 0 {
			return false
		}
		v = skipLWS(v[i+1:])
		if len(v) < len("branch") || !equalFold(v[:len("branch")], "branch") {
			continue
		}
		p := skipLWS(v[len("branch"):])
		if len(p) == 0 || p[0] != '=' {
			continue
		}
		p = skipLWS(p[1:])
		if len(p) >= len(magicCookie) && equalFold(p[:len(magicCookie)], magicCookie) {
			return true
		}
	}
}

// magicCookie starts every branch of an RFC 3261 client (RFC 3261 §8.1.1.7).
const magicCookie = "z9hG4bK"

func skipLWS(v []byte) []byte {
	for len(v) > 0 && isLWS(v[0]) {
		v = v[1:]
	}
	return v
}

func classifyRequest(method, headers []byte) Traffic {
	tag, _, single := dialogHeaders(headers)
	if !single {
		return TrafficNew
	}
	switch {
	case equalFold(method, "ACK"), equalFold(method, "CANCEL"):
		return TrafficDialog
	case equalFold(method, "INVITE"), equalFold(method, "BYE"), equalFold(method, "PRACK"),
		equalFold(method, "UPDATE"), equalFold(method, "INFO"):
		if tag != nil {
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

// dialogHeaders scans the header section h for the headers that identify a
// dialog. tag is the To header's tag value (nil when it has none, see
// tagParam) and exact reports that sipgo reads the same value. single is
// false when To, From, Call-ID or CSeq appears more than once, in any
// spelling (sipgo keeps the last; the stack refuses such a request, see
// sip.Stack's sanity checks): the caller must not treat such a request as
// in-dialog. Header lines end in CRLF; lines starting with SP or HT continue
// the previous header; an empty line ends the section. It does not allocate.
func dialogHeaders(h []byte) (tag []byte, exact, single bool) {
	var nTo, nFrom, nCallID, nCSeq int
	for len(h) > 0 {
		line, rest := cutLine(h)
		if len(line) == 0 {
			break // end of headers
		}
		end := len(h) - len(rest) // header with its continuation lines
		for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
			_, rest = cutLine(rest)
			end = len(h) - len(rest)
		}
		if c := bytes.IndexByte(line, ':'); c > 0 {
			switch name := trimLWS(line[:c]); {
			case equalFold(name, "to"), equalFold(name, "t"):
				nTo++
				tag, exact = tagParam(h[c+1 : end])
			case equalFold(name, "from"), equalFold(name, "f"):
				nFrom++
			case equalFold(name, "call-id"), equalFold(name, "i"):
				nCallID++
			case equalFold(name, "cseq"):
				nCSeq++
			}
		}
		h = rest
	}
	if nTo > 1 || nFrom > 1 || nCallID > 1 || nCSeq > 1 { // guard:M60 a repeated dialog header is never in-dialog
		return nil, false, false
	}
	return tag, exact, true
}

// tagParam scans a name-addr or addr-spec header value for a "tag" header
// parameter with a non-empty value and returns that value, or nil. Parameters inside <...> belong to the URI
// and quoted strings are skipped. The match is at least as strict as sipgo's:
// the name is lower-case "tag" right after ';' and right before '=' (sipgo
// does not see "TAG", "; tag" or "tag ="), and, as in sipgo, the last tag
// parameter wins, so "tag=abc;tag=" has no tag (threat model §7.2). A tag sipgo
// would not see never moves a request to the dialog bucket. exact reports
// that sipgo reads exactly tag as the value: false when white space follows
// the value before a further parameter ("tag=abc ;x=1" is "abc " to sipgo).
func tagParam(v []byte) (tag []byte, exact bool) {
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
			rest := v[i+1:]
			if !bytes.HasPrefix(rest, tagName) || len(rest) > len(tagName) && isTokenChar(rest[len(tagName)]) {
				continue // another parameter, such as tagx
			}
			// A tag parameter; only "tag=<value>" can hold a tag, any other
			// spelling counts as an empty one. The last one wins.
			tag, exact = nil, false
			if len(rest) > len(tagName) && rest[len(tagName)] == '=' {
				tag, exact = tagValue(rest[len(tagName)+1:])
			}
		}
	}
	return tag, exact
}

var tagName = []byte("tag")

// tagValue returns the non-empty token at the start of v if it ends the
// parameter: at the end, at ';', or at white space followed only by white
// space up to the next ';' or the end; otherwise nil. sipgo keeps everything
// up to the next ';' as the value ("abc x" for "tag=abc x"); such a value is
// not taken as a tag here. exact is false when white space comes before a
// further ';' (sipgo trims white space only at the end of the header).
func tagValue(v []byte) (tag []byte, exact bool) {
	n := 0
	for n < len(v) && isTokenChar(v[n]) {
		n++
	}
	if n == 0 {
		return nil, false
	}
	tag = v[:n]
	for i := n; i < len(v); i++ {
		switch {
		case v[i] == ';':
			return tag, i == n
		case !isLWS(v[i]):
			return nil, false
		}
	}
	return tag, true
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
