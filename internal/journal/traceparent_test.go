package journal

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestTraceParentRoundTrip: the call span's traceparent is saved and loaded with its entry,
// and an entry written before the field existed (no "traceparent" key) still loads, with
// an empty TraceParent (call.recover is then a root).
func TestTraceParentRoundTrip(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir)
	with, without := testEntry(newCallID(), 1), testEntry(newCallID(), 2)
	with.TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	j.Save(with)
	j.Close()
	// An older process's file: the same JSON without the key.
	old := mustJSON(t, without)
	if strings.Contains(old, "traceparent") {
		t.Fatalf("an empty traceparent is written: %s", old)
	}
	if err := os.WriteFile(filepath.Join(dir, SubDir, without.CallID+suffix), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	j2 := open(t, dir)
	defer j2.Close()
	got := load(t, j2)
	with.Version, without.Version = entryVersion, entryVersion
	if !reflect.DeepEqual(got, []Entry{with, without}) {
		t.Fatalf("Load =\n%+v\nwant\n%+v", got, []Entry{with, without})
	}
	b, err := os.ReadFile(filepath.Join(dir, SubDir, with.CallID+suffix))
	if err != nil || !strings.Contains(string(b), `"traceparent":"`+with.TraceParent+`"`) {
		t.Fatalf("stored entry %s, %v", b, err)
	}
}
