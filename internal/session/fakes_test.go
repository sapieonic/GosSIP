package session

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/ws"
)

// ---- clock ----

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// hasTimer reports whether a timer is pending exactly d from now.
func (c *fakeClock) hasTimer(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := c.now.Add(d)
	for _, t := range c.timers {
		if !t.stopped && !t.fired && t.at.Equal(at) {
			return true
		}
	}
	return false
}

// Advance moves the clock and runs the timers that became due, in time order.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	keep := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped || t.fired:
		case !t.at.After(c.now):
			t.fired = true
			due = append(due, t)
		default:
			keep = append(keep, t)
		}
	}
	c.timers = keep
	c.mu.Unlock()
	sort.SliceStable(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
	for _, t := range due {
		t.f()
	}
}

// ---- dialog ----

type fakeDialog struct {
	ev     chan dialog.Event
	params dialog.InviteParams
	target dialog.Target

	mu        sync.Mutex
	cancels   []sip.Reason
	byes      []sip.Reason
	abandoned bool
	closed    bool
	byeErr    error
}

func newFakeDialog() *fakeDialog { return &fakeDialog{ev: make(chan dialog.Event, 64)} }

func (d *fakeDialog) Events() <-chan dialog.Event { return d.ev }

func (d *fakeDialog) Cancel(r sip.Reason) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cancels = append(d.cancels, r)
}

func (d *fakeDialog) Abandon() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.abandoned = true
	d.closeLocked()
}

func (d *fakeDialog) Bye(r sip.Reason) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byes = append(d.byes, r)
	return d.byeErr
}

func (d *fakeDialog) closeLocked() {
	if !d.closed {
		d.closed = true
		close(d.ev)
	}
}

// push delivers an event; a terminal event closes the stream after it.
func (d *fakeDialog) push(e dialog.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.ev <- e
	if dialog.IsTerminal(e) {
		d.closeLocked()
	}
}

// closeStream closes the stream without a terminal event (Layer.Close).
func (d *fakeDialog) closeStream() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closeLocked()
}

func (d *fakeDialog) cancelReasons() []sip.Reason {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.cancels)
}

func (d *fakeDialog) byeReasons() []sip.Reason {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.byes)
}

func (d *fakeDialog) wasAbandoned() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.abandoned
}

type fakeUAC struct {
	dlgs chan *fakeDialog
	err  error
}

func (u *fakeUAC) Invite(_ context.Context, t dialog.Target, p dialog.InviteParams) (Dialog, error) {
	if u.err != nil {
		return nil, u.err
	}
	d := newFakeDialog()
	d.params, d.target = p, t
	u.dlgs <- d
	return d, nil
}

// ---- RTP ----

type fakeStream struct {
	alloc   *fakeAlloc
	inbound chan rtp.Frame
	dtmf    chan rtp.DTMFEvent

	mu      sync.Mutex
	remotes []rtp.Remote
	started bool
	closed  bool
	hold    []bool
	src     rtp.FrameSource
}

func (s *fakeStream) source() rtp.FrameSource { s.mu.Lock(); defer s.mu.Unlock(); return s.src }

func (s *fakeStream) Inbound() <-chan rtp.Frame     { return s.inbound }
func (s *fakeStream) DTMF() <-chan rtp.DTMFEvent    { return s.dtmf }
func (s *fakeStream) SetSource(src rtp.FrameSource) { s.mu.Lock(); s.src = src; s.mu.Unlock() }
func (s *fakeStream) Flush()                        {}
func (s *fakeStream) LastRTP() time.Time            { return time.Time{} }
func (s *fakeStream) Stats() rtp.Stats              { return rtp.Stats{} }
func (s *fakeStream) LocalAddr() netip.AddrPort     { return netip.MustParseAddrPort("10.0.0.5:40000") }
func (s *fakeStream) SetHold(h bool)                { s.mu.Lock(); s.hold = append(s.hold, h); s.mu.Unlock() }
func (s *fakeStream) SetRemote(r rtp.Remote) {
	s.mu.Lock()
	s.remotes = append(s.remotes, r)
	s.mu.Unlock()
}
func (s *fakeStream) Start() { s.mu.Lock(); s.started = true; s.mu.Unlock() }
func (s *fakeStream) remoteList() []rtp.Remote {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.remotes)
}
func (s *fakeStream) isStarted() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.started }
func (s *fakeStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.alloc.closed.Add(1)
	}
	return nil
}

type fakeAlloc struct {
	allocated, closed atomic.Int64
	err               error
	mu                sync.Mutex
	streams           []*fakeStream
}

func (a *fakeAlloc) Allocate() (MediaStream, error) {
	if a.err != nil {
		return nil, a.err
	}
	a.allocated.Add(1)
	s := &fakeStream{alloc: a, inbound: make(chan rtp.Frame), dtmf: make(chan rtp.DTMFEvent)}
	a.mu.Lock()
	a.streams = append(a.streams, s)
	a.mu.Unlock()
	return s, nil
}

func (a *fakeAlloc) last() *fakeStream {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streams[len(a.streams)-1]
}

// ---- media socket and bridge ----

type fakeSocket struct {
	recv  chan ws.InFrame
	done  chan struct{}
	alive chan struct{} // closed: the consumer reads the socket

	aliveOnce sync.Once

	mu    sync.Mutex
	stops []ws.StopReason
}

func newFakeSocket() *fakeSocket {
	s := newStalledSocket()
	s.markAlive()
	return s
}

// newStalledSocket is a socket whose consumer accepted the upgrade but does not read it
// (no pong, no frame) until markAlive.
func newStalledSocket() *fakeSocket {
	return &fakeSocket{recv: make(chan ws.InFrame), done: make(chan struct{}), alive: make(chan struct{})}
}

func (s *fakeSocket) markAlive()             { s.aliveOnce.Do(func() { close(s.alive) }) }
func (s *fakeSocket) Alive() <-chan struct{} { return s.alive }

func (s *fakeSocket) Send(ws.OutFrame) error         { return nil }
func (s *fakeSocket) Recv() <-chan ws.InFrame        { return s.recv }
func (s *fakeSocket) Done() <-chan struct{}          { return s.done }
func (s *fakeSocket) Err() error                     { return nil }
func (s *fakeSocket) AdvanceMediaTime(time.Duration) {}
func (s *fakeSocket) Stop(r ws.StopReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.stops) == 0 {
		close(s.done)
	}
	s.stops = append(s.stops, r)
}

func (s *fakeSocket) stopReasons() []ws.StopReason {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.stops)
}

type fakeSockets struct {
	err  error
	gate chan struct{} // when set, Dial waits for it (or ctx)
	errs []error       // when set, the next dials' outcomes in order (nil: success); then err
	// stalled makes the sockets dialled from now on stalled (newStalledSocket).
	stalled bool

	mu      sync.Mutex
	opts    []ws.Options
	urls    []string
	ctxs    []context.Context
	sockets []*fakeSocket
}

func (f *fakeSockets) Dial(ctx context.Context, url string, opts ws.Options) (MediaSocket, error) {
	f.mu.Lock()
	f.opts = append(f.opts, opts)
	f.urls = append(f.urls, url)
	f.ctxs = append(f.ctxs, ctx)
	gate, err := f.gate, f.err
	if len(f.errs) > 0 {
		err, f.errs = f.errs[0], f.errs[1:]
	}
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	s := newFakeSocket()
	if f.stalled {
		s = newStalledSocket()
	}
	f.sockets = append(f.sockets, s)
	f.mu.Unlock()
	return s, nil
}

func (f *fakeSockets) dials() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.urls)
}

func (f *fakeSockets) dialLog() ([]string, []ws.Options) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.urls), slices.Clone(f.opts)
}

func (f *fakeSockets) script(gate chan struct{}, errs ...error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate, f.errs = gate, errs
}

func (f *fakeSockets) all() []*fakeSocket {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sockets)
}

type fakeBridge struct {
	cfg     media.BridgeConfig
	result  chan error
	lost    chan error      // the test reports a lost socket here
	resumed chan fakeResume // what Resume was handed
	resumeE error           // Resume's error

	mu    sync.Mutex
	holds []bool
	taps  []media.RecorderTap
	tap   media.RecorderTap
}

func (b *fakeBridge) Run(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-b.result:
		return err
	}
}

type fakeResume struct {
	sock  media.ConsumerMedia
	start ws.Start
}

func (b *fakeBridge) Lost() <-chan error { return b.lost }

func (b *fakeBridge) Resume(c media.ConsumerMedia, st *ws.Start) error {
	if b.resumeE != nil {
		return b.resumeE
	}
	b.resumed <- fakeResume{sock: c, start: *st}
	return nil
}

func (b *fakeBridge) SetHold(h bool) { b.mu.Lock(); b.holds = append(b.holds, h); b.mu.Unlock() }

func (b *fakeBridge) SetRecorder(t media.RecorderTap) {
	b.mu.Lock()
	b.taps = append(b.taps, t)
	b.mu.Unlock()
}

func (b *fakeBridge) holdList() []bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.holds)
}

func (b *fakeBridge) tapList() []media.RecorderTap {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.taps)
}

type fakeBridges struct{ made chan *fakeBridge }

func (f *fakeBridges) NewBridge(_ media.TrunkMedia, _ media.ConsumerMedia, tap media.RecorderTap, cfg media.BridgeConfig) Bridge {
	b := &fakeBridge{cfg: cfg, result: make(chan error, 1), tap: tap, lost: make(chan error, 1),
		resumed: make(chan fakeResume, 16)}
	f.made <- b
	return b
}

// ---- callbacks ----

type fakeCallbacks struct {
	mu     sync.Mutex
	begun  map[string]callbacks.CallConfig
	events []callbacks.Event
	ended  map[string]int
}

func newFakeCallbacks() *fakeCallbacks {
	return &fakeCallbacks{begun: map[string]callbacks.CallConfig{}, ended: map[string]int{}}
}

func (f *fakeCallbacks) BeginCall(id string, cfg callbacks.CallConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begun[id] = cfg
}

func (f *fakeCallbacks) Emit(ev callbacks.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *fakeCallbacks) EndCall(id string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended[id]++
	n := int64(1)
	for _, e := range f.events {
		if e.Header().CallID == id {
			n++
		}
	}
	return n
}

func (f *fakeCallbacks) forCall(id string) []callbacks.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []callbacks.Event
	for _, e := range f.events {
		if e.Header().CallID == id {
			out = append(out, e)
		}
	}
	return out
}

func (f *fakeCallbacks) names(id string) []callbacks.EventName {
	var out []callbacks.EventName
	for _, e := range f.forCall(id) {
		out = append(out, e.Name())
	}
	return out
}

func (f *fakeCallbacks) hangups(id string) []*callbacks.Hangup {
	var out []*callbacks.Hangup
	for _, e := range f.forCall(id) {
		if h, ok := e.(*callbacks.Hangup); ok {
			out = append(out, h)
		}
	}
	return out
}

func (f *fakeCallbacks) began(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.begun[id]
	return ok
}

// ---- limits and trunks ----

type fakeLimits struct {
	err       error
	active    atomic.Int64
	taken     atomic.Int64
	confirmed atomic.Int64
}

type fakeLease struct {
	l    *fakeLimits
	once sync.Once
}

func (l *fakeLease) Release() { l.once.Do(func() { l.l.active.Add(-1) }) }

// Confirm counts the inbound calls confirmed by the caller's ACK.
func (l *fakeLease) Confirm() { l.l.confirmed.Add(1) }

func (f *fakeLimits) AcquireOutbound(context.Context, core.ConsumerID, limits.Trunk) (limits.Lease, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.active.Add(1)
	f.taken.Add(1)
	return &fakeLease{l: f}, nil
}

func (f *fakeLimits) AcquireInbound(core.ConsumerID, limits.Trunk) (limits.InboundLease, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.active.Add(1)
	f.taken.Add(1)
	return &fakeLease{l: f}, nil
}

type fakeTrunks struct {
	targets  map[core.TrunkKey]trunks.Target
	down     bool
	interval int
}

func (f *fakeTrunks) Target(k core.TrunkKey) (trunks.Target, bool) {
	t, ok := f.targets[k]
	return t, ok
}

func (f *fakeTrunks) Dialable(k core.TrunkKey) error {
	if _, ok := f.targets[k]; !ok {
		return trunks.ErrNotFound
	}
	if f.down {
		return trunks.ErrTrunkDown
	}
	return nil
}

func (f *fakeTrunks) Get(c core.ConsumerID, id string) (trunks.Trunk, bool) {
	if _, ok := f.targets[core.TrunkKey{Consumer: c, ID: id}]; !ok {
		return trunks.Trunk{}, false
	}
	return trunks.Trunk{ID: id, Consumer: c, Options: trunks.OptionsView{Enabled: true, IntervalS: f.interval}}, true
}

// ---- recording ----

type fakeRecorder struct {
	meta   recording.Meta
	closed atomic.Int32
	err    error
	clock  *fakeClock
	start  time.Time
}

func (r *fakeRecorder) Trunk(rtp.Frame)    {}
func (r *fakeRecorder) Consumer(rtp.Frame) {}
func (r *fakeRecorder) Close() (recording.SpoolItem, error) {
	r.closed.Add(1)
	now := r.clock.Now()
	it := recording.SpoolItem{
		State: recording.StateClosed, CallID: r.meta.CallID, Consumer: r.meta.Consumer,
		Bucket: r.meta.Bucket, Region: r.meta.Region, Prefix: r.meta.Prefix,
		Key: r.meta.Prefix + "k/" + r.meta.CallID + ".wav", NextSequence: r.meta.NextSequence,
		StartedAt: r.start, EndedAt: now, DurationMS: now.Sub(r.start).Milliseconds(),
		TraceParent: r.meta.TraceParent,
	}
	return it, r.err
}

type fakeRecorders struct {
	clock    *fakeClock
	err      error
	closeErr error
	mu       sync.Mutex
	recs     []*fakeRecorder
}

func (f *fakeRecorders) Start(m recording.Meta) (Recorder, error) {
	if f.err != nil {
		return nil, f.err
	}
	r := &fakeRecorder{meta: m, clock: f.clock, start: f.clock.Now(), err: f.closeErr}
	f.mu.Lock()
	f.recs = append(f.recs, r)
	f.mu.Unlock()
	return r, nil
}

func (f *fakeRecorders) all() []*fakeRecorder {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.recs)
}

type fakeUploads struct {
	mu    sync.Mutex
	items []recording.SpoolItem
	err   error
}

func (f *fakeUploads) Enqueue(it recording.SpoolItem) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(f.items, it)
	return f.err
}

func (f *fakeUploads) all() []recording.SpoolItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.items)
}

type fakePresigner struct{}

func (fakePresigner) Presign(_ context.Context, loc recording.Location) (string, error) {
	if loc.Key == "" {
		return "", errors.New("no key")
	}
	return "https://s3.example/" + loc.Bucket + "/" + loc.Key + "?sig=x", nil
}

// ---- rig ----

const (
	agency    core.ConsumerID = "agency"
	voiceCore core.ConsumerID = "voice-core"
	trunkID                   = "main"
)

type rig struct {
	t       *testing.T
	clock   *fakeClock
	uac     *fakeUAC
	alloc   *fakeAlloc
	socks   *fakeSockets
	bridges *fakeBridges
	cbs     *fakeCallbacks
	lim     *fakeLimits
	trunks  *fakeTrunks
	recs    *fakeRecorders
	ups     *fakeUploads
	m       *Manager
}

func newRig(t *testing.T, mods ...func(*Config, *Deps)) *rig {
	t.Helper()
	clock := newFakeClock()
	r := &rig{
		t: t, clock: clock,
		uac:     &fakeUAC{dlgs: make(chan *fakeDialog, 16)},
		alloc:   &fakeAlloc{},
		socks:   &fakeSockets{},
		bridges: &fakeBridges{made: make(chan *fakeBridge, 16)},
		cbs:     newFakeCallbacks(),
		lim:     &fakeLimits{},
		trunks: &fakeTrunks{targets: map[core.TrunkKey]trunks.Target{
			{Consumer: agency, ID: trunkID}: {
				Key: core.TrunkKey{Consumer: agency, ID: trunkID}, Host: "sip.carrier.test", Port: 5060,
				Addresses: []netip.Addr{netip.MustParseAddr("203.0.113.9")}, Transport: sip.UDP,
				AllowedPrefixes: []string{"+91"}, Codecs: []trunks.Codec{trunks.CodecPCMA, trunks.CodecPCMU},
				Auth: trunks.Auth{Mode: trunks.AuthDigest, Username: "u", Password: "p", Realm: "r"},
			},
		}},
		recs: &fakeRecorders{clock: clock},
		ups:  &fakeUploads{},
	}
	cfg := Config{
		ExternalIP: netip.MustParseAddr("198.51.100.7"),
		Consumers: map[core.ConsumerID]Consumer{
			agency: {ID: agency, Secrets: []core.Secret{"s1"}, RecordingBucket: "agency-rec",
				RecordingPrefix: "gossip/", RecordingRegion: "ap-south-1", RecordingBucketOwner: "111122223333"},
			voiceCore: {ID: voiceCore, Secrets: []core.Secret{"s2"}},
		},
	}
	d := Deps{
		Trunks: r.trunks, Limits: r.lim, UAC: r.uac, Streams: r.alloc, Sockets: r.socks,
		Bridges: r.bridges, Callbacks: r.cbs, Recorders: r.recs, Uploads: r.ups, Presigner: fakePresigner{},
		Clock: clock,
	}
	for _, mod := range mods {
		mod(&cfg, &d)
	}
	m, err := New(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	r.m = m
	t.Cleanup(func() {
		m.Close()
	})
	return r
}

func baseReq() DialRequest {
	return DialRequest{
		To: "+919812345678", From: "+918045671234", TrunkID: trunkID,
		StreamURL: "wss://agency.internal/stream", StreamParams: map[string]string{"agent": "a1"},
		ClientRef: new("lead-1"),
	}
}

type dialOutcome struct {
	view CallView
	err  error
}

// startDial dials in the background and returns the dialog the UAC got and the outcome
// channel.
func (r *rig) startDial(req DialRequest) (*fakeDialog, <-chan dialOutcome) {
	r.t.Helper()
	out := make(chan dialOutcome, 1)
	go func() {
		v, err := r.m.Dial(context.Background(), agency, req)
		out <- dialOutcome{v, err}
	}()
	select {
	case d := <-r.uac.dlgs:
		return d, out
	case o := <-out:
		r.t.Fatalf("dial returned before INVITE: %+v", o)
	case <-time.After(5 * time.Second):
		r.t.Fatal("no INVITE")
	}
	return nil, nil
}

func waitOutcome(t *testing.T, ch <-chan dialOutcome) dialOutcome {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not return")
	}
	return dialOutcome{}
}

// connect dials and delivers a 180: the call is created and ringing.
func (r *rig) connect(req DialRequest) (string, *fakeDialog) {
	r.t.Helper()
	d, out := r.startDial(req)
	d.push(dialog.Provisional{Code: 180})
	o := waitOutcome(r.t, out)
	if o.err != nil {
		r.t.Fatalf("dial: %v", o.err)
	}
	if o.view.State != core.StateRinging {
		r.t.Fatalf("201 state %s, want ringing", o.view.State)
	}
	return o.view.ID, d
}

func answered(codec sdp.Codec, hold bool) dialog.Answered {
	pt := uint8(8)
	if codec == sdp.PCMU {
		pt = 0
	}
	return dialog.Answered{Negotiated: sdp.Negotiated{
		Codec: codec, PT: pt, DTMFPT: 101, Remote: netip.MustParseAddrPort("203.0.113.9:30000"), Hold: hold,
	}, Record: testRecord()}
}

// testRecord is a valid dialog record (journaled only when Deps.Journal is set).
func testRecord() dialog.Record {
	return dialog.Record{
		CallID: "sip-call-1@198.51.100.7", LocalTag: "ours", RemoteTag: "theirs",
		LocalURI: "sip:+918045671234@198.51.100.7", RemoteURI: "sip:+919812345678@sip.carrier.test",
		RemoteTarget: "sip:trunk@203.0.113.9:5060", CSeq: dialog.CSeqReserve + 7, Transport: sip.UDP,
		Dest: netip.MustParseAddrPort("203.0.113.9:5060"),
	}
}

// answer delivers the 200 and waits for the bridge to run.
func (r *rig) answer(d *fakeDialog) *fakeBridge {
	r.t.Helper()
	d.push(answered(sdp.PCMA, false))
	return r.waitBridge()
}

func (r *rig) waitBridge() *fakeBridge {
	r.t.Helper()
	select {
	case b := <-r.bridges.made:
		return b
	case <-time.After(5 * time.Second):
		r.t.Fatal("no bridge")
	}
	return nil
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *rig) waitEnded(id string) CallView {
	r.t.Helper()
	var v CallView
	eventually(r.t, "call "+id+" ended", func() bool {
		var ok bool
		v, ok = r.m.Get(agency, id)
		return ok && v.Ended() && r.m.Active() == 0
	})
	return v
}

func (r *rig) waitState(id string, st core.CallState) {
	r.t.Helper()
	eventually(r.t, "state "+string(st), func() bool {
		v, ok := r.m.Get(agency, id)
		return ok && v.State == st
	})
}

// checkReleased verifies nothing leaked: lease, ports, live calls.
func (r *rig) checkReleased() {
	r.t.Helper()
	eventually(r.t, "resources released", func() bool {
		return r.lim.active.Load() == 0 && r.alloc.closed.Load() == r.alloc.allocated.Load() && r.m.Active() == 0
	})
}

func (r *rig) oneHangup(id string) *callbacks.Hangup {
	r.t.Helper()
	// The call's state reads ended just before its hangup is queued.
	eventually(r.t, "a hangup callback", func() bool { return len(r.cbs.hangups(id)) > 0 })
	time.Sleep(10 * time.Millisecond) // room for a duplicate to show
	hs := r.cbs.hangups(id)
	if len(hs) != 1 {
		r.t.Fatalf("hangup callbacks: %d, want exactly 1 (events %v)", len(hs), r.cbs.names(id))
	}
	return hs[0]
}

func (f *fakeSockets) setStalled(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stalled = v
}
