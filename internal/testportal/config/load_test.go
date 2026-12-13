package config

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Test secrets: long enough to pass, distinctive enough to find in any output.
const (
	testPassword = "pw-SECRET-0123456789abcdef"
	testToken    = "edge-token-SECRET-0123456789abcdef0123"
	testCallback = "callback-SECRET-0123456789abcdef01234567"
	testAdmin    = "admin-token-SECRET-0123456789abcdef01234"
)

// validEnv returns a complete, valid environment (without the prefix in the keys).
func validEnv() map[string]string {
	return map[string]string{
		"ENABLED":                      "true",
		"USERNAME":                     "tester",
		"PASSWORD":                     testPassword,
		"PUBLIC_URL":                   "https://portal.example.com",
		"EDGE_CONTROL_URL":             "http://10.0.1.20:8080",
		"EDGE_OPS_URL":                 "http://10.0.1.20:9090",
		"EDGE_TOKEN":                   testToken,
		"CALLBACK_SECRETS":             testCallback,
		"ALLOWED_DESTINATION_PREFIXES": "+91, +44",
	}
}

func envFunc(m map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := m[strings.TrimPrefix(name, Prefix)]
		if !strings.HasPrefix(name, Prefix) {
			return "", false
		}
		return v, ok
	}
}

func load(t *testing.T, m map[string]string) (Config, []string) {
	t.Helper()
	c, err := Load(envFunc(m))
	if err == nil {
		return c, nil
	}
	var ce *Error
	if !errors.As(err, &ce) || len(ce.Problems) == 0 {
		t.Fatalf("Load error = %v, want *Error", err)
	}
	for _, p := range ce.Problems {
		for _, s := range []string{testPassword, testToken, testCallback, testAdmin} {
			if strings.Contains(p, s) {
				t.Fatalf("problem %q holds a secret", p)
			}
		}
	}
	return Config{}, ce.Problems
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadValid(t *testing.T) {
	c, probs := load(t, validEnv())
	if probs != nil {
		t.Fatalf("problems: %q", probs)
	}
	want := Config{
		Enabled: true, Username: "tester", Password: testPassword,
		PublicURL: "https://portal.example.com", ListenAddr: "127.0.0.1:8088", ConsumerID: "testportal",
		EdgeControlURL: "http://10.0.1.20:8080", EdgeOpsURL: "http://10.0.1.20:9090",
		EdgeToken: testToken, CallbackSecrets: []string{testCallback},
		AllowedDestinationPrefixes: []string{"+91", "+44"},
		TrustedProxies:             []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")},
		SessionIdle:                30 * time.Minute, SessionMax: 8 * time.Hour, SyncInterval: 5 * time.Second,
		LogLevel: slog.LevelInfo,
	}
	if c.Username != want.Username || c.Password != want.Password || c.PublicURL != want.PublicURL ||
		c.ListenAddr != want.ListenAddr || c.ConsumerID != want.ConsumerID || c.EdgeControlURL != want.EdgeControlURL ||
		c.EdgeOpsURL != want.EdgeOpsURL || c.EdgeToken != want.EdgeToken || !slices.Equal(c.CallbackSecrets, want.CallbackSecrets) ||
		!slices.Equal(c.AllowedDestinationPrefixes, want.AllowedDestinationPrefixes) ||
		!slices.Equal(c.TrustedProxies, want.TrustedProxies) || c.SessionIdle != want.SessionIdle ||
		c.SessionMax != want.SessionMax || c.SyncInterval != want.SyncInterval || c.LogLevel != want.LogLevel ||
		!c.Enabled || c.AdminToken != "" || c.AllowDrain || c.InsecureDev || c.DevMode() {
		t.Fatalf("config = %+v", c)
	}
	if c.CallbackURL != "https://portal.example.com/gossip/callbacks" ||
		c.MediaURLPrefix != "wss://portal.example.com/gossip/media/" {
		t.Fatalf("derived = %q %q", c.CallbackURL, c.MediaURLPrefix)
	}
}

// TestPublicURLNormalised: PUBLIC_URL is kept as a browser writes its Origin (lower-case
// scheme and host, no default port), so the Origin check does not fail closed on every
// form, and the derived URLs follow.
func TestPublicURLNormalised(t *testing.T) {
	for in, want := range map[string]string{
		"HTTPS://Portal.Example.COM:443/": "https://portal.example.com",
		"https://portal.example.com:8443": "https://portal.example.com:8443",
		"https://PORTAL.example.com":      "https://portal.example.com",
		"https://[2001:DB8::1]:443":       "https://[2001:db8::1]",
		"https://[2001:db8::1]:8443/":     "https://[2001:db8::1]:8443",
	} {
		m := validEnv()
		m["PUBLIC_URL"] = in
		c, probs := load(t, m)
		if probs != nil {
			t.Fatalf("%s: %q", in, probs)
		}
		ws := "wss" + strings.TrimPrefix(want, "https")
		if c.PublicURL != want || c.MediaURLPrefix != ws+"/gossip/media/" || c.CallbackURL != want+"/gossip/callbacks" {
			t.Errorf("%s → %q %q %q", in, c.PublicURL, c.MediaURLPrefix, c.CallbackURL)
		}
	}
	m := validEnv()
	m["INSECURE_DEV"], m["PUBLIC_URL"], m["LISTEN_ADDR"] = "true", "http://LOCALHOST:80", "127.0.0.1:8088"
	if c, probs := load(t, m); probs != nil || c.PublicURL != "http://localhost" || c.MediaURLPrefix != "ws://localhost/gossip/media/" {
		t.Fatalf("dev: %q %q %q", probs, c.PublicURL, c.MediaURLPrefix)
	}
}

// TestListenUnixSocket: LISTEN_ADDR may be a unix socket (production, shared with Caddy).
func TestListenUnixSocket(t *testing.T) {
	m := validEnv()
	m["LISTEN_ADDR"] = "unix:/run/gossip-testportal/portal.sock"
	c, probs := load(t, m)
	if probs != nil {
		t.Fatalf("problems: %q", probs)
	}
	if n, a := c.Listen(); n != "unix" || a != "/run/gossip-testportal/portal.sock" {
		t.Fatalf("Listen = %s %s", n, a)
	}
	if n, a := ForTest().Listen(); n != "tcp" || a != "127.0.0.1:8088" {
		t.Fatalf("tcp Listen = %s %s", n, a)
	}
}

func TestLoadOptional(t *testing.T) {
	m := validEnv()
	m["PUBLIC_URL"] = "https://portal.example.com:8443/"
	m["LISTEN_ADDR"] = "10.0.1.5:8088"
	m["CONSUMER_ID"] = "tp-2"
	m["ADMIN_TOKEN"] = testAdmin
	m["ALLOW_DRAIN"] = "true"
	m["TRUSTED_PROXIES"] = "10.0.0.0/8"
	m["SESSION_IDLE"] = "10m"
	m["SESSION_MAX"] = "2h"
	m["SYNC_INTERVAL"] = "2s"
	m["LOG_LEVEL"] = "debug"
	m["DATA_DIR"] = "/var/lib/testportal"
	m["CALLBACK_SECRETS"] = testCallback + "," + testCallback + "x"
	m["CHECK_NUMBERS"] = `{"busy":"+919990000002"}`
	m["TRACE_URL_TEMPLATE"] = `https://grafana.example.com/explore?left={"queries":[{"query":"{trace_id}"}]}`
	c, probs := load(t, m)
	if probs != nil {
		t.Fatalf("problems: %q", probs)
	}
	if got := c.TraceURL("0af7651916cd43dd8448eb211c80319c"); got != `https://grafana.example.com/explore?left={"queries":[{"query":"0af7651916cd43dd8448eb211c80319c"}]}` {
		t.Fatalf("TraceURL = %q", got)
	}
	if ForTest().TraceURL("0af7651916cd43dd8448eb211c80319c") != "" {
		t.Fatal("TraceURL without a template")
	}
	if c.PublicURL != "https://portal.example.com:8443" || c.ListenAddr != "10.0.1.5:8088" || c.ConsumerID != "tp-2" ||
		c.AdminToken != testAdmin || !c.AllowDrain || c.TrustedProxies[0] != netip.MustParsePrefix("10.0.0.0/8") ||
		c.SessionIdle != 10*time.Minute || c.SessionMax != 2*time.Hour || c.SyncInterval != 2*time.Second ||
		c.LogLevel != slog.LevelDebug || c.DataDir != "/var/lib/testportal" || len(c.CallbackSecrets) != 2 ||
		c.CheckNumbers["busy"] != "+919990000002" {
		t.Fatalf("config = %+v", c)
	}
}

// TestRefusesWithoutEnabled is the M10 guard: without ENABLED=true nothing loads, even a
// configuration that is otherwise complete, and the one problem is the refusal.
func TestRefusesWithoutEnabled(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "1", "yes", " true", "true "} {
		m := validEnv()
		if v == "" {
			delete(m, "ENABLED")
		} else {
			m["ENABLED"] = v
		}
		_, probs := load(t, m)
		if !slices.Equal(probs, []string{EnabledProblem}) {
			t.Errorf("ENABLED=%q: problems = %q", v, probs)
		}
	}
	if !strings.Contains(EnabledProblem, `GOSSIP_TESTPORTAL_ENABLED is not "true" (test-only tool, see docs/test-portal.md)`) {
		t.Fatalf("EnabledProblem = %q", EnabledProblem)
	}
}

// TestRefusesShortPassword is the M11 guard.
func TestRefusesShortPassword(t *testing.T) {
	// Characters are counted, not bytes: 15 two-byte or four-byte characters are too short.
	for _, pw := range []string{"x", "fifteen-chars-x", strings.Repeat("a", 15), strings.Repeat("é", 15), strings.Repeat("🔑", 15)} {
		m := validEnv()
		m["PASSWORD"] = pw
		_, probs := load(t, m)
		if len(probs) != 1 || !strings.HasPrefix(probs[0], Prefix+"PASSWORD: too short") || strings.Contains(probs[0], pw) {
			t.Errorf("password of %d bytes: problems = %q", len(pw), probs)
		}
	}
	m := validEnv()
	for _, pw := range []string{strings.Repeat("a", 16), strings.Repeat("é", 16)} {
		m["PASSWORD"] = pw
		if _, probs := load(t, m); probs != nil {
			t.Fatalf("16 characters refused: %q", probs)
		}
	}
}

func TestLoadProblems(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  map[string]string
		del  []string
		want string // prefix of the first problem
	}{
		{"missing user", nil, []string{"USERNAME"}, "GOSSIP_TESTPORTAL_USERNAME: required but not set"},
		{"user too long", map[string]string{"USERNAME": strings.Repeat("u", 65)}, nil, "GOSSIP_TESTPORTAL_USERNAME: want 1 to 64"},
		{"user not ASCII", map[string]string{"USERNAME": "tést"}, nil, "GOSSIP_TESTPORTAL_USERNAME: want 1 to 64"},
		{"missing password", nil, []string{"PASSWORD"}, "GOSSIP_TESTPORTAL_PASSWORD: required but not set"},
		{"password too long", map[string]string{"PASSWORD": strings.Repeat("p", 257)}, nil, "GOSSIP_TESTPORTAL_PASSWORD: too long"},
		{"both password and file", map[string]string{"PASSWORD_FILE": "/nonexistent"}, nil, "GOSSIP_TESTPORTAL_PASSWORD: set either GOSSIP_TESTPORTAL_PASSWORD or GOSSIP_TESTPORTAL_PASSWORD_FILE, not both"},
		{"unreadable file", map[string]string{"EDGE_TOKEN_FILE": "/nonexistent/token"}, []string{"EDGE_TOKEN"}, "GOSSIP_TESTPORTAL_EDGE_TOKEN_FILE: cannot read /nonexistent/token"},
		{"empty destination prefixes", map[string]string{"ALLOWED_DESTINATION_PREFIXES": " , "}, nil, "GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES: lists no prefix"},
		{"missing destination prefixes", nil, []string{"ALLOWED_DESTINATION_PREFIXES"}, "GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES: required"},
		{"bad destination prefix", map[string]string{"ALLOWED_DESTINATION_PREFIXES": "91"}, nil, "GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES: \"91\" is not"},
		{"public listen address", map[string]string{"LISTEN_ADDR": "8.8.8.8:8088"}, nil, "GOSSIP_TESTPORTAL_LISTEN_ADDR: 8.8.8.8 is not a loopback or private address"},
		{"wildcard listen address", map[string]string{"LISTEN_ADDR": "0.0.0.0:8088"}, nil, "GOSSIP_TESTPORTAL_LISTEN_ADDR: 0.0.0.0 is not"},
		{"host name listen address", map[string]string{"LISTEN_ADDR": "localhost:8088"}, nil, "GOSSIP_TESTPORTAL_LISTEN_ADDR: want an IP literal"},
		{"relative unix socket", map[string]string{"LISTEN_ADDR": "unix:portal.sock"}, nil, "GOSSIP_TESTPORTAL_LISTEN_ADDR: want unix:/absolute/clean/path.sock"},
		{"unclean unix socket", map[string]string{"LISTEN_ADDR": "unix:/run/../tmp/portal.sock"}, nil, "GOSSIP_TESTPORTAL_LISTEN_ADDR: want unix:/absolute/clean/path.sock"},
		{"long unix socket", map[string]string{"LISTEN_ADDR": "unix:/" + strings.Repeat("d", MaxUnixPathLen)}, nil, "GOSSIP_TESTPORTAL_LISTEN_ADDR: want unix:/absolute/clean/path.sock"},
		{"http public URL", map[string]string{"PUBLIC_URL": "http://portal.example.com"}, nil, "GOSSIP_TESTPORTAL_PUBLIC_URL: http:// is allowed only with"},
		{"public URL with path", map[string]string{"PUBLIC_URL": "https://portal.example.com/x"}, nil, "GOSSIP_TESTPORTAL_PUBLIC_URL: must not have a path"},
		{"public URL with query", map[string]string{"PUBLIC_URL": "https://portal.example.com?a=b"}, nil, "GOSSIP_TESTPORTAL_PUBLIC_URL: must not have a query"},
		{"public URL with userinfo", map[string]string{"PUBLIC_URL": "https://u:p@portal.example.com"}, nil, "GOSSIP_TESTPORTAL_PUBLIC_URL: must not hold"},
		{"public URL with fragment", map[string]string{"PUBLIC_URL": "https://portal.example.com#x"}, nil, "GOSSIP_TESTPORTAL_PUBLIC_URL: must not have a query or fragment"},
		{"insecure dev with public URL", map[string]string{"INSECURE_DEV": "true", "PUBLIC_URL": "http://portal.example.com"}, nil, "GOSSIP_TESTPORTAL_INSECURE_DEV: needs a loopback GOSSIP_TESTPORTAL_PUBLIC_URL host"},
		{"insecure dev with private listen", map[string]string{"INSECURE_DEV": "true", "PUBLIC_URL": "http://127.0.0.1:8088", "LISTEN_ADDR": "10.0.0.1:8088"}, nil, "GOSSIP_TESTPORTAL_INSECURE_DEV: needs a loopback GOSSIP_TESTPORTAL_LISTEN_ADDR"},
		{"admin drain without token", map[string]string{"ALLOW_DRAIN": "true"}, nil, "GOSSIP_TESTPORTAL_ALLOW_DRAIN: needs GOSSIP_TESTPORTAL_ADMIN_TOKEN"},
		{"bad bool", map[string]string{"ALLOW_DRAIN": "yes"}, nil, "GOSSIP_TESTPORTAL_ALLOW_DRAIN: want true or false"},
		{"short edge token", map[string]string{"EDGE_TOKEN": "short"}, nil, "GOSSIP_TESTPORTAL_EDGE_TOKEN: too short"},
		{"missing edge token", nil, []string{"EDGE_TOKEN"}, "GOSSIP_TESTPORTAL_EDGE_TOKEN: required but not set"},
		{"short admin token", map[string]string{"ADMIN_TOKEN": "short"}, nil, "GOSSIP_TESTPORTAL_ADMIN_TOKEN: too short"},
		{"three callback secrets", map[string]string{"CALLBACK_SECRETS": testCallback + "," + testCallback + "," + testCallback}, nil, "GOSSIP_TESTPORTAL_CALLBACK_SECRETS: want 1 or 2"},
		{"short callback secret", map[string]string{"CALLBACK_SECRETS": testCallback + ",short"}, nil, "GOSSIP_TESTPORTAL_CALLBACK_SECRETS: secret 2 is too short"},
		{"missing control URL", nil, []string{"EDGE_CONTROL_URL"}, "GOSSIP_TESTPORTAL_EDGE_CONTROL_URL: required but not set"},
		{"bad control URL scheme", map[string]string{"EDGE_CONTROL_URL": "ftp://10.0.1.20"}, nil, "GOSSIP_TESTPORTAL_EDGE_CONTROL_URL: want http:// or https://"},
		{"bad consumer id", map[string]string{"CONSUMER_ID": "Test"}, nil, "GOSSIP_TESTPORTAL_CONSUMER_ID: \"Test\" is not a valid consumer id"},
		{"idle too short", map[string]string{"SESSION_IDLE": "1m"}, nil, "GOSSIP_TESTPORTAL_SESSION_IDLE: want a duration from 5m0s to 2h0m0s"},
		{"max too long", map[string]string{"SESSION_MAX": "48h"}, nil, "GOSSIP_TESTPORTAL_SESSION_MAX: want a duration from 1h0m0s to 24h0m0s"},
		{"sync too fast", map[string]string{"SYNC_INTERVAL": "100ms"}, nil, "GOSSIP_TESTPORTAL_SYNC_INTERVAL: want a duration"},
		{"bad log level", map[string]string{"LOG_LEVEL": "loud"}, nil, "GOSSIP_TESTPORTAL_LOG_LEVEL: want debug"},
		{"bad proxy", map[string]string{"TRUSTED_PROXIES": "10.0.0.1"}, nil, "GOSSIP_TESTPORTAL_TRUSTED_PROXIES: \"10.0.0.1\" is not a CIDR"},
		{"hook without dev", map[string]string{"DEV_SIMTRUNK_HOOK": "http://127.0.0.1:8099"}, nil, "GOSSIP_TESTPORTAL_DEV_SIMTRUNK_HOOK: needs GOSSIP_TESTPORTAL_INSECURE_DEV=true"},
		{"hook not loopback", map[string]string{"INSECURE_DEV": "true", "PUBLIC_URL": "http://127.0.0.1:8088", "DEV_SIMTRUNK_HOOK": "http://10.0.0.1:8099"}, nil, "GOSSIP_TESTPORTAL_DEV_SIMTRUNK_HOOK: want http://<loopback"},
		{"bad check numbers", map[string]string{"CHECK_NUMBERS": `{"busy":"12"}`}, nil, "GOSSIP_TESTPORTAL_CHECK_NUMBERS: entry \"busy\""},
		{"check numbers not JSON", map[string]string{"CHECK_NUMBERS": `busy=+91`}, nil, "GOSSIP_TESTPORTAL_CHECK_NUMBERS: want a JSON object"},
		{"trace template without placeholder", map[string]string{"TRACE_URL_TEMPLATE": "https://grafana.example.com/explore"}, nil, "GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE: must contain {trace_id}"},
		{"trace template not http", map[string]string{"TRACE_URL_TEMPLATE": "javascript:alert('{trace_id}')"}, nil, "GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE: want an absolute http(s):// URL"},
		{"trace template relative", map[string]string{"TRACE_URL_TEMPLATE": "/trace/{trace_id}"}, nil, "GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE: want an absolute"},
		{"trace template with userinfo", map[string]string{"TRACE_URL_TEMPLATE": "https://u:p@grafana.example.com/{trace_id}"}, nil, "GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE: must not hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := validEnv()
			for k, v := range tc.set {
				m[k] = v
			}
			for _, k := range tc.del {
				delete(m, k)
			}
			_, probs := load(t, m)
			if len(probs) == 0 || !strings.HasPrefix(probs[0], tc.want) {
				t.Fatalf("problems = %q, want first starting %q", probs, tc.want)
			}
		})
	}
}

func TestLoadSecretFiles(t *testing.T) {
	m := validEnv()
	for k, v := range map[string]string{
		"USERNAME": "tester", "PASSWORD": testPassword, "EDGE_TOKEN": testToken,
		"CALLBACK_SECRETS": testCallback, "ADMIN_TOKEN": testAdmin,
	} {
		delete(m, k)
		m[k+"_FILE"] = writeFile(t, "\n  "+v+"\n\n")
	}
	c, probs := load(t, m)
	if probs != nil {
		t.Fatalf("problems: %q", probs)
	}
	if c.Username != "tester" || c.Password != testPassword || c.EdgeToken != testToken ||
		!slices.Equal(c.CallbackSecrets, []string{testCallback}) || c.AdminToken != testAdmin {
		t.Fatalf("file secrets not read and trimmed: %+v", c)
	}

	m = validEnv()
	delete(m, "PASSWORD")
	m["PASSWORD_FILE"] = writeFile(t, " \n")
	if _, probs := load(t, m); len(probs) == 0 || !strings.HasPrefix(probs[0], Prefix+"PASSWORD_FILE: ") || !strings.HasSuffix(probs[0], " is empty") {
		t.Fatalf("empty file: %q", probs)
	}
}

func TestLoadDev(t *testing.T) {
	m := validEnv()
	m["INSECURE_DEV"] = "true"
	m["PUBLIC_URL"] = "http://127.0.0.1:8088"
	m["DEV_SIMTRUNK_HOOK"] = "http://127.0.0.1:8099"
	c, probs := load(t, m)
	if probs != nil {
		t.Fatalf("problems: %q", probs)
	}
	if !c.InsecureDev || !c.DevMode() || c.DevSimtrunkHook != "http://127.0.0.1:8099" ||
		c.MediaURLPrefix != "ws://127.0.0.1:8088/gossip/media/" {
		t.Fatalf("config = %+v", c)
	}
}

func TestLoadListsEveryProblem(t *testing.T) {
	_, probs := load(t, map[string]string{"ENABLED": "true"})
	for _, name := range []string{"USERNAME", "PASSWORD", "PUBLIC_URL", "EDGE_CONTROL_URL", "EDGE_TOKEN", "CALLBACK_SECRETS", "ALLOWED_DESTINATION_PREFIXES"} {
		if !slices.ContainsFunc(probs, func(p string) bool { return strings.HasPrefix(p, Prefix+name+": required") }) {
			t.Errorf("no problem for %s in %q", name, probs)
		}
	}
}
