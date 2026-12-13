package core

import (
	"crypto/rand"

	"github.com/oklog/ulid/v2"
)

// NewULID returns a new ULID string (26 characters, Crockford base32) for the current time,
// with 80 fresh bits from crypto/rand. Every id the edge issues (boot_, call_, str_, evt_
// and the SIP Call-ID) comes from here.
//
// ulid.Make's default entropy is math/rand seeded with the start time (a 31-bit seed): one
// observed id, such as the boot id on /v1/health, would predict the rest (audit VOIP-8).
// A monotonic reader is not used either: it makes the next id in the same millisecond the
// previous one plus a random value below 2^32, so an observed id would narrow its
// neighbours to 2^32 guesses (review D6). Ids made in the same millisecond therefore do
// not sort in the order they were made; nothing relies on that order (lists sort by time,
// and ids only break ties).
func NewULID() string {
	return ulid.MustNew(ulid.Now(), rand.Reader).String()
}
