package simtrunk

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

func (t *Trunk) newIncomingCall(req *sip.Request, s Script) *Call {
	id := ""
	if h := req.CallID(); h != nil {
		id = h.Value()
	}
	c := newCall(t, id, Incoming, s)
	c.transport = strings.ToUpper(req.Transport())
	c.source = req.Source()
	c.st.Transport = c.transport
	c.st.Remote = c.source
	if f := req.From(); f != nil {
		c.st.From = f.Address.User
	}
	if to := req.To(); to != nil {
		c.st.To = to.Address.User
	}
	return t.addCall(c)
}

func (t *Trunk) onInvite(req *sip.Request, tx sip.ServerTransaction) {
	if to := req.To(); to != nil && to.Params.Has("tag") {
		t.onReinvite(req, tx)
		return
	}
	if req.CallID() == nil || req.CSeq() == nil || req.From() == nil || req.To() == nil {
		t.respond(tx, req, 400, "", nil)
		return
	}
	c := t.Call(req.CallID().Value())
	if c == nil {
		c = t.newIncomingCall(req, t.scriptFor(req))
	}
	if c.Direction != Incoming {
		t.respond(tx, req, 482, "Loop Detected", nil)
		return
	}
	c.handleInvite(req, tx)
}

// stepResult is how a scripted wait ended.
type stepResult int

const (
	stepDone stepResult = iota
	stepCanceled
	stepAnswered
)

// wait sleeps for d (forever when d < 0) unless the call is cancelled,
// answered by AnswerOnCancel, or the trunk closes.
func (c *Call) wait(d time.Duration) stepResult {
	var timer <-chan time.Time
	if d >= 0 {
		tm := time.NewTimer(d)
		defer tm.Stop()
		timer = tm.C
	}
	select {
	case <-timer:
		return stepDone
	case <-c.answered:
		return stepAnswered
	case <-c.canceled:
		return stepCanceled
	case <-c.ctx.Done():
		return stepCanceled
	}
}

func (c *Call) handleInvite(req *sip.Request, tx sip.ServerTransaction) {
	s := c.Script
	t := c.t

	// One To tag for every response of this dialog, including the ones
	// sipgo builds itself (100 after 200 ms, 487).
	c.mu.Lock()
	if c.localTag == "" {
		c.localTag = sip.GenerateTagN(12)
	}
	to := req.To()
	if !to.Params.Has("tag") {
		if to.Params == nil {
			to.Params = sip.NewParams()
		}
		to.Params.Add("tag", c.localTag)
	}
	c.invite = req
	c.inviteTx = tx
	c.inviteCSeq = req.CSeq().SeqNo
	c.remoteTag, _ = req.From().Params.Get("tag")
	c.from = to.Address
	c.to = req.From().Address
	c.remoteTarget = req.From().Address
	if ct := req.Contact(); ct != nil {
		c.remoteTarget = ct.Address
	}
	c.answerFn = func() bool { return c.sendAnswer(req, tx) }
	authenticated := c.st.Authenticated
	c.mu.Unlock()

	if !tx.OnCancel(func(*sip.Request) { c.onCanceled() }) {
		c.onCanceled()
		return
	}

	// Admission.
	if ch := s.Challenge; ch != nil && !authenticated {
		code := ch.Code
		if code == 0 {
			code = 407
		}
		realm := ch.Realm
		if realm == "" {
			realm = "simtrunk"
		}
		if !ch.AlwaysReject {
			res, user := t.auth.verify(req, code, func(u string) (string, bool) { return ch.Password, u == ch.Username })
			switch {
			case res == authValid:
				authenticated = true
				c.update(func(st *CallState) { st.Authenticated, st.AuthUser = true, user })
			case res == authInvalid && ch.FailureCode != 0:
				c.update(func(st *CallState) { st.FinalCode = ch.FailureCode })
				t.respond(tx, req, ch.FailureCode, "", nil)
				return
			}
		}
		if !authenticated {
			c.update(func(st *CallState) { st.Challenges++; st.FinalCode = code })
			t.respond(tx, req, code, "", nil, t.auth.challenge(code, realm, ch.Algorithm, ch.QOP))
			return
		}
	}
	for _, name := range s.RequireHeaders {
		if firstHeader(req, name) == nil {
			f := s.MissingHeader
			if f.Code == 0 {
				f.Code = 403
			}
			f.After = 0
			c.finalResponse(req, tx, f)
			return
		}
	}
	if s.Require100rel && !hasToken(req, "Supported", "100rel") && !hasToken(req, "Require", "100rel") {
		c.update(func(st *CallState) { st.FinalCode = 421 })
		t.respond(tx, req, 421, "", nil, sip.NewHeader("Require", "100rel"))
		return
	}
	if st := s.SessionTimer; st != nil && st.MinSE > 0 {
		if se, _, ok := sessionExpires(req); ok && se < st.MinSE {
			c.update(func(st *CallState) { st.FinalCode = 422 })
			t.respond(tx, req, 422, "", nil, sip.NewHeader("Min-SE", fmt.Sprint(st.MinSE)))
			return
		}
	}

	// Media.
	var offer sdpInfo
	hasOffer := len(req.Body()) > 0
	if hasOffer {
		var err error
		if offer, err = parseSDP(req.Body()); err != nil {
			c.addError(err)
			c.finalResponse(req, tx, Final{Code: 488})
			return
		}
		c.update(func(st *CallState) { st.RemoteSDP = string(req.Body()) })
	}
	if err := c.ensureMedia(); err != nil {
		c.addError(err)
		c.finalResponse(req, tx, Final{Code: 500})
		return
	}
	if !c.prepareLocalSDP(offer, hasOffer) {
		c.finalResponse(req, tx, Final{Code: 488})
		return
	}

	if !s.NoTrying {
		c.provisional(req, tx, Provisional{Code: 100}, false)
	}
	for _, p := range s.Provisionals {
		for i := range max(p.Count, 1) {
			d := p.After
			if i > 0 {
				d = p.Interval
			}
			switch c.wait(d) {
			case stepCanceled:
				return
			case stepAnswered:
				c.waitAck()
				return
			}
			if !c.provisional(req, tx, p, s.Require100rel || s.ReliableAlways) {
				return
			}
		}
	}

	f := s.Final
	d := f.After
	if f.Code == 0 {
		d = -1
	}
	switch c.wait(d) {
	case stepCanceled:
		return
	case stepAnswered:
		c.waitAck()
		return
	}
	if f.Code >= 200 && f.Code < 300 {
		c.answerNow()
		c.waitAck()
		return
	}
	c.finalResponse(req, tx, f)
}

func (c *Call) onCanceled() {
	c.mu.Lock()
	answered := c.finalSent
	c.mu.Unlock()
	if answered {
		return // our final response crosses the CANCEL: its sender sees which one went out
	}
	c.recordCanceled()
}

// sendFinal sends a final response to the INVITE and reports whether it went out. sipgo
// answers a CANCEL with 487 by itself and refuses a final response that comes later: the
// call is then recorded as cancelled.
func (c *Call) sendFinal(tx sip.ServerTransaction, res *sip.Response) bool {
	err := tx.Respond(res)
	if errors.Is(err, sip.ErrTransactionCanceled) {
		c.recordCanceled()
		return false
	}
	if err != nil {
		c.addError(fmt.Errorf("send %d: %w", res.StatusCode, err))
	}
	return true
}

func (c *Call) recordCanceled() {
	c.update(func(st *CallState) { st.Canceled = true; st.FinalCode = 487 })
	c.signal(c.canceled)
	c.markEnded("peer", "")
}

// prepareLocalSDP chooses the codecs for the trunk's SDP. It returns false
// when the offer has no acceptable codec.
func (c *Call) prepareLocalSDP(offer sdpInfo, hasOffer bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !hasOffer {
		c.local.AudioPTs = offerPTs(c.Script.Codec)
		c.local.DTMFPT = ptDTMF
		c.local.Direction = "sendrecv"
		c.haveLocal = true
		return true
	}
	pt, ok := answerPT(c.Script.Codec, offer)
	if !ok {
		return false
	}
	c.local.AudioPTs = []uint8{pt}
	c.local.DTMFPT = offer.DTMFPT
	c.local.Direction = mirrorDirection(offer.Direction)
	c.haveLocal = true
	return true
}

func (c *Call) localSDP() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.local.marshal()
}

// startMediaFrom starts RTP towards the peer's SDP.
func (c *Call) startMediaFrom(peer []byte) {
	info, err := parseSDP(peer)
	if err != nil {
		c.addError(err)
		return
	}
	c.mu.Lock()
	m := c.media
	pt := uint8(ptPCMA)
	if len(c.local.AudioPTs) > 0 {
		pt = c.local.AudioPTs[0]
	}
	if c.Direction == Outgoing {
		// We offered; the answer's first audio type is what was chosen.
		if apt, ok := info.audioPT(); ok {
			pt = apt
		}
	}
	c.mu.Unlock()
	if m == nil {
		return
	}
	m.start(c.ctx, info.Addr, pt, info.DTMFPT, c.Script.Media)
	if info.Direction == "sendonly" || info.Direction == "inactive" {
		m.setHeld(true)
	}
	c.t.notify()
}

// provisional sends one 1xx. It returns false if the call was cancelled
// while waiting for a PRACK.
func (c *Call) provisional(req *sip.Request, tx sip.ServerTransaction, p Provisional, reliable bool) bool {
	var body []byte
	if p.SDP && len(req.Body()) > 0 {
		body = c.localSDP()
	}
	res := sip.NewResponseFromRequest(req, p.Code, reasonPhrase(p.Code, p.Reason), body)
	res.AppendHeader(sip.NewHeader("Server", c.t.opts.UserAgent))
	if p.Code > 100 {
		ct := c.t.contact(c.transport)
		res.AppendHeader(&ct)
	}
	if body != nil {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		c.update(func(st *CallState) { st.LocalSDP = string(body) })
	}
	var rseq uint32
	if reliable && p.Code > 100 {
		c.mu.Lock()
		if c.rseq == 0 {
			c.rseq = 1 + uint32(len(c.ID)%100)
		} else {
			c.rseq++
		}
		rseq = c.rseq
		c.mu.Unlock()
		res.AppendHeader(sip.NewHeader("Require", "100rel"))
		res.AppendHeader(sip.NewHeader("RSeq", fmt.Sprint(rseq)))
	}
	if err := tx.Respond(res); err != nil {
		c.addError(fmt.Errorf("send %d: %w", p.Code, err))
	}
	c.update(func(st *CallState) { st.Provisionals = append(st.Provisionals, p.Code) })
	if body != nil {
		c.startMediaFrom(req.Body())
	}
	if rseq == 0 {
		return true
	}
	return c.waitPRACK(tx, res, rseq)
}

// waitPRACK waits for the PRACK of a reliable provisional, retransmitting it
// over UDP (RFC 3262 section 3).
func (c *Call) waitPRACK(tx sip.ServerTransaction, res *sip.Response, rseq uint32) bool {
	timeout := c.Script.PRACKTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	interval := sip.T1
	retrans := time.NewTimer(interval)
	defer retrans.Stop()
	for {
		select {
		case got := <-c.prack:
			if got == rseq {
				return true
			}
		case <-retrans.C:
			if c.transport == "UDP" {
				_ = tx.Respond(res)
			}
			interval = min(2*interval, sip.T2)
			retrans.Reset(interval)
		case <-deadline.C:
			c.addError(fmt.Errorf("no PRACK for RSeq %d", rseq))
			return true
		case <-c.canceled:
			return false
		case <-c.ctx.Done():
			return false
		}
	}
}

// answerNow sends the 2xx once; it is safe to call from any goroutine.
func (c *Call) answerNow() bool {
	c.mu.Lock()
	fn := c.answerFn
	c.mu.Unlock()
	if fn == nil {
		return false
	}
	return fn()
}

func (c *Call) sendAnswer(req *sip.Request, tx sip.ServerTransaction) bool {
	c.mu.Lock()
	if c.finalSent || c.st.Canceled {
		c.mu.Unlock()
		return false
	}
	c.finalSent = true
	c.mu.Unlock()

	f := c.Script.Final
	code := f.Code
	if code < 200 || code >= 300 {
		code = 200
	}
	var body []byte
	if !f.NoSDP {
		body = c.localSDP()
	}
	res := sip.NewResponseFromRequest(req, code, reasonPhrase(code, f.Reason), body)
	res.AppendHeader(sip.NewHeader("Server", c.t.opts.UserAgent))
	ct := c.t.contact(c.transport)
	res.AppendHeader(&ct)
	res.AppendHeader(sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, OPTIONS, UPDATE, PRACK, INFO"))
	if body != nil {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	se, trunkRefreshes := c.sessionTimerHeaders(req, res)
	addHeaders(res, f.Headers)
	if !c.sendFinal(tx, res) {
		return false
	}
	now := time.Now()
	c.update(func(st *CallState) {
		st.FinalCode = code
		st.Answered = true
		st.AnsweredAt = now
		if body != nil {
			st.LocalSDP = string(body)
		}
	})
	c.signal(c.answered)
	if len(req.Body()) > 0 {
		c.startMediaFrom(req.Body())
	}
	go c.afterAnswer(tx, res, now, se, trunkRefreshes)
	return true
}

// sessionTimerHeaders adds RFC 4028 headers to a 2xx and returns the
// interval and whether the trunk refreshes.
func (c *Call) sessionTimerHeaders(req *sip.Request, res *sip.Response) (int, bool) {
	st := c.Script.SessionTimer
	if st == nil {
		return 0, false
	}
	reqSE, reqRef, ok := sessionExpires(req)
	se := st.Expires
	if se == 0 {
		se = 1800
		if ok {
			se = reqSE
		}
	}
	refresher := "uas"
	switch st.Refresher {
	case RefresherAsRequested:
		if reqRef == "uac" {
			refresher = "uac"
		}
	case RefresherPeer:
		refresher = "uac"
	}
	res.AppendHeader(sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=%s", se, refresher)))
	res.AppendHeader(sip.NewHeader("Require", "timer"))
	res.AppendHeader(sip.NewHeader("Supported", "timer"))
	return se, refresher == "uas"
}

// afterAnswer retransmits the 2xx until the ACK, then runs the in-call part
// of the script.
func (c *Call) afterAnswer(tx sip.ServerTransaction, res *sip.Response, answeredAt time.Time, se int, trunkRefreshes bool) {
	timeout := c.Script.AckTimeout
	if timeout <= 0 {
		timeout = 64 * sip.T1
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	interval := sip.T1
	retrans := time.NewTimer(interval)
	defer retrans.Stop()
wait:
	for {
		select {
		case <-c.acked:
			break wait
		case <-retrans.C:
			if c.transport == "UDP" {
				_ = tx.Respond(res)
			}
			interval = min(2*interval, sip.T2)
			retrans.Reset(interval)
		case <-deadline.C:
			c.addError(fmt.Errorf("no ACK within %s", timeout))
			c.byeNow(0)
			return
		case <-c.ctx.Done():
			return
		}
	}
	if c.transport == "UDP" {
		for range c.Script.Repeat2xx {
			_ = tx.Respond(res)
			time.Sleep(10 * time.Millisecond)
		}
	}
	c.runInCall(answeredAt, se, trunkRefreshes)
}

// waitAck keeps the INVITE handler (and so the transaction) alive until the
// ACK arrives or the call ends.
func (c *Call) waitAck() {
	select {
	case <-c.acked:
	case <-c.ctx.Done():
	}
}

// finalResponse sends a non-2xx final response.
func (c *Call) finalResponse(req *sip.Request, tx sip.ServerTransaction, f Final) {
	c.mu.Lock()
	if c.finalSent {
		c.mu.Unlock()
		return
	}
	c.finalSent = true
	c.mu.Unlock()
	res := sip.NewResponseFromRequest(req, f.Code, reasonPhrase(f.Code, f.Reason), nil)
	res.AppendHeader(sip.NewHeader("Server", c.t.opts.UserAgent))
	switch {
	case f.ReasonHeader != "":
		res.AppendHeader(sip.NewHeader("Reason", f.ReasonHeader))
	case f.Q850 > 0:
		res.AppendHeader(sip.NewHeader("Reason", Q850Reason(f.Q850)))
	}
	if f.RetryAfter > 0 {
		res.AppendHeader(sip.NewHeader("Retry-After", fmt.Sprint(f.RetryAfter)))
	}
	addHeaders(res, f.Headers)
	if !c.sendFinal(tx, res) {
		return
	}
	c.update(func(st *CallState) { st.FinalCode = f.Code })
	c.markEnded("trunk", "")
}
