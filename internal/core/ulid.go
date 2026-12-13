package core

import (
	"crypto/rand"
	"io"

	"github.com/oklog/ulid/v2"
)

// ulidEntropy draws the random part of every id from crypto/rand, monotonic within a
// millisecond like ulid.Make, and safe for concurrent use. ulid.Make's default entropy is
// math/rand seeded with the start time (a 31-bit seed): one observed id, such as the boot id
// on /v1/health, would predict the rest (audit VOIP-8).
var ulidEntropy io.Reader = &ulid.LockedMonotonicReader{MonotonicReader: ulid.Monotonic(rand.Reader, 0)}

// NewULID returns a new ULID string (26 characters, Crockford base32) for the current time,
// with 80 bits from crypto/rand. Every id the edge issues (boot_, call_, str_, evt_ and the
// SIP Call-ID) comes from here.
func NewULID() string {
	ms := ulid.Now()
	id, err := ulid.New(ms, ulidEntropy)
	if err != nil {
		// The monotonic increment overflowed within one millisecond (about 2^-40 per
		// millisecond); fall back to fresh random bits, ordering within that ms lost.
		id = ulid.MustNew(ms, rand.Reader)
	}
	return id.String()
}
