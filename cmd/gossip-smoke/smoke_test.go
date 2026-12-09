package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// TestUsageErrors: bad flags exit 2 before any request, with a message on stderr.
func TestUsageErrors(t *testing.T) {
	tok := map[string]string{envToken: "consumer-token-0123456789abcdefghijkl"}
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"no token", nil, nil, "no consumer token"},
		{"blank token", nil, map[string]string{envToken: "  "}, "no consumer token"},
		{"missing token file", []string{"-token-file", "/nonexistent/token"}, nil, "no such file"},
		{"control not a URL", []string{"-control", "10.0.1.20:8080"}, tok, "not an http(s) URL"},
		{"call without trunk", []string{"-call-to", "+919812345678"}, tok, "-call-to needs"},
		{"call parts without number", []string{"-call-trunk", "main"}, tok, "need -call-to"},
		{"zero timeout", []string{"-timeout", "0s"}, tok, "must be positive"},
		{"positional argument", []string{"extra"}, tok, "unexpected arguments"},
		{"unknown flag", []string{"-nope"}, tok, "flag provided but not defined"},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := run(context.Background(), tc.args, envOf(tc.env), &out, &errOut); code != exitUsage {
				t.Fatalf("exit %d, want %d", code, exitUsage)
			}
			if !strings.Contains(errOut.String(), tc.want) || out.Len() != 0 {
				t.Errorf("stderr %q, stdout %q", errOut.String(), out.String())
			}
		})
	}
}

// TestFirstFailureDecidesExitCode: with an unhealthy edge (draining) whose other checks
// also fail, the exit code is the health class, every check is still reported, and the
// token never appears in the output.
func TestFirstFailureDecidesExitCode(t *testing.T) {
	const token = "consumer-token-0123456789abcdefghijkl"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("X-Gossip-Boot-Id", "boot_01M9CQ0VHV6C0CWW247GST204T")
			_, _ = w.Write([]byte(`{"status":"draining","draining":true,"boot_id":"boot_01M9CQ0VHV6C0CWW247GST204T","version":"v1","started_at":"2026-12-08T10:15:30.123Z","drain":null}`))
		default:
			http.NotFound(w, r) // ops and auth checks fail too
		}
	}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-control", srv.URL, "-ops", srv.URL, "-json"},
		envOf(map[string]string{envToken: token}), &out, &errOut)
	if code != exitHealth {
		t.Fatalf("exit %d, want %d\n%s", code, exitHealth, out.String())
	}
	var r report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r.OK || r.ExitCode != exitHealth || len(r.Checks) != 4 || r.BootID == "" {
		t.Fatalf("report %+v", r)
	}
	for i, want := range []struct {
		name string
		code int
	}{{"health", exitHealth}, {"ops", exitOps}, {"auth", exitAuth}, {"trunks", exitTrunks}} {
		if c := r.Checks[i]; c.Name != want.name || c.OK || c.Code != want.code {
			t.Errorf("check %d %+v", i, c)
		}
	}
	if strings.Contains(out.String()+errOut.String(), token) {
		t.Error("output contains the token")
	}
}

func TestMetricFamilies(t *testing.T) {
	text := `# HELP sip_drain_state x
# TYPE sip_drain_state gauge
sip_drain_state{consumer="none"} 0
sip_calls_active{consumer="agency",direction="outbound"} 2
sip_calls_active{consumer="voice-core",direction="inbound"} 1
sip_rtp_jitter_seconds_bucket{consumer="agency",le="0.001"} 4
sip_rtp_jitter_seconds_sum{consumer="agency"} 0.1
go_goroutines 42
`
	f := metricFamilies(text)
	for _, want := range []string{"sip_drain_state", "sip_calls_active", "sip_rtp_jitter_seconds", "go_goroutines"} {
		if !f[want] {
			t.Errorf("missing %s in %v", want, f)
		}
	}
	if f["sip_trunk_up"] {
		t.Error("family without samples reported")
	}
	if got := sumSeries(text, "sip_calls_active"); got != 3 {
		t.Errorf("sum %v", got)
	}
}
