package telemetry

import (
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Exporter retry (ADR 0032 §4): 1 s initial, 5 s maximum interval, 15 s in all (and never
// beyond the export timeout of the request).
const (
	retryInitial = time.Second
	retryMax     = 5 * time.Second
	retryElapsed = 15 * time.Second
)

// signalURL joins the endpoint's base URL and a signal's path: "https://h/otlp" and
// "traces" give "https://h/otlp/v1/traces"; a trailing slash on the base is ignored.
func signalURL(endpoint, signal string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("telemetry: endpoint is not an absolute http(s) URL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/" + signal
	u.RawPath = ""
	return u.String(), nil
}

// newExportClient is the HTTP client of the OTLP exporters: its own transport (never the
// consumer egress client, whose policy refuses loopback), TLS 1.2 or later with the
// system roots, and the proxy of the environment. It never follows a redirect: the
// request carries the Authorization header, which a redirect (https to http, or to
// another host on the same name) would re-send elsewhere; a 3xx is an export failure.
func newExportClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyFromEnvironment
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Transport: t,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Every exporter option is given explicitly, so the SDK's own OTEL_EXPORTER_OTLP_*
// environment reading changes nothing (ADR 0032 §2).

func newSpanExporter(ctx context.Context, o OTelOptions, client *http.Client) (sdktrace.SpanExporter, error) {
	u, err := signalURL(o.Endpoint, SignalTraces)
	if err != nil {
		return nil, err
	}
	return otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(u),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf), // OTEL_EXPORTER_OTLP_PROTOCOL may say http/json
		otlptracehttp.WithHeaders(maps.Clone(o.Headers)),
		otlptracehttp.WithCompression(otlptracehttp.GzipCompression),
		otlptracehttp.WithTimeout(o.ExportTimeout),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{
			Enabled: true, InitialInterval: retryInitial, MaxInterval: retryMax, MaxElapsedTime: retryElapsed,
		}),
		otlptracehttp.WithHTTPClient(client),
	)
}

func newLogExporter(ctx context.Context, o OTelOptions, client *http.Client) (sdklog.Exporter, error) {
	u, err := signalURL(o.Endpoint, SignalLogs)
	if err != nil {
		return nil, err
	}
	return otlploghttp.New(ctx,
		otlploghttp.WithEndpointURL(u),
		otlploghttp.WithHeaders(maps.Clone(o.Headers)),
		otlploghttp.WithCompression(otlploghttp.GzipCompression),
		otlploghttp.WithTimeout(o.ExportTimeout),
		otlploghttp.WithRetry(otlploghttp.RetryConfig{
			Enabled: true, InitialInterval: retryInitial, MaxInterval: retryMax, MaxElapsedTime: retryElapsed,
		}),
		otlploghttp.WithHTTPClient(client),
	)
}

func newMetricExporter(ctx context.Context, o OTelOptions, client *http.Client) (sdkmetric.Exporter, error) {
	u, err := signalURL(o.Endpoint, SignalMetrics)
	if err != nil {
		return nil, err
	}
	return otlpmetrichttp.New(ctx,
		otlpmetrichttp.WithEndpointURL(u),
		otlpmetrichttp.WithHeaders(maps.Clone(o.Headers)),
		otlpmetrichttp.WithCompression(otlpmetrichttp.GzipCompression),
		otlpmetrichttp.WithTimeout(o.ExportTimeout),
		otlpmetrichttp.WithRetry(otlpmetrichttp.RetryConfig{
			Enabled: true, InitialInterval: retryInitial, MaxInterval: retryMax, MaxElapsedTime: retryElapsed,
		}),
		otlpmetrichttp.WithHTTPClient(client),
		otlpmetrichttp.WithTemporalitySelector(sdkmetric.DefaultTemporalitySelector),
		otlpmetrichttp.WithAggregationSelector(sdkmetric.DefaultAggregationSelector),
	)
}

// countingMetricExporter counts the data points it exports and its failures.
type countingMetricExporter struct {
	sdkmetric.Exporter
	o  *OTel
	st *signalState
}

func (e *countingMetricExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	n := dataPoints(rm)
	err := e.Exporter.Export(ctx, rm)
	if err == nil {
		e.o.exportSucceeded(e.st, n)
		return nil
	}
	e.st.drop(DropExportFailed, n)
	e.o.exportFailed(e.st, err)
	return countedError{err}
}

// dataPoints counts the data points in rm.
func dataPoints(rm *metricdata.ResourceMetrics) int {
	if rm == nil {
		return 0
	}
	n := 0
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				n += len(d.DataPoints)
			case metricdata.Gauge[float64]:
				n += len(d.DataPoints)
			case metricdata.Sum[int64]:
				n += len(d.DataPoints)
			case metricdata.Sum[float64]:
				n += len(d.DataPoints)
			case metricdata.Histogram[int64]:
				n += len(d.DataPoints)
			case metricdata.Histogram[float64]:
				n += len(d.DataPoints)
			case metricdata.ExponentialHistogram[int64]:
				n += len(d.DataPoints)
			case metricdata.ExponentialHistogram[float64]:
				n += len(d.DataPoints)
			case metricdata.Summary:
				n += len(d.DataPoints)
			}
		}
	}
	return n
}
