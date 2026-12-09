package dialog

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// A scripted network: every client transaction the layer starts is handed
// to the test, which answers it (or ends it) by hand. Together with the
// fake clock this drives in-dialog paths deterministically, without
// sockets: challenges to BYE and refreshes, refresh failures and
// timeouts, transport errors, glare.

type fakeClientTx struct {
	req  *siplib.Request
	res  chan *siplib.Response
	done chan struct{}
	once sync.Once

	mu         sync.Mutex
	err        error
	retrans    siplib.FnTxResponse
	terminated atomic.Bool
}

func newFakeClientTx(req *siplib.Request) *fakeClientTx {
	return &fakeClientTx{req: req, res: make(chan *siplib.Response, 16), done: make(chan struct{})}
}

func (tx *fakeClientTx) Terminate() {
	tx.terminated.Store(true)
	tx.end(siplib.ErrTransactionTerminated)
}

func (*fakeClientTx) OnTerminate(siplib.FnTxTerminate) bool { return true }
func (tx *fakeClientTx) Done() <-chan struct{}              { return tx.done }
func (tx *fakeClientTx) Responses() <-chan *siplib.Response { return tx.res }

func (tx *fakeClientTx) Err() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.err
}

func (tx *fakeClientTx) OnRetransmission(f siplib.FnTxResponse) bool {
	tx.mu.Lock()
	tx.retrans = f
	tx.mu.Unlock()
	return true
}

// end terminates the transaction with err (Timer F/B, transport error).
func (tx *fakeClientTx) end(err error) {
	tx.once.Do(func() {
		tx.mu.Lock()
		tx.err = err
		tx.mu.Unlock()
		close(tx.done)
	})
}

// reply sends a response to the request with code and extra headers.
func (tx *fakeClientTx) reply(code int, reason string, hdrs ...siplib.Header) *siplib.Response {
	res := siplib.NewResponseFromRequest(tx.req, code, reason, nil)
	for _, h := range hdrs {
		res.AppendHeader(h)
	}
	tx.res <- res
	return res
}

// retransmit feeds res to the retransmission hook (a 2xx after the
// transaction moved to Accepted).
func (tx *fakeClientTx) retransmit(res *siplib.Response) {
	tx.mu.Lock()
	f := tx.retrans
	tx.mu.Unlock()
	if f != nil {
		f(res)
	}
}

type scriptNet struct {
	reqs     chan *fakeClientTx
	writes   chan *siplib.Request
	failSend atomic.Pointer[error]
	dead     atomic.Bool // connAlive reports false
}

func newScriptNet() *scriptNet {
	return &scriptNet{reqs: make(chan *fakeClientTx, 64), writes: make(chan *siplib.Request, 64)}
}

func (n *scriptNet) request(_ context.Context, _ sip.Transport, req *siplib.Request) (siplib.ClientTransaction, error) {
	if p := n.failSend.Load(); p != nil {
		return nil, *p
	}
	tx := newFakeClientTx(req)
	n.reqs <- tx
	return tx, nil
}

func (n *scriptNet) write(_ sip.Transport, req *siplib.Request) error {
	n.writes <- req
	return nil
}

func (*scriptNet) contact(sip.Transport, string) *siplib.ContactHeader {
	return &siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: "gossip", Host: extIP.String(), Port: 5060}}
}

func (*scriptNet) advertised(sip.Transport) netip.AddrPort { return netip.AddrPortFrom(extIP, 5060) }

func (n *scriptNet) connAlive(sip.Transport, netip.AddrPort) bool { return !n.dead.Load() }

func (*scriptNet) handle(siplib.RequestMethod, sip.Handler) error { return nil }

func (*scriptNet) onUnhandledResponse(func(*siplib.Response)) {}

// harness is one confirmed outbound dialog (Call-ID fuzz-call, tags
// ourtag/t1) over a scriptNet and a fake clock.
type harness struct {
	t      *testing.T
	l      *Layer
	d      *dialog
	od     *OutboundDialog
	net    *scriptNet
	clock  *fakeClock
	counts *counter
}

type harnessOpts struct {
	cfg       func(*Config)
	target    func(*Target)
	transport sip.Transport
}

func newHarness(t *testing.T, o harnessOpts) *harness {
	t.Helper()
	n := newScriptNet()
	clock := newFakeClock()
	c := &counter{m: map[string]int{}}
	cfg := Config{Logger: testLogger(), Clock: clock, Count: c.add, T1: testT1, T2: testT2}
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	l, err := newLayer(n, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	tr := o.transport
	if tr == "" {
		tr = sip.UDP
	}
	tg := Target{Host: "carrier.example", Port: 5070, Addrs: []netip.Addr{loopback}, Transport: tr}
	if o.target != nil {
		o.target(&tg)
	}
	p := params()
	p.CallID = fuzzCallID
	d, err := l.newOutbound(tg, p)
	if err != nil {
		t.Fatal(err)
	}
	d.key.localTag = fuzzLocalTag
	ans, _, err := sdp.Answer(d.payload.offer, peerRTP, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.media.ApplyAnswer(ans); err != nil {
		t.Fatal(err)
	}
	d.leg = &leg{tag: fuzzPeerTag, target: siplib.Uri{Scheme: "sip", User: "trunk", Host: "127.0.0.1", Port: 5070}, dest: netip.MustParseAddrPort("127.0.0.1:5070"),
		remoteCSeq: 4, remoteCSeqSet: true}
	d.confirmed = true
	d.uac.final = true
	d.uac.gotProvisional = true
	d.uac.invite = d.buildInvite(d.uac.seq, d.payload, nil)
	if err := l.register(d); err != nil {
		t.Fatal(err)
	}
	go d.run()
	return &harness{t: t, l: l, d: d, od: &OutboundDialog{d: d}, net: n, clock: clock, counts: c}
}

// on runs f on the dialog goroutine and waits for it.
func (h *harness) on(f func()) {
	h.t.Helper()
	done := make(chan struct{})
	if !h.d.post(callMsg{f: func() { f(); close(done) }}) {
		h.t.Fatal("dialog ended")
	}
	<-done
}

// sync waits until the dialog goroutine has handled everything posted so
// far.
func (h *harness) sync() { h.on(func() {}) }

func (h *harness) advance(d time.Duration) {
	h.clock.Advance(d)
	done := make(chan struct{})
	if h.d.post(callMsg{f: func() { close(done) }}) {
		select {
		case <-done:
		case <-h.d.done:
		}
	}
}

// startTimer makes the dialog a session-timer dialog: interval iv, us the
// refresher when we, UPDATE allowed when update.
func (h *harness) startTimer(iv time.Duration, we, update bool) {
	h.on(func() {
		h.d.sess = sessionTimer{active: true, interval: iv, weRefresh: we, minSE: 90}
		h.d.peerUpdate = update
		h.d.restartSessionTimer()
	})
}

// nextTx returns the next client transaction, which must be for method.
func (h *harness) nextTx(method siplib.RequestMethod) *fakeClientTx {
	h.t.Helper()
	select {
	case tx := <-h.net.reqs:
		if tx.req.Method != method {
			h.t.Fatalf("sent %s, want %s", tx.req.Method, method)
		}
		return tx
	case <-time.After(waitTimeout):
		h.t.Fatalf("no %s sent", method)
	}
	return nil
}

func (h *harness) noTx(d time.Duration) {
	h.t.Helper()
	select {
	case tx := <-h.net.reqs:
		h.t.Fatalf("unexpected %s", tx.req.StartLine())
	case <-time.After(d):
	}
}

func (h *harness) nextWrite(method siplib.RequestMethod) *siplib.Request {
	h.t.Helper()
	select {
	case req := <-h.net.writes:
		if req.Method != method {
			h.t.Fatalf("wrote %s, want %s", req.Method, method)
		}
		return req
	case <-time.After(waitTimeout):
		h.t.Fatalf("no %s written", method)
	}
	return nil
}

// serve hands a raw request from the trunk to the layer and returns the
// responses written.
func (h *harness) serve(raw string) []*siplib.Response {
	h.t.Helper()
	m, err := sip.ParseMessage([]byte(raw))
	if err != nil {
		h.t.Fatalf("parse: %v\n%s", err, raw)
	}
	tx := newFakeServerTx()
	h.l.serve(m.(*siplib.Request), tx)
	return tx.responses()
}

// status serves raw and returns the single status code.
func (h *harness) status(raw string) int {
	h.t.Helper()
	res := h.serve(raw)
	if len(res) != 1 {
		h.t.Fatalf("%d responses", len(res))
	}
	return res[0].StatusCode
}

func (h *harness) ack(seq int, body string) {
	h.t.Helper()
	if res := h.serve(fuzzRequest("ACK", "ACK", seq, "", body)); len(res) != 0 {
		h.t.Fatalf("ACK answered %d", res[0].StatusCode)
	}
	h.sync()
}

const scriptChallenge = `Digest realm="carrier", nonce="n0nce", qop="auth", algorithm=MD5`

func withAuth(tg *Target) {
	tg.Auth = &Digest{Username: "alice", Password: "s3cret", Realm: "carrier"}
}
