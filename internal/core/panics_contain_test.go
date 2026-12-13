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
	if !strings.Contains(buf.String(), "contained") || strings.Count(buf.String(), "P") > maxPanicText+10 {
		t.Fatalf("log line of %d bytes", buf.Len())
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
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	const flood = 200
	for range flood {
		_ = Contained(log, ComponentSIP, "contained", "bad packet")
	}
	if counted != flood {
		t.Fatalf("counted %d of %d panics", counted, flood)
	}
	if n := strings.Count(buf.String(), "\n"); n > 20 {
		t.Fatalf("%d panic lines logged for a flood of %d", n, flood)
	}
	buf.Reset()
	time.Sleep(1100 * time.Millisecond) // earns one line back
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
	panicLog.mu.Lock()
	panicLog.last, panicLog.suppressed = time.Time{}, 0 // a fresh burst
	panicLog.mu.Unlock()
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
