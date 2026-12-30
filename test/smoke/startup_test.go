//go:build smoke

package smoke

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
)

// TestStartupOpsAndAuth starts the binary with a full development configuration and
// checks it from the outside: JSON start-up logs without secret values, /healthz and
// /metrics on the ops address (and not on the control address), the public, consumer and
// admin views of GET /v1/health with X-Gossip-Boot-Id, refusal of missing, wrong and
// misplaced tokens, a loopback trunk accepted only through the development override, and
// an idle SIGTERM that exits 0 at once.
func TestStartupOpsAndAuth(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p, ready := startEdge(t, e)

	// --- Start-up logs.
	boot := ready.Str("boot_id")
	if !strings.HasPrefix(boot, "boot_") || ready.Str("control_url") != e.control || ready.Str("ops_url") != e.ops {
		t.Errorf("ready line %v", ready)
	}
	starting, ok := p.findLog(func(l logLine) bool { return l.Msg() == "starting" })
	if !ok || starting.Str("version") != smokeVersion || starting.Str("external_ip") != "127.0.0.1" {
		t.Errorf("starting line %v", starting)
	}
	for _, l := range p.logs() {
		if l.Str("time") == "" || l.Level() == "" || l.Msg() == "" {
			t.Errorf("log line without time, level or msg: %v", l)
		}
		// Every line carries the stamped build version, so stdout shipped by a host agent can
		// be filtered by release like the OTLP records (service.version).
		if l.Str("version") != smokeVersion {
			t.Errorf("log line without version %s: %v", smokeVersion, l)
		}
		if l.Level() == "ERROR" {
			t.Errorf("error at start-up: %v", l)
		}
	}
	for _, want := range []string{"GOSSIP_ALLOW_INSECURE_URLS", "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP",
		"GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS", "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS"} {
		if _, ok := p.findLog(func(l logLine) bool { return l.Level() == "WARN" && strings.HasPrefix(l.Msg(), want+" is set") }); !ok {
			t.Errorf("no start-up warning for %s", want)
		}
	}

	// --- Ops endpoint.
	if code, _, _ := get(t, e.ops+"/healthz", ""); code != http.StatusOK {
		t.Errorf("/healthz %d", code)
	}
	if code, _, body := get(t, e.ops+"/readyz", ""); code != http.StatusOK || !strings.Contains(string(body), `"ready":true`) {
		t.Errorf("/readyz %d %s", code, body)
	}
	m := metrics(t, e)
	for _, fam := range []string{"sip_drain_state", "go_goroutines"} {
		if !strings.Contains(m, "\n"+fam) && !strings.HasPrefix(m, fam) {
			t.Errorf("/metrics lacks %s", fam)
		}
	}
	if v := metricValue(m, "gossip_build_info", `version="`+smokeVersion+`"`); v != 1 {
		t.Errorf("gossip_build_info{version=%q} = %v", smokeVersion, v)
	}
	if v := metricValue(m, "sip_drain_state"); v != 0 {
		t.Errorf("sip_drain_state = %v", v)
	}
	if code, _, _ := get(t, e.control+"/metrics", ""); code == http.StatusOK {
		t.Error("/metrics served on the control address")
	}

	// --- Every consumer is told once that this process started, with the boot id of the
	// ready line (edge-started, ADR 0044).
	for _, fc := range []*fakeconsumer.Consumer{e.agency, e.voice} {
		if _, err := fc.WaitEdgeStart(ctxT(t, 5*time.Second), boot); err != nil {
			t.Errorf("%s: %v", fc.ID(), err)
		}
	}

	// --- Trunks: one per consumer on the simulated trunk (loopback, development override).
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "a1", trunkSpec(tr, true))
	putTrunk(t, e.voiceCtl(), "v1", trunkSpec(tr, false))
	// Trunk passwords are secrets too: never logged.
	digest := trunkSpec(tr, false)
	digest.Auth = api.TrunkAuthInput{Mode: "digest", Username: ptr("agency_7731"), Password: ptr(trunkPassword)}
	putTrunk(t, e.agencyCtl(), "digest", digest)
	if res, err := e.agencyCtl().DeleteTrunk(context.Background(), "digest"); err != nil || res.StatusCode() != http.StatusNoContent {
		t.Fatalf("DELETE trunk: %v %v", err, res)
	}
	res, err := e.agencyCtl().CheckTrunk(context.Background(), "a1")
	if err != nil || res.StatusCode() != http.StatusOK {
		t.Fatalf("check trunk: %v %v", err, res)
	}

	// --- Health views.
	code, hdr, pub := health(t, e, "")
	if code != http.StatusOK || pub.BootId != boot || hdr.Get("X-Gossip-Boot-Id") != boot ||
		pub.Status != "ok" || pub.Draining || pub.Trunks != nil || pub.Version != smokeVersion {
		t.Errorf("public health %d %v %+v", code, hdr, pub)
	}
	trunkIDs := func(token string) []string {
		code, hdr, h := health(t, e, token)
		if code != http.StatusOK || hdr.Get("X-Gossip-Boot-Id") != boot || h.Trunks == nil {
			t.Fatalf("health %d %v %+v", code, hdr, h)
		}
		var out []string
		for _, th := range *h.Trunks {
			out = append(out, fmt.Sprintf("%s/%s/%s", th.Consumer, th.Id, th.State))
		}
		slices.Sort(out)
		return out
	}
	if got := trunkIDs(e.agency.Token()); !slices.Equal(got, []string{"agency/a1/up"}) {
		t.Errorf("agency health trunks %v", got)
	}
	if got := trunkIDs(e.voice.Token()); !slices.Equal(got, []string{"voice-core/v1/unknown"}) {
		t.Errorf("voice-core health trunks %v", got)
	}
	if got := trunkIDs(adminTok); !slices.Equal(got, []string{"agency/a1/up", "voice-core/v1/unknown"}) {
		t.Errorf("admin health trunks %v", got)
	}

	// --- Control API authentication.
	wrong := "gtk_smoke_not_a_real_token_0123456789abcdefgh"
	for _, tc := range []struct {
		name, method, path, token string
		want                      int
	}{
		{"no token", http.MethodGet, "/v1/trunks", "", http.StatusUnauthorized},
		{"wrong token", http.MethodGet, "/v1/trunks", wrong, http.StatusUnauthorized},
		{"wrong token on health", http.MethodGet, "/v1/health", wrong, http.StatusUnauthorized},
		{"other consumer's trunk", http.MethodGet, "/v1/trunks/v1", e.agency.Token(), http.StatusNotFound},
		{"consumer token on admin drain", http.MethodPost, "/v1/admin/drain", e.agency.Token(), http.StatusUnauthorized},
		{"no token on admin drain", http.MethodPost, "/v1/admin/drain", "", http.StatusUnauthorized},
		{"admin token on a consumer route", http.MethodGet, "/v1/trunks", adminTok, http.StatusUnauthorized},
	} {
		req, err := http.NewRequestWithContext(context.Background(), tc.method, e.control+tc.path, strings.NewReader(`{"deadline_s":1}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		res, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&body)
		_ = res.Body.Close()
		if res.StatusCode != tc.want || body.Error.Code == "" {
			t.Errorf("%s: %d %q, want %d", tc.name, res.StatusCode, body.Error.Code, tc.want)
		}
	}
	if _, _, h := health(t, e, ""); h.Draining {
		t.Fatal("a refused drain request started a drain")
	}
	if v := metricValue(metrics(t, e), "sip_control_auth_failures_total"); v < 1 {
		t.Errorf("sip_control_auth_failures_total = %v", v)
	}

	// --- Idle SIGTERM: exit 0 promptly, logging the drain and the stop.
	start := time.Now()
	p.signal(sigterm)
	if code := p.wait(20 * time.Second); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("idle shutdown took %v", d)
	}
	for _, msg := range []string{"shutdown requested; draining", "stopped"} {
		if _, ok := p.findLog(func(l logLine) bool { return l.Msg() == msg }); !ok {
			t.Errorf("no %q log", msg)
		}
	}
	p.checkNoSecrets(append(e.secrets(), trunkPassword))
	if s := p.stderr.String(); s != "" {
		t.Errorf("stderr not empty: %s", s)
	}
}

const trunkPassword = "smoke-trunk-password-0123456789"

// TestProductionGuardsByDefault: without the development overrides, the binary refuses a
// loopback trunk host (the SSRF guard, ADR 0007) even with a private external address.
func TestProductionGuardsByDefault(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	delete(e.vars, "GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS")
	delete(e.vars, "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS")
	p, _ := startEdge(t, e)
	tr := newTrunk(t)
	res, err := e.agencyCtl().PutTrunk(context.Background(), "a1", trunkSpec(tr, false))
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode() != http.StatusUnprocessableEntity || !strings.Contains(string(res.Body), "invalid_trunk_host") ||
		!strings.Contains(string(res.Body), "loopback") {
		t.Errorf("PUT loopback trunk: %d %s", res.StatusCode(), res.Body)
	}
	p.signal(sigterm)
	if code := p.wait(20 * time.Second); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

// TestBadConfiguration: each class of bad configuration stops the binary before it binds
// anything, with exit code 2 and a message naming the variable, and never echoes a secret.
func TestBadConfiguration(t *testing.T) {
	t.Parallel()
	bin := gossipBinary(t)
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	shortSecret := "short-secret-123"
	cases := []struct {
		name  string
		edit  func(v map[string]string)
		names []string // variables the message must name
	}{
		{"external ip missing", func(v map[string]string) { delete(v, "GOSSIP_EXTERNAL_IP") }, []string{"GOSSIP_EXTERNAL_IP"}},
		{"loopback external ip without override", func(v map[string]string) { delete(v, "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP") },
			[]string{"GOSSIP_EXTERNAL_IP", "GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS", "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS",
				"GOSSIP_ALLOW_INSECURE_URLS"}},
		{"external ip not an address", func(v map[string]string) { v["GOSSIP_EXTERNAL_IP"] = "gossip.example" }, []string{"GOSSIP_EXTERNAL_IP"}},
		{"admin token too short", func(v map[string]string) { v["GOSSIP_ADMIN_TOKEN"] = shortSecret }, []string{"GOSSIP_ADMIN_TOKEN"}},
		{"consumer token missing", func(v map[string]string) { delete(v, "GOSSIP_CONSUMER_AGENCY_TOKENS") }, []string{"GOSSIP_CONSUMER_AGENCY_TOKENS"}},
		{"callback secret too short", func(v map[string]string) { v["GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS"] = shortSecret },
			[]string{"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS"}},
		{"token shared by two consumers", func(v map[string]string) {
			v["GOSSIP_CONSUMER_VOICE_CORE_TOKENS"] = v["GOSSIP_CONSUMER_AGENCY_TOKENS"]
		}, []string{"GOSSIP_CONSUMER_VOICE_CORE_TOKENS"}},
		{"bad consumer id", func(v map[string]string) { v["GOSSIP_CONSUMERS"] = "agency,Voice_Core" }, []string{"GOSSIP_CONSUMERS"}},
		{"http callback without insecure override", func(v map[string]string) { delete(v, "GOSSIP_ALLOW_INSECURE_URLS") },
			[]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL", "GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES"}},
		{"token and token file both set", func(v map[string]string) { v["GOSSIP_CONSUMER_AGENCY_TOKENS_FILE"] = "/dev/null" },
			[]string{"GOSSIP_CONSUMER_AGENCY_TOKENS"}},
		{"insecure urls on a production edge", func(v map[string]string) {
			delete(v, "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP")
			delete(v, "GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS")
			delete(v, "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS")
			v["GOSSIP_EXTERNAL_IP"] = "203.0.113.10"
		}, []string{"GOSSIP_ALLOW_INSECURE_URLS"}},
		{"rtp range too small", func(v map[string]string) { v["GOSSIP_RTP_PORTS"] = "18000-18009" }, []string{"GOSSIP_RTP_PORTS"}},
		{"sip port inside rtp range", func(v map[string]string) {
			v["GOSSIP_RTP_PORTS"] = "18000-18039"
			v["GOSSIP_SIP_UDP_PORT"] = "18010"
		}, []string{"GOSSIP_SIP_UDP_PORT"}},
		{"public control address", func(v map[string]string) { v["GOSSIP_CONTROL_ADDR"] = "8.8.8.8:8080" }, []string{"GOSSIP_CONTROL_ADDR"}},
		{"ops address equals control", func(v map[string]string) { v["GOSSIP_OPS_ADDR"] = v["GOSSIP_CONTROL_ADDR"] }, []string{"GOSSIP_OPS_ADDR"}},
		{"reservations exceed channels", func(v map[string]string) { v["GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS"] = "9" },
			[]string{"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS"}},
		{"recording bucket without region", func(v map[string]string) { delete(v, "GOSSIP_CONSUMER_AGENCY_RECORDING_REGION") },
			[]string{"GOSSIP_CONSUMER_AGENCY_RECORDING_REGION"}},
		{"drain deadline too long", func(v map[string]string) { v["GOSSIP_DRAIN_DEADLINE"] = "200000s" }, []string{"GOSSIP_DRAIN_DEADLINE"}},
		{"bad duration", func(v map[string]string) { v["GOSSIP_NO_RTP_TIMEOUT"] = "soon" }, []string{"GOSSIP_NO_RTP_TIMEOUT"}},
		{"bad log level", func(v map[string]string) { v["GOSSIP_LOG_LEVEL"] = "loud" }, []string{"GOSSIP_LOG_LEVEL"}},
		{"clips dir missing", func(v map[string]string) { v["GOSSIP_CLIPS_DIR"] = missingDir }, []string{"GOSSIP_CLIPS_DIR"}},
		{"private trunk hosts on a production edge", func(v map[string]string) {
			v["GOSSIP_EXTERNAL_IP"] = "203.0.113.10"
			delete(v, "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP")
			delete(v, "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS")
		}, []string{"GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS"}},
	}
	for _, tc := range cases {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			tc.edit(e.vars)
			start := time.Now()
			p := startBinary(t, "gossip", bin, processEnv(t, e.vars))
			if code := p.wait(20 * time.Second); code != 2 {
				t.Fatalf("exit code %d, want 2\nstderr: %s", code, p.stderr.String())
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("refusal took %v", d)
			}
			msg := p.stderr.String()
			if !strings.HasPrefix(msg, "gossip: invalid configuration:\n") {
				t.Errorf("stderr %q", msg)
			}
			for _, name := range tc.names {
				if !strings.Contains(msg, "\n"+name+": ") {
					t.Errorf("message does not name %s:\n%s", name, msg)
				}
			}
			if out := p.stdout.String(); out != "" {
				t.Errorf("stdout not empty: %s", out)
			}
			p.checkNoSecrets(append(e.secrets(), shortSecret))
			// Nothing was bound: the control port is still free.
			ln, err := net.Listen("tcp", strings.TrimPrefix(e.control, "http://"))
			if err != nil {
				t.Errorf("control port taken after a refused start: %v", err)
			} else {
				_ = ln.Close()
			}
		})
	}
}

// TestPortInUse: a listening address already taken stops the binary cleanly with exit
// code 1 and an error log naming the listener; nothing is left running.
func TestPortInUse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		take func(t *testing.T, e *edgeEnv) func()
		want string
	}{
		{"control", func(t *testing.T, e *edgeEnv) func() {
			ln, err := net.Listen("tcp", e.vars["GOSSIP_CONTROL_ADDR"])
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = ln.Close() }
		}, "control listener"},
		{"ops", func(t *testing.T, e *edgeEnv) func() {
			ln, err := net.Listen("tcp", e.vars["GOSSIP_OPS_ADDR"])
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = ln.Close() }
		}, "ops listener"},
		{"sip_udp", func(t *testing.T, e *edgeEnv) func() {
			pc, err := net.ListenPacket("udp", e.sipAddr)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = pc.Close() }
		}, e2eAddrPlaceholder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			release := tc.take(t, e)
			defer release()
			p := startBinary(t, "gossip", gossipBinary(t), processEnv(t, e.vars))
			if code := p.wait(20 * time.Second); code != 1 {
				t.Fatalf("exit code %d, want 1", code)
			}
			l, ok := p.findLog(func(l logLine) bool { return l.Msg() == "cannot build the service" })
			want := tc.want
			if want == e2eAddrPlaceholder {
				want = e.sipAddr
			}
			if !ok || l.Level() != "ERROR" || !strings.Contains(l.Str("error"), want) ||
				!strings.Contains(l.Str("error"), "address already in use") {
				t.Errorf("error log %v, want one naming %q", l, want)
			}
			if _, ok := p.findLog(func(l logLine) bool { return l.Msg() == "ready" }); ok {
				t.Error("logged ready")
			}
			p.checkNoSecrets(e.secrets())
		})
	}
}

// e2eAddrPlaceholder stands for the case's SIP address in TestPortInUse.
const e2eAddrPlaceholder = "<sip address>"
