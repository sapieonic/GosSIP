package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

// fakeEdge serves /v1/health with the trunk states returned by trunks (called once per
// request), and the ops endpoints with readyz as the /readyz status.
func fakeEdge(t *testing.T, readyz int, trunks func() string) *httptest.Server {
	t.Helper()
	const boot = "boot_01M9CQ0VHV6C0CWW247GST204T"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("X-Gossip-Boot-Id", boot)
			list := ""
			if r.Header.Get("Authorization") != "" {
				list = `,"trunks":[` + trunks() + `]`
			}
			_, _ = w.Write([]byte(`{"status":"ok","draining":false,"boot_id":"` + boot + `","version":"v1","started_at":"2026-12-08T10:15:30.123Z","drain":null` + list + `}`))
		case "/v1/trunks":
			if r.Header.Get("Authorization") != "Bearer consumer-token-0123456789abcdefghijkl" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"` + codeUnauthorised + `"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
		case "/healthz":
			_, _ = w.Write([]byte("ok\n"))
		case "/readyz":
			w.WriteHeader(readyz)
			_, _ = w.Write([]byte(`{"ready":false,"checks":{"spool":"not writable: read-only file system"}}`))
		case "/metrics":
			_, _ = w.Write([]byte("sip_drain_state 0\nsip_recording_spool_files 0\nsip_recording_spool_bytes 0\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func trunkJSON(id, state, reg string) string {
	return `{"consumer":"agency","id":"` + id + `","state":"` + state + `","registration_state":"` + reg + `","last_checked_at":null,"active_channels":0}`
}

// TestReadyzFailsOps: an edge that is alive but not ready (here: spool not writable) fails
// the ops check with the readiness detail.
func TestReadyzFailsOps(t *testing.T) {
	srv := fakeEdge(t, http.StatusServiceUnavailable, func() string { return "" })
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-control", srv.URL, "-ops", srv.URL},
		envOf(map[string]string{envToken: "consumer-token-0123456789abcdefghijkl"}), &out, &errOut)
	if code != exitOps || !strings.Contains(out.String(), "GET /readyz: HTTP 503 {") ||
		!strings.Contains(out.String(), "spool") {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errOut.String())
	}
	srv = fakeEdge(t, http.StatusOK, func() string { return "" })
	out.Reset()
	if code := run(context.Background(), []string{"-control", srv.URL, "-ops", srv.URL},
		envOf(map[string]string{envToken: "consumer-token-0123456789abcdefghijkl"}), &out, &errOut); code != exitOK {
		t.Fatalf("ready edge: exit %d\n%s", code, out.String())
	}
}

// TestWaitTrunksUp: without -wait-trunks-up a trunk still unknown passes; with it the
// check polls until the trunk is up and registered, and fails if it never gets there.
func TestWaitTrunksUp(t *testing.T) {
	var mu sync.Mutex
	polls := 0
	srv := fakeEdge(t, http.StatusOK, func() string {
		mu.Lock()
		defer mu.Unlock()
		polls++
		switch {
		case polls < 3:
			return trunkJSON("main", "unknown", "registering") + "," + trunkJSON("never", "up", "disabled")
		case polls < 5:
			return trunkJSON("main", "up", "registering") + "," + trunkJSON("never", "up", "disabled")
		default:
			return trunkJSON("main", "up", "registered") + "," + trunkJSON("never", "up", "disabled")
		}
	})
	env := envOf(map[string]string{envToken: "consumer-token-0123456789abcdefghijkl"})
	base := []string{"-control", srv.URL, "-ops", srv.URL, "-json"}
	runJSON := func(args ...string) (int, report) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(context.Background(), append(append([]string{}, base...), args...), env, &out, &errOut)
		var r report
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatalf("%v: %s %s", err, out.String(), errOut.String())
		}
		return code, r
	}
	// No wait: unknown passes on the first poll.
	if code, r := runJSON(); code != exitOK {
		t.Fatalf("no wait: exit %d %+v", code, r)
	}
	// Wait: polls until up and registered (polls 2, 3, 4, 5 here).
	mu.Lock()
	polls = 1
	mu.Unlock()
	pollInterval := "-wait-trunks-up=10s"
	code, r := runJSON(pollInterval)
	mu.Lock()
	n := polls
	mu.Unlock()
	if code != exitOK || n != 5 {
		t.Fatalf("wait: exit %d after %d polls: %+v", code, n, r.Checks)
	}

	// A trunk that never comes up fails once the wait is over.
	srv2 := fakeEdge(t, http.StatusOK, func() string { return trunkJSON("main", "unknown", "disabled") })
	var out, errOut bytes.Buffer
	start := time.Now()
	code = run(context.Background(), []string{"-control", srv2.URL, "-ops", srv2.URL, "-wait-trunks-up", "1500ms"}, env, &out, &errOut)
	if code != exitTrunks || !strings.Contains(out.String(), "agency/main still unknown (registration disabled) after 1.5s") {
		t.Fatalf("never up: exit %d\n%s", code, out.String())
	}
	if d := time.Since(start); d < 1500*time.Millisecond || d > 10*time.Second {
		t.Errorf("waited %v for -wait-trunks-up 1500ms", d)
	}
}

func TestVersionFlag(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-version"}, envOf(nil), &out, &errOut); code != exitOK ||
		out.String() != "gossip-smoke "+version+"\n" {
		t.Fatalf("exit %d stdout %q stderr %q", code, out.String(), errOut.String())
	}
}
