package simtrunk

import (
	"net/netip"

	"github.com/emiago/sipgo/sip"
)

// filter runs on sipgo's read goroutine for every received message, before
// sipgo parses it or creates a transaction. It records the message and
// drops the ones a script wants to ignore. It never returns an error: for
// UDP that would stop the listener.
func (t *Trunk) filter(p sip.TransportReadProps, data []byte) ([]byte, error) {
	local, remote := "", ""
	if p.LocalAddr != nil {
		local = p.LocalAddr.String()
	}
	if p.RemoteAddr != nil {
		remote = p.RemoteAddr.String()
	}
	msg, err := sip.ParseMessage(append([]byte(nil), data...))
	if err != nil {
		// Let sipgo see (and reject) what does not parse.
		t.recordRaw(DirIn, p.Transport, local, remote, data, false)
		return data, nil //nolint:nilerr // an error would stop the UDP listener
	}
	drop := t.shouldDrop(msg) || !t.sourceAllowed(msg, remote)
	m := t.recordRaw(DirIn, p.Transport, local, remote, data, drop)
	t.mu.Lock()
	df := t.dropFilter
	t.mu.Unlock()
	if !drop && df != nil && df(m) {
		drop = true
	}
	if drop {
		return nil, nil
	}
	if req, ok := msg.(*sip.Request); ok && req.IsCancel() {
		if c := t.Call(m.CallID()); c != nil && c.Script.AnswerOnCancel {
			// Answer just before the CANCEL reaches the transaction layer,
			// so the 200 OK crosses the CANCEL on the wire.
			c.answerNow()
		}
	}
	return data, nil
}

func (t *Trunk) shouldDrop(msg sip.Message) bool {
	req, ok := msg.(*sip.Request)
	if !ok {
		return false
	}
	callID := ""
	if h := req.CallID(); h != nil {
		callID = h.Value()
	}
	if c := t.Call(callID); c != nil {
		if c.Script.NoResponse {
			return true
		}
		if req.IsCancel() && c.Script.IgnoreCancel {
			return true
		}
		return false
	}
	switch req.Method {
	case sip.INVITE:
		if to := req.To(); to != nil && to.Params.Has("tag") {
			return false
		}
		if s := t.scriptFor(req); s.NoResponse {
			c := t.newIncomingCall(req, s)
			c.update(func(st *CallState) { st.Ignored = true })
			return true
		}
	case sip.OPTIONS:
		if to := req.To(); to != nil && to.Params.Has("tag") {
			return false
		}
		t.mu.Lock()
		code := t.optionsCode
		t.mu.Unlock()
		return code < 0
	}
	return false
}

// sourceAllowed applies Options.AllowedSources to requests. Responses are
// always accepted: they belong to transactions the trunk started.
func (t *Trunk) sourceAllowed(msg sip.Message, remote string) bool {
	if len(t.opts.AllowedSources) == 0 {
		return true
	}
	if _, ok := msg.(*sip.Request); !ok {
		return true
	}
	ap, err := netip.ParseAddrPort(remote)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	for _, p := range t.opts.AllowedSources {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
