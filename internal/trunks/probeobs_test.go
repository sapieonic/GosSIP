package trunks

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/sapieonic/gossip/internal/core"
)

type probeSeen struct {
	key  core.TrunkKey
	kind ProbeKind
	out  Outcome
}

type probeLog struct {
	mu   sync.Mutex
	seen []probeSeen
}

func (l *probeLog) add(k core.TrunkKey, kind ProbeKind, out Outcome) {
	l.mu.Lock()
	l.seen = append(l.seen, probeSeen{k, kind, out})
	l.mu.Unlock()
}

func (l *probeLog) all() []probeSeen {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]probeSeen(nil), l.seen...)
}

// Every scheduled and manual probe reaches the ProbeObserver once with its kind and
// outcome; a probe cut short by a re-PUT does not.
func TestProbeObserver(t *testing.T) {
	rig := newProbeRig(t)
	log := &probeLog{}
	rig.r.SetProbeObserver(log.add)
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(true), IntervalS: ptr(30)}
	mustPut(t, rig.r, agency, "main", spec)
	rig.prober.script(Outcome{Result: ResultOK, SIPStatus: 200, RTT: 30 * time.Millisecond}, Outcome{Result: ResultTimeout})
	rig.tick(t, 30*time.Second, 1)
	rig.tick(t, 30*time.Second, 2)
	waitFor(t, "two probes observed", func() bool { return len(log.all()) == 2 })

	reg := validSpec()
	reg.Options = &OptionsSpec{Enabled: ptr(false)}
	reg.Register = &RegisterSpec{Enabled: true}
	mustPut(t, rig.r, agency, "reg", reg)
	rig.prober.script(Outcome{Result: ResultRejected, SIPStatus: 403})
	if _, err := rig.r.Check(context.Background(), agency, "reg"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "manual probe observed", func() bool { return len(log.all()) == 3 })
	got := log.all()
	want := []probeSeen{
		{key, KindOptions, Outcome{Result: ResultOK, SIPStatus: 200, RTT: 30 * time.Millisecond}},
		{key, KindOptions, Outcome{Result: ResultTimeout}},
		{core.TrunkKey{Consumer: agency, ID: "reg"}, KindRegister, Outcome{Result: ResultRejected, SIPStatus: 403}},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("probe %d: %+v, want %+v", i, got[i], want[i])
		}
	}

	// A stale probe (trunk replaced while it ran) is not reported.
	gate := make(chan struct{})
	rig.prober.gate = gate
	stale := validSpec()
	stale.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, rig.r, agency, "stale", stale)
	done := make(chan struct{})
	go func() {
		_, _ = rig.r.Check(context.Background(), agency, "stale")
		close(done)
	}()
	waitFor(t, "stale probe sent", func() bool { return rig.prober.callCount() == 4 })
	stale.MaxChannels++
	mustPut(t, rig.r, agency, "stale", stale)
	<-done
	close(gate)
	rig.r.Close()
	if n := len(log.all()); n != 3 {
		t.Errorf("%d probes observed, want 3 (the stale one is not reported)", n)
	}

	rig.r.SetProbeObserver(nil) // removing is allowed
}

// POST /v1/trunks/{id}/check is traced as trunk.check, a child of the request's span.
func TestCheckSpan(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	clock := newFakeClock()
	prober := &fakeProber{}
	r, _ := newTestRegistry(t, newResolver("sip.carrier.test", []netip.Addr{pubA}), func(c *Config) {
		c.Clock = clock
		c.Prober = prober
		c.TracerProvider = tp
	})
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(false)}
	mustPut(t, r, agency, "main", spec)

	ctx, parent := tp.Tracer("test").Start(context.Background(), "POST /v1/trunks/{id}/check")
	prober.script(Outcome{Result: ResultRejected, SIPStatus: 503})
	if _, err := r.Check(ctx, agency, "main"); err != nil {
		t.Fatal(err)
	}
	parent.End()
	if _, err := r.Check(ctx, agency, "missing"); err == nil {
		t.Fatal("missing trunk checked")
	}
	var span sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == "trunk.check" {
			if span != nil {
				t.Fatal("more than one trunk.check span")
			}
			span = s
		}
	}
	if span == nil {
		t.Fatal("no trunk.check span")
	}
	if span.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Error("trunk.check is not a child of the request span")
	}
	attrs := map[attribute.Key]attribute.Value{}
	for _, kv := range span.Attributes() {
		attrs[kv.Key] = kv.Value
	}
	for k, want := range map[attribute.Key]string{"trunk_id": "main", "kind": "options", "result": "rejected"} {
		if got := attrs[k].AsString(); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := attrs["sip_status"].AsInt64(); got != 503 {
		t.Errorf("sip_status = %d", got)
	}
}
