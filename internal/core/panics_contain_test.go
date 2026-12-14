package core

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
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
	// Look for the panic value itself: a run of P longer than the cut. Counting every "P"
	// would also count the stack trace's file paths (a checkout in /…/GosSIP/ adds some).
	if !strings.Contains(buf.String(), "contained") || strings.Contains(buf.String(), strings.Repeat("P", maxPanicText+1)) {
		t.Fatalf("panic value not cut to %d bytes in a log line of %d bytes", maxPanicText, buf.Len())
	}
	if !strings.Contains(buf.String(), strings.Repeat("P", maxPanicText)) {
		t.Fatalf("panic value missing from the log line: %s", buf.String())
	}
	if pe := Contained(log, ComponentSIP, "x", nil); pe != nil {
		t.Fatal("nil value gave a panic")
	}
}

// A flood of contained panics (a packet that trips a bug, sent at line rate) logs only a
// burst of lines with their stacks, then about one a second; the next line logged carries
// the number suppressed, and every panic is still counted (red team RT-03, ADR 0042).
func TestContainedPanicLogIsRateLimited(t *testing.T) {
	var mu sync.Mutex
	counted := 0
	SetPanicCounter(func(string) { mu.Lock(); counted++; mu.Unlock() })
	t.Cleanup(func() { SetPanicCounter(nil) })
	// A fake clock, from a fresh burst: the test does not depend on the machine's speed.
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	panicLogNow = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	t.Cleanup(func() { panicLogNow = time.Now })
	panicLog.Reset()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	const flood = 200
	for range flood {
		_ = Contained(log, ComponentSIP, "contained", "bad packet")
	}
	if counted != flood {
		t.Fatalf("counted %d of %d panics", counted, flood)
	}
	if n := strings.Count(buf.String(), "\n"); n != panicLogBurst {
		t.Fatalf("%d panic lines logged for a flood of %d, want the burst of %d", n, flood, panicLogBurst)
	}
	buf.Reset()
	clockMu.Lock()
	now = now.Add(1100 * time.Millisecond) // earns one line back
	clockMu.Unlock()
	_ = Contained(log, ComponentSIP, "contained", "bad packet")
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("no line after the refill: %q", buf.String())
	}
	if s, _ := line["suppressed"].(float64); s < 1 {
		t.Fatalf("line after the flood has suppressed %v", line["suppressed"])
	}
	if counted != flood+1 {
		t.Fatalf("counted %d", counted)
	}
}

// A panic value cut for the log is cut on a rune boundary, so the line stays valid UTF-8
// (review nit 7).
func TestPanicLogCutsOnRuneBoundary(t *testing.T) {
	panicLog.Reset() // a fresh burst
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	v := strings.Repeat("a", maxPanicText-1) + strings.Repeat("é", 10)
	NewPanicError(ComponentSIP, v).Log(log, "contained")
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("no line: %q", buf.String())
	}
	got, _ := line["panic"].(string)
	if want := strings.Repeat("a", maxPanicText-1) + "…"; got != want {
		t.Fatalf("panic value %q, want %q", got, want)
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("cut value holds a broken rune: %q", got)
	}
}

// Guard returns f's result, or onPanic's for a panic in f, which it logs and counts once.
func TestGuardRecoversIntoAResult(t *testing.T) {
	var mu sync.Mutex
	got := map[string]int{}
	SetPanicCounter(func(c string) { mu.Lock(); got[c]++; mu.Unlock() })
	t.Cleanup(func() { SetPanicCounter(nil) })
	log := slog.New(slog.DiscardHandler)
	onPanic := func(pe *PanicError) string { return "recovered: " + pe.Component }
	if r := Guard(log, ComponentTrunks, "x", onPanic, func() string { return "ok" }); r != "ok" || got[ComponentTrunks] != 0 {
		t.Fatalf("no panic: %q, counted %v", r, got)
	}
	if r := Guard(log, ComponentTrunks, "x", onPanic, func() string { panic("boom") }); r != "recovered: trunks" || got[ComponentTrunks] != 1 {
		t.Fatalf("panic: %q, counted %v", r, got)
	}
}

// Go contains a panic in its goroutine and runs done after the panic is counted.
func TestGoContainsAndThenRunsDone(t *testing.T) {
	var mu sync.Mutex
	counted := 0
	SetPanicCounter(func(string) { mu.Lock(); counted++; mu.Unlock() })
	t.Cleanup(func() { SetPanicCounter(nil) })
	done := make(chan int)
	Go(slog.New(slog.DiscardHandler), ComponentRegister, "x", func() { panic("boom") }, func() {
		mu.Lock()
		defer mu.Unlock()
		done <- counted
	})
	if n := <-done; n != 1 {
		t.Fatalf("done ran with %d panics counted, want 1", n)
	}
}
