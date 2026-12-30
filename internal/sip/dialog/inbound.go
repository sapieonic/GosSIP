package dialog

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// InboundHandler receives every new INVITE (no To tag) that passed the
// stack's source filter and the layer's checks (mandatory headers, From
// tag, Require, Session-Expires ≥ Min-SE, SDP content type). It runs on
// its own goroutine and may block; it must end the INVITE with Accept or
// Reject unless the caller cancels first (Canceled{ByCaller}). Routing and
// ownership decisions belong to the handler.
type InboundHandler func(*InboundDialog)

// SetInbound installs the handler for new INVITEs; nil restores the default
// (480 Temporarily Unavailable). It is safe to call at any time.
func (l *Layer) SetInbound(h InboundHandler) {
	if h == nil {
		l.inbound.Store(nil)
		return
	}
	l.inbound.Store(&h)
}

// IncomingCall is what the layer knows about a new INVITE, for routing.
type IncomingCall struct {
	// Source is the packet source (UDP) or the connection's remote address
	// (TCP); Transport the transport it arrived on.
	Source    netip.AddrPort
	Transport sip.Transport
	// RequestUser and ToUser are the user parts of the Request-URI and To
	// (the number of a tel: URI), as written by the trunk (parse them with
	// sip.ParseNumber).
	RequestUser string
	ToUser      string
	// Caller is the calling party (P-Asserted-Identity, then
	// P-Preferred-Identity, then From); HasCaller is false for none.
	Caller    sip.Identity
	HasCaller bool
	CallID    string
	// SDP is the offer, nil for an offerless INVITE (our 200 then carries
	// the offer and the ACK the answer).
	SDP []byte
	// Require and Supported are the option tags, lower case.
	Require   []string
	Supported []string
	// SessionExpires is the caller's Session-Expires when HasSessionExpires.
	SessionExpires    sip.SessionExpires
	HasSessionExpires bool
	// Request is a copy of the INVITE, for anything else the handler needs
	// (Diversion, custom headers). It is not shared with the layer.
	Request *siplib.Request
}

// InboundDialog is one inbound call. Its methods are safe for concurrent
// use and never block on the network.
type InboundDialog struct {
	d    *dialog
	info IncomingCall
	rec  atomic.Pointer[Record] // set by a successful Accept
}

// Info returns the INVITE's routing data.
func (i *InboundDialog) Info() IncomingCall { return i.info }

// Events returns the event stream, with the semantics of
// OutboundDialog.Events. Inbound calls end with: Canceled{ByCaller} (the
// caller cancelled before our final response), Rejected (our Reject or the
// answer timeout), RemoteBye (also before the ACK: then without Answered),
// TransportError (Answered true: no ACK for our 200), SessionExpired,
// ByeCompleted, or AnswerUnusable when the ACK's answer to our offer is
// unusable.
// Answered is delivered when the caller's ACK arrives.
func (i *InboundDialog) Events() <-chan Event { return i.d.events.out }

// CallID returns the Call-ID.
func (i *InboundDialog) CallID() string { return i.d.key.callID }

// LocalTag returns our To tag, the same on every response but the 100
// Trying the layer sent and sipgo's own 487 after a CANCEL.
func (i *InboundDialog) LocalTag() string { return i.d.key.localTag }

// Done is closed when the dialog has left the routing table.
func (i *InboundDialog) Done() <-chan struct{} { return i.d.done }

// Ringing sends 180 Ringing. When the caller requires 100rel it sends
// nothing and returns nil: we never send reliable provisionals, and the 200
// follows soon (PA-15). It returns ErrTerminated after a final response.
func (i *InboundDialog) Ringing() error {
	return i.d.call(func() error { return i.d.doRinging() })
}

// Accept answers the INVITE with 200 OK. With an offer, media answers it
// with the same rules as re-offers (codecs is our preference, nil means
// sdp.DefaultCodecs) and the result is returned; on sdp.ErrNoG711 or
// sdp.ErrMalformed nothing is sent and the caller should Reject (488 or
// 400). Without an offer the 200 carries media's offer and the zero
// Negotiated is returned; Answered carries the outcome. media belongs to
// the dialog afterwards. The 200 carries Session-Expires with
// refresher=uac unless the caller asked us to refresh (ADR 0024), and is
// retransmitted over UDP until the ACK; with no ACK in 64·T1 the layer
// sends BYE and the stream ends with TransportError. If the caller's
// CANCEL wins the race the stream ends with Canceled{ByCaller} instead.
// It returns ErrTerminated when a final response was already sent.
func (i *InboundDialog) Accept(media *sdp.Session, codecs []sdp.Codec) (sdp.Negotiated, error) {
	var neg sdp.Negotiated
	err := i.d.call(func() error {
		var err error
		neg, err = i.d.doAccept(media, codecs)
		if err == nil {
			r := i.d.record()
			i.rec.Store(&r)
		}
		return err
	})
	return neg, err
}

// Record describes the dialog our 200 created, for the crash-recovery journal
// (ByeFromRecord, ADR 0030): the caller's dialog is up, and billable, from the
// moment it has our 200, before its ACK (and Answered) arrive. It is the zero
// Record before a successful Accept.
func (i *InboundDialog) Record() Record {
	if r := i.rec.Load(); r != nil {
		return *r
	}
	return Record{}
}

// Reject answers the INVITE with a final non-2xx code (300–699), with
// reason as a Reason header when its Protocol is set and extra headers
// (Retry-After for 503, for example). The stream ends with Rejected, or
// Canceled{ByCaller} when the caller's CANCEL won the race. No 100 Trying
// is needed first: the layer always sent one.
func (i *InboundDialog) Reject(code int, reason sip.Reason, extra ...siplib.Header) error {
	if code < 300 || code > 699 {
		return fmt.Errorf("dialog: reject with %d", code)
	}
	return i.d.call(func() error { return i.d.doReject(code, reason, extra, nil) })
}

// Bye hangs up an accepted call. Before the caller's ACK the BYE waits for
// it, or for the ACK timeout (RFC 3261 §15). The stream ends with
// ByeCompleted. It returns ErrNotAnswered before Accept (use Reject) and
// ErrTerminated after the end.
func (i *InboundDialog) Bye(reason sip.Reason) error {
	return i.d.call(func() error { return i.d.doBye(reason) })
}

// call runs f on the dialog goroutine and returns its result.
func (d *dialog) call(f func() error) error {
	errc := make(chan error, 1)
	if !d.post(callMsg{f: func() { errc <- f() }}) {
		return ErrTerminated
	}
	select {
	case err := <-errc:
		return err
	case <-d.done:
		select {
		case err := <-errc:
			return err
		default:
			return ErrTerminated
		}
	}
}

// uasState is the server side of the initial INVITE.
type uasState struct {
	invite *siplib.Request // the INVITE as received; read only
	// remoteTag and seq are the INVITE's From tag and CSeq, immutable, for
	// merged-request detection under the layer's lock (Layer.register).
	remoteTag string
	seq       uint32
	tx        siplib.ServerTransaction
	reliable  bool // the caller requires 100rel: no 180
	offer     []byte

	final      bool // our final response is decided (or the caller cancelled)
	finalDone  chan struct{}
	finalOnce  sync.Once
	answerSDP  []byte // the SDP of our 200
	acceptNeg  sdp.Negotiated
	byeOnAck   *sip.Reason // Bye called before the ACK
	finalErr   error       // Err for Rejected (answer timeout)
	cancelQ850 int
}

func (u *uasState) releaseHandler() { u.finalOnce.Do(func() { close(u.finalDone) }) }

// msgs from the server transaction
type (
	callerCancel struct{ q850 int }
	finalSent    struct {
		code int
		err  error
	}
)

// supportedRequire are the option tags a caller may require.
var supportedRequire = []string{"timer", "100rel"}

// newInvite handles an INVITE outside any dialog. It runs on sipgo's
// handler goroutine and returns once our final response is on the wire
// (sipgo terminates a TCP server transaction when its handler returns).
func (l *Layer) newInvite(req *siplib.Request, tx siplib.ServerTransaction) {
	res, info := l.checkInvite(req)
	if res != nil {
		respond(l.log, tx, res)
		return
	}
	hp := l.inbound.Load()
	if hp == nil {
		respond(l.log, tx, siplib.NewResponseFromRequest(req, 480, "Temporarily Unavailable", nil))
		return
	}
	d := l.newInboundDialog(req, tx, info)
	if err := l.register(d); err != nil {
		d.send.close()
		d.events.abandon()
		if errors.Is(err, errMerged) {
			respond(l.log, tx, siplib.NewResponseFromRequest(req, 482, "Loop Detected", nil))
			return
		}
		respond(l.log, tx, siplib.NewResponseFromRequest(req, 480, "Temporarily Unavailable", nil))
		return
	}
	u := d.uas
	// Listen for CANCEL before anything can be sent, then 100 Trying at once
	// (it also stops sipgo's own 100 after 200 ms).
	if !tx.OnCancel(func(c *siplib.Request) { go d.post(callerCancel{q850: q850(c)}) }) {
		// The CANCEL came on the heels of the INVITE and sipgo has answered it (487). There
		// is no call: nothing is routed, no consumer hears of it, and this line is its only trace.
		l.log.Info("inbound INVITE cancelled before it was routed", "sip_call_id", info.CallID, "source", info.Source.String())
		l.unregister(d)
		d.send.close()
		d.events.abandon()
		return
	}
	respond(l.log, tx, siplib.NewResponseFromRequest(req, 100, "Trying", nil))
	d.arm(tAnswerGuard, d.l.cfg.InboundAnswerTimeout) // before run: no race
	go d.run()
	go l.routeInbound(*hp, &InboundDialog{d: d, info: info})
	select {
	case <-u.finalDone:
	case <-tx.Done():
	}
}

// routeInbound runs the inbound handler (the app's router) on its own goroutine. A panic
// there is logged without the request, counted (sip_panics_total{component="inbound"})
// and the caller gets 500, unless the call was already answered or refused; the edge
// serves on (audit DOS-7, ADR 0042).
func (l *Layer) routeInbound(h InboundHandler, in *InboundDialog) {
	defer func() {
		if core.Contained(l.log, core.ComponentInbound, "panic routing an inbound SIP call", recover()) != nil {
			defer func() { _ = recover() }()
			_ = in.Reject(500, sip.Reason{})
		}
	}()
	h(in)
}

// checkInvite validates a new INVITE before anyone sees it. A non-nil
// response refuses it.
func (l *Layer) checkInvite(req *siplib.Request) (*siplib.Response, IncomingCall) {
	var info IncomingCall
	if cs := req.CSeq(); cs.MethodName != siplib.INVITE {
		return newResponse(req, 400, "CSeq Method Mismatch"), info
	}
	if fromTag(req) == "" {
		return newResponse(req, 400, "Missing From Tag"), info
	}
	src, err := netip.ParseAddrPort(req.Source())
	if err != nil {
		return newResponse(req, 400, "Bad Source"), info
	}
	tr, err := sip.ParseTransport(req.Transport())
	if err != nil {
		return newResponse(req, 400, "Bad Transport"), info
	}
	if bad := sip.UnsupportedTags(req, supportedRequire...); len(bad) > 0 {
		res := newResponse(req, 420, "Bad Extension")
		res.AppendHeader(siplib.NewHeader("Unsupported", strings.Join(bad, ", ")))
		return res, info
	}
	se, hasSE, err := sip.SessionExpiresFromMessage(req)
	if err != nil {
		return newResponse(req, 400, "Bad Session-Expires"), info
	}
	if hasSE && se.Delta < l.cfg.MinSE {
		res := newResponse(req, 422, "Session Interval Too Small")
		res.AppendHeader(siplib.NewHeader(sip.HeaderMinSE, strconv.Itoa(l.cfg.MinSE)))
		return res, info
	}
	if len(req.Body()) > 0 && !hasSDP(req) {
		return unsupportedMedia(req), info
	}
	info = IncomingCall{
		Source:            netip.AddrPortFrom(src.Addr().Unmap(), src.Port()),
		Transport:         tr,
		RequestUser:       sip.URIUser(req.Recipient),
		ToUser:            sip.URIUser(req.To().Address),
		CallID:            callIDOf(req),
		Require:           sip.OptionTags(req, sip.HeaderRequire),
		Supported:         sip.OptionTags(req, sip.HeaderSupported),
		SessionExpires:    se,
		HasSessionExpires: hasSE,
		Request:           req.Clone(),
	}
	info.Caller, info.HasCaller = sip.CallerID(req)
	if len(req.Body()) > 0 {
		info.SDP = bytes.Clone(req.Body())
	}
	return nil, info
}

func (l *Layer) newInboundDialog(req *siplib.Request, tx siplib.ServerTransaction, info IncomingCall) *dialog {
	d := &dialog{
		l:          l,
		key:        dialogKey{callID: info.CallID, localTag: core.NewSIPTag()},
		transport:  info.Transport,
		target:     Target{Addrs: []netip.Addr{info.Source.Addr()}, Transport: info.Transport},
		dest:       info.Source,
		requestURI: *req.Recipient.Clone(),
		fromURI:    *req.To().Address.Clone(), // our side
		toURI:      *req.From().Address.Clone(),
		contact:    l.net.contact(info.Transport, l.cfg.ContactUser),
		inbox:      make(chan any, 256),
		done:       make(chan struct{}),
		events:     newEventQueue(),
		localCSeq:  randomCSeq(),
		acks:       make(map[ackKey]*siplib.Request),
	}
	d.send = newSender(d.panicked)
	d.log = l.log.With("call_id", info.CallID, "direction", "inbound")
	d.peerUpdate = allowsUpdate(req)
	d.uas = &uasState{
		invite:    req,
		remoteTag: fromTag(req),
		seq:       cseqOf(req),
		tx:        tx,
		reliable:  hasTag(info.Require, "100rel"),
		offer:     info.SDP,
		finalDone: make(chan struct{}),
	}
	return d
}

func hasTag(tags []string, t string) bool {
	for _, x := range tags {
		if x == t {
			return true
		}
	}
	return false
}

// response builds a response to the INVITE with our To tag.
func (d *dialog) uasResponse(code int, reason string, body []byte) *siplib.Response {
	res := siplib.NewResponseFromRequest(d.uas.invite, code, reason, body)
	if to := res.To(); to != nil {
		to.Params.Add("tag", d.key.localTag)
	}
	return res
}

func (d *dialog) doRinging() error {
	u := d.uas
	if u.final || d.terminal {
		return ErrTerminated
	}
	if u.reliable {
		return nil // PA-15: skip the 180 rather than send it reliably
	}
	res := d.uasResponse(180, "Ringing", nil)
	res.AppendHeader(d.contact.Clone())
	tx := u.tx
	d.send.do(func() { _ = tx.Respond(res) })
	return nil
}

func (d *dialog) doAccept(media *sdp.Session, codecs []sdp.Codec) (sdp.Negotiated, error) {
	u := d.uas
	if u.final || d.terminal {
		return sdp.Negotiated{}, ErrTerminated
	}
	if media == nil {
		return sdp.Negotiated{}, errors.New("dialog: Accept without SDP session")
	}
	var (
		body      []byte
		neg       sdp.Negotiated
		offerless = u.offer == nil
	)
	if offerless {
		body = media.Offer(codecs)
	} else {
		var err error
		body, neg, err = media.Answer(u.offer, codecs)
		if err != nil {
			return sdp.Negotiated{}, err
		}
	}
	u.final = true
	d.disarm(tAnswerGuard)
	d.media = media
	d.codecs = append([]sdp.Codec(nil), codecs...)
	u.answerSDP = body
	u.acceptNeg = neg

	// The dialog exists from our 2xx (RFC 3261 §12.1.1): route set from
	// Record-Route in order, remote target from Contact.
	lg := &leg{tag: fromTag(u.invite), target: *u.invite.From().Address.Clone()}
	if c := u.invite.Contact(); c != nil && c.Address.Host != "" {
		lg.target = *c.Address.Clone()
	}
	lg.routes = routeValues(u.invite, "Record-Route")
	lg.remoteCSeq, lg.remoteCSeqSet = u.invite.CSeq().SeqNo, true
	if d.transport == sip.TCP {
		// Keep using the caller's connection; once it is closed, connect to
		// the caller's IP at its Contact port (sendDest).
		lg.dest = d.dest
		port := 5060
		if c := u.invite.Contact(); c != nil && c.Address.Port > 0 && c.Address.Port <= 65535 {
			port = c.Address.Port
		}
		lg.redial = netip.AddrPortFrom(d.dest.Addr(), uint16(port))
	} else {
		lg.dest = d.destFor(lg)
	}
	d.leg = lg

	res := d.uasResponse(200, "OK", body)
	d.addCommon(res)
	ct := siplib.ContentTypeHeader(contentTypeSDP)
	res.AppendHeader(&ct)
	d.sessionTimerAnswer(res)

	d.pendingIn = &pendingReInvite{seq: u.invite.CSeq().SeqNo, res: res, tx: u.tx, offerless: offerless, interval: d.l.cfg.T1, initial: true}
	d.arm(tAckWait, 64*d.l.cfg.T1)
	if d.transport == sip.UDP {
		d.arm(tRetransmit2xx, d.l.cfg.T1)
	}
	d.respondFinal(res)
	return neg, nil
}

// sessionTimerAnswer puts RFC 4028 headers in our 200 (ADR 0024): the
// caller's interval and refresher (uac when it named none); our own
// interval with refresher=uac when the caller supports timers without
// asking; nothing when it does not support them. Without Supported:
// timer a Session-Expires was inserted by a proxy, so we refresh.
func (d *dialog) sessionTimerAnswer(res *siplib.Response) {
	d.sess.minSE = d.l.cfg.MinSE
	var ours sip.SessionExpires
	if peerSupportsTimer(d.uas.invite) {
		ours = sip.SessionExpires{Delta: d.l.cfg.SessionExpires, Refresher: "uac"}
	}
	d.uasSessionTimer(d.uas.invite, res, ours)
}

func (d *dialog) doReject(code int, reason sip.Reason, extra []siplib.Header, err error) error {
	u := d.uas
	if u.final || d.terminal {
		return ErrTerminated
	}
	u.final = true
	u.finalErr = err
	d.disarm(tAnswerGuard)
	res := d.uasResponse(code, reasonPhrase(code), nil)
	if reason.Protocol != "" {
		res.AppendHeader(reason.Header())
	}
	for _, h := range extra {
		res.AppendHeader(h)
	}
	d.respondFinal(res)
	return nil
}

// respondFinal writes our final response from the sender; finalSent tells
// whether the caller's CANCEL won (sipgo then refuses the response with
// ErrTransactionCanceled).
func (d *dialog) respondFinal(res *siplib.Response) {
	u := d.uas
	tx := u.tx
	code := res.StatusCode
	d.send.do(func() {
		err := tx.Respond(res)
		u.releaseHandler()
		d.post(finalSent{code: code, err: err})
	})
}

func (d *dialog) onFinalSent(m finalSent) {
	u := d.uas
	switch {
	case d.terminal:
	case errors.Is(m.err, siplib.ErrTransactionCanceled):
		// The caller's CANCEL won; its callerCancel (always posted when
		// sipgo refuses our response this way) ends the call.
	case m.err != nil:
		d.end(TransportError{Err: m.err, Answered: m.code < 300})
	case m.code >= 300:
		d.end(Rejected{Code: m.code, Err: u.finalErr})
	}
}

func (d *dialog) onCallerCancel(m callerCancel) {
	u := d.uas
	u.cancelQ850 = m.q850
	u.final = true
	d.disarm(tAnswerGuard)
	u.releaseHandler()
	d.end(Canceled{Code: 487, Q850: m.q850, ByCaller: true})
}

func (d *dialog) onAnswerTimeout() {
	if d.uas == nil || d.uas.final || d.terminal {
		return
	}
	d.log.Info("inbound INVITE not answered in time")
	_ = d.doReject(480, sip.Reason{}, nil, fmt.Errorf("%w: no Accept or Reject", ErrTimeout))
}

// onInitialAck confirms an inbound dialog (the ACK for our 200).
func (d *dialog) onInitialAck(p *pendingReInvite, ack *siplib.Request) {
	u := d.uas
	d.confirmed = true
	neg := u.acceptNeg
	remote := u.offer
	if p.offerless {
		var err error
		if !hasSDP(ack) {
			err = errors.New("ACK without the answer to our offer")
		} else {
			remote = bytes.Clone(ack.Body())
			neg, err = d.media.ApplyAnswer(remote)
		}
		if err != nil {
			d.sendBye(sip.Q850Reason(88, "media_not_acceptable"))
			d.end(AnswerUnusable{Err: fmt.Errorf("%w: %w", ErrAnswerSDP, err)})
			return
		}
	}
	if u.byeOnAck != nil {
		d.sendBye(*u.byeOnAck)
		return
	}
	ev := Answered{SDP: bytes.Clone(remote), Negotiated: neg}
	if d.sess.active {
		ev.SessionTimer = d.sess.interval
		ev.Refresher = d.sess.weRefresh
	}
	ev.Record = d.record()
	// Timers first: whoever reads Answered finds the session timer running (a fake clock
	// advanced right after Answered must see it armed).
	d.restartSessionTimer()
	d.emit(ev)
}

func reasonPhrase(code int) string {
	switch code {
	case 403:
		return "Forbidden"
	case 404:
		return "Not Found"
	case 480:
		return "Temporarily Unavailable"
	case 486:
		return "Busy Here"
	case 487:
		return "Request Terminated"
	case 488:
		return "Not Acceptable Here"
	case 500:
		return "Server Internal Error"
	case 503:
		return "Service Unavailable"
	case 603:
		return "Decline"
	}
	switch {
	case code < 400:
		return "Redirect"
	case code < 500:
		return "Request Failure"
	case code < 600:
		return "Server Failure"
	}
	return "Global Failure"
}
