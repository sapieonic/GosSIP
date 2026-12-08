package simtrunk

import (
	"crypto/rand"
	"encoding/hex"
	"sync"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

// digestAuth issues digest challenges and checks answers (RFC 2617/7616
// through icholy/digest, the same library sipgo uses as a client).
type digestAuth struct {
	mu     sync.Mutex
	nonces map[string]*digest.Challenge
}

func newDigestAuth() *digestAuth {
	return &digestAuth{nonces: make(map[string]*digest.Challenge)}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// challenge creates a fresh challenge and returns the header to send.
func (a *digestAuth) challenge(code int, realm, algorithm string, qop bool) sip.Header {
	ch := &digest.Challenge{Realm: realm, Nonce: randomHex(16), Opaque: randomHex(8), Algorithm: algorithm}
	if qop {
		ch.QOP = []string{"auth"}
	}
	a.mu.Lock()
	a.nonces[ch.Nonce] = ch
	a.mu.Unlock()
	name := "WWW-Authenticate"
	if code == 407 {
		name = "Proxy-Authenticate"
	}
	return sip.NewHeader(name, ch.String())
}

// authResult is the outcome of checking a request's credentials.
type authResult int

const (
	authMissing authResult = iota
	authInvalid
	authValid
)

// verify checks the Authorization (401) or Proxy-Authorization (407) header.
func (a *digestAuth) verify(req *sip.Request, code int, lookup func(user string) (password string, ok bool)) (authResult, string) {
	name := "Authorization"
	if code == 407 {
		name = "Proxy-Authorization"
	}
	h := req.GetHeader(name)
	if h == nil {
		return authMissing, ""
	}
	cred, err := digest.ParseCredentials(h.Value())
	if err != nil {
		return authInvalid, ""
	}
	a.mu.Lock()
	ch, ok := a.nonces[cred.Nonce]
	a.mu.Unlock()
	if !ok || cred.Realm != ch.Realm {
		return authInvalid, cred.Username
	}
	password, known := lookup(cred.Username)
	if !known {
		return authInvalid, cred.Username
	}
	want, err := digest.Digest(ch, digest.Options{
		Method:   string(req.Method),
		URI:      cred.URI,
		Username: cred.Username,
		Password: password,
		Cnonce:   cred.Cnonce,
		Count:    cred.Nc,
	})
	if err != nil || want.Response != cred.Response {
		return authInvalid, cred.Username
	}
	return authValid, cred.Username
}
