package dialog

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// inRequest is a request from the trunk inside a dialog of ours. The
// dialog goroutine computes the response and sends it on reply (nil: no
// response); the handler goroutine writes it.
type inRequest struct {
	req   *siplib.Request
	tx    siplib.ServerTransaction
	reply chan *siplib.Response
}

// inAck is an ACK from the trunk inside a dialog of ours.
type inAck struct{ req *siplib.Request }

// pendingReInvite is a re-INVITE from the trunk we answered 2xx and whose
// ACK we await. Over UDP the 2xx is retransmitted until then (RFC 3261
// §13.3.1.4; sipgo does not, LE §2.6 item 6).
type pendingReInvite struct {
	seq       uint32
	res       *siplib.Response
	tx        siplib.ServerTransaction
	offerless bool // our 2xx carried the offer; the ACK carries the answer
	initial   bool // the 200 to an inbound INVITE: the ACK confirms the dialog
	interval  time.Duration
}

func newResponse(req *siplib.Request, code int, reason string) *siplib.Response {
	return siplib.NewResponseFromRequest(req, code, reason, nil)
}

// onRequest handles a request from the trunk (never ACK or CANCEL) and
// returns the response to send. It must not panic on any input: the fuzz
// target drives it with malformed requests.
func (d *dialog) onRequest(req *siplib.Request, tx siplib.ServerTransaction) *siplib.Response {
	cs := req.CSeq()
	if cs == nil || req.From() == nil || req.To() == nil || req.CallID() == nil {
		return newResponse(req, 400, "Missing Mandatory Header")
	}
	if cs.MethodName != req.Method {
		return newResponse(req, 400, "CSeq Method Mismatch")
	}
	remote := fromTag(req)
	lg := d.legFor(remote)
	if lg == nil {
		if req.Method == siplib.BYE && d.uac != nil && d.leg == nil && remote != "" && !d.terminal {
			// A BYE that overtook the trunk's 2xx (or ended an early
			// dialog): accept it; on2xx turns it into RemoteBye.
			d.uac.earlyBye[remote] = q850(req)
			return newResponse(req, 200, "OK")
		}
		d.count(CountUnknownDialog)
		return newResponse(req, 481, "Call/Transaction Does Not Exist")
	}
	if d.terminal && req.Method != siplib.BYE {
		return newResponse(req, 481, "Call/Transaction Does Not Exist")
	}
	// RFC 3261 §12.2.2: a lower CSeq than the last one is out of order.
	if lg.remoteCSeqSet && cs.SeqNo <= lg.remoteCSeq {
		return newResponse(req, 500, "Server Internal Error")
	}
	lg.remoteCSeq, lg.remoteCSeqSet = cs.SeqNo, true

	switch req.Method {
	case siplib.BYE:
		return d.onBye(req, lg)
	case siplib.INVITE:
		return d.onReInvite(req, tx, lg)
	case siplib.UPDATE:
		return d.onUpdate(req, lg)
	case siplib.INFO:
		return newResponse(req, 200, "OK") // DTMF arrives in RTP (ADR 0010)
	case siplib.PRACK:
		// We never send reliable provisionals (PA-15).
		return newResponse(req, 481, "Call/Transaction Does Not Exist")
	}
	res := newResponse(req, 405, "Method Not Allowed")
	res.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	return res
}

// legFor returns the leg a request from remote tag belongs to: the
// confirmed one, or an early one before the 2xx.
func (d *dialog) legFor(remote string) *leg {
	if remote == "" {
		return nil
	}
	if d.leg != nil {
		if d.leg.tag == remote {
			return d.leg
		}
		return nil
	}
	if d.uac != nil {
		return d.uac.early[remote]
	}
	return nil
}

func (d *dialog) onBye(req *siplib.Request, lg *leg) *siplib.Response {
	res := newResponse(req, 200, "OK")
	switch {
	case d.terminal:
		// Crossing BYEs, or a BYE while lingering.
	case lg != d.leg:
		d.uac.earlyBye[lg.tag] = q850(req)
	case d.userBye:
		// Our BYE is in flight; ByeCompleted still ends the stream.
	default:
		d.end(RemoteBye{Q850: q850(req)})
	}
	return res
}

// offerState says whether an offer/answer exchange is in progress on the
// dialog, which makes a new offer collide (RFC 3261 §14.1, RFC 3311 §5.2).
func (d *dialog) offerPending() bool {
	if d.pendingIn != nil {
		return true
	}
	return d.pendingOut != nil && d.pendingOut.method == siplib.INVITE
}

func (d *dialog) onReInvite(req *siplib.Request, tx siplib.ServerTransaction, lg *leg) *siplib.Response {
	if d.userBye {
		// We are hanging up: the session is over from our side (RFC 3261 §15), so a new
		// offer gets 481 rather than an invitation to retry.
		return newResponse(req, 481, "Call/Transaction Does Not Exist")
	}
	if lg != d.leg {
		// Before our ACK of the 2xx.
		d.count(CountGlare)
		return newResponse(req, 491, "Request Pending")
	}
	if d.offerPending() {
		d.count(CountGlare)
		return newResponse(req, 491, "Request Pending")
	}
	if bad := d.checkSessionExpires(req); bad != nil {
		return bad
	}
	var (
		body      []byte
		neg       sdp.Negotiated
		offerless bool
	)
	switch {
	case len(req.Body()) == 0:
		// Offerless re-INVITE: our current SDP is the offer, the ACK
		// carries the answer (PA-3, FreeSWITCH pattern).
		body = d.media.Offer(d.codecs)
		offerless = true
	case !hasSDP(req):
		return unsupportedMedia(req)
	default:
		var res *siplib.Response
		body, neg, res = d.answerOffer(req)
		if res != nil {
			return res
		}
	}
	res := d.okWithSDP(req, body)
	d.refreshedBy(req, res)
	d.refreshTarget(req)
	d.pendingIn = &pendingReInvite{seq: req.CSeq().SeqNo, res: res, tx: tx, offerless: offerless, interval: d.l.cfg.T1}
	d.arm(tAckWait, 64*d.l.cfg.T1)
	if d.transport == sip.UDP {
		d.arm(tRetransmit2xx, d.l.cfg.T1)
	}
	if !offerless {
		d.emit(MediaUpdate{Method: string(siplib.INVITE), Negotiated: neg})
	}
	return res
}

func (d *dialog) onUpdate(req *siplib.Request, lg *leg) *siplib.Response {
	if lg != d.leg {
		// UPDATE in an early dialog: no session timer yet; answer an offer
		// with the same SDP like after answer.
		if len(req.Body()) == 0 {
			return d.okUpdate(req, nil)
		}
		if !hasSDP(req) {
			return unsupportedMedia(req)
		}
		body, _, res := d.answerOffer(req)
		if res != nil {
			return res
		}
		return d.okUpdate(req, body)
	}
	if bad := d.checkSessionExpires(req); bad != nil {
		return bad
	}
	var (
		body []byte
		neg  sdp.Negotiated
	)
	if len(req.Body()) > 0 {
		if !hasSDP(req) {
			return unsupportedMedia(req)
		}
		if d.offerPending() {
			d.count(CountGlare)
			return newResponse(req, 491, "Request Pending")
		}
		var res *siplib.Response
		body, neg, res = d.answerOffer(req)
		if res != nil {
			return res
		}
	}
	res := d.okUpdate(req, body)
	d.refreshedBy(req, res)
	d.refreshTarget(req)
	if body != nil {
		d.emit(MediaUpdate{Method: string(siplib.UPDATE), Negotiated: neg})
	}
	return res
}

// answerOffer answers the SDP offer in req with the same SDP (direction
// mirrored, sdp.Session.Answer). On failure it returns the error response:
// 488 when there is no G.711 (the call keeps its media, PA-3), 400 for a
// malformed body.
func (d *dialog) answerOffer(req *siplib.Request) ([]byte, sdp.Negotiated, *siplib.Response) {
	body, neg, err := d.media.Answer(req.Body(), d.codecs)
	switch {
	case err == nil:
		return body, neg, nil
	case errors.Is(err, sdp.ErrNoG711):
		d.count(CountCodecRejected)
		res := newResponse(req, 488, "Not Acceptable Here")
		res.AppendHeader(siplib.NewHeader("Warning", `304 gossip "Media type not available"`))
		return nil, neg, res
	default:
		d.log.Info("bad SDP in re-offer", "method", req.Method, "error", err)
		return nil, neg, newResponse(req, 400, "Bad Request")
	}
}

func unsupportedMedia(req *siplib.Request) *siplib.Response {
	res := newResponse(req, 415, "Unsupported Media Type")
	res.AppendHeader(siplib.NewHeader("Accept", contentTypeSDP))
	return res
}

// okWithSDP is our 2xx to a re-INVITE.
func (d *dialog) okWithSDP(req *siplib.Request, body []byte) *siplib.Response {
	res := siplib.NewResponseFromRequest(req, 200, "OK", body)
	d.addCommon(res)
	ct := siplib.ContentTypeHeader(contentTypeSDP)
	res.AppendHeader(&ct)
	return res
}

// okUpdate is our 2xx to an UPDATE, with SDP when body is not nil.
func (d *dialog) okUpdate(req *siplib.Request, body []byte) *siplib.Response {
	if body == nil {
		res := newResponse(req, 200, "OK")
		d.addCommon(res)
		return res
	}
	return d.okWithSDP(req, body)
}

func (d *dialog) addCommon(res *siplib.Response) {
	res.AppendHeader(d.contact.Clone())
	res.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	res.AppendHeader(siplib.NewHeader(sip.HeaderSupported, sip.SupportedHeaderValue))
}

// onAck handles the trunk's ACK for our 2xx to its re-INVITE.
func (d *dialog) onAck(req *siplib.Request) {
	p := d.pendingIn
	if p == nil || req.CSeq() == nil || req.CSeq().SeqNo != p.seq || fromTag(req) != d.leg.tag {
		return
	}
	d.pendingIn = nil
	d.disarm(tRetransmit2xx)
	d.disarm(tAckWait)
	if p.initial {
		if !d.terminal {
			d.onInitialAck(p, req)
		}
		return
	}
	if !p.offerless || d.terminal {
		return
	}
	if !hasSDP(req) {
		d.log.Info("ACK without the answer to our offer; keeping the old media")
		return
	}
	neg, err := d.media.ApplyAnswer(req.Body())
	if err != nil {
		// The trunk accepted our offer with an answer we cannot use; the
		// session's old negotiation stays (sdp.Session is unchanged).
		d.log.Info("unusable answer in ACK", "error", err)
		return
	}
	d.emit(MediaUpdate{Method: string(siplib.ACK), Negotiated: neg})
}

func (d *dialog) onRetransmit2xx() {
	p := d.pendingIn
	if p == nil || d.terminal {
		return
	}
	res, tx := p.res, p.tx
	d.send.do(func() { _ = tx.Respond(res) })
	p.interval = min(2*p.interval, d.l.cfg.T2)
	d.arm(tRetransmit2xx, p.interval)
}

// onAckTimeout: no ACK for our 2xx within 64*T1. RFC 3261 §14.2: end the
// dialog with BYE.
func (d *dialog) onAckTimeout() {
	if d.pendingIn == nil || d.terminal {
		return
	}
	p := d.pendingIn
	d.pendingIn = nil
	d.disarm(tRetransmit2xx)
	if p.initial {
		d.count(CountInviteNoACK)
		if b := d.uas.byeOnAck; b != nil {
			d.sendBye(*b) // Bye was waiting for the ACK; ByeCompleted ends it
			return
		}
		d.sendBye(sip.Q850Reason(41, "transport_error"))
		d.end(TransportError{Err: fmt.Errorf("%w: no ACK for our 200", ErrTimeout), Answered: true})
		return
	}
	d.count(CountReInviteNoACK)
	d.sendBye(sip.Q850Reason(41, "transport_error"))
	d.end(TransportError{Err: fmt.Errorf("%w: no ACK for our 2xx to a re-INVITE", ErrTimeout), Answered: true})
}

// checkSessionExpires validates a Session-Expires in a refresh request:
// unparseable → 400, below our Min-SE → 422 with Min-SE (RFC 4028 §8.1).
func (d *dialog) checkSessionExpires(req *siplib.Request) *siplib.Response {
	se, ok, err := sip.SessionExpiresFromMessage(req)
	if err != nil {
		return newResponse(req, 400, "Bad Session-Expires")
	}
	if ok && se.Delta < d.l.cfg.MinSE {
		res := newResponse(req, 422, "Session Interval Too Small")
		res.AppendHeader(siplib.NewHeader(sip.HeaderMinSE, strconv.Itoa(d.l.cfg.MinSE)))
		return res
	}
	return nil
}
