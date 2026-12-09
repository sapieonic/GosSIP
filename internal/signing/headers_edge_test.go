package signing

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestVerifyHeaderOddities: what proxies and client libraries do to
// headers — whitespace, empty and odd entries, separators, lower-case
// prefixes, header lines split or joined — is accepted when the bytes the
// edge signed are still there and refused otherwise; nothing is ever
// accepted with a signature that does not match.
func TestVerifyHeaderOddities(t *testing.T) {
	t.Parallel()
	good := Sign([]string{testSecret}, http.MethodPost, testURL, testTS, testNonce, "agency", testBody)
	val := strings.TrimPrefix(good, "v1=")
	tests := []struct {
		name string
		edit func(h http.Header)
		want Kind
	}{
		{"leading comma", func(h http.Header) { h.Set(HeaderSignature, ","+good) }, KindOK},
		{"trailing comma", func(h http.Header) { h.Set(HeaderSignature, good+",") }, KindOK},
		{"tabs around", func(h http.Header) { h.Set(HeaderSignature, "\t"+good+"\t") }, KindOK},
		{"empty v1 then good", func(h http.Header) { h.Set(HeaderSignature, "v1=,"+good) }, KindOK},
		{"space after equals", func(h http.Header) { h.Set(HeaderSignature, "v1= "+val) }, KindSignatureMismatch},
		{"semicolon separator", func(h http.Header) { h.Set(HeaderSignature, "v2=x;"+good) }, KindNoV1Signature},
		{"value with parameter", func(h http.Header) { h.Set(HeaderSignature, good+";alg=sha256") }, KindSignatureMismatch},
		{"only empty v1", func(h http.Header) { h.Set(HeaderSignature, "v1=") }, KindSignatureMismatch},
		{"bare v1", func(h http.Header) { h.Set(HeaderSignature, "v1") }, KindNoV1Signature},
		{"six lines of one entry", func(h http.Header) {
			h.Del(HeaderSignature)
			for range 5 {
				h.Add(HeaderSignature, "v1=00")
			}
			h.Add(HeaderSignature, good)
		}, KindTooManySignatures},
		{"empty extra line", func(h http.Header) { h.Add(HeaderSignature, "") }, KindOK},
		{"timestamp with spaces", func(h http.Header) { h.Set(HeaderTimestamp, " 1796724930") }, KindBadTimestamp},
		{"timestamp 12 zeros", func(h http.Header) { h.Set(HeaderTimestamp, "000000000000") }, KindTimestampOutOfWindow},
		{"timestamp full-width digits", func(h http.Header) { h.Set(HeaderTimestamp, "１７９６７２４９３０") }, KindBadTimestamp},
		{"nonce with spaces", func(h http.Header) { h.Set(HeaderNonce, " "+testNonce[1:]) }, KindMissingHeader},
		{"nonce non-ASCII", func(h http.Header) { h.Set(HeaderNonce, "é"+testNonce[2:]) }, KindMissingHeader},
		{"consumer with spaces", func(h http.Header) { h.Set(HeaderConsumer, "agency ") }, KindConsumerMismatch},
		{"repeated consumer", func(h http.Header) { h.Add(HeaderConsumer, "agency") }, KindMissingHeader},
		{"repeated timestamp", func(h http.Header) { h.Add(HeaderTimestamp, "1796724930") }, KindMissingHeader},
		{"non-canonical key ignored", func(h http.Header) {
			h.Del(HeaderSignature)
			h["x-gossip-signature"] = []string{good}
		}, KindMissingHeader},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := signedHeader([]string{testSecret}, testTS, testNonce)
			tt.edit(h)
			err := testVerifier(testTS+1, testSecret).Verify(h, http.MethodPost, testURL, testBody)
			if got := KindOf(err); got != tt.want {
				t.Fatalf("kind %q (%v), want %q", got, err, tt.want)
			}
		})
	}
}

// TestVerifyRequestOverRealHeaders: header names arrive in any case on
// the wire; net/http canonicalises them before Verify sees them.
func TestVerifyRequestOverRealHeaders(t *testing.T) {
	t.Parallel()
	h := signedHeader([]string{testSecret}, testTS, testNonce)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, testURL, strings.NewReader(string(testBody)))
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(strings.ToLower(k), v) // Add canonicalises
		}
	}
	if _, err := testVerifier(testTS, testSecret).VerifyRequest(req, testURL); err != nil {
		t.Fatal(err)
	}
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("disk on fire") }
func (failingBody) Close() error             { return nil }

func TestSignRequestBodyError(t *testing.T) {
	t.Parallel()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, testURL, failingBody{})
	if err != nil {
		t.Fatal(err)
	}
	if err := SignRequest(req, "", "agency", []string{testSecret}, time.Unix(testTS, 0)); err == nil || req.Header.Get(HeaderSignature) != "" {
		t.Fatalf("SignRequest = %v, headers %v", err, req.Header)
	}
	req.Body = failingBody{}
	if _, err := testVerifier(testTS, testSecret).VerifyRequest(req, testURL); err == nil {
		t.Fatal("VerifyRequest with a failing body")
	}
	// No body and no header map: signs the empty body.
	req, _ = http.NewRequestWithContext(context.Background(), http.MethodGet, testURL, nil)
	req.Header = nil
	if err := SignRequest(req, testURL, "agency", []string{testSecret}, time.Unix(testTS, 0)); err != nil {
		t.Fatal(err)
	}
	if err := testVerifier(testTS, testSecret).Verify(req.Header, http.MethodGet, testURL, nil); err != nil {
		t.Fatal(err)
	}
}
