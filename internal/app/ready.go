package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"github.com/sapieonic/gossip/internal/sip"
)

// opsHandler serves the ops endpoint: /metrics and /healthz (liveness) from telemetry, and
// /readyz (readiness).
func (a *App) opsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", a.readyz)
	mux.Handle("/", a.metrics.Handler())
	return mux
}

// readiness is the body of /readyz.
type readiness struct {
	Ready bool `json:"ready"`
	// Checks maps each check (sip, spool, draining, and trunks when asked) to "ok" or why
	// it fails.
	Checks map[string]string `json:"checks"`
}

// readyz answers 200 when the edge can take new calls: both SIP listeners are bound and
// serving, the recording spool directory is writable, the edge is not draining and, with
// ?min_trunks=N, at least N trunks (of any consumer) are stored. Otherwise 503, so an
// orchestrator or load balancer stops sending new work. /healthz stays a liveness check:
// a draining edge is alive and must not be restarted.
func (a *App) readyz(w http.ResponseWriter, r *http.Request) {
	minTrunks := 0
	if v := r.URL.Query().Get("min_trunks"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			http.Error(w, "min_trunks must be a non-negative integer", http.StatusBadRequest)
			return
		}
		minTrunks = n
	}
	res := readiness{Ready: true, Checks: map[string]string{}}
	set := func(name, problem string) {
		if problem == "" {
			res.Checks[name] = "ok"
			return
		}
		res.Checks[name] = problem
		res.Ready = false
	}
	set("sip", a.sipProblem())
	set("spool", spoolProblem(a.cfg.SpoolDir))
	draining := ""
	if a.calls.Draining() {
		draining = "draining"
	}
	set("draining", draining)
	if minTrunks > 0 {
		problem := ""
		if n := len(a.trunks.All()); n < minTrunks {
			problem = fmt.Sprintf("%d stored, want at least %d", n, minTrunks)
		}
		set("trunks", problem)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !res.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(res)
}

// sipProblem reports why SIP is not serving, or "".
func (a *App) sipProblem() string {
	a.stateMu.Lock()
	started := a.started
	a.stateMu.Unlock()
	if !started {
		return "not started"
	}
	select {
	case <-a.stackCtx.Done():
		return "stopped"
	default:
	}
	for _, t := range []sip.Transport{sip.UDP, sip.TCP} {
		if !a.stack.LocalAddr(t).IsValid() {
			return "no " + t.Network() + " listener"
		}
	}
	return ""
}

// spoolProblem reports why a file cannot be created and written in dir, or "". The
// probe file is removed at once; the spool scan ignores its name.
func spoolProblem(dir string) string {
	f, err := os.CreateTemp(dir, ".readyz-*")
	if err != nil {
		return "not writable: " + err.Error()
	}
	_, werr := f.Write([]byte{0})
	cerr := f.Close()
	_ = os.Remove(f.Name())
	if werr != nil {
		return "not writable: " + werr.Error()
	}
	if cerr != nil {
		return "not writable: " + cerr.Error()
	}
	return ""
}
