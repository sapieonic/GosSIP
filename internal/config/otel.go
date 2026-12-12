package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
)

// OTel is the OpenTelemetry export configuration (ADR 0032), read from the standard
// OTEL_* variables. Nothing is exported unless Enabled.
type OTel struct {
	// Enabled is OTEL_ENABLED: OTLP export of traces, metrics and logs.
	Enabled bool
	// Endpoint is the OTLP/HTTP base URL: https, or http to a loopback host; no
	// credentials, query or fragment. /v1/traces, /v1/metrics, /v1/logs are appended.
	Endpoint string
	// Headers are sent with every export request (Grafana Cloud: Authorization). Their
	// values are secrets.
	Headers []OTelHeader
	// ServiceName is service.name: gossip, gossip-Staging, gossip-Dedicated, or any other
	// name for a development deployment.
	ServiceName string
	// ResourceAttributes are extra resource attributes; service.name, service.version and
	// service.instance.id are refused (GosSIP sets them).
	ResourceAttributes map[string]string
	// MetricInterval is the OTLP metric export interval, 5 s to 10 min.
	MetricInterval time.Duration
	// Sampler is one of the OTEL_TRACES_SAMPLER names of ADR 0035; SamplerArg its ratio.
	Sampler    string
	SamplerArg float64
	// Traces, Metrics and Logs are the per-signal exporters (OTEL_*_EXPORTER otlp or none).
	Traces, Metrics, Logs bool

	// setWhileDisabled names the OTEL_* variables set while Enabled is false (Warnings).
	setWhileDisabled []string
}

// OTelHeader is one OTLP request header.
type OTelHeader struct {
	Name  string
	Value core.Secret
}

// Signals lists the signals exported over OTLP ("traces", "metrics", "logs"), none when
// export is off.
func (o OTel) Signals() []string {
	if !o.Enabled {
		return nil
	}
	var out []string
	for _, s := range []struct {
		on   bool
		name string
	}{{o.Traces, "traces"}, {o.Metrics, "metrics"}, {o.Logs, "logs"}} {
		if s.on {
			out = append(out, s.name)
		}
	}
	return out
}

// EndpointHost returns the scheme and host of Endpoint ("https://otlp.example.net"), the
// part that may be logged.
func (o OTel) EndpointHost() string {
	u, err := url.Parse(o.Endpoint)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// Names of the OTEL_* variables (the OpenTelemetry specification's, as ADR 0032 lists).
const (
	varOTelEnabled        = "OTEL_ENABLED"
	varOTelEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	varOTelHeaders        = "OTEL_EXPORTER_OTLP_HEADERS"
	varOTelProtocol       = "OTEL_EXPORTER_OTLP_PROTOCOL"
	varOTelServiceName    = "OTEL_SERVICE_NAME"
	varOTelResourceAttrs  = "OTEL_RESOURCE_ATTRIBUTES"
	varOTelMetricInterval = "OTEL_METRIC_EXPORT_INTERVAL"
	varOTelSampler        = "OTEL_TRACES_SAMPLER"
	varOTelSamplerArg     = "OTEL_TRACES_SAMPLER_ARG"
	varOTelTraces         = "OTEL_TRACES_EXPORTER"
	varOTelMetrics        = "OTEL_METRICS_EXPORTER"
	varOTelLogs           = "OTEL_LOGS_EXPORTER"
	varLogStdout          = Prefix + "LOG_STDOUT"
)

// otelVars are listed by Describe after the GOSSIP_ global variables. Their values are
// parsed whether or not OTEL_ENABLED is true, so a typo is caught before it matters.
var otelVars = []globalVar{
	{Var{varOTelEnabled, "false", "Export traces, metrics and logs over OTLP/HTTP (ADR 0032); nothing is exported unless true.", false},
		func(v string, c *Config) (err error) { c.OTel.Enabled, err = parseBool(v); return }},
	{Var{varOTelEndpoint, "", "OTLP/HTTP base URL; /v1/traces, /v1/metrics and /v1/logs are appended to its path (Grafana Cloud: https://otlp-gateway-<zone>.grafana.net/otlp). https://, or http:// only to a loopback host (a local collector); no credentials, query or fragment. Required when OTEL_ENABLED=true.", false},
		func(v string, c *Config) (err error) { c.OTel.Endpoint, err = parseOTelEndpoint(v); return }},
	{Var{varOTelHeaders, "", "Headers of every export request, name=value pairs separated by commas, values percent-decoded (Grafana Cloud: Authorization=Basic%20<base64 instance-id:token>). The values are secrets: never logged.", false},
		func(v string, c *Config) (err error) { c.OTel.Headers, err = parseOTelHeaders(v); return }},
	{Var{varOTelProtocol, "http/protobuf", "OTLP protocol; only http/protobuf is supported (grpc and http/json are refused).", false},
		func(v string, _ *Config) error { return parseOTelProtocol(v) }},
	{Var{varOTelServiceName, "", "service.name of every signal: gossip (production), gossip-Staging or gossip-Dedicated; any other name is a development deployment. Required when OTEL_ENABLED=true.", false},
		func(v string, c *Config) (err error) { c.OTel.ServiceName, err = parseServiceName(v); return }},
	{Var{varOTelResourceAttrs, "", "Extra resource attributes, key=value pairs separated by commas, values percent-decoded (for example deployment.environment.name=staging); service.name, service.version and service.instance.id are refused.", false},
		func(v string, c *Config) (err error) {
			c.OTel.ResourceAttributes, err = parseResourceAttributes(v)
			return
		}},
	{Var{varOTelMetricInterval, "60000", "Interval of OTLP metric exports, in milliseconds (or a duration such as 60s), 5s to 10m.", false},
		func(v string, c *Config) (err error) { c.OTel.MetricInterval, err = parseOTelInterval(v); return }},
	{Var{varOTelSampler, "parentbased_traceidratio", "Trace sampler (ADR 0035): always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio.", false},
		func(v string, c *Config) (err error) { c.OTel.Sampler, err = parseSampler(v); return }},
	{Var{varOTelSamplerArg, "1.0", "Ratio of traces sampled by the two ratio samplers, 0 to 1.", false},
		func(v string, c *Config) (err error) { c.OTel.SamplerArg, err = parseRatio(v); return }},
	{Var{varOTelTraces, "otlp", "Traces exporter: otlp or none.", false},
		func(v string, c *Config) (err error) { c.OTel.Traces, err = parseOTelExporter(v); return }},
	{Var{varOTelMetrics, "otlp", "Metrics exporter: otlp or none (the Prometheus page on GOSSIP_OPS_ADDR stays either way).", false},
		func(v string, c *Config) (err error) { c.OTel.Metrics, err = parseOTelExporter(v); return }},
	{Var{varOTelLogs, "otlp", "Logs exporter: otlp or none (ADR 0033; turn one path off when a host agent also ships stdout).", false},
		func(v string, c *Config) (err error) { c.OTel.Logs, err = parseOTelExporter(v); return }},
}

// readOTel reads otelVars and notes which were set while export is off.
func (l *loader) readOTel(cfg *Config) {
	for _, g := range otelVars {
		l.read(g.Name, g.Var, fileVariant(g.Name), func(v string) error { return g.parse(v, cfg) })
	}
	if cfg.OTel.Enabled {
		return
	}
	for _, g := range otelVars[1:] {
		if _, set := l.value(g.Name); set {
			cfg.OTel.setWhileDisabled = append(cfg.OTel.setWhileDisabled, g.Name)
		}
		if !fileVariant(g.Name) {
			continue
		}
		if _, set := l.value(g.Name + "_FILE"); set {
			cfg.OTel.setWhileDisabled = append(cfg.OTel.setWhileDisabled, g.Name+"_FILE")
		}
	}
}

// validateOTel checks the rules that span several OTEL_* variables.
func (l *loader) validateOTel(cfg *Config) {
	if cfg.OTel.Enabled {
		for _, name := range []string{varOTelEndpoint, varOTelServiceName} {
			if _, set := l.value(name); !set {
				l.addf(name, "required when OTEL_ENABLED=true")
			}
		}
	}
	if _, set := l.value(varLogStdout); set && !cfg.LogStdout && (!cfg.OTel.Enabled || !cfg.OTel.Logs) {
		l.addf(varLogStdout, "false needs OTEL_ENABLED=true and OTEL_LOGS_EXPORTER=otlp; logs would go nowhere")
	}
}

// otelWarning names the OTEL_* variables set while export is off, or "".
func (o OTel) otelWarning() string {
	if o.Enabled || len(o.setWhileDisabled) == 0 {
		return ""
	}
	return fmt.Sprintf("%s is not true, so %s %s ignored: nothing is exported over OTLP",
		varOTelEnabled, strings.Join(o.setWhileDisabled, ", "), map[bool]string{true: "is", false: "are"}[len(o.setWhileDisabled) == 1])
}

// parseOTelEndpoint accepts an https URL, or an http URL to a loopback host. Problems
// echo at most scheme://host: the rest of a bad URL may hold a credential.
func parseOTelEndpoint(v string) (string, error) {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "", errors.New("is not an absolute URL (https://host[:port][/path])")
	}
	origin := u.Scheme + "://" + u.Host
	switch {
	case u.User != nil:
		return "", fmt.Errorf("%s: must not carry credentials (use %s)", origin, varOTelHeaders)
	case u.RawQuery != "" || u.ForceQuery:
		return "", fmt.Errorf("%s: must not have a query", origin)
	case u.Fragment != "":
		return "", fmt.Errorf("%s: must not have a fragment", origin)
	case u.Scheme != "https" && u.Scheme != "http":
		return "", fmt.Errorf("%s: scheme must be https (or http to a loopback host)", origin)
	}
	if u.Scheme == "http" && !netguard.IsLoopbackHost(u.Hostname()) { // guard:M35
		return "", fmt.Errorf("%s: plain http is only allowed to a loopback host (127.0.0.1, ::1, localhost); use https", origin)
	}
	return v, nil
}

// forEachEntry calls f, until it fails, with each non-blank entry of a comma-separated
// "k=v,…" list: its 1-based position, its key (trimmed) and its raw value. An entry with
// no "=" or an empty key is refused as "entry n is not <word>=value".
func forEachEntry(v, word string, f func(n int, key, raw string) error) error {
	for i, entry := range strings.Split(v, ",") {
		n := i + 1
		if strings.TrimSpace(entry) == "" {
			continue
		}
		key, raw, ok := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return fmt.Errorf("entry %d is not %s=value", n, word)
		}
		if err := f(n, key, raw); err != nil {
			return err
		}
	}
	return nil
}

// headerName is an RFC 9110 token.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// parseOTelHeaders parses name=value,… with percent-encoded values. Problems name the
// entry by position and never echo a name or value.
func parseOTelHeaders(v string) ([]OTelHeader, error) {
	var out []OTelHeader
	seen := map[string]bool{}
	err := forEachEntry(v, "name", func(n int, name, raw string) error {
		if !headerName.MatchString(name) {
			return fmt.Errorf("entry %d: the name is not a valid header name", n)
		}
		val, err := url.PathUnescape(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("entry %d: the value is not valid percent-encoding", n)
		}
		val = strings.TrimSpace(val)
		if val == "" {
			return fmt.Errorf("entry %d: the value is empty", n)
		}
		if strings.ContainsAny(val, "\r\n\x00") {
			return fmt.Errorf("entry %d: the value holds a control character", n)
		}
		key := strings.ToLower(name)
		if seen[key] {
			return fmt.Errorf("entry %d repeats an earlier header name", n)
		}
		seen[key] = true
		out = append(out, OTelHeader{Name: name, Value: core.Secret(val)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("lists no header")
	}
	return out, nil
}

func parseOTelProtocol(v string) error {
	if v != "http/protobuf" {
		return fmt.Errorf("%q: only http/protobuf is supported (ADR 0032)", v)
	}
	return nil
}

// maxServiceName bounds OTEL_SERVICE_NAME.
const maxServiceName = 255

func parseServiceName(v string) (string, error) {
	if len(v) > maxServiceName {
		return "", fmt.Errorf("is longer than %d characters", maxServiceName)
	}
	for _, r := range v {
		if r <= ' ' || r == 0x7f {
			return "", fmt.Errorf("%q holds white space or a control character", v)
		}
	}
	return v, nil
}

// reservedResourceKeys are set by GosSIP and cannot be overridden.
var reservedResourceKeys = []string{"service.name", "service.version", "service.instance.id"}

// parseResourceAttributes parses key=value,… with percent-encoded values.
func parseResourceAttributes(v string) (map[string]string, error) {
	out := map[string]string{}
	err := forEachEntry(v, "key", func(n int, key, raw string) error {
		if slices.Contains(reservedResourceKeys, key) {
			if key == "service.name" {
				return fmt.Errorf("entry %d sets service.name; use %s", n, varOTelServiceName)
			}
			return fmt.Errorf("entry %d sets %s, which GosSIP sets itself", n, key)
		}
		val, err := url.PathUnescape(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("entry %d (%s): the value is not valid percent-encoding", n, key)
		}
		if _, dup := out[key]; dup {
			return fmt.Errorf("entry %d repeats %s", n, key)
		}
		out[key] = val
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Bounds of OTEL_METRIC_EXPORT_INTERVAL.
const (
	minMetricInterval = 5 * time.Second
	maxMetricInterval = 10 * time.Minute
)

// parseOTelInterval accepts milliseconds, as the specification says, or a Go duration.
func parseOTelInterval(v string) (time.Duration, error) {
	var d time.Duration
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 || n > int64(maxMetricInterval/time.Millisecond) {
			return 0, fmt.Errorf("%s ms is out of range %s-%s", v, minMetricInterval, maxMetricInterval)
		}
		d = time.Duration(n) * time.Millisecond
	} else if d, err = time.ParseDuration(v); err != nil {
		return 0, fmt.Errorf("%q is not a duration (milliseconds, or for example 60s)", v)
	}
	if d < minMetricInterval || d > maxMetricInterval {
		return 0, fmt.Errorf("%s is out of range %s-%s", d, minMetricInterval, maxMetricInterval)
	}
	return d, nil
}

// samplers are the OTEL_TRACES_SAMPLER values of ADR 0035.
var samplers = []string{
	"always_on", "always_off", "traceidratio",
	"parentbased_always_on", "parentbased_always_off", "parentbased_traceidratio",
}

func parseSampler(v string) (string, error) {
	if !slices.Contains(samplers, v) {
		return "", fmt.Errorf("%q is not one of %s", v, strings.Join(samplers, ", "))
	}
	return v, nil
}

// parseRatio accepts 0 <= v <= 1.
func parseRatio(v string) (float64, error) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not a number", v)
	}
	if f < 0 || f > 1 {
		return 0, fmt.Errorf("%g is not between 0 and 1", f)
	}
	return f, nil
}

func parseOTelExporter(v string) (bool, error) {
	switch v {
	case "otlp":
		return true, nil
	case "none":
		return false, nil
	}
	return false, fmt.Errorf("%q is not otlp or none", v)
}
