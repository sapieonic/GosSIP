package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// otelEnv is baseEnv with OTLP export switched on.
func otelEnv(extra map[string]string) map[string]string {
	env := baseEnv()
	env["OTEL_ENABLED"] = "true"
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://otlp-gateway-prod-eu-west-2.grafana.net/otlp"
	env["OTEL_SERVICE_NAME"] = "gossip-Staging"
	for k, v := range extra {
		if v == "" {
			delete(env, k)
			continue
		}
		env[k] = v
	}
	return env
}

const otelCred = "MTIzNDU2OmdsY19leUp2SWpvaU1USXpORFUySWl3aWJpSTZJbk4wWVdOcklpd2lheUk2SW5ObFkzSmxkQ0o5"

func TestOTelDefaults(t *testing.T) {
	cfg, cerr := load(t, baseEnv())
	if cerr != nil {
		t.Fatal(cerr)
	}
	want := OTel{
		MetricInterval: time.Minute, Sampler: "parentbased_traceidratio", SamplerArg: 1,
		Traces: true, Metrics: true, Logs: true, ResourceAttributes: nil,
	}
	if !reflect.DeepEqual(cfg.OTel, want) {
		t.Errorf("OTel = %+v, want %+v", cfg.OTel, want)
	}
	if !cfg.LogStdout {
		t.Error("LogStdout is off by default")
	}
	if cfg.OTel.Signals() != nil || cfg.OTel.EndpointHost() != "" {
		t.Error("disabled OTel reports signals or an endpoint")
	}
}

func TestOTelVariables(t *testing.T) {
	cfg, cerr := load(t, otelEnv(map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Basic%20" + otelCred + ", X-Scope-OrgID = tenant%2C1",
		"OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf",
		"OTEL_RESOURCE_ATTRIBUTES":    "deployment.environment.name=qa, team=voice%20edge,empty=",
		"OTEL_METRIC_EXPORT_INTERVAL": "15000",
		"OTEL_TRACES_SAMPLER":         "traceidratio",
		"OTEL_TRACES_SAMPLER_ARG":     "0.25",
		"OTEL_LOGS_EXPORTER":          "none",
		"GOSSIP_LOG_STDOUT":           "true",
	}))
	if cerr != nil {
		t.Fatal(cerr)
	}
	o := cfg.OTel
	if !o.Enabled || o.ServiceName != "gossip-Staging" || o.Endpoint != "https://otlp-gateway-prod-eu-west-2.grafana.net/otlp" {
		t.Errorf("OTel %+v", o)
	}
	wantH := []OTelHeader{{"Authorization", core.Secret("Basic " + otelCred)}, {"X-Scope-OrgID", "tenant,1"}}
	if !reflect.DeepEqual(o.Headers, wantH) {
		t.Errorf("headers %v", o.Headers)
	}
	wantA := map[string]string{"deployment.environment.name": "qa", "team": "voice edge", "empty": ""}
	if !reflect.DeepEqual(o.ResourceAttributes, wantA) {
		t.Errorf("resource attributes %v", o.ResourceAttributes)
	}
	if o.MetricInterval != 15*time.Second || o.Sampler != "traceidratio" || o.SamplerArg != 0.25 {
		t.Errorf("interval %s sampler %s %g", o.MetricInterval, o.Sampler, o.SamplerArg)
	}
	if !o.Traces || !o.Metrics || o.Logs {
		t.Errorf("signals %v", o.Signals())
	}
	if got := strings.Join(o.Signals(), ","); got != "traces,metrics" {
		t.Errorf("Signals = %s", got)
	}
	if got := o.EndpointHost(); got != "https://otlp-gateway-prod-eu-west-2.grafana.net" {
		t.Errorf("EndpointHost = %s", got)
	}
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "OTEL_") {
			t.Errorf("warning while enabled: %s", w)
		}
	}

	cfg, cerr = load(t, otelEnv(map[string]string{"OTEL_METRIC_EXPORT_INTERVAL": "90s"}))
	if cerr != nil || cfg.OTel.MetricInterval != 90*time.Second {
		t.Errorf("Go duration interval: %v %v", cfg.OTel.MetricInterval, cerr)
	}
	cfg, cerr = load(t, otelEnv(map[string]string{"GOSSIP_LOG_STDOUT": "false"}))
	if cerr != nil || cfg.LogStdout {
		t.Errorf("LOG_STDOUT=false with OTLP logs: %v %v", cfg.LogStdout, cerr)
	}
}

// TestOTelRefusals: each problem is one line naming its variable; header values never
// appear.
func TestOTelRefusals(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": ""}, "OTEL_EXPORTER_OTLP_ENDPOINT: required when OTEL_ENABLED=true"},
		{map[string]string{"OTEL_SERVICE_NAME": ""}, "OTEL_SERVICE_NAME: required when OTEL_ENABLED=true"},
		{map[string]string{"OTEL_ENABLED": "yes"}, `OTEL_ENABLED: "yes" is not a boolean`},
		{map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"}, `OTEL_EXPORTER_OTLP_PROTOCOL: "grpc": only http/protobuf is supported (ADR 0032)`},
		{map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "http/json"}, `OTEL_EXPORTER_OTLP_PROTOCOL: "http/json": only http/protobuf is supported (ADR 0032)`},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "Authorization"}, "OTEL_EXPORTER_OTLP_HEADERS: entry 1 is not name=value"},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "a=1,Bad Name=" + otelCred}, "OTEL_EXPORTER_OTLP_HEADERS: entry 2: the name is not a valid header name"},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=" + otelCred + "%zz"}, "OTEL_EXPORTER_OTLP_HEADERS: entry 1: the value is not valid percent-encoding"},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=%20"}, "OTEL_EXPORTER_OTLP_HEADERS: entry 1: the value is empty"},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "A=" + otelCred + ",a=" + otelCred}, "OTEL_EXPORTER_OTLP_HEADERS: entry 2 repeats an earlier header name"},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "A=x%0D%0AInjected: " + otelCred}, "OTEL_EXPORTER_OTLP_HEADERS: entry 1: the value holds a control character"},
		{map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": ","}, "OTEL_EXPORTER_OTLP_HEADERS: lists no header"},
		{map[string]string{"OTEL_SERVICE_NAME": "gossip staging"}, `OTEL_SERVICE_NAME: "gossip staging" holds white space`},
		{map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "service.name=x"}, "OTEL_RESOURCE_ATTRIBUTES: entry 1 sets service.name; use OTEL_SERVICE_NAME"},
		{map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "a=1,service.version=2"}, "OTEL_RESOURCE_ATTRIBUTES: entry 2 sets service.version, which GosSIP sets itself"},
		{map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "service.instance.id=2"}, "OTEL_RESOURCE_ATTRIBUTES: entry 1 sets service.instance.id"},
		{map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "novalue"}, "OTEL_RESOURCE_ATTRIBUTES: entry 1 is not key=value"},
		{map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "a=1,a=2"}, "OTEL_RESOURCE_ATTRIBUTES: entry 2 repeats a"},
		{map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "a=%zz"}, "OTEL_RESOURCE_ATTRIBUTES: entry 1 (a): the value is not valid percent-encoding"},
		{map[string]string{"OTEL_METRIC_EXPORT_INTERVAL": "4999"}, "OTEL_METRIC_EXPORT_INTERVAL: 4.999s is out of range 5s-10m0s"},
		{map[string]string{"OTEL_METRIC_EXPORT_INTERVAL": "11m"}, "OTEL_METRIC_EXPORT_INTERVAL: 11m0s is out of range 5s-10m0s"},
		{map[string]string{"OTEL_METRIC_EXPORT_INTERVAL": "soon"}, `OTEL_METRIC_EXPORT_INTERVAL: "soon" is not a duration`},
		{map[string]string{"OTEL_TRACES_SAMPLER": "jaeger_remote"}, `OTEL_TRACES_SAMPLER: "jaeger_remote" is not one of always_on, always_off, traceidratio`},
		{map[string]string{"OTEL_TRACES_SAMPLER_ARG": "1.5"}, "OTEL_TRACES_SAMPLER_ARG: 1.5 is not between 0 and 1"},
		{map[string]string{"OTEL_TRACES_SAMPLER_ARG": "NaN"}, `OTEL_TRACES_SAMPLER_ARG: "NaN" is not a number`},
		{map[string]string{"OTEL_TRACES_EXPORTER": "console"}, `OTEL_TRACES_EXPORTER: "console" is not otlp or none`},
		{map[string]string{"OTEL_METRICS_EXPORTER": "prometheus"}, `OTEL_METRICS_EXPORTER: "prometheus" is not otlp or none`},
		{map[string]string{"OTEL_LOGS_EXPORTER": "otlp,console"}, `OTEL_LOGS_EXPORTER: "otlp,console" is not otlp or none`},
		{map[string]string{"GOSSIP_LOG_STDOUT": "false", "OTEL_LOGS_EXPORTER": "none"}, "GOSSIP_LOG_STDOUT: false needs OTEL_ENABLED=true and OTEL_LOGS_EXPORTER=otlp; logs would go nowhere"},
		{map[string]string{"GOSSIP_LOG_STDOUT": "false", "OTEL_ENABLED": "false"}, "GOSSIP_LOG_STDOUT: false needs OTEL_ENABLED=true"},
	} {
		_, cerr := load(t, otelEnv(c.env))
		if cerr == nil {
			t.Errorf("%v accepted", c.env)
			continue
		}
		if len(cerr.Problems) != 1 || !strings.HasPrefix(cerr.Problems[0], c.want) {
			t.Errorf("%v: problems %q, want one starting %q", c.env, cerr.Problems, c.want)
		}
		if strings.Contains(cerr.Error(), otelCred) {
			t.Errorf("%v: a problem echoes the header value: %v", c.env, cerr)
		}
	}
	// Both required variables missing: one line each.
	_, cerr := load(t, otelEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "", "OTEL_SERVICE_NAME": ""}))
	if cerr == nil || len(cerr.Problems) != 2 {
		t.Fatalf("problems %v", cerr)
	}
}

// TestOTelEndpoint: https anywhere, plain http only to a loopback host (mutation guard
// M35); a refused endpoint is echoed as scheme://host at most.
func TestOTelEndpoint(t *testing.T) {
	for _, ok := range []string{
		"https://otlp-gateway-prod-eu-west-2.grafana.net/otlp",
		"https://collector.internal:4318",
		"http://127.0.0.1:4318",
		"http://[::1]:4318/otlp/",
		"http://localhost:4318",
		"http://127.0.0.2:4318",
	} {
		cfg, cerr := load(t, otelEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": ok}))
		if cerr != nil || cfg.OTel.Endpoint != ok {
			t.Errorf("%s refused: %v", ok, cerr)
		}
	}
	for in, want := range map[string]string{
		"http://collector.internal:4318":          "OTEL_EXPORTER_OTLP_ENDPOINT: http://collector.internal:4318: plain http is only allowed to a loopback host",
		"http://10.0.0.5:4318/otlp":               "OTEL_EXPORTER_OTLP_ENDPOINT: http://10.0.0.5:4318: plain http is only allowed to a loopback host",
		"http://localhost.evil.example:4318":      "OTEL_EXPORTER_OTLP_ENDPOINT: http://localhost.evil.example:4318: plain http",
		"https://user:s3cr3tpass@h.example/otlp":  "OTEL_EXPORTER_OTLP_ENDPOINT: https://h.example: must not carry credentials",
		"https://h.example/otlp?token=s3cr3tpass": "OTEL_EXPORTER_OTLP_ENDPOINT: https://h.example: must not have a query",
		"https://h.example/otlp#s3cr3tpass":       "OTEL_EXPORTER_OTLP_ENDPOINT: https://h.example: must not have a fragment",
		"grpc://h.example:4317":                   "OTEL_EXPORTER_OTLP_ENDPOINT: grpc://h.example:4317: scheme must be https",
		"h.example:4318/s3cr3tpass":               "OTEL_EXPORTER_OTLP_ENDPOINT: is not an absolute URL",
		"/otlp/s3cr3tpass":                        "OTEL_EXPORTER_OTLP_ENDPOINT: is not an absolute URL",
	} {
		_, cerr := load(t, otelEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": in}))
		if cerr == nil {
			t.Errorf("%s accepted", in)
			continue
		}
		if len(cerr.Problems) != 1 || !strings.HasPrefix(cerr.Problems[0], want) {
			t.Errorf("%s: %q, want %q", in, cerr.Problems, want)
		}
		if strings.Contains(cerr.Error(), "s3cr3tpass") {
			t.Errorf("%s: problem echoes more than scheme://host: %v", in, cerr)
		}
	}
}

// Header values may come from OTEL_EXPORTER_OTLP_HEADERS_FILE (a Docker secret); a
// problem in the file never shows its content.
func TestOTelHeadersFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "headers")
	if err := os.WriteFile(good, []byte("Authorization=Basic%20"+otelCred+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, cerr := load(t, otelEnv(map[string]string{"OTEL_EXPORTER_OTLP_HEADERS_FILE": good}))
	if cerr != nil {
		t.Fatal(cerr)
	}
	if len(cfg.OTel.Headers) != 1 || cfg.OTel.Headers[0].Value.Reveal() != "Basic "+otelCred {
		t.Errorf("headers %v", cfg.OTel.Headers)
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("Authorization "+otelCred), 0o600); err != nil {
		t.Fatal(err)
	}
	for env, want := range map[string]map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS: entry 1 is not name=value":                {"OTEL_EXPORTER_OTLP_HEADERS_FILE": bad},
		"OTEL_EXPORTER_OTLP_HEADERS: set either OTEL_EXPORTER_OTLP_HEADERS or": {"OTEL_EXPORTER_OTLP_HEADERS_FILE": good, "OTEL_EXPORTER_OTLP_HEADERS": "A=" + otelCred},
		"OTEL_EXPORTER_OTLP_HEADERS_FILE: cannot read":                         {"OTEL_EXPORTER_OTLP_HEADERS_FILE": filepath.Join(dir, "missing")},
	} {
		_, cerr := load(t, otelEnv(want))
		if cerr == nil || len(cerr.Problems) != 1 || !strings.HasPrefix(cerr.Problems[0], env) {
			t.Errorf("%v: %v, want %q", want, cerr, env)
			continue
		}
		if strings.Contains(cerr.Error(), otelCred) {
			t.Errorf("problem echoes the header value: %v", cerr)
		}
	}
	// The value is redacted wherever the configuration is printed.
	if s := strings.Join([]string{cfg.OTel.Headers[0].Value.String()}, ""); strings.Contains(s, otelCred) {
		t.Error("a header value prints in clear")
	}
}

// TestOTelValuesCheckedWhenDisabled: a typo is caught before OTEL_ENABLED is turned on,
// and set variables draw a start-up warning while it is off.
func TestOTelValuesCheckedWhenDisabled(t *testing.T) {
	env := baseEnv()
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = "http://collector.internal:4318"
	env["OTEL_TRACES_SAMPLER"] = "sometimes"
	_, cerr := load(t, env)
	if cerr == nil || len(cerr.Problems) != 2 {
		t.Fatalf("problems %v, want the endpoint and the sampler", cerr)
	}

	env = baseEnv()
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://collector.internal:4318"
	env["OTEL_SERVICE_NAME"] = "gossip"
	env["OTEL_EXPORTER_OTLP_HEADERS_FILE"] = filepath.Join(t.TempDir(), "h")
	if err := os.WriteFile(env["OTEL_EXPORTER_OTLP_HEADERS_FILE"], []byte("A="+otelCred), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, cerr := load(t, env)
	if cerr != nil {
		t.Fatal(cerr)
	}
	if cfg.OTel.Enabled || cfg.OTel.Signals() != nil {
		t.Error("enabled without OTEL_ENABLED")
	}
	ws := cfg.Warnings()
	want := "OTEL_ENABLED is not true, so OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_EXPORTER_OTLP_HEADERS_FILE, OTEL_SERVICE_NAME are ignored: nothing is exported over OTLP"
	if len(ws) == 0 || ws[0] != want {
		t.Errorf("warnings %q, want first %q", ws, want)
	}
	env = baseEnv()
	env["OTEL_SERVICE_NAME"] = "gossip"
	cfg, _ = load(t, env)
	if ws := cfg.Warnings(); len(ws) == 0 || !strings.Contains(ws[0], "OTEL_SERVICE_NAME is ignored") {
		t.Errorf("warnings %q", ws)
	}
	cfg, _ = load(t, otelEnv(nil))
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "OTEL_") {
			t.Errorf("warning while enabled: %s", w)
		}
	}
}
