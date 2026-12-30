package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/testutil"
	"github.com/sapieonic/gossip/test/fakeconsumer"
)

// The edge-started callback through the whole edge (ADR 0044). The fake consumers verify
// the signature, the schema and the absence of call fields of every one they get.

// bootIDs are the boot ids of the edge-started events fc accepted, in order.
func bootIDs(fc *fakeconsumer.Consumer) []string {
	var out []string
	for _, ev := range fc.EdgeStarts() {
		out = append(out, ev.BootID())
	}
	return out
}

// sameConsumers makes an edge serve the consumer services of e, as a restart does.
func sameConsumers(e *itEdge) func(*config.Config) {
	return func(c *config.Config) { c.Consumers = e.cfg.Consumers }
}

// TestEdgeStartedOncePerConsumerAndStart: every consumer gets one event per process start,
// carrying the boot id GET /v1/health reports, also when the edge starts three times within
// seconds; each start has an event id of its own.
func TestEdgeStartedOncePerConsumerAndStart(t *testing.T) {
	t.Parallel()
	first := newITEdge(t, itConfig{})
	edges := []*itEdge{first}
	var want []string
	for i := range 3 {
		e := edges[i]
		for _, fc := range []*fakeconsumer.Consumer{first.agency, first.voice} {
			if _, err := fc.WaitEdgeStart(itCtx(t, 5*time.Second), e.app.BootID()); err != nil {
				t.Fatalf("start %d, %s: %v", i+1, fc.ID(), err)
			}
			h, err := fc.Control(e.app.ControlURL()).Health(itCtx(t, 5*time.Second))
			if err != nil || h.JSON200 == nil || h.JSON200.BootId != e.app.BootID() {
				t.Fatalf("health: %v %+v", err, h)
			}
		}
		itEventually(t, 5*time.Second, "the delivery counted", func() bool {
			return value(e.scrape(), "sip_callbacks_delivered_total", `consumer="agency"`, `event="edge-started"`) == 1
		})
		want = append(want, e.app.BootID())
		e.stop()
		if i < 2 {
			edges = append(edges, newITEdge(t, itConfig{cfg: sameConsumers(first)}))
		}
	}
	for _, fc := range []*fakeconsumer.Consumer{first.agency, first.voice} {
		if got := bootIDs(fc); !slices.Equal(got, want) {
			t.Errorf("%s: boot ids %v, want %v", fc.ID(), got, want)
		}
		ids := map[string]bool{}
		for _, ev := range fc.EdgeStarts() {
			ids[ev.EventID] = true
		}
		if len(ids) != 3 || len(fc.EdgeStartDeliveries()) != 3 {
			t.Errorf("%s: %d event ids in %d deliveries, want 3 and 3", fc.ID(), len(ids), len(fc.EdgeStartDeliveries()))
		}
	}
}

// TestEdgeStartedControlAPIServes: a consumer that reacts from inside its callback handler
// finds the control API serving, with the announced boot id, and its push is accepted. The
// edge is not draining and crash recovery is over.
func TestEdgeStartedControlAPIServes(t *testing.T) {
	udp, tcp, ctl, ops := freePorts(t)
	cfg := testConfig(t)
	cfg.SIPPortUDP, cfg.SIPPortTCP = udp, tcp
	cfg.ControlAddr, cfg.OpsAddr = netip.AddrPortFrom(lo, uint16(ctl)), netip.AddrPortFrom(lo, uint16(ops))
	result := make(chan error, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		result <- pushFromCallback(fmt.Sprintf("http://127.0.0.1:%d", ctl), b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := cfg.Consumers["agency"]
	c.CallbackURL = srv.URL + "/cb"
	cfg.Consumers["agency"] = c
	a, err := New(cfg, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	// Nothing is sent before Start, however long that takes.
	time.Sleep(50 * time.Millisecond)
	if len(result) != 0 {
		t.Fatal("a callback before Start")
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Stop(context.Background()) }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no edge-started callback")
	}
}

// pushFromCallback does what the consumer guide asks for on an edge-started body: confirm
// the boot id with GET /v1/health, then push a trunk.
func pushFromCallback(control string, body []byte) error {
	var ev callbacks.EdgeStarted
	if err := json.Unmarshal(body, &ev); err != nil {
		return fmt.Errorf("callback %s: %w", body, err)
	}
	if ev.Event != callbacks.EventEdgeStarted {
		return fmt.Errorf("callback %s, want edge-started", body)
	}
	call := func(method, path, body string) (int, []byte, error) {
		req, err := http.NewRequest(method, control+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+agencyTok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		return res.StatusCode, b, err
	}
	code, b, err := call(http.MethodGet, "/v1/health", "")
	if err != nil || code != http.StatusOK || !bytes.Contains(b, []byte(`"boot_id":"`+ev.BootID+`"`)) {
		return fmt.Errorf("health from the callback: %d %s %w", code, b, err)
	}
	code, b, err = call(http.MethodPut, "/v1/trunks/t1", `{"host":"127.0.0.1","transport":"udp","auth":{"mode":"ip"},`+
		`"number_format":"e164_plus","caller_id_header":"from","max_channels":10,"cps":5}`)
	if err != nil || code != http.StatusCreated {
		return fmt.Errorf("PUT trunk from the callback: %d %s %w", code, b, err)
	}
	return nil
}

// TestEdgeStartedConsumerDownThenUp: a consumer that is down when the edge starts gets the
// event once its endpoint is back, retried under the same event id; the other consumer is
// told at once.
func TestEdgeStartedConsumerDownThenUp(t *testing.T) {
	t.Parallel()
	agency, voice := itConsumer(t, itAgency), itConsumer(t, itVoice)
	agency.SetCallbackOutage(0) // connections are cut without an answer
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) {
		c.Consumers[itAgency] = itConsumerConfig(agency, 20)
		c.Consumers[itVoice] = itConsumerConfig(voice, 20)
	}})
	if _, err := voice.WaitEdgeStart(itCtx(t, 5*time.Second), e.app.BootID()); err != nil {
		t.Fatalf("the healthy consumer waits for the other: %v", err)
	}
	tries, err := agency.WaitEdgeStartDeliveries(itCtx(t, 10*time.Second), 3)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(agency.EdgeStarts()); n != 0 {
		t.Fatalf("%d events accepted during the outage", n)
	}
	agency.EndCallbackOutage()
	ev, err := agency.WaitEdgeStart(itCtx(t, 5*time.Second), e.app.BootID())
	if err != nil {
		t.Fatal(err)
	}
	if ev.EventID != tries[0].EventID {
		t.Errorf("event id %s after the outage, %s first", ev.EventID, tries[0].EventID)
	}
	if len(agency.EdgeStarts()) != 1 || len(voice.EdgeStarts()) != 1 {
		t.Errorf("accepted: agency %v, voice-core %v", bootIDs(agency), bootIDs(voice))
	}
}

// TestEdgeStartedRefusedIsDropped: a consumer that predates the event may answer 4xx. That
// is one attempt, counted as dropped and logged, and nothing else of the consumer changes.
func TestEdgeStartedRefusedIsDropped(t *testing.T) {
	t.Parallel()
	agency := itConsumer(t, itAgency)
	agency.FailCallbacks(fakeconsumer.FailurePlan{Event: fakeconsumer.EventEdgeStarted, Count: 100, Status: http.StatusUnprocessableEntity})
	logs := &testutil.Buffer{}
	e := newITEdge(t, itConfig{
		cfg:  func(c *config.Config) { c.Consumers[itAgency] = itConsumerConfig(agency, 20) },
		opts: func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) },
	})
	itEventually(t, 5*time.Second, "the drop counted", func() bool {
		return value(e.scrape(), "sip_callbacks_dropped_total", `consumer="agency"`, `event="edge-started"`, `reason="http_4xx"`) == 1
	})
	time.Sleep(300 * time.Millisecond) // several retry delays of this harness
	if n := len(agency.EdgeStartDeliveries()); n != 1 {
		t.Errorf("%d attempts, want 1", n)
	}
	itEventually(t, 5*time.Second, "the drop logged", func() bool {
		return strings.Contains(logs.String(), `"msg":"callback dropped"`)
	})
	if strings.Contains(logs.String(), `"call_id":""`) {
		t.Errorf("a log line with an empty call_id:\n%s", logs.String())
	}
	// The consumer still pushes and dials as before.
	ctl := agency.Control(e.app.ControlURL())
	e.putTrunk(ctl, "t1", e.trunkSpec())
}

// TestEdgeStartedNotSentByFailedStart: a process that never gets to serve announces nothing,
// whether New or Start fails, or it is stopped before Start.
func TestEdgeStartedNotSentByFailedStart(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	conf := func() config.Config {
		cfg := testConfig(t)
		c := cfg.Consumers["agency"]
		c.CallbackURL = srv.URL + "/cb"
		cfg.Consumers["agency"] = c
		return cfg
	}

	// New fails: the ops port, bound last, is taken.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	cfg := conf()
	cfg.OpsAddr = netip.MustParseAddrPort(l.Addr().String())
	if a, err := New(cfg, testOptions()); err == nil {
		_ = a.Stop(context.Background())
		t.Fatal("New succeeded on a taken port")
	}

	// Start fails: the SIP stack cannot serve.
	a, err := New(conf(), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.stack.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Error("Start succeeded on a closed SIP stack")
	}
	_ = a.Stop(context.Background())

	// Stopped before Start.
	a, err = New(conf(), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Stop(context.Background())

	time.Sleep(200 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Errorf("%d callbacks from processes that never served", n)
	}
}

// TestEdgeStartedAbandonedAtStop: the edge stops while a consumer is still down. The stop is
// clean and does not spend the callback flush budget on the event, no "callbacks lost"
// warning is logged, and nothing is left in the outbox: the next process sends its own boot
// id and never the old one.
func TestEdgeStartedAbandonedAtStop(t *testing.T) {
	t.Parallel()
	agency := itConsumer(t, itAgency)
	agency.SetCallbackOutage(http.StatusServiceUnavailable)
	store := callbacks.NewMemoryStore()
	logs := &testutil.Buffer{}
	conf := itConfig{
		cfg: func(c *config.Config) { c.Consumers[itAgency] = itConsumerConfig(agency, 20) },
		opts: func(o *Options) {
			o.CallbackStore = store
			o.Logger = slog.New(slog.NewJSONHandler(logs, nil))
		},
	}
	e1 := newITEdge(t, conf)
	if _, err := agency.WaitEdgeStartDeliveries(itCtx(t, 5*time.Second), 2); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	e1.stopped.Store(true)
	if err := e1.app.Stop(itCtx(t, 30*time.Second)); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if d := time.Since(begin); d >= e1.cfg.ShutdownCallbackFlush {
		t.Errorf("Stop took %s: the flush budget was spent on the announcement", d)
	}
	if strings.Contains(logs.String(), "callbacks dropped at shutdown") {
		t.Errorf("the abandoned announcement is reported as a lost callback:\n%s", logs.String())
	}
	if n := store.Len(); n != 0 {
		t.Errorf("%d events in the outbox", n)
	}
	agency.EndCallbackOutage()
	e2 := newITEdge(t, conf)
	if _, err := agency.WaitEdgeStart(itCtx(t, 5*time.Second), e2.app.BootID()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := bootIDs(agency); !slices.Equal(got, []string{e2.app.BootID()}) {
		t.Errorf("accepted boot ids %v, want only %s", got, e2.app.BootID())
	}
}
