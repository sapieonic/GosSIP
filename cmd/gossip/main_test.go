package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net"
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

// testEnv returns validEnv with free ports and a temporary spool, so the service can
// really start next to other tests.
func testEnv(t *testing.T) map[string]string {
	t.Helper()
	env := maps.Clone(validEnv)
	env["GOSSIP_SPOOL_DIR"] = t.TempDir()
	env["GOSSIP_BIND_IP"] = "127.0.0.1"
	env["GOSSIP_SIP_UDP_PORT"] = fmt.Sprint(freePort(t, "udp"))
	env["GOSSIP_SIP_TCP_PORT"] = fmt.Sprint(freePort(t, "tcp"))
	env["GOSSIP_CONTROL_ADDR"] = fmt.Sprintf("127.0.0.1:%d", freePort(t, "tcp"))
	env["GOSSIP_OPS_ADDR"] = fmt.Sprintf("127.0.0.1:%d", freePort(t, "tcp"))
	env["GOSSIP_RTP_PORTS"] = "47000-47399"
	env["GOSSIP_DRAIN_DEADLINE"] = "2s"
	return env
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func lookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestRunStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuffer
	var errOut bytes.Buffer
	done := make(chan int, 1)
	env := testEnv(t)
	go func() { done <- run(ctx, lookup(env), &out, &errOut) }()
	waitFor(t, &out, `"msg":"ready"`)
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
	for k, v := range testEnv(t) {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout syncBuffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stdout.String(), `"msg":"ready"`) {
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

func waitFor(t *testing.T, out *syncBuffer, s string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), s) {
		if time.Now().After(deadline) {
			t.Fatalf("log never had %s: %s", s, out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
