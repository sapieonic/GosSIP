package auth

import (
	"crypto/sha256"
	"crypto/subtle"
)

// checkPassword compares user and pass with the configured ones in constant time: both
// are hashed to a fixed length first, both comparisons always run, and the results are
// combined without a branch (§4.2, guard:M11-cmp).
func (m *SessionManager) checkPassword(user, pass string) bool {
	if m.onCompare != nil {
		m.onCompare()
	}
	u := sha256.Sum256([]byte(user))
	p := sha256.Sum256([]byte(pass))
	userOK := subtle.ConstantTimeCompare(u[:], m.userHash[:])
	passOK := subtle.ConstantTimeCompare(p[:], m.passHash[:])
	ok := userOK & passOK // guard:M11-cmp
	return ok == 1
}
