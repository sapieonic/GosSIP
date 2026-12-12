package telemetry

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// The export client never follows a redirect: a collector (or anything in front of it)
// answering 307 to a plain-http URL must not receive the Authorization header in clear.
func TestExportClientDoesNotFollowRedirects(t *testing.T) {
	var plainHits, plainAuth atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			plainAuth.Add(1)
		}
	}))
	defer plain.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer tlsSrv.Close()

	client := newExportClient()
	roots := x509.NewCertPool()
	roots.AddCert(tlsSrv.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots

	o := withDefaults(OTelOptions{Endpoint: tlsSrv.URL, Headers: map[string]string{"Authorization": testAuth}, ExportTimeout: 2 * time.Second})
	exp, err := newSpanExporter(t.Context(), o, client)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = exp.Shutdown(context.Background()) }()
	tp := sdktrace.NewTracerProvider()
	_, span := tp.Tracer("t").Start(t.Context(), "x")
	span.End()
	ro, ok := span.(sdktrace.ReadOnlySpan)
	if !ok {
		t.Fatal("span is not a ReadOnlySpan")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := exp.ExportSpans(ctx, []sdktrace.ReadOnlySpan{ro}); err == nil {
		t.Error("export through a redirect succeeded")
	}
	if plainHits.Load() != 0 || plainAuth.Load() != 0 {
		t.Errorf("redirect followed: %d requests to the plain server, %d with Authorization", plainHits.Load(), plainAuth.Load())
	}
}
