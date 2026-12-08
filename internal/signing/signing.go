// Package signing implements GosSIP request signing, version 1 (api/signing.md).
//
// The edge signs every request it sends to a consumer (callbacks, the inbound offer and the
// media WebSocket upgrade) with HMAC-SHA256 over a canonical string of the method, the exact
// URL, a timestamp, a nonce, the consumer id and the SHA-256 of the body. Sign, SetHeaders
// and SignRequest are the signing side; Verifier is the consumer side, used by the fake
// consumer and in tests.
//
// Secrets are passed as plain strings: one, or two while rotating (oldest first). They are
// never logged by this package.
package signing

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Header names (api/signing.md §2).
const (
	HeaderConsumer  = "X-Gossip-Consumer"
	HeaderTimestamp = "X-Gossip-Timestamp"
	HeaderNonce     = "X-Gossip-Nonce"
	HeaderSignature = "X-Gossip-Signature"
)

// Version is the signature scheme version, used as the first canonical field and as the
// prefix of each signature entry ("v1=").
const Version = "v1"

// Limits and defaults from api/signing.md §5.
const (
	// DefaultSkew is the largest accepted difference between the verifier's clock and the
	// signed timestamp.
	DefaultSkew = 300 * time.Second
	// MinNonceTTL is the shortest lifetime of a replay-cache entry: the whole ±300 s window.
	MinNonceTTL = 600 * time.Second
	// MaxSignatureEntries is the most entries a signature header may carry.
	MaxSignatureEntries = 5
	// MaxTimestampDigits is the longest accepted timestamp.
	MaxTimestampDigits = 12
	// NonceLen is the length of a nonce: 32 lower-case hex characters (128 bits).
	NonceLen = 32
)

// EmptyBodySHA256 is the body hash of a request without a body (the WebSocket upgrade).
const EmptyBodySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// BodySHA256 returns the lower-case hex SHA-256 of body.
func BodySHA256(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// CanonicalString returns the bytes that are signed (api/signing.md §3): seven fields joined
// by a line feed, without a trailing line feed. url is used byte for byte, as given.
func CanonicalString(method, url string, ts int64, nonce, consumer string, body []byte) string {
	return canonical(method, url, strconv.FormatInt(ts, 10), nonce, consumer, BodySHA256(body))
}

func canonical(method, url, ts, nonce, consumer, bodyHash string) string {
	var b strings.Builder
	b.Grow(len(Version) + len(method) + len(url) + len(ts) + len(nonce) + len(consumer) + len(bodyHash) + 6)
	for i, f := range [...]string{Version, method, url, ts, nonce, consumer, bodyHash} {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(f)
	}
	return b.String()
}

// mac returns the lower-case hex HMAC-SHA256 of msg with the secret's UTF-8 bytes as key.
func mac(secret, msg string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))
}

// signCanonical returns the signature header value for an already built canonical string.
func signCanonical(secrets []string, canon string) string {
	entries := make([]string, 0, len(secrets))
	for _, s := range secrets {
		entries = append(entries, Version+"="+mac(s, canon))
	}
	return strings.Join(entries, ",")
}

// Sign returns the X-Gossip-Signature header value: one "v1=<hex>" entry per secret, in the
// order given (oldest first while rotating), separated by ",". method must be upper case and
// url exactly the URL the request is sent to.
func Sign(secrets []string, method, url string, ts int64, nonce, consumer string, body []byte) string {
	return signCanonical(secrets, CanonicalString(method, url, ts, nonce, consumer, body))
}

// NewNonce returns a fresh nonce: 128 random bits from crypto/rand as 32 lower-case hex
// characters. Use a new one for every request and every retry.
func NewNonce() string {
	var b [NonceLen / 2]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (it aborts the program instead)
	return hex.EncodeToString(b[:])
}

// SetHeaders signs a request and sets the four signing headers on h, with a new nonce and
// the timestamp now. Other headers in h are left alone. It is the building block for
// SignRequest and for the WebSocket dialer, which only needs the headers (empty body).
func SetHeaders(h http.Header, secrets []string, method, url, consumer string, now time.Time, body []byte) {
	ts := now.Unix()
	nonce := NewNonce()
	h.Set(HeaderConsumer, consumer)
	h.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	h.Set(HeaderNonce, nonce)
	h.Set(HeaderSignature, Sign(secrets, method, url, ts, nonce, consumer, body))
}
