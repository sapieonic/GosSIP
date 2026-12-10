package sip

import (
	"crypto/md5" //nolint:gosec // RFC 2617 digest uses MD5; this is an independent oracle.
	"encoding/hex"
	"strings"
	"testing"

	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

// md5hex is the RFC 2617 H() function.
func md5hex(parts ...string) string {
	sum := md5.Sum([]byte(strings.Join(parts, ":"))) //nolint:gosec // see import
	return hex.EncodeToString(sum[:])
}

// FuzzDigestChallenge feeds arbitrary WWW-Authenticate / Proxy-Authenticate values through
// Challenge and CheckRealm (which run on trunk responses before credentials are sent) and,
// when a challenge parses, computes the digest answer exactly as the dialog layer and the
// register loop do. Nothing may panic, a realm mismatch must never be accepted, and for
// MD5 challenges the response must equal an independent RFC 2617 / 7616 computation.
func FuzzDigestChallenge(f *testing.F) {
	for _, s := range []string{
		`Digest realm="sip.example", nonce="abc", algorithm=MD5`,
		`Digest realm="sip.example", nonce="abc", qop="auth"`,
		`Digest realm="sip.example", nonce="abc", qop="auth,auth-int", opaque="x"`,
		`Digest realm="sip.example", nonce="n", algorithm=SHA-256, qop=auth`,
		`Digest realm="", nonce=""`,
		`Basic realm="x"`,
		`Digest realm="a\"b", nonce="c"`,
		`Digest realm=unquoted, nonce=n, stale=true`,
	} {
		f.Add(s, uint16(401), "sip.example")
	}
	f.Fuzz(func(t *testing.T, value string, code uint16, want string) {
		status := 401
		if code%2 == 1 {
			status = 407
		}
		res := siplib.NewResponse(status, "Unauthorized") //nolint:misspell // SIP reason phrase (RFC 3261)
		name := "WWW-Authenticate"
		if status == 407 {
			name = "Proxy-Authenticate"
		}
		res.AppendHeader(siplib.NewHeader(name, value))

		realm, err := CheckRealm(res, want)
		if err == nil && want != "" && realm != want {
			t.Fatalf("realm %q accepted when %q was configured", realm, want)
		}
		ch, err := Challenge(res)
		if err != nil {
			return
		}
		const user, pass, uri = "u", "p", "sip:+919800000001@203.0.113.10"
		cred, err := digest.Digest(ch, digest.Options{Method: "INVITE", URI: uri, Username: user, Password: pass, Count: 1, Cnonce: "c0ffee"})
		if err != nil {
			return
		}
		alg := strings.ToUpper(ch.Algorithm)
		if alg != "" && alg != "MD5" {
			return
		}
		ha1 := md5hex(user, ch.Realm, pass)
		ha2 := md5hex("INVITE", uri)
		var expect string
		switch cred.QOP {
		case "":
			expect = md5hex(ha1, ch.Nonce, ha2)
		case "auth":
			expect = md5hex(ha1, ch.Nonce, "00000001", "c0ffee", "auth", ha2)
		default:
			return // auth-int hashes the body; covered by dialog tests
		}
		if cred.Response != expect {
			t.Fatalf("digest response %s, independent computation %s (challenge %q)", cred.Response, expect, value)
		}
	})
}
