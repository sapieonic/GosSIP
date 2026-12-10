//go:build smoke

package smoke

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk"
)

var (
	smokeOnce sync.Once
	smokePath string
	smokeErr  error
)

// smokeBinary builds ./cmd/gossip-smoke once per test run.
func smokeBinary(t testing.TB) string {
	return buildOnce(t, &smokeOnce, &smokePath, &smokeErr, "github.com/sapieonic/gossip/cmd/gossip-smoke", "gossip-smoke")
}

// smokeReport is the -json output of gossip-smoke.
type smokeReport struct {
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	BootID   string `json:"boot_id"`
	Version  string `json:"version"`
	Checks   []struct {
		Name   string         `json:"name"`
		OK     bool           `json:"ok"`
		Code   int            `json:"exit_code"`
		Detail string         `json:"detail"`
		Data   map[string]any `json:"data"`
	} `json:"checks"`
}

func (r smokeReport) check(name string) (ok bool, detail string, data map[string]any) {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.OK, c.Detail, c.Data
		}
	}
	return false, "<no such check>", nil
}

// runSmoke runs gossip-smoke with the consumer token in its environment and returns its
// exit code, stdout and stderr.
func runSmoke(t testing.TB, token string, args ...string) (int, string, string) {
	t.Helper()
	env := []string{"PATH=" + os.Getenv("PATH")}
	if token != "" {
		env = append(env, "GOSSIP_SMOKE_TOKEN="+token)
	}
	p := startBinary(t, "gossip-smoke", smokeBinary(t), env, args...)
	code := p.wait(2 * time.Minute)
	return code, p.stdout.String(), p.stderr.String()
}

// runSmokeJSON runs gossip-smoke -json and decodes its report.
func runSmokeJSON(t testing.TB, token string, args ...string) (int, smokeReport) {
	t.Helper()
	code, out, errOut := runSmoke(t, token, append([]string{"-json"}, args...)...)
	var r smokeReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("gossip-smoke -json output: %v\n%s\nstderr: %s", err, out, errOut)
	}
	if r.ExitCode != code || r.OK != (code == 0) {
		t.Errorf("report exit_code %d ok %v, process exit code %d", r.ExitCode, r.OK, code)
	}
	return code, r
}

// TestSmokeCheckAgainstBinary runs the post-deploy checker cmd/gossip-smoke against the
// real binary: a healthy edge passes every check (text and JSON output, trunk states,
// optional test call), and each failure class gets its own exit code.
func TestSmokeCheckAgainstBinary(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p, ready := startEdge(t, e)
	boot := ready.Str("boot_id")
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, true))
	if res, err := e.agencyCtl().CheckTrunk(context.Background(), "carrier"); err != nil || res.StatusCode() != http.StatusOK {
		t.Fatalf("check: %v %v", err, res)
	}
	putTrunk(t, e.voiceCtl(), "voice-carrier", trunkSpec(tr, false))
	base := []string{"-control", e.control, "-ops", e.ops, "-timeout", "5s"}
	tok := e.agency.Token()
	with := func(extra ...string) []string { return append(append([]string(nil), base...), extra...) }

	t.Run("healthy_text", func(t *testing.T) {
		code, out, errOut := runSmoke(t, tok, with("-expect-version", smokeVersion, "-expect-trunks", "carrier")...)
		if code != 0 {
			t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
		}
		for _, want := range []string{"PASS health", "PASS ops", "PASS auth", "PASS trunks", "agency/carrier up (registration disabled",
			boot, "OK all checks passed"} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		if strings.Contains(out+errOut, tok) {
			t.Error("output contains the token")
		}
	})

	// -version prints the stamped version; -wait-trunks-up waits for the trunk the probes
	// have found up (and fails at once for none, as there is nothing to wait for).
	t.Run("version_and_wait_trunks_up", func(t *testing.T) {
		code, out, errOut := runSmoke(t, tok, "-version")
		if code != 0 || strings.TrimSpace(out) != "gossip-smoke "+smokeVersion {
			t.Fatalf("-version: exit %d %q %q", code, out, errOut)
		}
		code, r := runSmokeJSON(t, tok, with("-expect-trunks", "carrier", "-wait-trunks-up", "20s")...)
		if ok, detail, _ := r.check("trunks"); code != 0 || !ok || !strings.Contains(detail, "agency/carrier up") {
			t.Fatalf("-wait-trunks-up: exit %d %v %q", code, ok, detail)
		}
		if ok, detail, _ := r.check("ops"); !ok || !strings.Contains(detail, "/readyz ok") {
			t.Errorf("ops %v %q", ok, detail)
		}
	})

	t.Run("healthy_json_admin_view", func(t *testing.T) {
		dir := t.TempDir()
		adminFile := filepath.Join(dir, "admin")
		if err := os.WriteFile(adminFile, []byte(adminTok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, r := runSmokeJSON(t, tok, with("-admin-token-file", adminFile)...)
		if code != 0 || r.BootID != boot || r.Version != smokeVersion || len(r.Checks) != 4 {
			t.Fatalf("exit %d report %+v", code, r)
		}
		_, _, data := r.check("trunks")
		rows, _ := data["trunks"].([]any)
		if data["view"] != "admin" || len(rows) != 2 {
			t.Errorf("trunks %v", data)
		}
	})

	t.Run("test_call", func(t *testing.T) {
		const number = "+919812300041"
		tr.SetScript(number, answered(0))
		code, r := runSmokeJSON(t, tok, with("-call-to", number, "-call-from", fromNum, "-call-trunk", "carrier",
			"-call-stream-url", e.agency.StreamURL("smoke-call"), "-call-hold", "1s", "-call-timeout", "20s")...)
		ok, detail, data := r.check("call")
		if code != 0 || !ok || data["status"] != "completed" || data["answered"] != true {
			t.Fatalf("exit %d call %v %s %v", code, ok, detail, data)
		}
		id, _ := data["call_id"].(string)
		h := hangup(t, e.agency, id, "completed", "", "local")
		if h.String("client_ref") != "gossip-smoke" {
			t.Errorf("hangup %s", h.Body)
		}
		tc := waitTrunkCall(t, tr, number)
		if st := tc.State(); !st.Answered {
			t.Errorf("trunk call %+v", st)
		}
	})

	t.Run("failure_classes", func(t *testing.T) {
		closed := fmt.Sprintf("http://127.0.0.1:%d", freeTCPPort(t))
		const busy = "+919812300042"
		tr.SetScript(busy, simtrunk.Reject(486, 17))
		for _, tc := range []struct {
			name  string
			token string
			args  []string
			code  int
			check string
		}{
			{"control unreachable", tok, []string{"-control", closed, "-ops", e.ops}, 10, "health"},
			{"wrong version", tok, with("-expect-version", "v9.9.9"), 10, "health"},
			{"boot id unchanged", tok, with("-previous-boot-id", boot), 10, "health"},
			{"ops unreachable", tok, []string{"-control", e.control, "-ops", closed}, 11, "ops"},
			{"metric family missing", tok, with("-metrics", "sip_drain_state,sip_no_such_family"), 11, "ops"},
			{"token refused", "gtk_smoke_wrong_token_0123456789abcdefghijklmn", base, 12, "auth"},
			{"expected trunk missing", tok, with("-expect-trunks", "carrier,backup"), 13, "trunks"},
			{"call refused", tok, with("-call-to", busy, "-call-from", fromNum, "-call-trunk", "carrier",
				"-call-stream-url", e.agency.StreamURL("smoke-busy"), "-call-timeout", "20s"), 14, "call"},
		} {
			t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
				code, r := runSmokeJSON(t, tc.token, tc.args...)
				if code != tc.code {
					t.Fatalf("exit %d, want %d: %+v", code, tc.code, r)
				}
				if ok, detail, _ := r.check(tc.check); ok || detail == "" {
					t.Errorf("check %s ok %v detail %q", tc.check, ok, detail)
				}
			})
		}
	})

	t.Run("usage", func(t *testing.T) {
		for _, args := range [][]string{
			{"-control", e.control},       // no token
			{"-call-to", "+919812300043"}, // call without trunk and stream
			{"-control", "127.0.0.1:1"},   // not a URL
			{"-timeout", "0s"},            // not positive
			{"unexpected-argument"},       // positional
		} {
			token := tok
			if len(args) == 2 && args[0] == "-control" && args[1] == e.control {
				token = ""
			}
			if code, out, errOut := runSmoke(t, token, args...); code != 2 || !strings.HasPrefix(errOut, "gossip-smoke: ") {
				t.Errorf("%v: exit %d\n%s\n%s", args, code, out, errOut)
			}
		}
	})

	// A trunk the OPTIONS probes find dead is reported down and fails the trunk check,
	// unless -allow-trunk-down.
	t.Run("trunk_down", func(t *testing.T) {
		dead := newTrunk(t)
		dead.SetOptionsCode(503)
		putTrunk(t, e.agencyCtl(), "dead", trunkSpec(dead, true))
		for range 3 {
			if res, err := e.agencyCtl().CheckTrunk(context.Background(), "dead"); err != nil || res.StatusCode() != http.StatusOK {
				t.Fatalf("check: %v %v", err, res)
			}
		}
		code, r := runSmokeJSON(t, tok, base...)
		ok, detail, _ := r.check("trunks")
		if code != 13 || ok || !strings.Contains(detail, "agency/dead is down") {
			t.Fatalf("exit %d trunks %v %q", code, ok, detail)
		}
		if code, _ := runSmokeJSON(t, tok, with("-allow-trunk-down")...); code != 0 {
			t.Errorf("-allow-trunk-down exit %d", code)
		}
	})

	// Draining fails the health check; it runs last because drain cannot be undone.
	t.Run("draining", func(t *testing.T) {
		code, _, err := e.adminCtl().Do(context.Background(), http.MethodPost, "/v1/admin/drain", []byte(`{"deadline_s":60}`), nil)
		if err != nil || code != http.StatusAccepted {
			t.Fatalf("drain: %v %d", err, code)
		}
		code, r := runSmokeJSON(t, tok, base...)
		ok, detail, _ := r.check("health")
		if code != 10 || ok || !strings.Contains(detail, "draining") {
			t.Errorf("exit %d health %v %q", code, ok, detail)
		}
	})

	p.signal(sigterm)
	if code := p.wait(30 * time.Second); code != 0 {
		t.Errorf("edge exit code %d", code)
	}
}
