package control

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/telemetry"
)

func scrape(t *testing.T, m *telemetry.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	b, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestControlMetrics(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(o *Options) { o.Metrics = m })

	h.do("", http.MethodGet, "/v1/trunks", nil)
	h.do(tokAgency, http.MethodGet, "/v1/trunks/missing", nil)

	out := scrape(t, m)
	for _, want := range []string{
		`sip_control_auth_failures_total{consumer="unknown",reason="missing_token"} 1`,
		`sip_control_requests_total{code="404",consumer="agency",method="GET",route="GET /v1/trunks/{trunk_id}"} 1`,
		`sip_control_requests_total{code="401",consumer="none",method="GET",route="unmatched"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output lacks %s\n%s", want, grep(out, "sip_control"))
		}
	}
}

// TestIdempotencyMetric: every way a repeated dial is not dialled again is counted, by outcome.
func TestIdempotencyMetric(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(o *Options) { o.Metrics = m })
	dial := func(hdr ...string) result {
		return h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), hdr...)
	}
	expectStatus(t, dial(idemKeyHeader, "k"), http.StatusCreated)
	expectStatus(t, dial(idemKeyHeader, "k"), http.StatusCreated)
	expectStatus(t, dial(idemKeyHeader, "k", ExpectedBootIDHeader, "boot_01KBZ3HWBYZZZZZZZZZZZZZZZZ"), http.StatusConflict)

	out := scrape(t, m)
	for _, outcome := range []string{"replayed", "boot_id_mismatch"} {
		want := `sip_control_idempotency_hits_total{consumer="agency",outcome="` + outcome + `"} 1`
		if !strings.Contains(out, want) {
			t.Errorf("metrics output lacks %s\n%s", want, grep(out, "idempotency"))
		}
	}
}

// TestControlMetricsMethodIsBounded: arbitrary request methods do not create metric series.
func TestControlMetricsMethodIsBounded(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(o *Options) { o.Metrics = m })
	for i := range 20 {
		h.do("", fmt.Sprintf("X%d", i), "/v1/trunks", nil, noValidation, "1")
	}
	out := scrape(t, m)
	if n := strings.Count(out, "sip_control_requests_total{"); n != 1 {
		t.Errorf("%d request series, want 1\n%s", n, grep(out, "sip_control_requests_total"))
	}
	want := `sip_control_requests_total{code="401",consumer="none",method="other",route="unmatched"} 20`
	if !strings.Contains(out, want) {
		t.Errorf("metrics output lacks %s\n%s", want, grep(out, "sip_control_requests_total"))
	}
}

func grep(s, sub string) string {
	var b strings.Builder
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) && !strings.HasPrefix(l, "#") {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}
