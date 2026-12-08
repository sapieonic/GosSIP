package signing

import (
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	apifiles "github.com/sapieonic/gossip/api"
)

type vector struct {
	ID              string            `json:"id"`
	Method          string            `json:"method"`
	URL             string            `json:"url"`
	BodyUTF8        string            `json:"body_utf8"`
	BodyBase64      string            `json:"body_base64"`
	BodySHA256      string            `json:"body_sha256"`
	SigningSecrets  []string          `json:"signing_secrets"`
	CanonicalString string            `json:"canonical_string"`
	Headers         map[string]string `json:"headers"`
	VerifierCons    string            `json:"verifier_consumer"`
	VerifierSecrets []string          `json:"verifier_secrets"`
	VerifierNow     int64             `json:"verifier_now"`
	VerifierSeen    [][2]string       `json:"verifier_seen_nonces"`
	ExpectValid     bool              `json:"expect_valid"`
	ExpectReason    Kind              `json:"expect_reason"`
}

func loadVectors(t testing.TB) []vector {
	t.Helper()
	raw, err := fs.ReadFile(apifiles.Files, "fixtures/signing-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		SkewSeconds int      `json:"skew_seconds"`
		Vectors     []vector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.SkewSeconds != int(DefaultSkew/time.Second) {
		t.Fatalf("vectors use skew %d s, package default is %v", f.SkewSeconds, DefaultSkew)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	return f.Vectors
}

func (v vector) body(t testing.TB) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(v.BodyBase64)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != v.BodyUTF8 {
		t.Fatalf("%s: body_base64 and body_utf8 differ", v.ID)
	}
	return b
}

func (v vector) header() http.Header {
	h := http.Header{}
	for k, val := range v.Headers {
		h.Set(k, val)
	}
	return h
}

// TestVectorsSign is the signing direction. For valid vectors the canonical string and the
// signature header computed by this package equal the vector byte for byte. For invalid ones,
// signing the request as the verifier sees it must reproduce the header's signature exactly
// when the rejection is not about the signature (time, replay, version prefix), and must not
// when it is (signature or consumer mismatch).
func TestVectorsSign(t *testing.T) {
	for _, v := range loadVectors(t) {
		t.Run(v.ID, func(t *testing.T) {
			body := v.body(t)
			if got := BodySHA256(body); got != v.BodySHA256 {
				t.Fatalf("body hash %s, want %s", got, v.BodySHA256)
			}
			ts, err := strconv.ParseInt(v.Headers[HeaderTimestamp], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			nonce, consumer := v.Headers[HeaderNonce], v.Headers[HeaderConsumer]
			canon := CanonicalString(v.Method, v.URL, ts, nonce, consumer, body)
			// The header with any version prefix normalised to v1.
			var vals []string
			for e := range strings.SplitSeq(v.Headers[HeaderSignature], ",") {
				_, val, _ := strings.Cut(strings.TrimSpace(e), "=")
				vals = append(vals, "v1="+val)
			}
			header := strings.Join(vals, ",")

			switch v.ExpectReason {
			case KindOK:
				if canon != v.CanonicalString {
					t.Fatalf("canonical string:\n got %q\nwant %q", canon, v.CanonicalString)
				}
				if got := Sign(v.SigningSecrets, v.Method, v.URL, ts, nonce, consumer, body); got != v.Headers[HeaderSignature] {
					t.Fatalf("Sign:\n got %s\nwant %s", got, v.Headers[HeaderSignature])
				}
			case KindSignatureMismatch, KindConsumerMismatch:
				if got := signCanonical(v.VerifierSecrets, canon); strings.Contains(header, got) {
					t.Fatalf("verifier-side signature %s is in the header", got)
				}
				if got := signCanonical(v.SigningSecrets, v.CanonicalString); got != header && v.CanonicalString != canon {
					t.Fatalf("canonical string is neither the signed nor the verifier-side one")
				}
			default:
				if canon != v.CanonicalString {
					t.Fatalf("canonical string:\n got %q\nwant %q", canon, v.CanonicalString)
				}
				if got := signCanonical(v.SigningSecrets, canon); got != header {
					t.Fatalf("signature:\n got %s\nwant %s", got, header)
				}
			}
		})
	}
}

// TestVectorsVerify is the verifying direction: Verify returns the expected result and kind.
func TestVectorsVerify(t *testing.T) {
	for _, v := range loadVectors(t) {
		t.Run(v.ID, func(t *testing.T) {
			now := time.Unix(v.VerifierNow, 0)
			cache := NewMemoryNonceCache(func() time.Time { return now }, 0)
			for _, s := range v.VerifierSeen {
				if cache.Seen(s[0], s[1], MinNonceTTL) {
					t.Fatal("seed nonce already present")
				}
			}
			ver := &Verifier{
				Consumer: v.VerifierCons,
				Secrets:  v.VerifierSecrets,
				Nonces:   cache,
				Now:      func() time.Time { return now },
			}
			err := ver.Verify(v.header(), v.Method, v.URL, v.body(t))
			if got := KindOf(err); got != v.ExpectReason {
				t.Fatalf("Verify: kind %q (%v), want %q", got, err, v.ExpectReason)
			}
			if (err == nil) != v.ExpectValid {
				t.Fatalf("Verify valid=%v, want %v", err == nil, v.ExpectValid)
			}
			if v.ExpectValid {
				// The same request again is a replay.
				if got := KindOf(ver.Verify(v.header(), v.Method, v.URL, v.body(t))); got != KindNonceReplayed {
					t.Fatalf("second delivery: kind %q, want %q", got, KindNonceReplayed)
				}
			}
		})
	}
}
