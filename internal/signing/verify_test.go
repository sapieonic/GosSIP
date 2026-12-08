package signing

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testSecret    = "gsk_test_agency_7f3c2a9e41b84d0c9a6e5f1d2b3c4a5e"
	testSecretNew = "gsk_test_agency_next_0b1c2d3e4f5061728394a5b6c7d8e9f0"
	testURL       = "https://agency.internal.example/api/v1/gossip/events"
	testNonce     = "3f2a9c1e5b7d40a8b6c4e2f0a1b3c5d7"
	testTS        = int64(1796724930)
)

var testBody = []byte(`{"event":"ringing"}`)

func signedHeader(secrets []string, ts int64, nonce string) http.Header {
	h := http.Header{}
	h.Set(HeaderConsumer, "agency")
	h.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	h.Set(HeaderNonce, nonce)
	h.Set(HeaderSignature, Sign(secrets, http.MethodPost, testURL, ts, nonce, "agency", testBody))
	return h
}

func testVerifier(now int64, secrets ...string) *Verifier {
	clock := func() time.Time { return time.Unix(now, 0) }
	return &Verifier{Consumer: "agency", Secrets: secrets, Nonces: NewMemoryNonceCache(clock, 0), Now: clock}
}

func TestVerifyTable(t *testing.T) {
	good := Sign([]string{testSecret}, http.MethodPost, testURL, testTS, testNonce, "agency", testBody)
	goodVal := strings.TrimPrefix(good, "v1=")
	tests := []struct {
		name   string
		edit   func(h http.Header)
		now    int64
		skew   time.Duration
		secret []string
		want   Kind
	}{
		{name: "ok", want: KindOK},
		{name: "ok at +300", now: testTS + 300, want: KindOK},
		{name: "ok at -300", now: testTS - 300, want: KindOK},
		{name: "out at +301", now: testTS + 301, want: KindTimestampOutOfWindow},
		{name: "custom skew", now: testTS + 301, skew: 400 * time.Second, want: KindOK},
		{name: "custom skew out", now: testTS + 61, skew: time.Minute, want: KindTimestampOutOfWindow},
		{name: "missing consumer", edit: func(h http.Header) { h.Del(HeaderConsumer) }, want: KindMissingHeader},
		{name: "missing timestamp", edit: func(h http.Header) { h.Del(HeaderTimestamp) }, want: KindMissingHeader},
		{name: "missing nonce", edit: func(h http.Header) { h.Del(HeaderNonce) }, want: KindMissingHeader},
		{name: "missing signature", edit: func(h http.Header) { h.Del(HeaderSignature) }, want: KindMissingHeader},
		{name: "blank signature", edit: func(h http.Header) { h.Set(HeaderSignature, "  ") }, want: KindMissingHeader},
		{name: "empty consumer", edit: func(h http.Header) { h.Set(HeaderConsumer, "") }, want: KindMissingHeader},
		{name: "repeated nonce header", edit: func(h http.Header) { h.Add(HeaderNonce, testNonce) }, want: KindMissingHeader},
		{name: "nonce upper case", edit: func(h http.Header) { h.Set(HeaderNonce, strings.ToUpper(testNonce)) }, want: KindMissingHeader},
		{name: "nonce short", edit: func(h http.Header) { h.Set(HeaderNonce, testNonce[:31]) }, want: KindMissingHeader},
		{name: "consumer mismatch", edit: func(h http.Header) { h.Set(HeaderConsumer, "voice-core") }, want: KindConsumerMismatch},
		{name: "consumer case", edit: func(h http.Header) { h.Set(HeaderConsumer, "Agency") }, want: KindConsumerMismatch},
		{name: "timestamp letters", edit: func(h http.Header) { h.Set(HeaderTimestamp, "17967x4930") }, want: KindBadTimestamp},
		{name: "timestamp sign", edit: func(h http.Header) { h.Set(HeaderTimestamp, "+1796724930") }, want: KindBadTimestamp},
		{name: "timestamp negative", edit: func(h http.Header) { h.Set(HeaderTimestamp, "-1") }, want: KindBadTimestamp},
		{name: "timestamp 13 digits", edit: func(h http.Header) { h.Set(HeaderTimestamp, "1796724930000") }, want: KindBadTimestamp},
		{name: "timestamp leading zero is signed as is", edit: func(h http.Header) { h.Set(HeaderTimestamp, "01796724930") }, want: KindSignatureMismatch},
		{name: "spaces around entries", edit: func(h http.Header) { h.Set(HeaderSignature, "  v2=abc ,\t"+good+" ") }, want: KindOK},
		{name: "two header lines", edit: func(h http.Header) {
			h.Set(HeaderSignature, "v1=00")
			h.Add(HeaderSignature, good)
		}, want: KindOK},
		{name: "five entries", edit: func(h http.Header) { h.Set(HeaderSignature, "v1=a,v1=b,v1=c,v1=d,"+good) }, want: KindOK},
		{name: "six entries", edit: func(h http.Header) { h.Set(HeaderSignature, "v1=a,v1=b,v1=c,v1=d,v1=e,"+good) }, want: KindTooManySignatures},
		{name: "six empty entries", edit: func(h http.Header) { h.Set(HeaderSignature, ",,,,,") }, want: KindTooManySignatures},
		{name: "only v2", edit: func(h http.Header) { h.Set(HeaderSignature, "v2="+goodVal) }, want: KindNoV1Signature},
		{name: "V1 upper case prefix", edit: func(h http.Header) { h.Set(HeaderSignature, "V1="+goodVal) }, want: KindNoV1Signature},
		{name: "upper case hex", edit: func(h http.Header) { h.Set(HeaderSignature, "v1="+strings.ToUpper(goodVal)) }, want: KindSignatureMismatch},
		{name: "truncated", edit: func(h http.Header) { h.Set(HeaderSignature, good[:len(good)-1]) }, want: KindSignatureMismatch},
		{name: "no secrets", secret: []string{}, want: KindSignatureMismatch},
		{name: "two verifier secrets", secret: []string{testSecretNew, testSecret}, want: KindOK},
		{name: "wrong secret", secret: []string{testSecretNew}, want: KindSignatureMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := signedHeader([]string{testSecret}, testTS, testNonce)
			if tc.edit != nil {
				tc.edit(h)
			}
			now := tc.now
			if now == 0 {
				now = testTS + 7
			}
			secrets := []string{testSecret}
			if tc.secret != nil {
				secrets = tc.secret
			}
			v := testVerifier(now, secrets...)
			v.Skew = tc.skew
			err := v.Verify(h, http.MethodPost, testURL, testBody)
			if got := KindOf(err); got != tc.want {
				t.Fatalf("kind %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestVerifyTamper(t *testing.T) {
	h := signedHeader([]string{testSecret}, testTS, testNonce)
	tests := []struct {
		name, method, url string
		body              []byte
	}{
		{"method", http.MethodPut, testURL, testBody},
		{"lower-case method", "post", testURL, testBody},
		{"url path", http.MethodPost, testURL + "2", testBody},
		{"url default port", http.MethodPost, "https://agency.internal.example:443/api/v1/gossip/events", testBody},
		{"url host case", http.MethodPost, "https://Agency.internal.example/api/v1/gossip/events", testBody},
		{"body", http.MethodPost, testURL, []byte(`{"event":"answer"}`)},
		{"empty body", http.MethodPost, testURL, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := testVerifier(testTS, testSecret).Verify(h, tc.method, tc.url, tc.body)
			if KindOf(err) != KindSignatureMismatch {
				t.Fatalf("got %v, want signature_mismatch", err)
			}
		})
	}
}

func TestVerifyReplay(t *testing.T) {
	clock := func() time.Time { return time.Unix(testTS, 0) }
	cache := NewMemoryNonceCache(clock, 0)
	agency := &Verifier{Consumer: "agency", Secrets: []string{testSecret}, Nonces: cache, Now: clock}
	voice := &Verifier{Consumer: "voice-core", Secrets: []string{testSecret}, Nonces: cache, Now: clock}

	// A bad signature does not reach the replay cache.
	bad := signedHeader([]string{testSecretNew}, testTS, testNonce)
	if KindOf(agency.Verify(bad, http.MethodPost, testURL, testBody)) != KindSignatureMismatch {
		t.Fatal("bad signature accepted")
	}
	if cache.Len() != 0 {
		t.Fatalf("cache has %d entries after a rejected request", cache.Len())
	}

	h := signedHeader([]string{testSecret}, testTS, testNonce)
	if err := agency.Verify(h, http.MethodPost, testURL, testBody); err != nil {
		t.Fatal(err)
	}
	if KindOf(agency.Verify(h, http.MethodPost, testURL, testBody)) != KindNonceReplayed {
		t.Fatal("replay accepted")
	}
	// The same nonce from another consumer is a different key.
	hv := http.Header{}
	hv.Set(HeaderConsumer, "voice-core")
	hv.Set(HeaderTimestamp, strconv.FormatInt(testTS, 10))
	hv.Set(HeaderNonce, testNonce)
	hv.Set(HeaderSignature, Sign([]string{testSecret}, http.MethodPost, testURL, testTS, testNonce, "voice-core", testBody))
	if err := voice.Verify(hv, http.MethodPost, testURL, testBody); err != nil {
		t.Fatalf("same nonce, other consumer: %v", err)
	}
}

func TestVerifyMisconfigured(t *testing.T) {
	v := &Verifier{Consumer: "agency", Secrets: []string{testSecret}}
	err := v.Verify(signedHeader([]string{testSecret}, testTS, testNonce), http.MethodPost, testURL, testBody)
	if err == nil || KindOf(err) != "" {
		t.Fatalf("got %v, want a configuration error", err)
	}
}

func TestNonceTTL(t *testing.T) {
	tests := []struct {
		ttl, skew, want time.Duration
	}{
		{0, DefaultSkew, MinNonceTTL},
		{time.Minute, DefaultSkew, MinNonceTTL},
		{time.Hour, DefaultSkew, time.Hour},
		{0, 15 * time.Minute, 30 * time.Minute},
	}
	for _, tc := range tests {
		if got := (&Verifier{NonceTTL: tc.ttl}).nonceTTL(tc.skew); got != tc.want {
			t.Errorf("nonceTTL(ttl %v, skew %v) = %v, want %v", tc.ttl, tc.skew, got, tc.want)
		}
	}
}

func TestVerifyErrorText(t *testing.T) {
	err := fail(KindMissingHeader, HeaderNonce)
	if err.Error() != "signing: missing_header: X-Gossip-Nonce" {
		t.Errorf("Error() = %q", err.Error())
	}
	if (&VerifyError{Kind: KindNonceReplayed}).Error() != "signing: nonce_replayed" {
		t.Error("Error() without detail")
	}
	if KindOf(errors.Join(errors.New("x"), err)) != KindMissingHeader {
		t.Error("KindOf does not unwrap")
	}
	if KindOf(errors.New("x")) != "" || KindOf(nil) != KindOK {
		t.Error("KindOf of plain or nil error")
	}
}

func TestSignAndNonce(t *testing.T) {
	if Sign(nil, "GET", testURL, testTS, testNonce, "agency", nil) != "" {
		t.Error("no secrets should give an empty header")
	}
	two := Sign([]string{testSecret, testSecretNew}, "POST", testURL, testTS, testNonce, "agency", testBody)
	one := Sign([]string{testSecret}, "POST", testURL, testTS, testNonce, "agency", testBody)
	if !strings.HasPrefix(two, one+",v1=") || strings.Count(two, "v1=") != 2 {
		t.Errorf("rotation header %q does not start with the old secret's entry", two)
	}
	if BodySHA256(nil) != EmptyBodySHA256 {
		t.Error("empty body hash")
	}
	seen := map[string]bool{}
	for range 100 {
		n := NewNonce()
		if !validNonce(n) || seen[n] {
			t.Fatalf("bad or repeated nonce %q", n)
		}
		seen[n] = true
	}
}

func TestSetHeadersRoundTrip(t *testing.T) {
	now := time.Unix(testTS, 0)
	h := http.Header{}
	h.Set("X-Gossip-Event", "ringing")
	SetHeaders(h, []string{testSecret, testSecretNew}, http.MethodPost, testURL, "agency", now, testBody)
	if h.Get("X-Gossip-Event") != "ringing" || h.Get(HeaderTimestamp) != strconv.FormatInt(testTS, 10) {
		t.Fatalf("headers %v", h)
	}
	for _, s := range []string{testSecret, testSecretNew} {
		if err := testVerifier(testTS+1, s).Verify(h, http.MethodPost, testURL, testBody); err != nil {
			t.Fatalf("verifier with one rotation secret: %v", err)
		}
	}
	h2 := http.Header{}
	SetHeaders(h2, []string{testSecret}, http.MethodPost, testURL, "agency", now, testBody)
	if h2.Get(HeaderNonce) == h.Get(HeaderNonce) {
		t.Fatal("nonce reused")
	}
}
