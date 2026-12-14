package core

import (
	"testing"

	"github.com/oklog/ulid/v2"
)

// NewULID gives valid, unique ids whose time part never goes back, from crypto/rand
// entropy rather than the library's default.
func TestNewULID(t *testing.T) {
	prev := ulid.ULID{}
	seen := map[string]bool{}
	for range 10000 {
		s := NewULID()
		id, err := ulid.ParseStrict(s)
		if err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		if seen[s] || id.Time() < prev.Time() {
			t.Fatalf("%q after %q: not unique, or earlier", s, prev)
		}
		seen[s], prev = true, id
	}
}

// Every id carries 80 fresh random bits, also next to an id made in the same millisecond
// (review D6): with a monotonic reader the second id is the first plus a random value
// below 2^32, so its upper 48 bits of entropy repeat the first's and one observed id
// (the boot id, a Call-ID) would narrow its neighbours to 2^32 guesses.
func TestNewULIDFullEntropyWithinOneMillisecond(t *testing.T) {
	sameMS := 0
	prev := ulid.MustParseStrict(NewULID())
	for range 20000 {
		id := ulid.MustParseStrict(NewULID())
		if id.Time() == prev.Time() {
			sameMS++
			if a, b := id.Entropy(), prev.Entropy(); string(a[:6]) == string(b[:6]) {
				t.Fatalf("%s after %s in the same millisecond: upper 48 bits of entropy repeat", id, prev)
			}
		}
		prev = id
	}
	if sameMS == 0 {
		t.Fatal("no two ids in the same millisecond: the test proved nothing")
	}
}
