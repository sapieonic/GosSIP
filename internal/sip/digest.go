package sip

import (
	"errors"
	"fmt"

	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

// ErrRealmMismatch means a 401/407 challenge named a realm other than the
// one configured for the trunk. Treat it as auth_rejected and do not answer
// the challenge: our credentials must not be offered to another realm.
var ErrRealmMismatch = errors.New("sip: digest realm mismatch")

// ErrNoChallenge means a 401/407 carried no parseable digest challenge.
var ErrNoChallenge = errors.New("sip: no digest challenge")

// Challenge returns the digest challenge of a 401 (WWW-Authenticate) or 407
// (Proxy-Authenticate) response. sipgo answers challenges itself through
// icholy/digest; this exists to inspect them first.
func Challenge(res *siplib.Response) (*digest.Challenge, error) {
	name := "WWW-Authenticate"
	if res.StatusCode == 407 {
		name = "Proxy-Authenticate"
	}
	h := res.GetHeader(name)
	if h == nil {
		return nil, ErrNoChallenge
	}
	ch, err := digest.ParseChallenge(h.Value())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoChallenge, err)
	}
	return ch, nil
}

// CheckRealm verifies the challenge of a 401/407 against the trunk's
// configured realm before credentials are sent (LE §2.5: sipgo takes the
// realm from the challenge and cannot be told one). An empty want accepts
// any realm. The challenge's realm is returned either way when it parsed.
func CheckRealm(res *siplib.Response, want string) (string, error) {
	ch, err := Challenge(res)
	if err != nil {
		return "", err
	}
	if want != "" && ch.Realm != want {
		return ch.Realm, fmt.Errorf("%w: got %q, want %q", ErrRealmMismatch, ch.Realm, want)
	}
	return ch.Realm, nil
}
