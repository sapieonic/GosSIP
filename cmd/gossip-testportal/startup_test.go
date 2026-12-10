package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/config"
)

// TestExit2WithoutEnabled builds the command and runs it without (and with a wrong)
// GOSSIP_TESTPORTAL_ENABLED: exit code 2 and exactly one stderr line, the refusal (M10).
func TestExit2WithoutEnabled(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the command")
	}
	bin := filepath.Join(t.TempDir(), "gossip-testportal")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	want := "gossip-testportal: " + config.EnabledProblem + "\n"
	for _, enabled := range []string{"", "false", "TRUE"} {
		cmd := exec.Command(bin)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
		if enabled != "" {
			cmd.Env = append(cmd.Env, config.Prefix+"ENABLED="+enabled)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != exitConfig {
			t.Fatalf("ENABLED=%q: err = %v, want exit code 2", enabled, err)
		}
		if stderr.String() != want || stdout.Len() != 0 {
			t.Fatalf("ENABLED=%q: stderr = %q, stdout = %q; want stderr %q", enabled, stderr.String(), stdout.String(), want)
		}
	}
}

// TestNoSecretsInStartupLog starts the portal with known secrets (direct and from files)
// and checks that none appears in anything it writes.
func TestNoSecretsInStartupLog(t *testing.T) {
	secrets := map[string]string{
		"PASSWORD":         "pw-SECRET-startup-0123456789",
		"EDGE_TOKEN":       "edge-SECRET-startup-0123456789abcdef0123",
		"CALLBACK_SECRETS": "cb1-SECRET-startup-0123456789abcdef012345,cb2-SECRET-startup-0123456789abcdef012345",
		"ADMIN_TOKEN":      "admin-SECRET-startup-0123456789abcdef01234",
	}
	dir := t.TempDir()
	env := map[string]string{
		"ENABLED":                      "true",
		"USERNAME":                     "tester",
		"PUBLIC_URL":                   "http://127.0.0.1:8088",
		"LISTEN_ADDR":                  "127.0.0.1:0",
		"INSECURE_DEV":                 "true",
		"DEV_SIMTRUNK_HOOK":            "http://127.0.0.1:8099",
		"EDGE_CONTROL_URL":             "http://127.0.0.1:18080",
		"EDGE_OPS_URL":                 "http://127.0.0.1:19090",
		"ALLOWED_DESTINATION_PREFIXES": "+91",
		"ALLOW_DRAIN":                  "true",
		"LOG_LEVEL":                    "debug",
		"PASSWORD":                     secrets["PASSWORD"],
		"CALLBACK_SECRETS":             secrets["CALLBACK_SECRETS"],
	}
	for _, name := range []string{"EDGE_TOKEN", "ADMIN_TOKEN"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(secrets[name]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env[name+"_FILE"] = p
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[strings.TrimPrefix(k, config.Prefix)]
		return v, ok && strings.HasPrefix(k, config.Prefix)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // start up, then stop at once
	var stdout, stderr bytes.Buffer
	code := run(ctx, lookup, &stdout, &stderr)
	if code == exitConfig {
		t.Fatalf("configuration refused: %s", stderr.String())
	}
	out := stdout.String() + stderr.String()
	for _, want := range []string{`"msg":"starting"`, "GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL=http://127.0.0.1:8088/gossip/callbacks", "INSECURE_DEV", `"level":"WARN"`} {
		if !strings.Contains(out, want) {
			t.Errorf("start-up log lacks %q:\n%s", want, out)
		}
	}
	for name, v := range secrets {
		for _, part := range strings.Split(v, ",") {
			if strings.Contains(out, part) || strings.Contains(out, part[:16]) {
				t.Errorf("start-up output holds %s:\n%s", name, out)
			}
		}
	}
}
