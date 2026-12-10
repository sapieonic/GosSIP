package simtrunk

import (
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

// Direction says whether the trunk received or sent a message.
type Direction int

const (
	// DirIn is a message the trunk received.
	DirIn Direction = iota + 1
	// DirOut is a message the trunk sent.
	DirOut
)

func (d Direction) String() string {
	switch d {
	case DirIn:
		return "in"
	case DirOut:
		return "out"
	default:
		return "unknown"
	}
}

// Message is one SIP message as it crossed the wire.
type Message struct {
	Seq       int // position in the trunk's message log, from 1
	Time      time.Time
	Dir       Direction
	Transport string // "UDP" or "TCP"
	Local     string // trunk side ip:port
	Remote    string // peer ip:port
	Raw       []byte
	// Msg is the parsed message, or nil if it did not parse. Treat it as
	// read-only: it is shared by every accessor.
	Msg sip.Message
	// Dropped is true for a received message the trunk discarded on purpose
	// (no-response scripts, an OPTIONS policy, a drop filter, a source
	// outside Options.AllowedSources).
	Dropped bool
	// SendErr is set on a sent message whose write failed.
	SendErr string
}

// Request returns the message as a request, or nil.
func (m Message) Request() *sip.Request {
	r, _ := m.Msg.(*sip.Request)
	return r
}

// Response returns the message as a response, or nil.
func (m Message) Response() *sip.Response {
	r, _ := m.Msg.(*sip.Response)
	return r
}

// Method returns the request method, or the CSeq method of a response.
func (m Message) Method() sip.RequestMethod {
	if r := m.Request(); r != nil {
		return r.Method
	}
	if r := m.Response(); r != nil {
		if cs := r.CSeq(); cs != nil {
			return cs.MethodName
		}
	}
	return ""
}

// StatusCode returns the status code of a response, or 0 for a request.
func (m Message) StatusCode() int {
	if r := m.Response(); r != nil {
		return r.StatusCode
	}
	return 0
}

// IsRequest reports whether the message is a request.
func (m Message) IsRequest() bool { return m.Request() != nil }

// CallID returns the Call-ID header value.
func (m Message) CallID() string {
	if m.Msg == nil {
		return ""
	}
	if h := m.Msg.CallID(); h != nil {
		return h.Value()
	}
	return ""
}

// Header returns the value of the first header with this name (case
// insensitive), or "".
func (m Message) Header(name string) string {
	if m.Msg == nil {
		return ""
	}
	if h := firstHeader(m.Msg, name); h != nil {
		return h.Value()
	}
	return ""
}

// Headers returns the values of every header with this name.
func (m Message) Headers(name string) []string {
	if m.Msg == nil {
		return nil
	}
	hs := m.Msg.GetHeaders(name)
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.Value())
	}
	return out
}

// Body returns the message body.
func (m Message) Body() []byte {
	if m.Msg == nil {
		return nil
	}
	return m.Msg.Body()
}

// String returns a one-line summary such as "in INVITE" or "out 180 (INVITE)".
func (m Message) String() string {
	var b strings.Builder
	b.WriteString(m.Dir.String())
	b.WriteByte(' ')
	switch {
	case m.Request() != nil:
		b.WriteString(string(m.Request().Method))
	case m.Response() != nil:
		b.WriteString(m.Response().StartLine())
		b.WriteString(" (" + string(m.Method()) + ")")
	default:
		b.WriteString("unparsed")
	}
	if m.Dropped {
		b.WriteString(" [dropped]")
	}
	return b.String()
}

// MessageMatch is a predicate over messages, for the Wait helpers.
type MessageMatch func(Message) bool

// Received matches a request with this method that the trunk received.
func Received(method sip.RequestMethod) MessageMatch {
	return func(m Message) bool { return m.Dir == DirIn && m.Request() != nil && m.Request().Method == method }
}

// ReceivedResponse matches a response the trunk received with this code to a
// request with this method ("" matches any method).
func ReceivedResponse(code int, method sip.RequestMethod) MessageMatch {
	return responseMatch(DirIn, code, method)
}

// Sent matches a request with this method that the trunk sent.
func Sent(method sip.RequestMethod) MessageMatch {
	return func(m Message) bool { return m.Dir == DirOut && m.Request() != nil && m.Request().Method == method }
}

// SentResponse matches a response the trunk sent with this code to a request
// with this method ("" matches any method).
func SentResponse(code int, method sip.RequestMethod) MessageMatch {
	return responseMatch(DirOut, code, method)
}

func responseMatch(dir Direction, code int, method sip.RequestMethod) MessageMatch {
	return func(m Message) bool {
		return m.Dir == dir && m.StatusCode() == code && (method == "" || m.Method() == method)
	}
}

// Filter returns the messages that match.
func Filter(msgs []Message, match MessageMatch) []Message {
	var out []Message
	for _, m := range msgs {
		if match(m) {
			out = append(out, m)
		}
	}
	return out
}
