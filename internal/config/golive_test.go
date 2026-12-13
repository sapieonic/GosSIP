package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The go-live settings: requested Session-Expires, the edge-wide destination allowlist,
// the consumer CA file, the *_FILE variants of secrets, the gating of
// GOSSIP_ALLOW_INSECURE_URLS and the start-up warnings.

func TestSessionExpires(t *testing.T) {
	cfg, cerr := load(t, baseEnv())
	if cerr != nil {
		t.Fatal(cerr)
	}
	if cfg.SessionExpires != 600*time.Second {
		t.Errorf("default SessionExpires = %s, want 600s", cfg.SessionExpires)
	}
	for _, tc := range []struct {
		v       string
		want    time.Duration
		wantErr string
	}{
		{"90", 90 * time.Second, ""},
		{"5m", 300 * time.Second, ""},
		{"7200s", 7200 * time.Second, ""},
		{"89", 0, "GOSSIP_SESSION_EXPIRES: 1m29s is out of range 90s-7200s"},
		{"7201", 0, "GOSSIP_SESSION_EXPIRES: 2h0m1s is out of range"},
		{"300.5s", 0, "GOSSIP_SESSION_EXPIRES: 5m0.5s is not a whole number of seconds"},
		{"soon", 0, "GOSSIP_SESSION_EXPIRES: \"soon\" is not a duration"},
	} {
		env := baseEnv()
		env["GOSSIP_SESSION_EXPIRES"] = tc.v
		cfg, cerr := load(t, env)
		if tc.wantErr != "" {
			if cerr == nil || !strings.Contains(cerr.Error(), tc.wantErr) {
				t.Errorf("%s: error %v, want %q", tc.v, cerr, tc.wantErr)
			}
			continue
		}
		if cerr != nil || cfg.SessionExpires != tc.want {
			t.Errorf("%s: %s %v, want %s", tc.v, cfg.SessionExpires, cerr, tc.want)
		}
	}
}

func TestAllowedDestinationPrefixes(t *testing.T) {
	cfg, cerr := load(t, baseEnv())
	if cerr != nil || cfg.AllowedDestinationPrefixes != nil {
		t.Fatalf("default: %v %v", cfg.AllowedDestinationPrefixes, cerr)
	}
	env := baseEnv()
	env["GOSSIP_ALLOWED_DESTINATION_PREFIXES"] = " +91, +1800 ,"
	cfg, cerr = load(t, env)
	if cerr != nil || !slices.Equal(cfg.AllowedDestinationPrefixes, []string{"+91", "+1800"}) {
		t.Fatalf("got %v %v", cfg.AllowedDestinationPrefixes, cerr)
	}
	for _, bad := range []string{"91", "+", "+9a", "+1234567890123456"} {
		env["GOSSIP_ALLOWED_DESTINATION_PREFIXES"] = "+91," + bad
		if _, cerr := load(t, env); cerr == nil || !strings.Contains(cerr.Error(), "GOSSIP_ALLOWED_DESTINATION_PREFIXES: \""+bad+"\" is not '+' followed by 1 to 15 digits") {
			t.Errorf("%q: %v", bad, cerr)
		}
	}
}

// The development switch for insecure consumer URLs is refused on an edge configured for
// production, like the other development switches.
func TestInsecureURLsNeedPrivateExternalIP(t *testing.T) {
	env := baseEnv()
	env["GOSSIP_ALLOW_INSECURE_URLS"] = "true"
	_, cerr := load(t, env)
	if cerr == nil || !strings.Contains(cerr.Error(),
		"GOSSIP_ALLOW_INSECURE_URLS: development only; refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true is also set") {
		t.Fatalf("insecure URLs on a production edge: %v", cerr)
	}
	env["GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP"] = "true"
	cfg, cerr := load(t, env)
	if cerr != nil || !cfg.AllowInsecureURLs {
		t.Fatalf("with the private override: %v %v", cfg.AllowInsecureURLs, cerr)
	}
	env["GOSSIP_ALLOW_INSECURE_URLS"] = "false"
	delete(env, "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP")
	if _, cerr := load(t, env); cerr != nil {
		t.Fatalf("explicit false: %v", cerr)
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Every secret variable can be read from a file named by <VAR>_FILE (Docker secrets); the
// file's surrounding white space is trimmed, setting both is refused, and an unreadable or
// empty file is reported on the _FILE variable. No secret value appears in a problem.
func TestSecretFiles(t *testing.T) {
	dir := t.TempDir()
	env := baseEnv()
	secretVars := map[string]string{
		"GOSSIP_ADMIN_TOKEN":                          adminTok,
		"GOSSIP_CONSUMER_AGENCY_TOKENS":               agencyTok,
		"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS":     agencySec,
		"GOSSIP_CONSUMER_VOICE_CORE_TOKENS":           vcTok + "," + vcTok + "-next",
		"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS": vcSec,
	}
	for name, v := range secretVars {
		delete(env, name)
		env[name+"_FILE"] = writeFile(t, dir, name, "\n"+v+"\n")
	}
	cfg, cerr := load(t, env)
	if cerr != nil {
		t.Fatalf("secrets from files: %v", cerr)
	}
	if !cfg.AdminToken.Matches(adminTok) || !cfg.Consumers["agency"].Tokens[0].Matches(agencyTok) ||
		!cfg.Consumers["agency"].CallbackSecrets[0].Matches(agencySec) ||
		len(cfg.Consumers["voice-core"].Tokens) != 2 || !cfg.Consumers["voice-core"].CallbackSecrets[0].Matches(vcSec) {
		t.Errorf("secrets not read from their files: %+v", cfg.Consumers)
	}

	empty := writeFile(t, dir, "empty", " \n")
	short := writeFile(t, dir, "short", "short-secret-value")
	for _, tc := range []struct {
		name    string
		edit    func(map[string]string)
		wantErr string
	}{
		{"both set", func(e map[string]string) { e["GOSSIP_ADMIN_TOKEN"] = adminTok },
			"GOSSIP_ADMIN_TOKEN: set either GOSSIP_ADMIN_TOKEN or GOSSIP_ADMIN_TOKEN_FILE, not both"},
		{"missing file", func(e map[string]string) { e["GOSSIP_CONSUMER_AGENCY_TOKENS_FILE"] = filepath.Join(dir, "nope") },
			"GOSSIP_CONSUMER_AGENCY_TOKENS_FILE: cannot read"},
		{"empty file", func(e map[string]string) { e["GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS_FILE"] = empty },
			"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS_FILE: " + empty + " is empty"},
		{"short secret in file", func(e map[string]string) { e["GOSSIP_ADMIN_TOKEN_FILE"] = short },
			"GOSSIP_ADMIN_TOKEN: must be at least 32 characters"},
	} {
		e := make(map[string]string, len(env))
		for k, v := range env {
			e[k] = v
		}
		tc.edit(e)
		_, cerr := load(t, e)
		if cerr == nil || !strings.Contains(cerr.Error(), tc.wantErr) {
			t.Errorf("%s: %v, want %q", tc.name, cerr, tc.wantErr)
			continue
		}
		for _, v := range append(slices.Collect(mapValues(secretVars)), "short-secret-value") {
			if strings.Contains(cerr.Error(), v) {
				t.Errorf("%s: problem echoes a secret: %v", tc.name, cerr)
			}
		}
	}
	// A non-secret variable has no _FILE variant: it is ignored like any unknown variable.
	e := baseEnv()
	e["GOSSIP_CONSUMER_AGENCY_CALLBACK_URL_FILE"] = filepath.Join(dir, "nope")
	if _, cerr := load(t, e); cerr != nil {
		t.Errorf("_FILE of a non-secret variable: %v", cerr)
	}
}

func mapValues(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for _, v := range m {
			if !yield(v) {
				return
			}
		}
	}
}

// selfSignedPEM returns a PEM-encoded self-signed CA certificate.
func selfSignedPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gossip test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestConsumerCAFile(t *testing.T) {
	dir := t.TempDir()
	good := writeFile(t, dir, "ca.pem", string(selfSignedPEM(t)))
	notPEM := writeFile(t, dir, "junk.pem", "not a certificate")
	env := baseEnv()
	env["GOSSIP_CONSUMER_CA_FILE"] = good
	cfg, cerr := load(t, env)
	if cerr != nil || cfg.ConsumerCAFile != good {
		t.Fatalf("good CA file: %q %v", cfg.ConsumerCAFile, cerr)
	}
	pool, err := ConsumerCAPool(good)
	if err != nil || pool == nil {
		t.Fatalf("ConsumerCAPool: %v", err)
	}
	if p, err := ConsumerCAPool(""); p != nil || err != nil {
		t.Errorf("ConsumerCAPool(\"\") = %v, %v; want nil, nil (system roots)", p, err)
	}
	for _, tc := range []struct{ v, wantErr string }{
		{notPEM, "GOSSIP_CONSUMER_CA_FILE: " + notPEM + " holds no PEM certificate"},
		{filepath.Join(dir, "nope.pem"), "GOSSIP_CONSUMER_CA_FILE: cannot read"},
	} {
		env["GOSSIP_CONSUMER_CA_FILE"] = tc.v
		if _, cerr := load(t, env); cerr == nil || !strings.Contains(cerr.Error(), tc.wantErr) {
			t.Errorf("%s: %v, want %q", tc.v, cerr, tc.wantErr)
		}
	}
}

func TestWarnings(t *testing.T) {
	has := func(ws []string, frag string) bool {
		return slices.ContainsFunc(ws, func(w string) bool { return strings.Contains(w, frag) })
	}
	// baseEnv: two consumers, no reservations, MAX_CHANNELS defaulting to the global
	// ceiling, no destination allowlist.
	cfg, cerr := load(t, baseEnv())
	if cerr != nil {
		t.Fatal(cerr)
	}
	ws := cfg.Warnings()
	for _, frag := range []string{
		"GOSSIP_ALLOWED_DESTINATION_PREFIXES is empty",
		"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS is 0 and GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS equals GOSSIP_GLOBAL_CHANNELS (100): one consumer can take every channel",
		"GOSSIP_CONSUMER_VOICE_CORE_RESERVED_CHANNELS is 0",
		"spoofed inbound INVITEs for its DIDs that are never ACKed",
		"GOSSIP_CONSUMER_AGENCY_DID_PREFIXES is empty: after a restart another consumer can claim",
		"GOSSIP_CONSUMER_VOICE_CORE_DID_PREFIXES is empty",
	} {
		if !has(ws, frag) {
			t.Errorf("warnings %q lack %q", ws, frag)
		}
	}

	env := baseEnv()
	env["GOSSIP_ALLOWED_DESTINATION_PREFIXES"] = "+91"
	env["GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS"] = "10" // agency is safe
	env["GOSSIP_CONSUMER_VOICE_CORE_MAX_CHANNELS"] = "60"  // voice-core is capped
	env["GOSSIP_CONSUMER_AGENCY_DID_PREFIXES"] = "+9180001"
	env["GOSSIP_CONSUMER_VOICE_CORE_DID_PREFIXES"] = "+9180002,+9122"
	cfg, cerr = load(t, env)
	if cerr != nil {
		t.Fatal(cerr)
	}
	if got := cfg.Consumers["voice-core"].DIDPrefixes; !slices.Equal(got, []string{"+9180002", "+9122"}) {
		t.Errorf("voice-core DID prefixes %q", got)
	}
	env["GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK"] = "0"
	env["GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER"] = "0"
	if cfg, _ := load(t, env); !has(cfg.Warnings(), "INBOUND_UNCONFIRMED_PER_CONSUMER are 0") {
		t.Errorf("no warning with both unconfirmed caps off: %q", cfg.Warnings())
	}
	delete(env, "GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK")
	delete(env, "GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER")
	env["GOSSIP_CONSUMER_AGENCY_DID_PREFIXES"] = "91800"
	if _, cerr := load(t, env); cerr == nil || !strings.Contains(cerr.Error(), "GOSSIP_CONSUMER_AGENCY_DID_PREFIXES") {
		t.Errorf("bad DID prefix accepted: %v", cerr)
	}
	env["GOSSIP_CONSUMER_AGENCY_DID_PREFIXES"] = "+9180001"
	cfg, cerr = load(t, env)
	if cerr != nil {
		t.Fatal(cerr)
	}
	if ws := cfg.Warnings(); len(ws) != 0 {
		t.Errorf("safe configuration warns: %q", ws)
	}

	// One consumer may take every channel: nobody else to starve.
	env = baseEnv()
	env["GOSSIP_ALLOWED_DESTINATION_PREFIXES"] = "+91"
	env["GOSSIP_CONSUMERS"] = "agency"
	cfg, cerr = load(t, env)
	if cerr != nil {
		t.Fatal(cerr)
	}
	if ws := cfg.Warnings(); len(ws) != 0 {
		t.Errorf("single consumer warns: %q", ws)
	}
}
