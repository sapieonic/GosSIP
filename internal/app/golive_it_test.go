package app

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// The go-live settings, end to end through the edge: the Session-Expires we ask for, the
// edge-wide destination allowlist, the per-trunk caller-id allowlist, readiness, the
// consumer CA and the start-up warnings.

// The configured Session-Expires is what outbound INVITEs ask for, so a trunk that honours
// session timers tears a leg down within it after the edge dies.
func TestSessionExpiresFromConfig(t *testing.T) {
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) { c.SessionExpires = 300 * time.Second }})
	e.tr.SetDefaultScript(simtrunk.RingForever())
	e.putTrunk(e.agencyCtl, "t1", e.trunkSpec())
	code, _, b := raw(t, e.agencyCtl, "POST", "/v1/calls", itDialReq(e.agency, "t1", "+919800000001", "a"), nil)
	if code != 201 {
		t.Fatalf("dial: %d %s", code, b)
	}
	id := callID(t, b)
	c, err := e.tr.WaitCall(itCtx(t, 5*time.Second), func(*simtrunk.Call) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	var se, minSE string
	for _, m := range c.Messages() {
		if m.Dir == simtrunk.DirIn && strings.HasPrefix(string(m.Raw), "INVITE ") {
			se, minSE = m.Header("Session-Expires"), m.Header("Min-SE")
			break
		}
	}
	if se != "300;refresher=uas" || minSE != "90" {
		t.Errorf("INVITE Session-Expires %q Min-SE %q, want 300;refresher=uas and 90", se, minSE)
	}
	raw(t, e.agencyCtl, "DELETE", "/v1/calls/"+id, nil, nil)
	if _, err := e.agency.WaitHangup(itCtx(t, 10*time.Second), id); err != nil {
		t.Fatal(err)
	}
}

// The edge-wide destination allowlist refuses a number the trunk alone would allow, with
// 403 destination_not_allowed and no INVITE; the trunk's caller-id allowlist refuses a
// from it does not list with 400 invalid_request, also before any INVITE.
func TestDialAllowlists(t *testing.T) {
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) { c.AllowedDestinationPrefixes = []string{"+91"} }})
	e.tr.SetDefaultScript(simtrunk.RingForever())
	spec := e.trunkSpec() // no allowed_prefixes: the trunk alone allows any number
	ids := []string{"+918045"}
	spec.AllowedCallerIds = &ids
	e.putTrunk(e.agencyCtl, "t1", spec)

	code, ec, b := raw(t, e.agencyCtl, "POST", "/v1/calls", itDialReq(e.agency, "t1", "+447700900123", "a"), nil)
	if pe := parseItErr(b); code != 403 || ec != "destination_not_allowed" || pe == nil ||
		pe.Details["number"] != "+447700900123" || len(pe.Details["allowed_prefixes"].([]any)) != 1 ||
		pe.Details["allowed_prefixes"].([]any)[0] != "+91" {
		t.Errorf("international number: %d %s", code, b)
	}
	req := itDialReq(e.agency, "t1", "+919800000001", "a")
	req.From = "+912261000000"
	code, ec, b = raw(t, e.agencyCtl, "POST", "/v1/calls", req, nil)
	if pe := parseItErr(b); code != 400 || ec != "invalid_request" || pe == nil ||
		pe.Details["field"] != "from" || pe.Details["problem"] != "caller_id_not_allowed" {
		t.Errorf("caller id outside allowed_caller_ids: %d %s", code, b)
	}
	if n := len(e.tr.Calls()); n != 0 {
		t.Fatalf("%d INVITEs sent for refused dials", n)
	}

	// Both allowed: the call goes out.
	code, _, b = raw(t, e.agencyCtl, "POST", "/v1/calls", itDialReq(e.agency, "t1", "+919800000001", "a"), nil)
	if code != 201 {
		t.Fatalf("allowed dial: %d %s", code, b)
	}
	id := callID(t, b)
	raw(t, e.agencyCtl, "DELETE", "/v1/calls/"+id, nil, nil)
	if _, err := e.agency.WaitHangup(itCtx(t, 10*time.Second), id); err != nil {
		t.Fatal(err)
	}
}

type readyBody struct {
	Ready  bool              `json:"ready"`
	Checks map[string]string `json:"checks"`
}

func getReady(t *testing.T, e *itEdge, query string) (int, readyBody) {
	t.Helper()
	res, err := http.Get(e.app.OpsURL() + "/readyz" + query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	var rb readyBody
	if err := json.Unmarshal(b, &rb); err != nil {
		t.Fatalf("/readyz body %q: %v", b, err)
	}
	if (res.StatusCode == http.StatusOK) != rb.Ready {
		t.Errorf("/readyz %d with ready %v", res.StatusCode, rb.Ready)
	}
	return res.StatusCode, rb
}

// /readyz is 200 only while SIP is listening, the spool is writable and the edge is not
// draining (and, when asked, enough trunks are stored); /healthz stays liveness only.
func TestReadyz(t *testing.T) {
	e := newITEdge(t, itConfig{})
	if code, rb := getReady(t, e, ""); code != 200 || rb.Checks["sip"] != "ok" || rb.Checks["spool"] != "ok" || rb.Checks["draining"] != "ok" {
		t.Fatalf("fresh edge: %d %+v", code, rb)
	}
	if code, rb := getReady(t, e, "?min_trunks=1"); code != 503 || !strings.Contains(rb.Checks["trunks"], "0 stored, want at least 1") {
		t.Errorf("no trunks with min_trunks=1: %d %+v", code, rb)
	}
	e.putTrunk(e.agencyCtl, "t1", e.trunkSpec())
	if code, rb := getReady(t, e, "?min_trunks=1"); code != 200 || rb.Checks["trunks"] != "ok" {
		t.Errorf("one trunk with min_trunks=1: %d %+v", code, rb)
	}
	if res, err := http.Get(e.app.OpsURL() + "/readyz?min_trunks=x"); err != nil || res.StatusCode != 400 {
		t.Errorf("bad min_trunks: %v %v", res, err)
	} else {
		_ = res.Body.Close()
	}

	// A spool that cannot be written (here: replaced by a file) is not ready.
	spool := e.cfg.SpoolDir
	moved := spool + ".moved"
	if err := os.Rename(spool, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spool, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, rb := getReady(t, e, ""); code != 503 || rb.Checks["spool"] == "ok" {
		t.Errorf("unwritable spool: %d %+v", code, rb)
	}
	_ = os.Remove(spool)
	if err := os.Rename(moved, spool); err != nil {
		t.Fatal(err)
	}
	if code, _ := getReady(t, e, ""); code != 200 {
		t.Errorf("spool restored: %d", code)
	}
	// No temporary file of the check is left behind: only the spool's own directories
	// (failed/ and, with the crash journal on, journal/).
	ents, _ := os.ReadDir(spool)
	var names []string
	for _, en := range ents {
		if en.IsDir() && (en.Name() == "failed" || en.Name() == "journal") {
			continue
		}
		names = append(names, en.Name())
	}
	if len(names) != 0 {
		t.Errorf("spool holds %v after readiness checks", names)
	}

	// Draining: not ready, but alive.
	e.app.Drain(time.Now().Add(time.Minute))
	if code, rb := getReady(t, e, ""); code != 503 || rb.Checks["draining"] != "draining" {
		t.Errorf("draining: %d %+v", code, rb)
	}
	res, err := http.Get(e.app.OpsURL() + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("/healthz while draining: %v %v", res, err)
	}
	_ = res.Body.Close()
	if !strings.Contains(e.scrape(), "sip_drain_state") {
		t.Error("/metrics no longer served next to /readyz")
	}
}

// syncLog is a log sink safe for concurrent writes.
type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncLog) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncLog) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// The configuration warnings (config.Config.Warnings) are logged at start-up.
func TestStartupWarnings(t *testing.T) {
	var logs syncLog
	newITEdge(t, itConfig{
		cfg: func(c *config.Config) {
			a := c.Consumers[itAgency]
			a.ReservedChannels, a.MaxChannels = 0, c.GlobalChannels
			c.Consumers[itAgency] = a
		},
		opts: func(o *Options) { o.Logger = slog.New(slog.NewTextHandler(&logs, nil)) },
	})
	for _, want := range []string{
		`level=WARN msg="GOSSIP_ALLOWED_DESTINATION_PREFIXES is empty`,
		`level=WARN msg="GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS is 0 and GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS equals GOSSIP_GLOBAL_CHANNELS (50): one consumer can take every channel`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "GOSSIP_CONSUMER_VOICE_CORE_RESERVED_CHANNELS") {
		t.Error("warning for a consumer with a reservation")
	}
}

// tlsConsumer is an https consumer endpoint with a certificate from a private CA, and
// that CA as a PEM file.
func tlsConsumer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "consumer-ca.pem")
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, pemData, 0o600); err != nil {
		t.Fatal(err)
	}
	return srv, ca
}

// egressGet sends one GET through the edge's consumer egress client built for cfg.
func egressGet(cfg config.Config, url string) error {
	a := &App{cfg: cfg, opts: Options{AllowLoopbackEgress: true}}
	if err := a.buildEgress(); err != nil {
		return err
	}
	res, err := a.egress.Get(url)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// GOSSIP_CONSUMER_CA_FILE makes the egress client (callbacks, offers, media WebSockets)
// trust a consumer certificate from a private CA; without it the same server is refused.
func TestEgressConsumerCAFile(t *testing.T) {
	srv, ca := tlsConsumer(t)
	if err := egressGet(config.Config{}, srv.URL); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("private CA trusted without GOSSIP_CONSUMER_CA_FILE: %v", err)
	}
	if err := egressGet(config.Config{ConsumerCAFile: ca}, srv.URL); err != nil {
		t.Fatalf("with GOSSIP_CONSUMER_CA_FILE: %v", err)
	}
	if err := egressGet(config.Config{ConsumerCAFile: filepath.Join(t.TempDir(), "missing.pem")}, srv.URL); err == nil {
		t.Fatal("a missing CA file builds an egress client")
	}
}

// The documented alternative, SSL_CERT_FILE, works with the egress client too (Go reads it
// once per process, so the check runs in a child process).
func TestEgressSSLCertFile(t *testing.T) {
	if url := os.Getenv("GOSSIP_TEST_EGRESS_URL"); url != "" {
		if err := egressGet(config.Config{}, url); err != nil {
			t.Fatalf("child: %v", err)
		}
		return
	}
	srv, ca := tlsConsumer(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestEgressSSLCertFile$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GOSSIP_TEST_EGRESS_URL="+srv.URL, "SSL_CERT_FILE="+ca, "SSL_CERT_DIR="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("egress with SSL_CERT_FILE: %v\n%s", err, out)
	}
	cmd = exec.Command(os.Args[0], "-test.run=^TestEgressSSLCertFile$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GOSSIP_TEST_EGRESS_URL="+srv.URL)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("egress trusted the private CA without SSL_CERT_FILE:\n%s", out)
	}
}
