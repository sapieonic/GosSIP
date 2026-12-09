package recording

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRaiseNextSequence: crash recovery (ADR 0030) raises the stored sequence of a
// recording whose call died, before the scan, so its recording callback comes after the
// recovered hangup; the scan keeps the raised value.
func TestRaiseNextSequence(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	crashRecording(t, dir, clk, testCallA, 50) // stored next_sequence 3 (testMeta)

	s := newTestSpool(t, dir, clk) // a new process
	it, ok, err := s.RaiseNextSequence(testCallA, 4)
	if err != nil || !ok || it.NextSequence != 4 {
		t.Fatalf("RaiseNextSequence = %+v, %v, %v", it, ok, err)
	}
	if disk := readMeta(t, dir, testCallA); disk.NextSequence != 4 {
		t.Fatalf("on disk next_sequence %d", disk.NextSequence)
	}
	// Never lowered.
	if it, ok, err := s.RaiseNextSequence(testCallA, 2); err != nil || !ok || it.NextSequence != 4 {
		t.Fatalf("lower: %+v, %v, %v", it, ok, err)
	}
	items, err := s.Scan()
	if err != nil || len(items) != 1 || items[0].NextSequence != 4 {
		t.Fatalf("Scan = %+v, %v", items, err)
	}

	// No item, or one the scan will delete without a callback: not pending.
	if _, ok, err := s.RaiseNextSequence(testCallB, 4); ok || err != nil {
		t.Fatalf("missing item: ok %v err %v", ok, err)
	}
	crashRecording(t, dir, clk, testCallB, 10)
	_ = os.Remove(filepath.Join(dir, testCallB+wavSuffix+tmpSuffix))
	s = newTestSpool(t, dir, clk)
	if _, ok, err := s.RaiseNextSequence(testCallB, 4); ok || err != nil {
		t.Fatalf("item without audio: ok %v err %v", ok, err)
	}
	if _, _, err := s.RaiseNextSequence("../etc/passwd", 4); err == nil {
		t.Fatal("a path was accepted as call id")
	}

	// A recording live in this process is refused.
	r, err := s.Start(testMeta("call_01KBZ3XAAAAAAAAAAAAAAAAAAA"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RaiseNextSequence("call_01KBZ3XAAAAAAAAAAAAAAAAAAA", 9); err == nil {
		t.Fatal("active recording accepted")
	}
	clk.Advance(time.Second)
	closeAndWait(t, r)
}
