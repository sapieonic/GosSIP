package sip

import (
	"fmt"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"
)

// Handler handles one request in its own goroutine (sipgo runs one per
// request). For a server transaction, sipgo calls tx.TerminateGracefully
// after the handler returns, so an INVITE handler may block until the call is
// answered or cancelled.
type Handler = sipgo.RequestHandler

// Methods are the request methods the edge answers (PA-9). Handlers can be
// registered for these only. REGISTER and SUBSCRIBE are dropped silently: we
// are not a registrar. Any other method gets 405 with Allow.
var Methods = []siplib.RequestMethod{
	siplib.INVITE, siplib.ACK, siplib.BYE, siplib.CANCEL,
	siplib.OPTIONS, siplib.UPDATE, siplib.INFO, siplib.PRACK,
}

// AllowHeaderValue lists Methods for Allow headers.
const AllowHeaderValue = "INVITE, ACK, CANCEL, BYE, OPTIONS, UPDATE, INFO, PRACK"

// SupportedHeaderValue lists the extensions we support. 100rel is not
// listed: we send PRACK only when a trunk requires it (brief §3).
const SupportedHeaderValue = "timer"

func methodIndex(m siplib.RequestMethod) int {
	for i, x := range Methods {
		if x == m {
			return i
		}
	}
	return -1
}

// Handle registers h for method, replacing any earlier handler; nil restores
// the default. It is safe to call at any time, also while serving. Defaults:
// OPTIONS → 200 with Allow, Accept and Supported; ACK → ignored; INVITE
// outside a dialog → 480; anything else (in-dialog INVITE, BYE, CANCEL with
// no matching transaction, UPDATE, INFO, PRACK) → 481.
func (s *Stack) Handle(method siplib.RequestMethod, h Handler) error {
	i := methodIndex(method)
	if i < 0 {
		return fmt.Errorf("sip: no handler can be registered for %s", method)
	}
	if h == nil {
		s.handlers[i].Store(nil)
		return nil
	}
	s.handlers[i].Store(&h)
	return nil
}

// OnUnhandledResponse sets the function that receives responses matching no
// client transaction, such as 2xx retransmissions for an INVITE whose
// transaction has ended (the dialog layer re-sends its ACK on these). nil
// restores the default, which logs at debug. It runs on its own goroutine per
// response and must not block for long.
func (s *Stack) OnUnhandledResponse(f func(*siplib.Response)) {
	if f == nil {
		s.unhandled.Store(nil)
		return
	}
	s.unhandled.Store(&f)
}

func (s *Stack) unhandledResponse(r *siplib.Response) {
	if f := s.unhandled.Load(); f != nil {
		(*f)(r)
		return
	}
	s.log.Debug("unhandled SIP response", "status", r.StatusCode, "call_id", callID(r))
}

func (s *Stack) registerHandlers() {
	for i, m := range Methods {
		s.srv.OnRequest(m, s.dispatcher(i))
	}
	silent := func(*siplib.Request, siplib.ServerTransaction) {}
	s.srv.OnRegister(silent)
	s.srv.OnSubscribe(silent)
	s.srv.OnNoRoute(func(req *siplib.Request, tx siplib.ServerTransaction) {
		res := siplib.NewResponseFromRequest(req, 405, "Method Not Allowed", nil)
		res.AppendHeader(siplib.NewHeader("Allow", AllowHeaderValue))
		s.respond(tx, res)
	})
}

func (s *Stack) dispatcher(i int) Handler {
	return func(req *siplib.Request, tx siplib.ServerTransaction) {
		if !s.sane(req, tx) {
			return
		}
		if h := s.handlers[i].Load(); h != nil {
			(*h)(req, tx)
			return
		}
		s.defaultHandler(req, tx)
	}
}

// sane applies the cheap request checks of PA-9 that sipgo does not: To,
// From, Call-ID and CSeq must each appear exactly once, the CSeq method must
// equal the request method, and Max-Forwards must not be 0. sipgo itself
// answers 400 when Via or CSeq is missing.
func (s *Stack) sane(req *siplib.Request, tx siplib.ServerTransaction) bool {
	reason := ""
	code := 400
	switch {
	case req.From() == nil, req.To() == nil, req.CallID() == nil:
		reason = "Missing Mandatory Header"
	case repeatedDialogHeader(req): // guard:M60 sipgo keeps the last; the read filter will not guess
		reason = "Repeated Header"
	case req.CSeq() == nil || req.CSeq().MethodName != req.Method:
		reason = "CSeq Method Mismatch"
	case req.MaxForwards() != nil && req.MaxForwards().Val() == 0 && !req.IsAck():
		code, reason = 483, "Too Many Hops"
	default:
		return true
	}
	if !req.IsAck() {
		s.respond(tx, siplib.NewResponseFromRequest(req, code, reason, nil))
	}
	return false
}

// repeatedDialogHeader reports whether req has more than one To, From,
// Call-ID or CSeq header. sipgo keeps the last of each, so the read filter
// (netguard.ClassifySIPKnown) never treats such a request as in-dialog and
// the stack refuses it (audit DOS-1).
func repeatedDialogHeader(req *siplib.Request) bool {
	var to, from, callID, cseq int
	for _, h := range req.Headers() {
		switch h.(type) {
		case *siplib.ToHeader:
			to++
		case *siplib.FromHeader:
			from++
		case *siplib.CallIDHeader:
			callID++
		case *siplib.CSeqHeader:
			cseq++
		}
	}
	return to > 1 || from > 1 || callID > 1 || cseq > 1
}

func (s *Stack) defaultHandler(req *siplib.Request, tx siplib.ServerTransaction) {
	switch req.Method {
	case siplib.ACK:
		return
	case siplib.OPTIONS:
		res := siplib.NewResponseFromRequest(req, 200, "OK", nil)
		res.AppendHeader(siplib.NewHeader("Allow", AllowHeaderValue))
		res.AppendHeader(siplib.NewHeader("Accept", "application/sdp"))
		res.AppendHeader(siplib.NewHeader("Supported", SupportedHeaderValue))
		s.respond(tx, res)
	case siplib.INVITE:
		if to := req.To(); to != nil && to.Params.Has("tag") {
			s.respond(tx, siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
			return
		}
		s.respond(tx, siplib.NewResponseFromRequest(req, 480, "Temporarily Unavailable", nil))
	default:
		s.respond(tx, siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
	}
}

func (s *Stack) respond(tx siplib.ServerTransaction, res *siplib.Response) {
	if err := tx.Respond(res); err != nil {
		s.log.Debug("SIP respond failed", "status", res.StatusCode, "error", err)
	}
}

func callID(m siplib.Message) string {
	if c := m.CallID(); c != nil {
		return c.Value()
	}
	return ""
}
