package core

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// Contain, deferred directly, recovers, logs (the panic value cut short) and counts once
// with the process-wide counter (audit DOS-7).
func TestContainRecoversLogsAndCounts(t *testing.T) {
	var mu sync.Mutex
	got := map[string]int{}
	SetPanicCounter(func(c string) { mu.Lock(); got[c]++; mu.Unlock() })
	t.Cleanup(func() { SetPanicCounter(nil) })
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	func() {
		defer Contain(log, ComponentSIP, "contained")
		panic(strings.Repeat("P", 10000))
	}()
	if got[ComponentSIP] != 1 {
		t.Fatalf("counted %v", got)
	}
	if !strings.Contains(buf.String(), "contained") || strings.Count(buf.String(), "P") > maxPanicText+10 {
		t.Fatalf("log line of %d bytes", buf.Len())
	}
	if pe := Contained(log, ComponentSIP, "x", nil); pe != nil {
		t.Fatal("nil value gave a panic")
	}
}
