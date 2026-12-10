package dialog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/sip"
)

// authState is the digest challenge we answered last. Requests that need
// credentials again for the same realm (the INVITE retried after a 422)
// answer it with the next nonce count (RFC 7616 §3.4.5).
type authState struct {
	chal   *digest.Challenge
	header string // Authorization or Proxy-Authorization
	nc     int
}

// algorithmRank orders the digest algorithms we can answer; the strongest
// offered wins (RFC 8760 §2.4). MD5-sess and the other -sess variants are
// not supported: a challenge offering only those fails as auth_rejected.
var algorithmRank = map[string]int{
	"":            1, // MD5 by default
	"MD5":         1,
	"SHA-256":     3,
	"SHA-512-256": 4,
}

// pickChallenge returns the challenge of res (every WWW-Authenticate of a
// 401, every Proxy-Authenticate of a 407) we answer: one for the trunk's
// realm (any realm when none is configured) with an algorithm we support,
// the strongest when several are offered. The header name for the answer
// is returned too.
func (d *dialog) pickChallenge(res *siplib.Response) (*digest.Challenge, string, error) {
	name, answer := "WWW-Authenticate", "Authorization"
	if res.StatusCode == 407 {
		name, answer = "Proxy-Authenticate", "Proxy-Authorization"
	}
	want := ""
	if d.target.Auth != nil {
		want = d.target.Auth.Realm
	}
	var (
		best        *digest.Challenge
		realms      []string
		unsupported string // the algorithm of a challenge we cannot answer
		usable      bool   // some challenge was for our realm
		parsedAny   bool
	)
	for _, h := range res.GetHeaders(name) {
		ch, err := digest.ParseChallenge(h.Value())
		if err != nil {
			continue // another scheme, or garbage
		}
		parsedAny = true
		if want != "" && ch.Realm != want {
			realms = append(realms, ch.Realm)
			continue
		}
		ch.Algorithm = strings.ToUpper(strings.TrimSpace(ch.Algorithm))
		for i, q := range ch.QOP {
			ch.QOP[i] = strings.TrimSpace(q)
		}
		usable = true
		rank, ok := algorithmRank[ch.Algorithm]
		if !ok || !digest.CanDigest(ch) {
			unsupported = ch.Algorithm
			continue
		}
		if best == nil || rank > algorithmRank[best.Algorithm] {
			best = ch
		}
	}
	switch {
	case best != nil:
		return best, answer, nil
	case !parsedAny:
		return nil, "", sip.ErrNoChallenge
	case usable:
		return nil, "", fmt.Errorf("unsupported digest challenge (algorithm %q)", unsupported)
	default:
		return nil, "", fmt.Errorf("%w: got %q, want %q", sip.ErrRealmMismatch, realms[0], want)
	}
}

// authorize computes the Authorization (401) or Proxy-Authorization (407)
// header answering res for req, after checking the realm, and remembers
// the challenge for later requests. Unlike sipgo it hashes the real body
// for qop=auth-int (LE §2.5).
func (d *dialog) authorize(res *siplib.Response, req *siplib.Request) (siplib.Header, error) {
	if d.target.Auth == nil {
		return nil, errors.New("no credentials")
	}
	ch, name, err := d.pickChallenge(res)
	if err != nil {
		return nil, err
	}
	d.auth = &authState{chal: ch, header: name}
	return d.credentials(req)
}

// credentials answers the remembered challenge for req with the next nonce
// count and a new cnonce.
func (d *dialog) credentials(req *siplib.Request) (siplib.Header, error) {
	a, st := d.target.Auth, d.auth
	if a == nil || st == nil {
		return nil, errors.New("no credentials")
	}
	st.nc++
	body := bytes.Clone(req.Body())
	cred, err := digest.Digest(st.chal, digest.Options{
		Method:   string(req.Method),
		URI:      req.Recipient.String(),
		Username: a.Username,
		Password: a.Password.Reveal(),
		Count:    st.nc,
		GetBody:  func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil },
	})
	if err != nil {
		return nil, err
	}
	return siplib.NewHeader(st.header, cred.String()), nil
}

// copyCredentials puts the Authorization and Proxy-Authorization headers
// of inv on its ACK (RFC 3261 §13.2.2.4: the ACK for a 2xx carries the
// INVITE's credentials).
func copyCredentials(ack, inv *siplib.Request) {
	if inv == nil {
		return
	}
	for _, name := range []string{"Authorization", "Proxy-Authorization"} {
		for _, h := range inv.GetHeaders(name) {
			ack.AppendHeader(siplib.HeaderClone(h))
		}
	}
}
