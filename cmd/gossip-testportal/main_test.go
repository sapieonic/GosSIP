package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunConfigErrorExit2(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), func(string) (string, bool) { return "", false }, &stdout, &stderr)
	if code != exitConfig {
		t.Fatalf("exit code = %d, want %d", code, exitConfig)
	}
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "gossip-testportal: ") {
		t.Fatalf("stderr = %q, want one line", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q", stdout.String())
	}
}
