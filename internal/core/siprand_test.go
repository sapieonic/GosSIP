package core

import (
	"strings"
	"testing"
)

// NewSIPTag and NewSIPBranch give distinct values of crypto/rand length; a branch keeps the
// RFC 3261 magic cookie.
func TestNewSIPTagAndBranch(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		tag, br := NewSIPTag(), NewSIPBranch()
		if len(tag) != 26 || seen[tag] {
			t.Fatalf("tag %q", tag)
		}
		if !strings.HasPrefix(br, "z9hG4bK.") || len(br) != len("z9hG4bK.")+26 || seen[br] {
			t.Fatalf("branch %q", br)
		}
		seen[tag], seen[br] = true, true
	}
}
