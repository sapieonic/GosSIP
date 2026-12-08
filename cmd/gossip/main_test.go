package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var validEnv = map[string]string{
	"GOSSIP_EXTERNAL_IP":                          "127.0.0.1",
	"GOSSIP_ADMIN_TOKEN":                          "admin-token-0123456789abcdefghijklmnop",
	"GOSSIP_CONSUMERS":                            "agency",
	"GOSSIP_CONSUMER_AGENCY_TOKENS":               "agency-token-0123456789abcdefghijklmno",
	"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS":     "agency-secret-0123456789abcdefghijklmn",
	"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL":         "https://agency.internal/cb",
	"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": "https://agency.internal/",
}

func lookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestRunStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, lookup(validEnv), &out, &errOut) }()
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit %d, stderr %s", code, errOut.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	if !strings.Contains(out.String(), `"msg":"starting"`) || !strings.Contains(out.String(), `"msg":"stopped"`) {
		t.Errorf("unexpected log: %s", out.String())
	}
	if strings.Contains(out.String(), validEnv["GOSSIP_ADMIN_TOKEN"]) {
		t.Error("log contains a secret")
	}
}

func TestRunConfigError(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), lookup(map[string]string{}), &out, &errOut)
	if code != exitConfig {
		t.Fatalf("exit %d, want %d", code, exitConfig)
	}
	for _, v := range []string{"GOSSIP_EXTERNAL_IP: required", "GOSSIP_ADMIN_TOKEN: required", "GOSSIP_CONSUMERS: required"} {
		if !strings.Contains(errOut.String(), v) {
			t.Errorf("stderr lacks %q:\n%s", v, errOut.String())
		}
	}
}

// TestBinarySIGTERM builds the real binary and checks that it exits 0 on SIGTERM.
func TestBinarySIGTERM(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "gossip")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range validEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout syncBuffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stdout.String(), `"msg":"starting"`) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("binary did not start: %s", stdout.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("exit after SIGTERM: %v\n%s", err, stdout.String())
	}
}
