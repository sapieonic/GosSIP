package signing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"
)

// referenceSignature computes the v1 signature independently of the package code.
func referenceSignature(secret, method, url, ts, nonce, consumer string, body []byte) string {
	sum := sha256.Sum256(body)
	msg := "v1\n" + method + "\n" + url + "\n" + ts + "\n" + nonce + "\n" + consumer + "\n" + hex.EncodeToString(sum[:])
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// FuzzVerify checks that header parsing never panics and that Verify never accepts a request
// unless one of its v1 entries is the HMAC of the request under the verifier's secret, with
// the right consumer and a timestamp inside the window. It also checks that a request signed
// with Sign over the same fuzzed method, URL and body always verifies.
func FuzzVerify(f *testing.F) {
	for _, v := range loadVectors(f) {
		f.Add(v.Headers[HeaderConsumer], v.Headers[HeaderTimestamp], v.Headers[HeaderNonce], v.Headers[HeaderSignature], v.Method, v.URL, v.body(f))
	}
	f.Add("agency", "1796724930", testNonce, "v1=,v1=,v1=,v1=,v1=", "POST", testURL, []byte{})
	f.Add("", "", "", "", "", "", []byte(nil))
	f.Add("agency", "999999999999", testNonce, " v1 = x , ,v2=", "GET", "wss://a/b?c", []byte{0xff, 0})

	now := time.Unix(testTS+7, 0)
	f.Fuzz(func(t *testing.T, consumer, ts, nonce, sig, method, url string, body []byte) {
		v := &Verifier{
			Consumer: "agency",
			Secrets:  []string{testSecret},
			Nonces:   NewMemoryNonceCache(func() time.Time { return now }, 16),
			Now:      func() time.Time { return now },
		}
		h := http.Header{}
		h[HeaderConsumer] = []string{consumer}
		h[HeaderTimestamp] = []string{ts}
		h[HeaderNonce] = []string{nonce}
		h[HeaderSignature] = []string{sig}

		err := v.Verify(h, method, url, body)
		if err != nil && KindOf(err) == "" {
			t.Fatalf("unexpected error type: %v", err)
		}
		if err == nil {
			if consumer != "agency" {
				t.Fatalf("accepted consumer %q", consumer)
			}
			want := "v1=" + referenceSignature(testSecret, method, url, ts, nonce, consumer, body)
			found := false
			for e := range strings.SplitSeq(sig, ",") {
				if strings.Trim(e, " \t") == want {
					found = true
				}
			}
			if !found {
				t.Fatalf("accepted without a matching HMAC: sig %q", sig)
			}
			pts, ok := parseTimestamp(ts)
			if !ok || pts < now.Unix()-300 || pts > now.Unix()+300 {
				t.Fatalf("accepted timestamp %q", ts)
			}
		}

		// Round trip: a properly signed request over the same method, URL and body verifies.
		good := http.Header{}
		SetHeaders(good, []string{testSecretNew, testSecret}, method, url, "agency", now, body)
		if err := v.Verify(good, method, url, body); err != nil {
			t.Fatalf("round trip failed: %v", err)
		}
	})
}
