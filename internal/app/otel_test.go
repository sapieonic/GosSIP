package app

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
)

const otelAuth = "Basic b3RlbC1hcHAtdGVzdDpzZWNyZXQtdG9rZW4tdmFsdWU="

// otelConfig is testConfig with every OTEL_* value set as Load would set it, pointing at
// r; enabled says whether OTEL_ENABLED is true.
func otelConfig(t *testing.T, r *otlptest.Receiver, enabled bool) config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.OTel = config.OTel{
		Enabled:            enabled,
		Endpoint:           r.URL() + "/otlp",
		Headers:            []config.OTelHeader{{Name: "Authorization", Value: core.Secret(otelAuth)}},
		ServiceName:        "gossip-Staging",
		ResourceAttributes: map[string]string{"team": "voice"},
		MetricInterval:     time.Minute,
		Sampler:            "parentbased_traceidratio",
		SamplerArg:         1,
		Traces:             true, Metrics: true, Logs: true,
	}
	return cfg
}

func TestOTelOptions(t *testing.T) {
	r := otlptest.NewReceiver(t)
	cfg := otelConfig(t, r, true)
	o := OTelOptions(cfg, "v1.2.3", "boot_X")
	if !o.Enabled || o.Endpoint != r.URL()+"/otlp" || o.Headers["Authorization"] != otelAuth {
		t.Errorf("options %+v", o)
	}
	if !reflect.DeepEqual(o.Resource, telemetry.ResourceOptions{ServiceName: "gossip-Staging", ServiceVersion: "v1.2.3", InstanceID: "boot_X", Attributes: cfg.OTel.ResourceAttributes}) {
		t.Errorf("resource %+v", o.Resource)
	}
	if !o.Traces || !o.Metrics || !o.Logs || o.MetricInterval != time.Minute {
		t.Errorf("signals or interval %+v", o)
	}
	for _, c := range []struct {
		name string
		arg  float64
		want telemetry.SamplerOptions
	}{
		{"parentbased_traceidratio", 0.5, telemetry.SamplerOptions{Name: "parentbased_traceidratio", Arg: 0.5}},
		{"parentbased_traceidratio", 0, telemetry.SamplerOptions{Name: "parentbased_always_off"}},
		{"traceidratio", 0, telemetry.SamplerOptions{Name: "always_off"}},
		{"always_on", 0, telemetry.SamplerOptions{Name: "always_on"}},
	} {
		cfg.OTel.Sampler, cfg.OTel.SamplerArg = c.name, c.arg
		if got := OTelOptions(cfg, "", "").Sampler; got != c.want {
			t.Errorf("%s %g → %+v, want %+v", c.name, c.arg, got, c.want)
		}
	}
	cfg.OTel.Headers = nil
	if OTelOptions(cfg, "", "").Headers != nil {
		t.Error("headers without any configured")
	}
}

// TestOTelSwitchOffBuildsNothing: with every OTEL_* value set but OTEL_ENABLED off,
// NewOTel builds nothing and an edge that starts, serves and stops sends nothing to the
// endpoint (mutation guard M30).
func TestOTelSwitchOffBuildsNothing(t *testing.T) {
	r := otlptest.NewReceiver(t)
	cfg := otelConfig(t, r, false)
	bootID := NewBootID()
	o, err := telemetry.NewOTel(t.Context(), OTelOptions(cfg, "test", bootID))
	if err != nil {
		t.Fatal(err)
	}
	opts := testOptions()
	opts.OTel, opts.BootID = o, bootID
	a, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, a.ControlURL()+"/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.Header.Get(telemetry.HeaderTraceID) != "" {
		t.Error("trace id returned with OTLP off")
	}
	if err := o.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o != nil {
		t.Errorf("NewOTel(disabled) = %v, want nil", o)
	}
	if n := len(r.Raw()); n != 0 {
		t.Errorf("the endpoint got %d requests with OTEL_ENABLED off", n)
	}
}

// TestOTelExportsAndFlushesOnStop: with OTLP on, Stop flushes the spans and a final
// metric collection to the endpoint, under the process resource and with the
// configured headers, within the stop budget.
func TestOTelExportsAndFlushesOnStop(t *testing.T) {
	r := otlptest.NewReceiver(t)
	cfg := otelConfig(t, r, true)
	bootID := NewBootID()
	o, err := telemetry.NewOTel(t.Context(), OTelOptions(cfg, "v9.9.9", bootID))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	opts := testOptions()
	opts.OTel, opts.BootID = o, bootID
	opts.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	a, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code, _ := do(t, http.MethodGet, a.OpsURL()+"/metrics", "", ""); code != http.StatusOK {
		t.Fatalf("metrics %d", code)
	}
	_, span := o.TracerProvider().Tracer(telemetry.ScopeName).Start(t.Context(), "test.before_stop")
	span.End()

	start := time.Now()
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > HTTPShutdownTimeout+2*time.Second {
		t.Errorf("Stop took %s", d)
	}
	// Besides the test's span there are only the attempts of the edge-started callback, which
	// this configuration's consumer does not take.
	n := 0
	for _, s := range r.Spans() {
		switch s.GetName() {
		case "test.before_stop":
			n++
		case callbacks.SpanCallbackDeliver:
		default:
			t.Errorf("span %s after Stop", s.GetName())
		}
	}
	if n != 1 {
		t.Errorf("the span ended before Stop was exported %d times", n)
	}
	if len(r.Metrics()) == 0 {
		t.Fatal("no metrics after Stop")
	}
	// The app's boot id (on its lines and /healthz) is the exported service.instance.id,
	// so Mimir's instance label and a trace lead back to the same process.
	if a.BootID() != bootID {
		t.Errorf("BootID() = %q, want %q", a.BootID(), bootID)
	}
	for _, rs := range r.ResourceSpans() {
		id := ""
		for _, kv := range rs.GetResource().GetAttributes() {
			if kv.GetKey() == "service.instance.id" {
				id = kv.GetValue().GetStringValue()
			}
		}
		if id != a.BootID() {
			t.Errorf("span resource service.instance.id = %q, BootID() = %q", id, a.BootID())
		}
	}
	if !strings.Contains(logs.String(), `"boot_id":"`+a.BootID()+`"`) {
		t.Errorf("no line with boot_id %s:\n%s", a.BootID(), logs.String())
	}
	names := map[string]bool{}
	for _, rm := range r.Metrics() {
		attrs := map[string]string{}
		for _, kv := range rm.GetResource().GetAttributes() {
			attrs[kv.GetKey()] = kv.GetValue().GetStringValue()
		}
		if attrs["service.name"] != "gossip-Staging" || attrs["service.instance.id"] != bootID ||
			attrs["service.version"] != "v9.9.9" || attrs["deployment.environment"] != "staging" || attrs["team"] != "voice" {
			t.Errorf("metric resource %v", attrs)
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				names[m.GetName()] = true
			}
		}
	}
	for _, want := range []string{"gossip_build_info", "sip_drain_state"} {
		if !names[want] {
			t.Errorf("metric %s not exported", want)
		}
	}
	for _, h := range r.Headers() {
		if h.Get("Authorization") != otelAuth {
			t.Errorf("Authorization %q", h.Get("Authorization"))
		}
	}
	if strings.Contains(logs.String(), "c2VjcmV0LXRva2VuLXZhbHVl") {
		t.Error("the logs hold the header value")
	}
	for _, s := range o.Stats() {
		if s.Signal != telemetry.SignalLogs && s.Exported == 0 {
			t.Errorf("%s: nothing exported (%+v)", s.Signal, s)
		}
	}
}

// With the collector black-holed, Stop still ends within its last step's budget.
func TestOTelBlackholeDoesNotDelayStop(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the HTTP shutdown budget")
	}
	r := otlptest.NewReceiver(t)
	r.SetBlackhole(true)
	cfg := otelConfig(t, r, true)
	// A consumer that takes the edge-started callback at once: exactly one span of ours.
	told := make(chan struct{}, 1)
	consumer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { told <- struct{}{} }))
	defer consumer.Close()
	c := cfg.Consumers["agency"]
	c.CallbackURL = consumer.URL + "/cb"
	cfg.Consumers["agency"] = c
	o, err := telemetry.NewOTel(t.Context(), OTelOptions(cfg, "v1", "boot_X"))
	if err != nil {
		t.Fatal(err)
	}
	opts := testOptions()
	opts.OTel = o
	a, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-told:
	case <-time.After(5 * time.Second):
		t.Fatal("no edge-started callback")
	}
	for range 3 {
		_, span := o.TracerProvider().Tracer(telemetry.ScopeName).Start(t.Context(), "x")
		span.End()
	}
	start := time.Now()
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > HTTPShutdownTimeout+2*time.Second {
		t.Errorf("Stop took %s with the collector black-holed", d)
	}
	if s := o.Stats()[0]; s.Signal != telemetry.SignalTraces || s.Dropped[telemetry.DropShutdown] != 3+1 {
		t.Errorf("traces %+v", s)
	}
}
