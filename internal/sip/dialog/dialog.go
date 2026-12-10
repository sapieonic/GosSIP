package dialog

import (
	"context"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// dialogKey identifies a dialog in the routing table: Call-ID and our tag
// (From tag when we created the dialog, To tag when we answered it). The
// remote tag is checked by the dialog itself, which knows its early legs.
type dialogKey struct {
	callID   string
	localTag string
}

// dialog is one call leg. All its state is owned by one goroutine (run);
// everything else (sipgo transaction readers, server handlers, timers, API
// calls) talks to it through inbox. Network I/O never happens on that
// goroutine: requests go through the sender, responses to the trunk's
// requests are written by the handler goroutine that received them.
type dialog struct {
	l         *Layer
	log       *slog.Logger
	key       dialogKey
	transport sip.Transport
	target    Target
	dest      netip.AddrPort // where the INVITE went: Addrs[0]:Port

	requestURI siplib.Uri
	fromURI    siplib.Uri
	toURI      siplib.Uri
	contact    *siplib.ContactHeader

	inbox  chan any
	done   chan struct{} // closed when run returns
	events *eventQueue
	send   *sender

	// --- owned by run ---
	localCSeq uint32
	media     *sdp.Session
	codecs    []sdp.Codec
	payload   invitePayload
	leg       *leg // the confirmed dialog; nil before the 2xx
	confirmed bool

	uac *uacState
	uas *uasState

	pendingIn  *pendingReInvite // a re-INVITE from the trunk awaiting our ACK
	pendingOut *pendingRefresh  // our refresh request in progress
	sess       sessionTimer
	peerUpdate bool // the trunk's Allow lists UPDATE

	acks map[ackKey]*siplib.Request // ACKs we sent for 2xx responses
	auth *authState                 // the digest challenge we answered last

	byeSent   bool // a BYE left on the confirmed leg
	userBye   bool // Bye was called: ByeCompleted ends the stream
	terminal  bool // the terminal event was decided (or Abandon)
	abandoned bool // Abandon: no more events
	exit      bool
	panics    int // panics recovered on this dialog's goroutines (panics.go)

	timers   [numTimers]Timer
	timerGen [numTimers]uint64
}

type ackKey struct {
	seq uint32
	tag string
}

func (d *dialog) count(name string) { d.l.cfg.Count(name) }

// --- actor ---

// post hands m to the dialog goroutine. It returns false when the dialog
// has ended.
func (d *dialog) post(m any) bool {
	select {
	case d.inbox <- m:
		return true
	case <-d.done:
		return false
	}
}

// closeMsg ends the dialog at once (Layer.Close).
type closeMsg struct{}

// callMsg runs f on the dialog goroutine (API calls).
type callMsg struct{ f func() }

func (d *dialog) run() {
	defer d.finish()
	for !d.exit {
		m := <-d.inbox
		d.step(m)
	}
}

func (d *dialog) handle(m any) {
	switch m := m.(type) {
	case callMsg:
		m.f()
	case closeMsg:
		d.abandoned = true
		d.events.abandon()
		d.exit = true
	case timerFired:
		if m.gen == d.timerGen[m.kind] {
			d.timers[m.kind] = nil
			d.onTimer(m.kind)
		}
	case txStarted:
		d.onTxStarted(m)
	case txResponse:
		d.onTxResponse(m)
	case txEnded:
		d.onTxEnded(m)
	case inRequest:
		res := d.onRequest(m.req, m.tx)
		m.reply <- res
	case inAck:
		d.onAck(m.req)
	case callerCancel:
		d.onCallerCancel(m)
	case finalSent:
		d.onFinalSent(m)
	case panicMsg:
		d.onPanic(m.pe)
	}
}

func (d *dialog) finish() {
	for k := range d.timers {
		d.disarm(timerKind(k))
	}
	d.l.unregister(d)
	if !d.events.terminated() {
		d.events.abandon()
	}
	close(d.done)
	d.send.close()
	if d.uac != nil && d.uac.tx != nil && !d.uac.final {
		go d.uac.tx.Terminate()
	}
	if d.uas != nil {
		d.uas.releaseHandler()
	}
}

// end decides the dialog's outcome: ev is queued as the terminal event (not
// when abandoned), dialog timers stop and the linger timer starts. Calling
// it again does nothing.
func (d *dialog) end(ev Event) {
	if d.terminal {
		return
	}
	d.terminal = true
	if ev != nil && !d.abandoned {
		d.events.push(ev)
	}
	d.stopCallTimers()
	d.arm(tLinger, d.l.cfg.Linger)
}

// emit queues a non-terminal event.
func (d *dialog) emit(ev Event) {
	if d.terminal || d.abandoned || d.userBye {
		return
	}
	d.events.push(ev)
}

// --- timers ---

type timerKind int

const (
	tLinger        timerKind = iota // ended: leave the routing table
	tCancelGuard                    // no final response after CANCEL
	tTCPCheck                       // poll the TCP connection
	tSessionExpiry                  // RFC 4028 expiry (BYE)
	tRefresh                        // RFC 4028: we refresh now
	tRefreshRetry                   // 491 back-off for our refresh
	tRefreshGuard                   // our refresh got no final response
	tRetransmit2xx                  // resend our 2xx to a re-INVITE (UDP)
	tAckWait                        // no ACK for our 2xx to a re-INVITE
	tAnswerGuard                    // an inbound INVITE was never answered
	numTimers
)

type timerFired struct {
	kind timerKind
	gen  uint64
}

func (d *dialog) arm(k timerKind, after time.Duration) {
	d.disarm(k)
	gen := d.timerGen[k]
	d.timers[k] = d.l.cfg.Clock.AfterFunc(after, func() { d.post(timerFired{kind: k, gen: gen}) })
}

func (d *dialog) disarm(k timerKind) {
	d.timerGen[k]++
	if t := d.timers[k]; t != nil {
		t.Stop()
		d.timers[k] = nil
	}
}

// stopCallTimers stops everything except linger and the CANCEL guard.
func (d *dialog) stopCallTimers() {
	for _, k := range []timerKind{tTCPCheck, tSessionExpiry, tRefresh, tRefreshRetry, tRefreshGuard, tRetransmit2xx, tAckWait} {
		d.disarm(k)
	}
}

func (d *dialog) onTimer(k timerKind) {
	switch k {
	case tLinger:
		d.exit = true
	case tCancelGuard:
		d.onCancelTimeout()
	case tTCPCheck:
		d.onTCPCheck()
	case tSessionExpiry:
		d.onSessionExpiry()
	case tRefresh, tRefreshRetry:
		d.sendRefresh()
	case tRefreshGuard:
		d.onRefreshTimeout()
	case tRetransmit2xx:
		d.onRetransmit2xx()
	case tAckWait:
		d.onAckTimeout()
	case tAnswerGuard:
		d.onAnswerTimeout()
	}
}

// --- client transactions ---

// txKind says what a client transaction of ours was for.
type txKind int

const (
	kindInvite txKind = iota
	kindCancel
	kindPrack
	kindBye
	kindForkBye
	kindRefresh
)

type txStarted struct {
	kind txKind
	req  *siplib.Request // snapshot of what was sent
	tx   siplib.ClientTransaction
}

type txResponse struct {
	kind txKind
	req  *siplib.Request // nil for a response matching no transaction
	tx   siplib.ClientTransaction
	res  *siplib.Response
}

type txEnded struct {
	kind txKind
	req  *siplib.Request
	tx   siplib.ClientTransaction // nil when the request could not be sent
	err  error
}

// startTx sends req in a client transaction from the sender goroutine and
// feeds its responses back. The dialog goroutine keeps a snapshot; req
// itself belongs to sipgo from now on.
func (d *dialog) startTx(kind txKind, req *siplib.Request) {
	snap := req.Clone()
	timeout := d.l.cfg.RequestTimeout
	d.send.do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		tx, err := d.l.net.request(ctx, d.transport, req)
		cancel()
		if err != nil {
			d.post(txEnded{kind: kind, req: snap, err: err})
			return
		}
		d.adoptTx(kind, snap, tx)
	})
}

// adoptTx starts reading tx. For INVITE transactions, 2xx retransmissions
// and 2xx from other forks (sipgo passes both through OnRetransmission once
// the transaction is Accepted) are fed back too.
func (d *dialog) adoptTx(kind txKind, snap *siplib.Request, tx siplib.ClientTransaction) {
	if !d.post(txStarted{kind: kind, req: snap, tx: tx}) {
		tx.Terminate()
		return
	}
	if snap.IsInvite() {
		tx.OnRetransmission(func(r *siplib.Response) {
			d.post(txResponse{kind: kind, req: snap, tx: tx, res: r})
		})
	}
	go d.readTx(kind, snap, tx)
}

// readTx forwards responses until the final one, or the transaction's end
// when no final response came.
func (d *dialog) readTx(kind txKind, snap *siplib.Request, tx siplib.ClientTransaction) {
	defer d.recoverInto()
	for {
		select {
		case r := <-tx.Responses():
			if !d.post(txResponse{kind: kind, req: snap, tx: tx, res: r}) {
				return
			}
			if r.StatusCode >= 200 {
				return
			}
		case <-tx.Done():
			d.post(txEnded{kind: kind, req: snap, tx: tx, err: tx.Err()})
			return
		case <-d.done:
			return
		}
	}
}

// writeReq sends a request outside any transaction (ACK), in order with the
// other requests of this dialog.
func (d *dialog) writeReq(req *siplib.Request) {
	d.send.do(func() {
		if err := d.l.net.write(d.transport, req); err != nil {
			d.log.Debug("SIP write failed", "method", req.Method, "error", err)
		}
	})
}

func (d *dialog) onTxStarted(m txStarted) {
	switch m.kind {
	case kindInvite:
		d.onInviteTxStarted(m)
	case kindRefresh:
		if d.pendingOut != nil && d.pendingOut.seq == cseqOf(m.req) {
			d.pendingOut.tx = m.tx
		} else {
			// The refresh already ended (its guard fired, or the call
			// ended) before its transaction was handed to us.
			go m.tx.Terminate()
		}
	}
}

func (d *dialog) onTxResponse(m txResponse) {
	cs := m.res.CSeq()
	if cs == nil {
		return
	}
	if cs.MethodName == siplib.INVITE && m.res.IsSuccess() {
		// 2xx to an INVITE: ACK retransmissions first, whatever sent them.
		if ack, ok := d.acks[ackKey{cs.SeqNo, toTag(m.res)}]; ok {
			d.writeReq(ack)
			return
		}
	}
	switch {
	case d.uac != nil && cs.MethodName == siplib.INVITE && cs.SeqNo == d.uac.seq:
		d.onInviteResponse(m)
	case cs.MethodName == siplib.CANCEL:
		// 200 or 481 to our CANCEL: the INVITE's final response decides.
	case m.kind == kindPrack || cs.MethodName == siplib.PRACK:
		d.onAuthChallenge(m) // a PRACK may be challenged; nothing else to do
	case cs.MethodName == siplib.BYE:
		d.onByeResponse(m)
	case d.pendingOut != nil && cs.SeqNo == d.pendingOut.seq:
		d.onRefreshResponse(m)
	}
}

func (d *dialog) onTxEnded(m txEnded) {
	switch m.kind {
	case kindInvite:
		d.onInviteTxEnded(m)
	case kindBye:
		if d.userBye && !d.terminal && m.err != nil {
			d.end(ByeCompleted{Err: m.err})
		}
	case kindRefresh:
		if d.pendingOut != nil && d.pendingOut.seq == cseqOf(m.req) {
			d.refreshFailed(0, m.err)
		}
	}
}

func cseqOf(m siplib.Message) uint32 {
	if m == nil {
		return 0
	}
	if c := m.CSeq(); c != nil {
		return c.SeqNo
	}
	return 0
}

// onAuthChallenge answers a 401/407 to one of our in-dialog requests once.
// It reports whether a new request was sent.
func (d *dialog) onAuthChallenge(m txResponse) bool {
	if m.req == nil || (m.res.StatusCode != 401 && m.res.StatusCode != 407) {
		return false
	}
	if m.req.GetHeader("Authorization") != nil || m.req.GetHeader("Proxy-Authorization") != nil {
		return false // already answered once
	}
	h, err := d.authorize(m.res, m.req)
	if err != nil {
		d.log.Info("in-dialog challenge not answered", "method", m.req.Method, "error", err)
		return false
	}
	d.count(CountAuthChallenge)
	req := d.rebuildWithAuth(m.req, h)
	if m.kind == kindRefresh && d.pendingOut != nil {
		d.pendingOut.seq = d.localCSeq
		d.pendingOut.req = req
	}
	d.startTx(m.kind, req)
	return true
}

// --- the BYE ---

// sendBye sends BYE with reason on the confirmed leg, once.
func (d *dialog) sendBye(reason sip.Reason) {
	if d.byeSent || d.leg == nil {
		return
	}
	d.byeSent = true
	req := d.newRequestOn(d.leg, siplib.BYE)
	if reason.Protocol != "" {
		req.AppendHeader(reason.Header())
	}
	d.startTx(kindBye, req)
}

func (d *dialog) onByeResponse(m txResponse) {
	if m.res.StatusCode < 200 {
		return
	}
	if d.onAuthChallenge(m) {
		return
	}
	if m.kind == kindBye && d.userBye {
		d.end(ByeCompleted{Code: m.res.StatusCode})
	}
}

// --- TCP connection check ---

func (d *dialog) startTCPCheck() {
	if d.transport == sip.TCP && !d.terminal && d.l.cfg.TCPCheckInterval > 0 {
		d.arm(tTCPCheck, d.l.cfg.TCPCheckInterval)
	}
}

func (d *dialog) onTCPCheck() {
	if d.terminal {
		return
	}
	if d.l.net.connAlive(d.transport, d.dest) {
		d.arm(tTCPCheck, d.l.cfg.TCPCheckInterval)
		return
	}
	d.log.Info("TCP connection to trunk lost", "dest", d.dest)
	d.onTransportLost(ErrConnectionLost)
}

// onTransportLost ends the call on a transport failure detected by the
// layer (failure-mapping rule 1, transport_error).
func (d *dialog) onTransportLost(err error) {
	if d.terminal {
		return
	}
	switch {
	case d.leg != nil:
		d.sendBye(sip.Q850Reason(41, "transport_error"))
		d.end(TransportError{Err: err, Answered: true})
	case d.uac != nil:
		d.inviteLost(err)
	default:
		d.end(TransportError{Err: err})
	}
}

// --- sender ---

// sender runs network sends for one dialog in order, off the dialog
// goroutine. Its queue is unbounded so do never blocks.
type sender struct {
	mu      sync.Mutex
	jobs    []func()
	closed  bool
	wake    chan struct{}
	onPanic func(*core.PanicError) // a job panicked (dialog.panicked)
}

func newSender(onPanic func(*core.PanicError)) *sender {
	s := &sender{wake: make(chan struct{}, 1), onPanic: onPanic}
	go s.run()
	return s
}

func (s *sender) do(f func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.jobs = append(s.jobs, f)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// close lets the queued jobs finish, then stops.
func (s *sender) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sender) run() {
	for {
		s.mu.Lock()
		if len(s.jobs) == 0 {
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			<-s.wake
			continue
		}
		f := s.jobs[0]
		s.jobs[0] = nil
		s.jobs = s.jobs[1:]
		s.mu.Unlock()
		s.runJob(f)
	}
}

// runJob runs one job, recovering a panic in it: the dialog ends with
// internal_error and the jobs queued behind it (its BYE among them) still run.
func (s *sender) runJob(f func()) {
	defer func() {
		if v := recover(); v != nil && s.onPanic != nil {
			s.onPanic(core.NewPanicError(core.ComponentDialog, v))
		}
	}()
	f()
}
