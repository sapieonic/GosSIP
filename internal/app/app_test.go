package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/trunks"
)

var lo = netip.MustParseAddr("127.0.0.1")

const (
	adminTok  = "admin-token-0123456789abcdefghijklmnop"
	agencyTok = "agency-token-0123456789abcdefghijklmno"
)

// testHTTPMaxConnsPerIP is GOSSIP_HTTP_MAX_CONNS_PER_IP's default, the per-IP connection
// cap of the test app's control and ops servers.
const testHTTPMaxConnsPerIP = 256

func testConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		ExternalIP: lo, BindIP: lo,
		RTPPorts:    config.PortRange{Min: 46000, Max: 46099},
		ControlAddr: netip.AddrPortFrom(lo, 0), OpsAddr: netip.AddrPortFrom(lo, 0),
		HTTPMaxConns: 1024, HTTPMaxConnsPerIP: testHTTPMaxConnsPerIP,
		AdminToken: adminTok, GlobalChannels: 10,
		DialResponseTimeout: time.Second, OfferBudget: time.Second, DrainDeadline: time.Second,
		NoRTPTimeout: 5 * time.Second, SpoolDir: t.TempDir(), RecordingPresignTTL: time.Minute,
		RecordingMaxSpoolAge: time.Hour, AllowInsecureURLs: true,
		Consumers: map[core.ConsumerID]config.Consumer{"agency": {
			ID: "agency", Tokens: []core.Secret{agencyTok},
			CallbackSecrets: []core.Secret{"agency-secret-0123456789abcdefghijklmn"},
			CallbackURL:     "http://127.0.0.1:1/cb", AllowedURLPrefixes: []string{"http://127.0.0.1:1/"},
			MaxChannels: 10, CPS: 5,
		}},
	}
}

func testOptions() Options {
	return Options{
		ObjectStore: recording.NewMemStore(),
		TrunkGuard:  trunks.PublicGuard{}.AllowLoopbackForTests(),
		// Consumer services in these tests listen on 127.0.0.1.
		AllowLoopbackEgress: true,
	}
}

func do(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestStartStop(t *testing.T) {
	a, err := New(testConfig(t), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Error("second Start accepted")
	}
	if code, body := do(t, http.MethodGet, a.OpsURL()+"/healthz", "", ""); code != 200 || body != "ok\n" {
		t.Errorf("healthz %d %q", code, body)
	}
	if code, body := do(t, http.MethodGet, a.OpsURL()+"/metrics", "", ""); code != 200 || !strings.Contains(body, "sip_drain_state") {
		t.Errorf("metrics %d", code)
	}
	code, body := do(t, http.MethodGet, a.ControlURL()+"/v1/health", adminTok, "")
	if code != 200 || !strings.Contains(body, a.BootID()) || !strings.Contains(body, `"status":"ok"`) {
		t.Errorf("health %d %s", code, body)
	}
	trunk := fmt.Sprintf(`{"host":"127.0.0.1","port":5099,"transport":"udp","auth":{"mode":"ip"},` +
		`"number_format":"e164_plus","caller_id_header":"from","max_channels":2,"cps":1,"options":{"enabled":false}}`)
	if code, body := do(t, http.MethodPut, a.ControlURL()+"/v1/trunks/t1", agencyTok, trunk); code != http.StatusCreated {
		t.Fatalf("PUT trunk %d %s", code, body)
	}
	if code, _ := do(t, http.MethodGet, a.ControlURL()+"/v1/trunks/t1", agencyTok, ""); code != 200 {
		t.Errorf("GET trunk %d", code)
	}
	if !a.SIPAddr("UDP").IsValid() || a.SIPAddr("UDP").Port() == 0 {
		t.Errorf("SIP addr %v", a.SIPAddr("UDP"))
	}

	start := time.Now()
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Stop took %s", d)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Errorf("second Stop: %v", err)
	}
	<-a.Stopped()
	if _, err := net.Dial("tcp", strings.TrimPrefix(a.ControlURL(), "http://")); err == nil {
		t.Error("control API still listening")
	}
}

// Stop without Start releases what New bound, so the same ports can be bound again.
func TestStopWithoutStartReleases(t *testing.T) {
	cfg := testConfig(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ControlAddr = netip.MustParseAddrPort(l.Addr().String())
	_ = l.Close()
	for range 2 {
		a, err := New(cfg, testOptions())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNewFailsOnBadClip(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClipsDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg.ClipsDir, "broken.wav"), []byte("not a wav"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, testOptions()); err == nil || !strings.Contains(err.Error(), "clips") {
		t.Fatalf("err %v", err)
	}
	// The ports New had bound are released again.
	a, err := New(testConfig(t), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Stop(context.Background())
}

func TestTrunkErrorMapping(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code core.ErrorCode
		det  map[string]any
	}{
		{"validation", &trunks.ValidationError{Fields: []*trunks.FieldError{{Field: "port", Problem: "maximum", Message: "port too big"}}},
			core.ErrInvalidRequest, map[string]any{"field": "port", "problem": "maximum"}},
		{"in use", &trunks.InUseError{DIDCount: 3}, core.ErrConflict, map[string]any{"did_count": 3}},
		{"not found", fmt.Errorf("x: %w", trunks.ErrNotFound), core.ErrNotFound, map[string]any{"resource": "trunk", "id": "t1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ce *control.Error
			if !errors.As(trunkError(tc.err, "t1"), &ce) || ce.Code != tc.code || fmt.Sprint(ce.Details) != fmt.Sprint(tc.det) {
				t.Fatalf("%+v", ce)
			}
		})
	}
	other := errors.New("boom")
	if got := trunkError(other, "t1"); !errors.Is(got, other) || got.Error() != other.Error() {
		t.Error("unknown error rewritten")
	}
}

func TestDIDErrorMapping(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code core.ErrorCode
		det  map[string]any
	}{
		{"owned", dids.ErrOwnedByOther, core.ErrDIDOwnedByOtherConsumer, map[string]any{"number": "+918000000001"}},
		{"trunk", dids.ErrTrunkNotFound, core.ErrNotFound, map[string]any{"resource": "trunk", "id": "t9"}},
		{"validation", &dids.ValidationError{Fields: []*dids.FieldError{{Field: "offer_url", Problem: "pattern", Message: "bad"}}},
			core.ErrInvalidRequest, map[string]any{"field": "offer_url", "problem": "pattern"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ce *control.Error
			if !errors.As(didError(tc.err, "+918000000001", "t9"), &ce) || ce.Code != tc.code || fmt.Sprint(ce.Details) != fmt.Sprint(tc.det) {
				t.Fatalf("%+v", ce)
			}
		})
	}
}
