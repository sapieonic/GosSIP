package signing

import (
	"crypto/hmac"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// NonceCache is the replay cache. Seen reports whether (consumer, nonce) was already
// recorded and still live; if not, it records it for ttl. It must be safe for concurrent use
// and the check-and-record must be atomic.
type NonceCache interface {
	Seen(consumer, nonce string, ttl time.Duration) bool
}

// Verifier checks signed requests for one consumer (api/signing.md §5). It is safe for
// concurrent use when Nonces is.
type Verifier struct {
	// Consumer is the consumer id the requests must carry in X-Gossip-Consumer.
	Consumer string
	// Secrets are the consumer's callback secrets: one, or two while rotating. A request is
	// accepted if any secret matches any v1 entry.
	Secrets []string
	// Skew is the accepted clock difference; zero means DefaultSkew (300 s).
	Skew time.Duration
	// NonceTTL is how long a nonce is remembered; it is raised to at least MinNonceTTL and
	// 2×Skew.
	NonceTTL time.Duration
	// Nonces is the replay cache. Required.
	Nonces NonceCache
	// Now returns the current time; nil means time.Now.
	Now func() time.Time
	// MaxBody is the largest body VerifyRequest and Middleware read; zero means
	// DefaultMaxBody (1 MiB).
	MaxBody int64
}

// NewVerifier returns a Verifier with default skew and an in-memory replay cache.
func NewVerifier(consumer string, secrets []string) *Verifier {
	return &Verifier{Consumer: consumer, Secrets: secrets, Nonces: NewMemoryNonceCache(nil, 0)}
}

// errNoNonceCache is a configuration error, not a verification result.
var errNoNonceCache = errors.New("signing: verifier has no nonce cache")

// Verify checks the signing headers in h for a request received with method on url (the URL
// handed to the edge, plus the query string received; see api/signing.md §5 on proxies) and
// the raw body bytes. It returns nil if the request is authentic and new, a *VerifyError if
// it must be rejected with 401, or another error if the Verifier is misconfigured.
//
// Checks run in the order of api/signing.md §5; the nonce is recorded only after a signature
// matched, so unsigned requests cannot fill the replay cache.
func (v *Verifier) Verify(h http.Header, method, url string, body []byte) error {
	if v.Nonces == nil {
		return errNoNonceCache
	}
	consumer, err := single(h, HeaderConsumer)
	if err != nil {
		return err
	}
	tsRaw, err := single(h, HeaderTimestamp)
	if err != nil {
		return err
	}
	nonce, err := single(h, HeaderNonce)
	if err != nil {
		return err
	}
	sigHeader := strings.Join(h.Values(HeaderSignature), ",")
	if strings.TrimSpace(sigHeader) == "" {
		return fail(KindMissingHeader, HeaderSignature)
	}
	if !validNonce(nonce) {
		return fail(KindMissingHeader, HeaderNonce+" is not 32 lower-case hex characters")
	}

	if consumer != v.Consumer {
		return fail(KindConsumerMismatch, "")
	}

	ts, ok := parseTimestamp(tsRaw)
	if !ok {
		return fail(KindBadTimestamp, "")
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	skew := v.Skew
	if skew <= 0 {
		skew = DefaultSkew
	}
	if d := now().Unix() - ts; d > int64(skew/time.Second) || -d > int64(skew/time.Second) {
		return fail(KindTimestampOutOfWindow, "")
	}

	entries, err := parseSignatures(sigHeader)
	if err != nil {
		return err
	}

	req := parsedRequest{
		consumer: consumer,
		nonce:    nonce,
		entries:  entries,
		canon:    canonical(method, url, tsRaw, nonce, consumer, BodySHA256(body)),
	}
	// The signature check is one statement so that the mutation guard (plan §4) can remove
	// it and the package still compiles; the tests must then fail.
	var sigErr error                        //nolint:staticcheck // S1021: kept apart so the guard line can be removed
	sigErr = req.matchSignatures(v.Secrets) // guard:M1
	if sigErr != nil {
		return sigErr
	}

	if v.Nonces.Seen(req.consumer, req.nonce, v.nonceTTL(skew)) {
		return fail(KindNonceReplayed, "")
	}
	return nil
}

// parsedRequest is what Verify has extracted from a request once the headers are checked.
type parsedRequest struct {
	consumer, nonce string
	entries         []string // values of the v1= entries
	canon           string   // canonical string rebuilt from the received request
}

// matchSignatures compares the expected signature for every secret with every v1 entry, in
// constant time and without an early exit, and fails unless some pair matches.
func (p parsedRequest) matchSignatures(secrets []string) error {
	matched := false
	for _, secret := range secrets {
		want := []byte(mac(secret, p.canon))
		for _, got := range p.entries {
			matched = hmac.Equal(want, []byte(got)) || matched
		}
	}
	if !matched {
		return fail(KindSignatureMismatch, "")
	}
	return nil
}

func (v *Verifier) nonceTTL(skew time.Duration) time.Duration {
	return max(v.NonceTTL, MinNonceTTL, 2*skew)
}

// single returns the one value of a header; a missing, empty or repeated header is rejected.
func single(h http.Header, name string) (string, error) {
	vals := h.Values(name)
	switch {
	case len(vals) == 0 || vals[0] == "":
		return "", fail(KindMissingHeader, name)
	case len(vals) > 1:
		return "", fail(KindMissingHeader, name+" is repeated")
	}
	return vals[0], nil
}

// parseTimestamp accepts 1–12 ASCII decimal digits.
func parseTimestamp(s string) (int64, bool) {
	if len(s) == 0 || len(s) > MaxTimestampDigits {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	ts, err := strconv.ParseInt(s, 10, 64)
	return ts, err == nil
}

func validNonce(s string) bool {
	if len(s) != NonceLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseSignatures splits the header on ",", trims spaces and keeps the values of "v1="
// entries. More than MaxSignatureEntries entries of any version, or no v1 entry, is an error.
func parseSignatures(h string) ([]string, error) {
	if strings.Count(h, ",") >= MaxSignatureEntries {
		return nil, fail(KindTooManySignatures, "")
	}
	var v1 []string
	for entry := range strings.SplitSeq(h, ",") {
		entry = strings.Trim(entry, " \t")
		if val, ok := strings.CutPrefix(entry, Version+"="); ok {
			v1 = append(v1, val)
		}
	}
	if len(v1) == 0 {
		return nil, fail(KindNoV1Signature, "")
	}
	return v1, nil
}
