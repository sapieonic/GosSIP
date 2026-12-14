package recording

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzSpoolScan (audit DOS-7) writes arbitrary metadata and audio for one call
// into a spool and runs the start-up scan the edge runs at boot. Scan must never panic (a
// panic at boot is a crash loop) and must not return items that fail validate.
func FuzzSpoolScan(f *testing.F) {
	const id = "call_01KBZ3HWBYHHHHHHHHHHHHHHHH"
	meta := func(state string) []byte {
		return []byte(`{"version":1,"state":"` + state + `","call_id":"` + id + `","consumer":"agency","direction":"outbound",` +
			`"callback_urls":{"recording":"https://agency.internal/rec"},"bucket":"b","region":"ap-south-1","prefix":"gossip/",` +
			`"key":"gossip/2026/12/08/` + id + `.wav","event_id":"evt_1","next_sequence":3,"started_at":"2026-12-08T10:00:00Z",` +
			`"duration_ms":0,"size_bytes":0,"created_at":"2026-12-08T10:00:00Z","attempts":0}`)
	}
	hdr := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x06\x00\x02\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x08\x00data\x00\x00\x00\x00")
	for _, st := range []string{"recording", "closed", "uploaded", "failed"} {
		f.Add(meta(st), hdr, uint8(1))
		f.Add(meta(st), append(append([]byte(nil), hdr...), make([]byte, 320)...), uint8(2))
	}
	f.Add([]byte(`{}`), []byte(nil), uint8(0))
	f.Fuzz(func(t *testing.T, m, wav []byte, mode uint8) {
		dir := t.TempDir()
		s, err := NewSpool(SpoolOptions{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+metaSuffix), m, 0o600); err != nil {
			t.Fatal(err)
		}
		switch mode % 3 {
		case 1:
			_ = os.WriteFile(filepath.Join(dir, id+wavSuffix), wav, 0o600)
		case 2:
			_ = os.WriteFile(filepath.Join(dir, id+wavSuffix+tmpSuffix), wav, 0o600)
		}
		items, err := s.Scan()
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if err := it.validate(); err != nil {
				t.Fatalf("Scan returned an invalid item: %v", err)
			}
		}
	})
}
