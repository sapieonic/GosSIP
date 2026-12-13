package netguard

import (
	"bytes"

	"github.com/sapieonic/gossip/internal/core"
)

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
	// TrafficStray is a datagram holding a response that cannot match a
	// client transaction of the edge: its first Via has no RFC 3261 branch
	// (magic cookie "z9hG4bK"). Every request the edge sends carries such a
	// branch and a response echoes it, so dropping a stray response never
	// drops a real one. Only ClassifySIPDatagram returns it, and the caller
	// drops the datagram before parsing; it is never given to
	// SourceFilter.Check. On a stream connection such a response is
	// TrafficResponse.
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

// ClassifySIP sorts the raw bytes of a message before any parsing. When b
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
// the exact "SIP/2.0 " prefix as a response. ACK and CANCEL are
// TrafficDialog: they continue a transaction and never draw a response
// that could amplify. BYE, PRACK, UPDATE, INFO and INVITE are TrafficDialog
// only with a tag parameter on their To header (RFC 3261 §12.2); a forged
// tag merely moves the request to the larger bucket and draws a 481. A
// request that repeats To, From, Call-ID or CSeq is always TrafficNew:
// sipgo keeps the last of them, so the classifier will not guess which one
// counts (the stack refuses such a request with 400). The classification
// does not depend on the transport; ClassifySIPDatagram adds the check that
// only applies to datagrams.
func ClassifySIP(b []byte) Traffic { return classifyMessages(b, nil, false) }

// ClassifySIPKnown is ClassifySIP with a dialog lookup (ADR 0007, lead
// decision D4, amended by ADR 0042). known(callID, toTag) reports whether
// the edge holds a dialog with that Call-ID whose local tag is toTag; with an
// empty toTag, whether it holds any dialog with that Call-ID. When known is
// not nil:
//
//   - a request whose method may come inside a dialog (methodPolicies: ACK,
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
	return classifyMessages(b, known, false)
}

// ClassifySIPDatagram is ClassifySIPKnown for a UDP datagram: a response
// whose first Via carries no RFC 3261 branch (magic cookie "z9hG4bK") makes
// the whole datagram TrafficStray. It can match no client transaction of the
// edge, and its source address may be forged. The check guards against a
// source that forges a trunk's address on UDP only: a TCP connection cannot
// be opened with a forged address, and a read filter cannot drop one message
// of a stream and keep it framed, so on a stream the check would only close
// the connection, and every dialog signalled on it, because the trunk sent
// one malformed or misrouted response (review D3, ADR 0042). sipgo parses
// such a response and drops it, as it matches no transaction.
func ClassifySIPDatagram(b []byte, known func(callID, toTag []byte) bool) Traffic {
	return classifyMessages(b, known, true)
}

// classifyMessages sorts every message in b, framed by Content-Length, and
// returns the strictest kind. datagram enables the stray-response check.
func classifyMessages(b []byte, known func(callID, toTag []byte) bool, datagram bool) Traffic {
	worst := TrafficResponse
	for {
		var m message
		m.parse(b, known != nil, datagram)
		worst = stricter(worst, m.classify(known, datagram))
		if worst == TrafficNew && !datagram {
			return worst // nothing is stricter: the rest cannot change the result
		}
		if !m.framed || m.clen < 0 || m.clen >= len(m.b)-m.end {
			return worst
		}
		b = m.b[m.end+m.clen:]
		if len(bytes.Trim(b, "\r\n")) == 0 {
			return worst // trailing keep-alive
		}
	}
}

// classifyOne sorts the message at the start of b, ignoring anything after it, as
// ClassifySIPKnown sorts each message. It is never TrafficStray.
func classifyOne(b []byte, known func(callID, toTag []byte) bool) Traffic {
	var m message
	m.parse(b, known != nil, false)
	return m.classify(known, false)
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

// startKind is what the start line of a message says it is.
type startKind uint8

const (
	startOther     startKind = iota // garbage, or a start line the classifier does not trust
	startKeepAlive                  // nothing but CRLFs (RFC 3261 §7.5, RFC 5626 §4.4.1)
	startRequest
	startResponse
)

// message is what the classifier reads from the message at the start of b, in one pass
// over its start line and header section.
type message struct {
	b      []byte // the message, leading CRLFs skipped
	kind   startKind
	policy methodPolicy // a request's

	// Header counts: a repeated To, From, Call-ID or CSeq is never in-dialog.
	nTo, nFrom, nCallID, nCSeq int
	to                         []byte // the last To header's value, continuation lines included
	callID                     []byte // the last Call-ID header's first line, untrimmed
	callIDFolded               bool
	branch                     bool // a response's first Via carries an RFC 3261 branch

	// Framing, as sipgo's stream parser frames it (see scanHeader): framed is true when
	// the header section ends at end, every line before it in CRLF, with every
	// Content-Length valid; clen is the last Content-Length, -1 when none.
	framed bool
	end    int
	clen   int
}

// parse reads the message at the start of b. lookup reports that the caller has a dialog
// lookup, datagram that it checks responses for a branch. It stops after the start line
// when the message can only be TrafficNew and nothing after it can be stricter.
func (m *message) parse(b []byte, lookup, datagram bool) {
	m.b, m.clen = skipCRLF(b), -1
	if len(m.b) == 0 {
		m.kind = startKeepAlive
		return
	}
	line, h := cutLine(m.b)
	framed := h != nil
	if p0, p2, ok := split3(line); ok {
		switch {
		case isRequestTail(p2):
			m.kind, m.policy = startRequest, policyOf(p0)
		case hasPrefix(line, "SIP/2.0 "):
			m.kind = startResponse
		}
	}
	if !datagram && (m.kind == startOther || m.kind == startRequest && !m.policy.mayLeaveNew(lookup)) {
		return // TrafficNew whatever its headers say
	}
	m.scanHeaders(h, framed, datagram && m.kind == startResponse)
}

// scanHeaders reads the header section h: the headers that name a dialog, the first Via's
// branch when via is set, and the framing (framed: the start line ended in CRLF).
func (m *message) scanHeaders(h []byte, framed, via bool) {
	for {
		f, rest, ok := nextHeader(h)
		if !ok {
			if framed && rest != nil {
				m.framed, m.end = true, len(m.b)-len(rest)
			}
			return
		}
		framed = framed && rest != nil
		switch kindOf(f.name) {
		case hTo:
			m.nTo++
			m.to = f.value
		case hFrom:
			m.nFrom++
		case hCallID:
			m.nCallID++
			m.callID, m.callIDFolded = f.first, f.folded
		case hCSeq:
			m.nCSeq++
		case hVia:
			if via {
				via = false // only the first Via
				m.branch = hopHasBranch(f.value)
			}
		}
		if framed && !f.contentLength(&m.clen) {
			framed = false // sipgo refuses an invalid Content-Length: nothing to frame after it
		}
		h = rest
	}
}

// headerKind names the headers the classifier reads.
type headerKind uint8

const (
	hOther headerKind = iota
	hTo
	hFrom
	hCallID
	hCSeq
	hVia
)

// kindOf returns the kind of a header name, full or compact, in any letter case.
func kindOf(name []byte) headerKind {
	switch len(name) {
	case 1:
		switch name[0] | 0x20 {
		case 't':
			return hTo
		case 'f':
			return hFrom
		case 'i':
			return hCallID
		case 'v':
			return hVia
		}
	case 2:
		if equalFold(name, "to") {
			return hTo
		}
	case 3:
		if equalFold(name, "via") {
			return hVia
		}
	case 4:
		switch {
		case equalFold(name, "from"):
			return hFrom
		case equalFold(name, "cseq"):
			return hCSeq
		}
	case 7:
		if equalFold(name, "call-id") {
			return hCallID
		}
	}
	return hOther
}

// classify sorts the parsed message, applying known as ClassifySIPKnown describes.
func (m *message) classify(known func(callID, toTag []byte) bool, datagram bool) Traffic {
	switch m.kind {
	case startKeepAlive:
		return TrafficDialog
	case startResponse:
		if datagram && !m.branch { // guard:M63 a response without our kind of branch is never parsed
			return TrafficStray
		}
		return TrafficResponse
	case startOther:
		return TrafficNew
	}
	if m.nTo > 1 || m.nFrom > 1 || m.nCallID > 1 || m.nCSeq > 1 { // guard:M60 a repeated dialog header is never in-dialog
		return TrafficNew
	}
	p := m.policy
	var tag []byte
	exact := false
	if m.nTo == 1 {
		tag, exact = tagParam(m.to)
	}
	if known == nil {
		if p.plain == plainAlways || p.plain == plainWithTag && tag != nil {
			return TrafficDialog
		}
		return TrafficNew
	}
	if id, ok := m.sipCallID(); ok {
		// guard:M41 a live Call-ID exempts only in-dialog requests from the bucket.
		if len(tag) > 0 && exact && p.inDialog {
			// guard:M61 and only with the To tag the edge issued for that Call-ID.
			if known(id, tag) {
				return TrafficKnown
			}
		} else if (p.callID == callIDAlways || p.callID == callIDWithoutTag && tag == nil) && known(id, nil) {
			return TrafficDialog
		}
	}
	return TrafficNew
}

// sipCallID returns the message's Call-ID as SIPCallID describes it.
func (m *message) sipCallID() ([]byte, bool) {
	if m.nCallID != 1 || m.callIDFolded {
		return nil, false
	}
	id := trimLWS(m.callID)
	if !validCallID(id) {
		return nil, false
	}
	return id, true
}

// methodPolicy is how a request method is sorted.
type methodPolicy struct {
	plain    plainRule  // without a dialog lookup (ClassifySIP)
	inDialog bool       // with a lookup: TrafficKnown with the To tag the edge issued
	callID   callIDRule // with a lookup: TrafficDialog for a known Call-ID, without a tag
}

type plainRule uint8

const (
	plainNever   plainRule = iota // TrafficNew
	plainAlways                   // TrafficDialog
	plainWithTag                  // TrafficDialog with a To tag
)

type callIDRule uint8

const (
	callIDNever      callIDRule = iota
	callIDAlways                // CANCEL: it names no dialog by tag
	callIDWithoutTag            // ACK without a To tag (of a non-2xx final response)
)

// mayLeaveNew reports whether a request of this method can be anything but TrafficNew.
func (p methodPolicy) mayLeaveNew(lookup bool) bool {
	if lookup {
		return p.inDialog || p.callID != callIDNever
	}
	return p.plain != plainNever
}

// methodPolicies are the methods a peer may send inside a dialog the edge
// holds: those the dialog layer handles (ACK, BYE, re-INVITE, UPDATE, INFO,
// PRACK), CANCEL, and those a carrier may send in a dialog although the edge
// answers them itself or refuses them (OPTIONS, the usual in-dialog
// keep-alive; MESSAGE, REFER, NOTIFY, SUBSCRIBE). Each still needs the To tag
// the edge issued to be TrafficKnown. Any other method (REGISTER and PUBLISH
// never belong to a dialog) is always limited tightly (review D1 of the audit,
// ADR 0042).
var methodPolicies = [...]struct {
	name string
	p    methodPolicy
}{
	{"ACK", methodPolicy{plain: plainAlways, inDialog: true, callID: callIDWithoutTag}},
	{"BYE", methodPolicy{plain: plainWithTag, inDialog: true}},
	{"INVITE", methodPolicy{plain: plainWithTag, inDialog: true}},
	{"CANCEL", methodPolicy{plain: plainAlways, callID: callIDAlways}},
	{"PRACK", methodPolicy{plain: plainWithTag, inDialog: true}},
	{"UPDATE", methodPolicy{plain: plainWithTag, inDialog: true}},
	{"INFO", methodPolicy{plain: plainWithTag, inDialog: true}},
	{"OPTIONS", methodPolicy{inDialog: true}},
	{"MESSAGE", methodPolicy{inDialog: true}},
	{"REFER", methodPolicy{inDialog: true}},
	{"NOTIFY", methodPolicy{inDialog: true}},
	{"SUBSCRIBE", methodPolicy{inDialog: true}},
}

// policyOf returns the policy of method m, in any letter case.
func policyOf(m []byte) methodPolicy {
	for _, e := range methodPolicies {
		if equalFold(m, e.name) {
			return e.p
		}
	}
	return methodPolicy{}
}

func skipCRLF(b []byte) []byte {
	for len(b) >= 2 && b[0] == '\r' && b[1] == '\n' {
		b = b[2:]
	}
	return b
}

// header is one header field of a header section.
type header struct {
	name   []byte // trimmed of white space; nil when its first line has no ':' after a name
	first  []byte // the value on its first line, after the ':'
	value  []byte // the value from after the ':' through its continuation lines, CRLFs included
	raw    []byte // the whole field, CRLFs included
	folded bool   // it has continuation lines
}

// nextHeader splits the header field at the start of the header section h,
// with the lines after it that start with SP or HT (continuation lines). It
// splits lines at CR, as sipgo does: rest is nil when a line of the field
// does not end in CRLF. At the end of the section, an empty line or no bytes
// left, ok is false and rest is what follows the empty line (nil when it did
// not end in CRLF). It does not allocate.
func nextHeader(h []byte) (f header, rest []byte, ok bool) {
	line, rest := cutLine(h)
	if len(line) == 0 {
		return header{}, rest, false
	}
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
		_, rest = cutLine(rest)
		f.folded = true
	}
	f.raw = h[:len(h)-len(rest)]
	if c := bytes.IndexByte(line, ':'); c > 0 {
		f.name, f.first, f.value = trimLWS(line[:c]), line[c+1:], f.raw[c+1:]
	}
	return f, rest, true
}

// contentLength records the field's value in *clen if it is a Content-Length
// header, as sipgo's ParseHeader would read it, and returns false for an
// invalid one, which sipgo refuses.
func (f header) contentLength(clen *int) bool {
	if f.folded {
		return contentLength(f.raw, clen)
	}
	name := f.name
	if len(name) == 0 {
		// No ':' after a name: sipgo refuses the header and closes the connection, or
		// (an empty name) it is not a Content-Length.
		return true
	}
	if n := name; n[0] < '!' || n[0] >= 0x80 || n[len(n)-1] < '!' || n[len(n)-1] >= 0x80 {
		name = bytes.TrimSpace(n) // white space trimLWS leaves, as sipgo trims it
	}
	if !equalFold(name, "content-length") && !equalFold(name, "l") {
		return true
	}
	v, ok := parseUint32(bytes.TrimSpace(f.first))
	if ok {
		*clen = v
	}
	return ok
}

// hopHasBranch looks for ";branch=z9hG4bK" in the first hop of a Via value
// (up to the first comma). It is lenient about white space around ';' and
// '=' and about letter case, so a trunk that rewrites the spelling of our
// Via is never caught: it errs towards keeping a response. It does not
// allocate.
func hopHasBranch(v []byte) bool {
	if i := bytes.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	for {
		i := bytes.IndexByte(v, ';')
		if i < 0 {
			return false
		}
		v = trimLWSLeft(v[i+1:])
		if len(v) < len("branch") || !equalFold(v[:len("branch")], "branch") {
			continue
		}
		p := trimLWSLeft(v[len("branch"):])
		if len(p) == 0 || p[0] != '=' {
			continue
		}
		p = trimLWSLeft(p[1:])
		if len(p) >= len(core.SIPBranchCookie) && equalFold(p[:len(core.SIPBranchCookie)], core.SIPBranchCookie) {
			return true
		}
	}
}

// cutLine splits b at its first CR, as sipgo does (a CR must start CRLF).
// rest is nil when the line does not end in CRLF.
func cutLine(b []byte) (line, rest []byte) {
	i := bytes.IndexByte(b, '\r')
	switch {
	case i < 0:
		return b, nil
	case i+1 < len(b) && b[i+1] == '\n':
		return b[:i], b[i+2:]
	}
	return b[:i], nil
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

func trimLWSLeft(v []byte) []byte {
	for len(v) > 0 && isLWS(v[0]) {
		v = v[1:]
	}
	return v
}

func trimLWS(v []byte) []byte {
	v = trimLWSLeft(v)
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
