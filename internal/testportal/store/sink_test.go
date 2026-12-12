package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// readAll returns the content of every sink file in dir, in name order.
func readAll(t *testing.T, dir string) []byte {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "testportal-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var b []byte
	for _, n := range names {
		c, err := os.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, c...)
	}
	return b
}

func TestSinkDailyFilesAndModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	clk := &fakeClock{now: time.Date(2026, 12, 10, 23, 59, 59, 0, time.UTC)}
	s, err := OpenSink(SinkOptions{Dir: dir, Clock: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	s.Write(KindEvent, model.Event{Name: "day1"})
	s.Write(KindAudit, map[string]string{"action": "login.ok"})
	// Records are filed by the time they were written (taken in Write), so moving the clock
	// now rotates the next one into the next day's file.
	clk.Set(time.Date(2026, 12, 11, 0, 0, 1, 0, time.UTC))
	s.Write(KindEvent, model.Event{Name: "day2"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v %v", st.Mode(), err)
	}
	for name, want := range map[string]string{"testportal-20261210.jsonl": "day1", "testportal-20261211.jsonl": "day2"} {
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v", name, st.Mode())
		}
		b, _ := os.ReadFile(p)
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("%s = %s", name, b)
		}
	}
	lines := strings.Split(strings.TrimSpace(string(readAll(t, dir))), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines = %d:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	kinds := []string{}
	for _, l := range lines {
		var r SinkRecord
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, r.Kind)
	}
	if got := strings.Join(kinds, ","); got != "event,audit,event" {
		t.Fatalf("kinds = %s", got)
	}
}

func TestMemoryWritesEventsToSink(t *testing.T) {
	dir := t.TempDir()
	m := newMem(t, Options{DataDir: dir})
	m.AppendEvent(model.Event{CallID: "c1", Name: "hangup"})
	m.AppendUnverified(model.Event{CallID: "c1", Name: "forged"})
	m.Record(KindAudit, map[string]string{"action": "call.dial"})
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	b := readAll(t, dir)
	for _, want := range []string{`"hangup"`, `"forged"`, `"call.dial"`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}
}

func TestSinkDropsWhenQueueFull(t *testing.T) {
	dir := t.TempDir()
	gate := make(chan struct{})
	s, err := openSink(SinkOptions{Dir: dir, Queue: 2, Clock: func() time.Time { return t0 }}, gate)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		s.Write(KindAudit, i)
	}
	if got := s.Dropped(); got != 3 {
		t.Fatalf("dropped = %d, want 3", got)
	}
	close(gate)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.Write(KindAudit, "after close")
	if got := s.Dropped(); got != 4 {
		t.Fatalf("dropped after close = %d, want 4", got)
	}
	if n := bytes.Count(readAll(t, dir), []byte("\n")); n != 2 {
		t.Fatalf("lines = %d, want 2", n)
	}
}

func TestSinkFileCap(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSink(SinkOptions{Dir: dir, MaxFileBytes: 200, Clock: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		s.Write(KindAudit, strings.Repeat("a", 40)) // about 100 bytes a line
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	b := readAll(t, dir)
	if len(b) > 200 || bytes.Count(b, []byte("\n")) != 2 {
		t.Fatalf("file %d bytes, %d lines", len(b), bytes.Count(b, []byte("\n")))
	}
	if s.Dropped() != 8 {
		t.Fatalf("dropped = %d, want 8", s.Dropped())
	}
}

func TestCheckRunsRestored(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	write := func(at time.Time, recs ...CheckRunRecord) {
		s, err := OpenSink(SinkOptions{Dir: dir, Clock: func() time.Time { return at }})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			s.Write(KindCheckRun, r)
		}
		s.Write(KindEvent, model.Event{Name: "not a run"})
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(now.Add(-8*24*time.Hour), CheckRunRecord{Run: &checks.Run{ID: "old", CheckID: "busy"}})
	write(now.Add(-6*24*time.Hour), CheckRunRecord{Run: &checks.Run{ID: "r1", CheckID: "busy"}})
	write(now.Add(-time.Hour),
		CheckRunRecord{Run: &checks.Run{ID: "r2", CheckID: "answer"}},
		CheckRunRecord{Run: &checks.Run{ID: "r1", CheckID: "busy", Verdict: checks.VerdictPass, Notes: "486 seen"}},
		CheckRunRecord{Meta: &checks.Meta{Trunk: "vobiz-1", Tester: "Asha"}})
	// A line too long to read back and a broken line are skipped.
	f, err := os.OpenFile(filepath.Join(dir, FileName(now)), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(strings.Repeat("x", maxLineBytes+10) + "\n{broken\n")
	_ = f.Close()

	var b checks.Book
	n, err := RestoreInto(dir, now, &b)
	if err != nil || n != 2 {
		t.Fatalf("restored %d, err %v", n, err)
	}
	runs := b.Runs()
	if runs[0].ID != "r1" || runs[0].Verdict != checks.VerdictPass || runs[0].Notes != "486 seen" || runs[1].ID != "r2" {
		t.Fatalf("runs = %+v", runs)
	}
	if b.Meta().Trunk != "vobiz-1" {
		t.Fatalf("meta = %+v", b.Meta())
	}
	if n, err := RestoreInto(filepath.Join(dir, "missing"), now, &checks.Book{}); n != 0 || err != nil {
		t.Fatalf("missing dir: %d %v", n, err)
	}
}
