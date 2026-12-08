package sdp

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzParseOffer feeds arbitrary bodies to the offer and answer paths. They
// must never panic, and whatever they accept must yield a well-formed answer
// that we can parse back.
func FuzzParseOffer(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join("testdata", "golden", "*.offer.sdp"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(b)
		}
	}
	f.Add([]byte(answerTmpl + "m=audio 4000 RTP/AVP 8\r\n"))
	f.Add([]byte("v=0\nm=audio 1 RTP/AVP 0\nc=IN IP4 0.0.0.0\n"))
	f.Fuzz(func(t *testing.T, body []byte) {
		s := NewSession(local, 1)
		ans, n, err := s.Answer(body, nil)
		if err == nil {
			if !n.Codec.Valid() {
				t.Fatalf("negotiated invalid codec %v", n.Codec)
			}
			if _, err := parseRemote(ans); err != nil {
				t.Fatalf("our answer does not parse: %v\n%s", err, ans)
			}
		}
		o := NewSession(local, 1)
		o.Offer(nil)
		if n, err := o.ApplyAnswer(body); err == nil && !n.Codec.Valid() {
			t.Fatalf("applied invalid codec %v", n.Codec)
		}
	})
}
