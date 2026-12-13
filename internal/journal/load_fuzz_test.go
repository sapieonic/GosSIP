package journal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// FuzzJournalLoad (audit DOS-7) writes arbitrary bytes as one journal entry and
// loads the journal as the edge does at boot. Load must never panic (a panic at boot is a
// crash loop) and must either return the entry valid or rename the file to .corrupt.
func FuzzJournalLoad(f *testing.F) {
	const id = "call_01KBZ3HWBYHHHHHHHHHHHHHHHH"
	good, err := json.Marshal(testEntry(id, 1))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good)
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":1,"call_id":"` + id + `","dialog":{"dest":"1.2.3.4:0"}}`))
	f.Add([]byte(`{"version":1,"created_at":"9999-12-31T23:59:59Z","dialog":{"route_set":[null]}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		dir := t.TempDir()
		j, err := Open(Options{SpoolDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		p := filepath.Join(dir, SubDir, id+suffix)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		es, err := j.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(es) == 1 {
			if err := es[0].Validate(); err != nil {
				t.Fatalf("loaded an invalid entry: %v", err)
			}
			return
		}
		if _, err := os.Stat(p + corruptSuffix); err != nil {
			t.Fatalf("rejected entry not renamed to .corrupt: %v", err)
		}
	})
}
