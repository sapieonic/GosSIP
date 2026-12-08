package simtrunk

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

// This file holds the in-dialog part of a call, shared by incoming and
// outgoing calls: requests the peer sends us, and requests we send.

func (t *Trunk) inDialogCall(req *sip.Request) *Call {
	if h := req.CallID(); h != nil {
		return t.Call(h.Value())
	}
	return nil
}

func (t *Trunk) onAck(req *sip.Request, _ sip.ServerTransaction) {
	c := t.inDialogCall(req)
	if c == nil {
		return
	}
	c.mu.Lock()
	isInviteAck := c.Direction == Incoming && req.CSeq() != nil && req.CSeq().SeqNo == c.inviteCSeq
	m := c.media
	c.mu.Unlock()
	started := m != nil && m.isStarted()
	if !isInviteAck {
		return
	}
	c.update(func(st *CallState) { st.Acked = true })
	c.signal(c.acked)
	if body := req.Body(); len(body) > 0 && !started {
		c.update(func(st *CallState) { st.RemoteSDP = string(body) })
		c.startMediaFrom(body)
	}
}

func (t *Trunk) onBye(req *sip.Request, tx sip.ServerTransaction) {
	c := t.inDialogCall(req)
	if c == nil {
		t.respond(tx, req, 481, "", nil)
		return
	}
	t.respond(tx, req, 200, "", nil)
	reason := ""
	if h := req.GetHeader("Reason"); h != nil {
		reason = h.Value()
	}
	c.markEnded("peer", reason)
}

func (t *Trunk) onCancel(req *sip.Request, tx sip.ServerTransaction) {
	// sipgo answers a CANCEL that matches a pending INVITE itself; this
	// handler only sees CANCELs that match nothing.
	t.respond(tx, req, 481, "", nil)
}

func (t *Trunk) onPrack(req *sip.Request, tx sip.ServerTransaction) {
	c := t.inDialogCall(req)
	if c == nil {
		t.respond(tx, req, 481, "", nil)
		return
	}
	var rseq uint64
	if h := req.GetHeader("RAck"); h != nil {
		if f := strings.Fields(h.Value()); len(f) == 3 {
			rseq, _ = strconv.ParseUint(f[0], 10, 32)
		}
	}
	if rseq == 0 {
		t.respond(tx, req, 400, "Bad RAck", nil)
		return
	}
	t.respond(tx, req, 200, "", nil)
	c.update(func(st *CallState) { st.PRACKs++ })
	select {
	case c.prack <- uint32(rseq):
	default:
	}
}

func (t *Trunk) onInDialogSimple(req *sip.Request, tx sip.ServerTransaction) {
	if t.inDialogCall(req) == nil {
		t.respond(tx, req, 481, "", nil)
		return
	}
	t.respond(tx, req, 200, "", nil)
}

func (t *Trunk) onReinvite(req *sip.Request, tx sip.ServerTransaction) {
	c := t.inDialogCall(req)
	if c == nil {
		t.respond(tx, req, 481, "", nil)
		return
	}
	c.handleOffer(req, tx, true)
}

func (t *Trunk) onUpdate(req *sip.Request, tx sip.ServerTransaction) {
	c := t.inDialogCall(req)
	if c == nil {
		t.respond(tx, req, 481, "", nil)
		return
	}
	c.handleOffer(req, tx, false)
}

// handleOffer answers a re-INVITE or UPDATE from the peer.
func (c *Call) handleOffer(req *sip.Request, tx sip.ServerTransaction, invite bool) {
	c.update(func(st *CallState) { st.Refreshes++ })
	select {
	case c.refreshed <- struct{}{}:
	default:
	}
	if code := c.Script.ReinviteResponse; code != 0 && code != 200 {
		c.t.respond(tx, req, code, "", nil)
		return
	}
	var body []byte
	if len(req.Body()) > 0 {
		info, err := parseSDP(req.Body())
		if err != nil || (c.Script.Codec == CodecAuto && !info.hasG711()) {
			c.t.respond(tx, req, 488, "", nil)
			return
		}
		held := info.Direction == "sendonly" || info.Direction == "inactive"
		c.mu.Lock()
		m := c.media
		dir := mirrorDirection(info.Direction)
		if dir != c.local.Direction {
			c.local.Direction = dir
			c.local.Version++
		}
		body = c.local.marshal()
		c.mu.Unlock()
		if m != nil {
			m.setRemote(info.Addr)
			m.setHeld(held)
		}
		c.update(func(st *CallState) {
			st.RemoteSDP = string(req.Body())
			st.RemoteHeld = held
			st.LocalSDP = string(body)
		})
	} else if invite {
		body = c.localSDP() // our offer; the answer comes in the ACK
	}
	res := sip.NewResponseFromRequest(req, 200, "OK", body)
	res.AppendHeader(sip.NewHeader("Server", c.t.opts.UserAgent))
	ct := c.t.contact(c.transport)
	res.AppendHeader(&ct)
	if body != nil {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	if se, refresher, ok := sessionExpires(req); ok && c.Script.SessionTimer != nil {
		if refresher == "" {
			refresher = "uac"
		}
		res.AppendHeader(sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=%s", se, refresher)))
		res.AppendHeader(sip.NewHeader("Require", "timer"))
	}
	if err := tx.Respond(res); err != nil {
		c.addError(fmt.Errorf("answer %s: %w", req.Method, err))
	}
}

// newRequest builds an in-dialog request from the trunk.
func (c *Call) newRequest(method sip.RequestMethod) *sip.Request {
	c.mu.Lock()
	target, transport, source := c.remoteTarget, c.transport, c.source
	localURI, remoteURI, localTag, remoteTag := c.from, c.to, c.localTag, c.remoteTag
	cseq := c.cseq + 1 // final number assigned by sendRequest
	c.mu.Unlock()

	req := sip.NewRequest(method, target)
	req.SetTransport(transport)
	if transport == "TCP" || c.t.opts.SendToSource {
		req.SetDestination(source)
	}
	from := &sip.FromHeader{Address: localURI, Params: sip.NewParams()}
	from.Params.Add("tag", localTag)
	to := &sip.ToHeader{Address: remoteURI, Params: sip.NewParams()}
	if remoteTag != "" {
		to.Params.Add("tag", remoteTag)
	}
	callID := sip.CallIDHeader(c.ID)
	maxFwd := sip.MaxForwardsHeader(70)
	contact := c.t.contact(transport)
	req.AppendHeader(from)
	req.AppendHeader(to)
	req.AppendHeader(&callID)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	req.AppendHeader(&maxFwd)
	req.AppendHeader(&contact)
	req.AppendHeader(sip.NewHeader("User-Agent", c.t.opts.UserAgent))
	return req
}

// sendRequest sends a request in a client transaction and returns the
// final response. The CSeq is assigned here, under sendMu, so that two
// requests sent at the same moment (a BYE and a session refresh) leave in
// CSeq order; otherwise the peer rightly answers the lower one 500.
func (c *Call) sendRequest(ctx context.Context, req *sip.Request) (*sip.Response, error) {
	cli := c.t.client(c.transport)
	if cli == nil {
		return nil, fmt.Errorf("simtrunk: no %s client", c.transport)
	}
	c.sendMu.Lock()
	c.mu.Lock()
	c.cseq++
	req.CSeq().SeqNo = c.cseq
	c.mu.Unlock()
	tx, err := cli.TransactionRequest(ctx, req)
	c.sendMu.Unlock()
	if err != nil {
		return nil, err
	}
	defer tx.Terminate()
	for {
		select {
		case res := <-tx.Responses():
			if res.IsProvisional() {
				continue
			}
			return res, nil
		case <-tx.Done():
			return nil, fmt.Errorf("simtrunk: %s: %w", req.Method, tx.Err())
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// sendAck sends the ACK for a 2xx to an INVITE with this CSeq.
func (c *Call) sendAck(cseq uint32, body []byte) {
	c.mu.Lock()
	target, transport, source := c.remoteTarget, c.transport, c.source
	localURI, remoteURI, localTag, remoteTag := c.from, c.to, c.localTag, c.remoteTag
	c.mu.Unlock()
	ack := sip.NewRequest(sip.ACK, target)
	ack.SetTransport(transport)
	if transport == "TCP" || c.t.opts.SendToSource {
		ack.SetDestination(source)
	}
	from := &sip.FromHeader{Address: localURI, Params: sip.NewParams()}
	from.Params.Add("tag", localTag)
	to := &sip.ToHeader{Address: remoteURI, Params: sip.NewParams()}
	to.Params.Add("tag", remoteTag)
	callID := sip.CallIDHeader(c.ID)
	maxFwd := sip.MaxForwardsHeader(70)
	ack.AppendHeader(from)
	ack.AppendHeader(to)
	ack.AppendHeader(&callID)
	ack.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: sip.ACK})
	ack.AppendHeader(&maxFwd)
	if body != nil {
		ack.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		ack.SetBody(body)
	}
	if err := c.t.client(transport).WriteRequest(ack); err != nil {
		c.addError(fmt.Errorf("send ACK: %w", err))
	}
}

// SendInDialog sends a request in the confirmed dialog now and returns the
// final response. A 2xx to a re-INVITE is acknowledged.
func (c *Call) SendInDialog(ctx context.Context, r InDialogRequest) (*sip.Response, error) {
	st := c.State()
	if !st.Answered || st.Ended {
		return nil, fmt.Errorf("simtrunk: call %s is not in a confirmed dialog", c.ID)
	}
	return c.sendInDialog(ctx, r)
}

func (c *Call) sendInDialog(ctx context.Context, r InDialogRequest) (*sip.Response, error) {
	method := r.Method
	if method == "" {
		method = sip.INVITE
	}
	req := c.newRequest(method)
	c.mu.Lock()
	next := c.local
	c.mu.Unlock()
	if (method == sip.INVITE || method == sip.UPDATE) && !r.NoSDP {
		if r.Codec != CodecAuto {
			next.AudioPTs = offerPTs(r.Codec)
		}
		next.Direction = "sendrecv"
		if r.Hold {
			next.Direction = "sendonly"
		}
		cur := c.localSDPStruct()
		if string(next.marshal()) != string(cur.marshal()) {
			next.Version = cur.Version + 1
		}
		body := next.marshal()
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.SetBody(body)
	}
	if se, refresher := c.sessionInfo(); se > 0 && (method == sip.INVITE || method == sip.UPDATE) {
		req.AppendHeader(sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=%s", se, refresher)))
		req.AppendHeader(sip.NewHeader("Supported", "timer"))
	}
	addHeaders(req, r.Headers)
	res, err := c.sendRequest(ctx, req)
	result := InDialogResult{Method: method}
	if err != nil {
		result.Err = err.Error()
	} else {
		result.Status = res.StatusCode
	}
	c.update(func(st *CallState) { st.InDialog = append(st.InDialog, result) })
	if err != nil {
		return nil, err
	}
	if method == sip.INVITE && res.IsSuccess() {
		c.sendAck(req.CSeq().SeqNo, nil)
	}
	if res.IsSuccess() && len(req.Body()) > 0 {
		c.mu.Lock()
		c.local = next
		m := c.media
		c.mu.Unlock()
		c.update(func(st *CallState) { st.LocalSDP = string(req.Body()) })
		if len(res.Body()) > 0 {
			if info, err := parseSDP(res.Body()); err == nil && m != nil {
				m.setRemote(info.Addr)
				c.update(func(st *CallState) { st.RemoteSDP = string(res.Body()) })
			}
		}
	}
	return res, nil
}

func (c *Call) localSDPStruct() sdpBody {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.local
}

// Bye sends BYE (with a Q.850 Reason when q850 > 0) and waits for the
// response. The call is marked ended whatever the response.
func (c *Call) Bye(ctx context.Context, q850 int) error {
	req := c.newRequest(sip.BYE)
	reason := ""
	if q850 > 0 {
		reason = Q850Reason(q850)
		req.AppendHeader(sip.NewHeader("Reason", reason))
	}
	res, err := c.sendRequest(ctx, req)
	status := 0
	if res != nil {
		status = res.StatusCode
	}
	c.update(func(st *CallState) { st.ByeStatus = status })
	c.markEnded("trunk", reason)
	return err
}

// byeNow sends BYE from a script timer.
func (c *Call) byeNow(q850 int) {
	ctx, cancel := context.WithTimeout(c.t.ctx, 64*sip.T1)
	defer cancel()
	if err := c.Bye(ctx, q850); err != nil {
		c.addError(err)
	}
}

// sessionInfo returns the session interval and the refresher parameter for
// requests the trunk sends.
func (c *Call) sessionInfo() (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seSeconds == 0 {
		return 0, ""
	}
	trunkRole := "uas"
	if c.Direction == Outgoing {
		trunkRole = "uac"
	}
	if c.trunkRefreshes {
		return c.seSeconds, trunkRole
	}
	if trunkRole == "uas" {
		return c.seSeconds, "uac"
	}
	return c.seSeconds, "uas"
}

// runInCall schedules the in-call part of the script, timed from the
// answer.
func (c *Call) runInCall(answeredAt time.Time, se int, trunkRefreshes bool) {
	s := c.Script
	at := func(d time.Duration, f func()) {
		go func() {
			tm := time.NewTimer(max(time.Until(answeredAt.Add(d)), 0))
			defer tm.Stop()
			select {
			case <-tm.C:
				f()
			case <-c.ctx.Done():
			}
		}()
	}
	for _, r := range s.InDialog {
		at(r.After, func() {
			ctx, cancel := context.WithTimeout(c.ctx, 64*sip.T1)
			defer cancel()
			if _, err := c.sendInDialog(ctx, r); err != nil {
				c.addError(err)
			}
		})
	}
	if s.ByeAfter > 0 {
		at(s.ByeAfter, func() { c.byeNow(s.ByeQ850) })
	}
	if s.CloseTCPAfter > 0 && c.transport == "TCP" {
		at(s.CloseTCPAfter, func() {
			if err := c.CloseTCP(); err != nil {
				c.addError(err)
			}
		})
	}
	if s.SessionTimer != nil && se > 0 {
		c.mu.Lock()
		c.seSeconds, c.trunkRefreshes = se, trunkRefreshes
		c.mu.Unlock()
		go c.sessionTimerLoop(se, trunkRefreshes)
	}
}

// sessionTimerLoop refreshes the session, or watches for the peer's
// refreshes and sends BYE when none arrives in time.
func (c *Call) sessionTimerLoop(se int, trunkRefreshes bool) {
	st := c.Script.SessionTimer
	if trunkRefreshes {
		every := st.RefreshEvery
		if every <= 0 {
			every = time.Duration(se) * time.Second / 2
		}
		method := st.Method
		if method == "" {
			method = sip.INVITE
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				ctx, cancel := context.WithTimeout(c.ctx, 64*sip.T1)
				_, err := c.sendInDialog(ctx, InDialogRequest{Method: method, NoSDP: method == sip.UPDATE})
				cancel()
				if err != nil {
					c.addError(err)
				}
			case <-c.ctx.Done():
				return
			}
		}
	}
	expire := st.ExpireAfter
	if expire < 0 {
		return
	}
	if expire == 0 {
		expire = time.Duration(se) * time.Second
	}
	tm := time.NewTimer(expire)
	defer tm.Stop()
	for {
		select {
		case <-c.refreshed:
			tm.Reset(expire)
		case <-tm.C:
			c.addError(fmt.Errorf("session expired: no refresh within %s", expire))
			c.byeNow(0)
			return
		case <-c.ctx.Done():
			return
		}
	}
}
