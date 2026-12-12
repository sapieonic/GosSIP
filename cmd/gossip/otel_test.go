package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
)

const otelCred = "b3RlbC1tYWluLXRlc3Q6dG9rZW4tc2VjcmV0LXZhbHVl"

// With OTEL_ENABLED the edge exports to the endpoint with the configured headers, and
// the starting line describes the export without the header value.
func TestRunExportsOverOTLP(t *testing.T) {
	r := otlptest.NewReceiver(t)
	env := testEnv(t)
	env["OTEL_ENABLED"] = "true"
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = r.URL() + "/otlp"
	env["OTEL_SERVICE_NAME"] = "gossip-Dedicated"
	env["OTEL_EXPORTER_OTLP_HEADERS"] = "Authorization=Basic%20" + otelCred
	env["OTEL_LOGS_EXPORTER"] = "none"

	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuffer
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, lookup(env), &out, &errOut) }()
	waitFor(t, &out, `"msg":"ready"`)
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit %d, stderr %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	for _, want := range []string{`"otel_enabled":true`, `"otel_endpoint_host":"` + r.URL() + `"`,
		`"otel_service_name":"gossip-Dedicated"`, `"otel_signals":["traces","metrics"]`,
		`"otel_sampler":"parentbased_traceidratio(1)"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("starting line lacks %s:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String()+errOut.String(), otelCred) {
		t.Error("the output holds the header value")
	}
	if len(r.Metrics()) == 0 {
		t.Fatal("no metrics exported by the stop")
	}
	for _, h := range r.Headers() {
		if h.Get("Authorization") != "Basic "+otelCred {
			t.Errorf("Authorization %q", h.Get("Authorization"))
		}
	}
}

// OTEL_ENABLED without its required variables refuses to start with exit 2, one line per
// variable.
func TestRunOTelConfigError(t *testing.T) {
	env := testEnv(t)
	env["OTEL_ENABLED"] = "true"
	env["OTEL_EXPORTER_OTLP_PROTOCOL"] = "grpc"
	var out, errOut bytes.Buffer
	code := run(context.Background(), lookup(env), &out, &errOut)
	if code != exitConfig {
		t.Fatalf("exit %d, want %d", code, exitConfig)
	}
	for _, want := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT: required when OTEL_ENABLED=true\n",
		"OTEL_SERVICE_NAME: required when OTEL_ENABLED=true\n",
		`OTEL_EXPORTER_OTLP_PROTOCOL: "grpc": only http/protobuf is supported (ADR 0032)` + "\n",
	} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
	if out.Len() != 0 {
		t.Errorf("stdout: %s", out.String())
	}
}

// Without OTEL_ENABLED nothing is exported even with an endpoint set: the edge runs,
// serves requests with a traceparent and stops, the receiver at the endpoint gets no
// request, and start-up warns that the OTEL_* variables are ignored.
func TestRunOTelOffByDefault(t *testing.T) {
	if f := otelFields(testConfigFromEnv(t)); len(f) != 2 || f[0] != "otel_enabled" || f[1] != false {
		t.Errorf("otelFields = %v", f)
	}
	r := otlptest.NewReceiver(t)
	env := testEnv(t)
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = r.URL() + "/otlp"
	env["OTEL_SERVICE_NAME"] = "gossip-Staging"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuffer
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, lookup(env), &out, &errOut) }()
	waitFor(t, &out, `"msg":"ready"`)
	for _, u := range []string{
		"http://" + env["GOSSIP_OPS_ADDR"] + "/healthz",
		"http://" + env["GOSSIP_OPS_ADDR"] + "/metrics",
		"http://" + env["GOSSIP_CONTROL_ADDR"] + "/v1/calls/call_unknown",
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+validEnv["GOSSIP_CONSUMER_AGENCY_TOKENS"])
		req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit %d, stderr %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	if n := len(r.Raw()); n != 0 {
		t.Errorf("the receiver got %d requests with OTEL_ENABLED unset", n)
	}
	for _, want := range []string{`"otel_enabled":false`,
		"OTEL_ENABLED is not true, so OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_SERVICE_NAME are ignored"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func testConfigFromEnv(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load(lookup(testEnv(t)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
