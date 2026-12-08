package dialog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/sip"
)

// abandonReason is the CANCEL/BYE reason after Abandon
// (failure-mapping §4: Q.850;cause=102;text="not_sent").
var abandonReason = sip.Q850Reason(102, "not_sent")

// uacState is the client side of our INVITE.
type uacState struct {
	invite *siplib.Request // snapshot of the current INVITE (for CANCEL and ACK)
	seq    uint32          // its CSeq
	tx     siplib.ClientTransaction

	sessionExpires int // what we ask for (raised by a 422)
	minSE          int
	authTried      bool
	retried422     bool

	gotProvisional bool
	final          bool // the INVITE's outcome is decided
	cancel         *sip.Reason
	cancelSent     bool

	early       map[string]*leg // early legs by remote tag
	earlySDP    []byte          // last 18x SDP
	earlyAnswer bool            // a reliable 18x carried the answer (applied)
	earlyBye    map[string]int  // BYE received on an early leg, by tag: Q.850 cause
}

// invitePayload is what is needed to rebuild the INVITE for a retry.
type invitePayload struct {
	offer []byte
}

// buildInvite builds our INVITE with CSeq seq and an optional
// Authorization header. Everything sipgo would add is present.
func (d *dialog) buildInvite(seq uint32, p invitePayload, auth siplib.Header) *siplib.Request {
	u := d.uac
	req := siplib.NewRequest(siplib.INVITE, *d.requestURI.Clone())
	req.AppendHeader(d.newVia())
	req.AppendHeader(maxForwards())
	req.AppendHeader(d.fromHeader())
	req.AppendHeader(d.toHeader(""))
	cid := siplib.CallIDHeader(d.key.callID)
	req.AppendHeader(&cid)
	req.AppendHeader(&siplib.CSeqHeader{SeqNo: seq, MethodName: siplib.INVITE})
	req.AppendHeader(d.contact.Clone())
	if d.target.CallerIDHeader != sip.CallerIDFrom && d.target.CallerIDHeader != "" {
		sip.SetCallerID(req, d.target.CallerIDHeader, d.fromURI.User, d.fromURI.Host)
	}
	req.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	req.AppendHeader(siplib.NewHeader(sip.HeaderSupported, sip.SupportedHeaderValue))
	req.AppendHeader(siplib.NewHeader(sip.HeaderSessionExpires, sip.SessionExpires{Delta: u.sessionExpires, Refresher: "uas"}.String()))
	req.AppendHeader(siplib.NewHeader(sip.HeaderMinSE, strconv.Itoa(u.minSE)))
	if auth != nil {
		req.AppendHeader(auth)
	}
	ct := siplib.ContentTypeHeader(contentTypeSDP)
	req.AppendHeader(&ct)
	req.SetBody(bytes.Clone(p.offer))
	setDest(req, d.transport, d.dest)
	return req
}

// onInviteTxStarted records the transaction of the current INVITE.
func (d *dialog) onInviteTxStarted(m txStarted) {
	u := d.uac
	if cseqOf(m.req) != u.seq {
		go m.tx.Terminate() // an older attempt
		return
	}
	u.tx = m.tx
	if d.abandoned && d.leg == nil && !u.gotProvisional {
		// Abandoned while this attempt was being sent: stop retransmitting.
		go m.tx.Terminate()
	}
}

// onInviteTxEnded handles the INVITE transaction ending without a final
// response: Timer B, a transport error, or our own Terminate.
func (d *dialog) onInviteTxEnded(m txEnded) {
	u := d.uac
	if cseqOf(m.req) != u.seq || u.final || d.abandoned {
		return
	}
	if m.err == nil || errors.Is(m.err, siplib.ErrTransactionTerminated) || errors.Is(m.err, siplib.ErrTransactionCanceled) {
		if m.tx != nil {
			return // ended normally, or by us
		}
	}
	err := m.err
	if errors.Is(err, siplib.ErrTransactionTimeout) {
		err = fmt.Errorf("%w: %w", ErrTimeout, m.err)
	}
	d.inviteLost(err)
}

// inviteLost ends an unanswered INVITE on a transport failure or timeout.
func (d *dialog) inviteLost(err error) {
	u := d.uac
	if u.final {
		return
	}
	u.final = true
	if u.tx != nil {
		go u.tx.Terminate()
	}
	d.disarm(tCancelGuard)
	switch {
	case d.abandoned:
		d.end(nil)
	case u.cancel != nil:
		d.end(Canceled{Err: err})
	default:
		d.end(TransportError{Err: err})
	}
}

// onInviteResponse handles every response to our current INVITE, from its
// transaction, from OnRetransmission, or unmatched (m.req == nil: the
// transaction is gone, e.g. after Abandon).
func (d *dialog) onInviteResponse(m txResponse) {
	res := m.res
	switch {
	case res.StatusCode < 200:
		d.onProvisional(res)
	case res.StatusCode < 300:
		d.on2xx(res)
	default:
		d.onFinalFailure(res, m.req == nil)
	}
}

func (d *dialog) onProvisional(res *siplib.Response) {
	u := d.uac
	if u.final || d.leg != nil {
		return // a 1xx overtaken by the final response (sipgo delivers on separate goroutines)
	}
	u.gotProvisional = true
	reliable := false
	if tag := toTag(res); tag != "" && res.StatusCode > 100 {
		lg := u.early[tag]
		if lg == nil {
			lg = d.legFromResponse(res)
			u.early[tag] = lg
		}
		if sip.HasOptionTag(res, sip.HeaderRequire, "100rel") {
			rs := res.GetHeader(sip.HeaderRSeq)
			if rs == nil {
				return // broken reliable provisional: ignore it
			}
			rseq, err := sip.ParseRSeq(rs.Value())
			if err != nil {
				return
			}
			if lg.lastRSeq != 0 && rseq <= lg.lastRSeq {
				return // retransmission or out of order (RFC 3262 §4)
			}
			lg.lastRSeq = rseq
			reliable = true
			d.count(CountReliable1xx)
			d.sendPrack(lg, rseq)
		}
	}
	var body []byte
	if hasSDP(res) {
		body = bytes.Clone(res.Body())
		u.earlySDP = body
		if reliable && !u.earlyAnswer && !d.abandoned {
			// With 100rel the SDP of a reliable 18x is the answer (RFC 3262 §5).
			if _, err := d.media.ApplyAnswer(body); err == nil {
				u.earlyAnswer = true
			}
		}
	}
	if d.abandoned || u.cancel != nil {
		d.sendCancel()
	}
	d.emit(Provisional{Code: res.StatusCode, Reason: res.Reason, SDP: body, Reliable: reliable})
}

// sendPrack acknowledges a reliable provisional (PA-15). The PRACK uses the
// next local CSeq; the ACK for the 2xx keeps the INVITE's.
func (d *dialog) sendPrack(lg *leg, rseq uint32) {
	req := d.newRequestOn(lg, siplib.PRACK)
	req.AppendHeader(siplib.NewHeader(sip.HeaderRAck, sip.RAck{RSeq: rseq, CSeq: d.uac.seq, Method: siplib.INVITE}.String()))
	d.startTx(kindPrack, req)
}

func (d *dialog) on2xx(res *siplib.Response) {
	u := d.uac
	tag := toTag(res)
	if d.leg != nil {
		if tag != d.leg.tag {
			d.onForked2xx(res)
		}
		return // same tag: its ACK was re-sent by onTxResponse
	}
	u.final = true
	d.disarm(tCancelGuard)
	lg := d.legFromResponse(res)
	if el := u.early[tag]; el != nil {
		lg.remoteCSeq, lg.remoteCSeqSet = el.remoteCSeq, el.remoteCSeqSet
	}
	d.leg = lg
	d.confirmed = true
	ack := d.buildAck2xx(lg, u.seq)
	d.acks[ackKey{u.seq, tag}] = ack
	d.writeReq(ack)
	d.peerUpdate = allowsUpdate(res)

	if d.terminal || d.abandoned || u.cancel != nil {
		// The 2xx crossed our CANCEL, or came after Abandon or a local
		// timeout: ACK it, then BYE (RFC 3261 §9.1, PA-14).
		d.count(CountCancelRace)
		reason := abandonReason
		if u.cancel != nil {
			reason = *u.cancel
		}
		d.sendBye(reason)
		d.end(Canceled{Code: res.StatusCode, Q850: q850(res), Crossed: true})
		return
	}

	body := res.Body()
	var negErr error
	neg, ok := d.media.Negotiated()
	switch {
	case hasSDP(res):
		neg, negErr = d.media.ApplyAnswer(body)
	case u.earlyAnswer && ok:
		body = u.earlySDP
	case len(u.earlySDP) > 0:
		// Lenient: a 2xx without SDP after an unreliable 18x with SDP.
		body = u.earlySDP
		neg, negErr = d.media.ApplyAnswer(body)
	default:
		negErr = errors.New("2xx without SDP")
	}
	if negErr != nil {
		d.sendBye(sip.Q850Reason(88, "media_not_acceptable"))
		d.end(Failed{Code: 488, Reason: "Not Acceptable Here", Err: fmt.Errorf("%w: %w", ErrAnswerSDP, negErr)})
		return
	}

	d.setupSessionTimer(res)
	ev := Answered{SDP: bytes.Clone(body), Negotiated: neg}
	if d.sess.active {
		ev.SessionTimer = d.sess.interval
		ev.Refresher = d.sess.weRefresh
	}
	d.emit(ev)
	if q, ok := u.earlyBye[tag]; ok {
		// The trunk's BYE overtook its own 2xx.
		d.end(RemoteBye{Q850: q})
		return
	}
	d.startTCPCheck()
}

// onForked2xx ACKs and BYEs a 2xx from a fork other than the one we
// accepted (PA-13, ADR 0011).
func (d *dialog) onForked2xx(res *siplib.Response) {
	d.count(CountForkedAnswer)
	d.log.Info("forked 2xx: ACK and BYE", "tag", toTag(res))
	lg := d.legFromResponse(res)
	ack := d.buildAck2xx(lg, d.uac.seq)
	d.acks[ackKey{d.uac.seq, lg.tag}] = ack
	d.writeReq(ack)
	bye := d.newRequestOn(lg, siplib.BYE)
	bye.AppendHeader(sip.Q850Reason(16, "forked_answer").Header())
	d.startTx(kindForkBye, bye)
}

func (d *dialog) onFinalFailure(res *siplib.Response, unmatched bool) {
	u := d.uac
	if unmatched {
		// The transaction is gone (Abandon): ACK it ourselves.
		d.writeReq(buildAckNon2xx(u.invite, res))
		d.count(CountLateResponse)
	}
	if u.final || d.leg != nil {
		return
	}
	code := res.StatusCode
	var failErr error
	if !d.abandoned && u.cancel == nil && !d.terminal {
		switch code {
		case 401, 407:
			var retried bool
			retried, failErr = d.retryAuth(res)
			if retried {
				return
			}
		case 422:
			var retried bool
			retried, failErr = d.retry422(res)
			if retried {
				return
			}
		}
	}
	u.final = true
	d.disarm(tCancelGuard)
	switch {
	case d.abandoned || d.terminal:
		d.end(nil)
	case u.cancel != nil:
		d.end(Canceled{Code: code, Q850: q850(res)})
	default:
		f := Failed{Code: code, Reason: res.Reason, Q850: q850(res), Err: failErr}
		f.RetryAfter, f.HasRetryAfter = sip.RetryAfterFromMessage(res)
		d.end(f)
	}
}

func q850(m siplib.Message) int {
	if q, ok := sip.Q850FromMessage(m); ok {
		return q
	}
	return 0
}

func allowsUpdate(m siplib.Message) bool {
	for _, t := range sip.OptionTags(m, "Allow") {
		if t == "update" {
			return true
		}
	}
	return false
}

// retryAuth answers a 401/407 to our INVITE once (LE §2.5): realm checked
// against the trunk, a new transaction with CSeq+1 on the same Call-ID.
func (d *dialog) retryAuth(res *siplib.Response) (bool, error) {
	u := d.uac
	if d.target.Auth == nil {
		return false, fmt.Errorf("%w: challenged but the trunk has no credentials", ErrAuthRejected)
	}
	if u.authTried {
		return false, fmt.Errorf("%w: challenged again after answering", ErrAuthRejected)
	}
	u.authTried = true
	h, err := d.authorize(res, u.invite)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAuthRejected, err)
	}
	d.count(CountAuthChallenge)
	d.resendInvite(h)
	return true, nil
}

// retry422 resends the INVITE once with the Min-SE the trunk asked for,
// capped at MaxMinSE (ADR 0024).
func (d *dialog) retry422(res *siplib.Response) (bool, error) {
	u := d.uac
	n, ok, _ := sip.MinSEFromMessage(res)
	if u.retried422 || !ok || n > d.l.cfg.MaxMinSE {
		return false, fmt.Errorf("%w: Min-SE %d", ErrSessionInterval, n)
	}
	u.retried422 = true
	n = max(n, d.l.cfg.MinSE)
	u.minSE = n
	u.sessionExpires = max(u.sessionExpires, n)
	d.count(CountIntervalRetry)
	// Keep credentials already given: the retry is a new request to the
	// same realm (RFC 3261 §22.3).
	var auth siplib.Header
	if h := u.invite.GetHeader("Proxy-Authorization"); h != nil {
		auth = siplib.HeaderClone(h)
	} else if h := u.invite.GetHeader("Authorization"); h != nil {
		auth = siplib.HeaderClone(h)
	}
	d.resendInvite(auth)
	return true, nil
}

// resendInvite sends a new INVITE transaction with the next CSeq.
func (d *dialog) resendInvite(auth siplib.Header) {
	u := d.uac
	d.localCSeq++
	u.seq = d.localCSeq
	u.tx = nil
	// The new transaction may only be cancelled after its own first 1xx
	// (RFC 3261 §9.1).
	u.gotProvisional = false
	req := d.buildInvite(u.seq, d.payload, auth)
	u.invite = req.Clone()
	d.startTx(kindInvite, req)
}

// authorize computes the Authorization (401) or Proxy-Authorization (407)
// header answering res for req, after checking the realm. Unlike sipgo it
// hashes the real body for qop=auth-int (LE §2.5).
func (d *dialog) authorize(res *siplib.Response, req *siplib.Request) (siplib.Header, error) {
	a := d.target.Auth
	if a == nil {
		return nil, errors.New("no credentials")
	}
	if _, err := sip.CheckRealm(res, a.Realm); err != nil {
		return nil, err
	}
	ch, err := sip.Challenge(res)
	if err != nil {
		return nil, err
	}
	ch.Algorithm = strings.ToUpper(ch.Algorithm)
	if !digest.CanDigest(ch) {
		return nil, fmt.Errorf("unsupported digest algorithm %q", ch.Algorithm)
	}
	body := bytes.Clone(req.Body())
	cred, err := digest.Digest(ch, digest.Options{
		Method:   string(req.Method),
		URI:      req.Recipient.String(),
		Username: a.Username,
		Password: a.Password.Reveal(),
		Count:    1,
		GetBody:  func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil },
	})
	if err != nil {
		return nil, err
	}
	name := "Authorization"
	if res.StatusCode == 407 {
		name = "Proxy-Authorization"
	}
	return siplib.NewHeader(name, cred.String()), nil
}

// --- CANCEL and Abandon ---

// sendCancel sends CANCEL for the current INVITE once a provisional has
// arrived (RFC 3261 §9.1), and starts the guard for its final response.
func (d *dialog) sendCancel() {
	u := d.uac
	if u.cancelSent || u.final || !u.gotProvisional {
		return
	}
	u.cancelSent = true
	reason := abandonReason
	if u.cancel != nil {
		reason = *u.cancel
	}
	d.startTx(kindCancel, buildCancel(u.invite, reason))
	d.arm(tCancelGuard, d.l.cfg.CancelTimeout)
}

func (d *dialog) onCancelTimeout() {
	u := d.uac
	if u == nil || u.final {
		return
	}
	u.final = true
	if u.tx != nil {
		go u.tx.Terminate()
	}
	if d.abandoned {
		d.end(nil)
		return
	}
	d.end(Canceled{Err: fmt.Errorf("%w: no final response after CANCEL", ErrTimeout)})
}

// doCancel runs Cancel on the dialog goroutine.
func (d *dialog) doCancel(reason sip.Reason) {
	u := d.uac
	if d.abandoned || d.terminal || u.cancel != nil || d.userBye {
		return
	}
	u.cancel = &reason
	switch {
	case d.leg != nil:
		// Answered already (the Answered event may be queued): same as a
		// 2xx crossing the CANCEL.
		d.count(CountCancelRace)
		d.sendBye(reason)
		d.end(Canceled{Code: 200, Crossed: true})
	case u.gotProvisional:
		d.sendCancel()
	default:
		// No provisional yet: CANCEL is deferred to the first 1xx. A final
		// response or Timer B ends the call meanwhile.
	}
}

// doAbandon runs Abandon on the dialog goroutine.
func (d *dialog) doAbandon() {
	if d.abandoned {
		return
	}
	d.abandoned = true
	d.events.abandon()
	u := d.uac
	switch {
	case d.terminal:
		// Outcome already decided; only late responses remain.
	case d.leg != nil:
		d.sendBye(abandonReason)
	case u.final:
	case u.gotProvisional:
		d.sendCancel()
	default:
		// Stop retransmitting. A late 1xx gets CANCEL, a late 2xx ACK+BYE,
		// a late final response an ACK: they reach us as unmatched
		// responses while the dialog lingers.
		if u.tx != nil {
			go u.tx.Terminate()
		}
	}
	d.end(nil)
}
