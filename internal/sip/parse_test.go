package sip

import (
	"errors"
	"testing"

	siplib "github.com/emiago/sipgo/sip"
)

const sampleInvite = "INVITE sip:+919812345678@sip.carrier.example;user=phone SIP/2.0\r\n" +
	"Via: SIP/2.0/UDP 203.0.113.10:5060;branch=z9hG4bK776asdhds;rport\r\n" +
	"Max-Forwards: 70\r\n" +
	"To: <sip:+919812345678@sip.carrier.example>\r\n" +
	"From: \"Agency\" <sip:+918000000000@203.0.113.10>;tag=1928301774\r\n" +
	"Call-ID: a84b4c76e66710@pc33.example\r\n" +
	"CSeq: 314159 INVITE\r\n" +
	"Contact: <sip:gossip@203.0.113.10:5060>\r\n" +
	"P-Asserted-Identity: \"Bob\" <sip:+918000000000@203.0.113.10;user=phone>, <tel:+918000000000>\r\n" +
	"Supported: timer, 100rel\r\nk: replaces\r\n" +
	"Session-Expires: 1800;refresher=uac\r\nMin-SE: 90\r\n" +
	"Reason: Q.850;cause=16;text=\"Normal, clearing\"\r\n" +
	"Content-Type: application/sdp\r\n" +
	"Content-Length: 4\r\n\r\nv=0\n"

func TestParseMessage(t *testing.T) {
	m, err := ParseMessage([]byte(sampleInvite))
	if err != nil {
		t.Fatal(err)
	}
	req, ok := m.(*siplib.Request)
	if !ok || req.Method != siplib.INVITE {
		t.Fatalf("got %T", m)
	}
	if _, err := ParseMessage([]byte("not sip")); err == nil {
		t.Fatal("garbage parsed")
	}
	if _, err := ParseMessage(nil); err == nil {
		t.Fatal("empty parsed")
	}
	if errors.Is(err, ErrParserPanic) {
		t.Fatal("unexpected panic marker")
	}
}

// exercise touches every accessor the edge uses on a received message, so
// that lazy header parsing inside sipgo is fuzzed too. It returns the
// recovered panic, if any.
func exercise(m siplib.Message) (rec any) {
	defer func() { rec = recover() }()
	_ = m.String()
	_ = m.Via()
	_ = m.From()
	_ = m.To()
	_ = m.CallID()
	_ = m.CSeq()
	_ = m.ContentLength()
	_ = m.Body()
	_, _ = dialogIDs(m)
	_ = ReasonsFromMessage(m)
	_ = OptionTags(m, HeaderSupported)
	_ = UnsupportedTags(m, "timer")
	_, _, _ = SessionExpiresFromMessage(m)
	_, _, _ = MinSEFromMessage(m)
	_, _ = RetryAfterFromMessage(m)
	switch m := m.(type) {
	case *siplib.Request:
		_ = m.Contact()
		_ = m.MaxForwards()
		_ = m.Recipient.String()
		_, _ = CallerID(m)
	case *siplib.Response:
		_ = m.Contact()
		_, _ = Challenge(m)
	}
	return nil
}

// dialogIDs is a test helper calling sipgo's dialog id functions.
func dialogIDs(m siplib.Message) (string, error) {
	switch m := m.(type) {
	case *siplib.Request:
		if _, err := siplib.DialogIDFromRequestUAS(m); err != nil {
			return "", err
		}
		return siplib.DialogIDFromRequestUAC(m)
	case *siplib.Response:
		return siplib.DialogIDFromResponse(m)
	}
	return "", nil
}

func TestExerciseSample(t *testing.T) {
	m, err := ParseMessage([]byte(sampleInvite))
	if err != nil {
		t.Fatal(err)
	}
	if rec := exercise(m); rec != nil {
		t.Fatal(rec)
	}
}

func FuzzSIPMessage(f *testing.F) {
	f.Add([]byte(sampleInvite))
	f.Add([]byte("OPTIONS sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\nContent-Length: 0\r\n\r\n"))
	f.Add([]byte("SIP/2.0 407 Proxy Authentication Required\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\n" +
		"From: <sip:a@b>;tag=1\r\nTo: <sip:c@d>;tag=2\r\nCall-ID: x\r\nCSeq: 1 INVITE\r\n" +
		"Proxy-Authenticate: Digest realm=\"r\", nonce=\"n\", qop=\"auth\"\r\nRetry-After: 30 (busy);duration=60\r\n" +
		"Require: 100rel\r\nRSeq: 1\r\nContent-Length: 0\r\n\r\n"))
	f.Add([]byte("BYE sip:a@b SIP/2.0\r\nv: SIP/2.0/TCP [2001:db8::1]:5060;branch=z9hG4bK2\r\nf: <sip:a@b>;tag=1\r\nt: <sip:c@d>;tag=2\r\ni: y\r\nCSeq: 2 BYE\r\nl: 0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ParseMessage(b)
		if errors.Is(err, ErrParserPanic) {
			t.Fatalf("sipgo parser panicked on %q: %v", b, err)
		}
		if err != nil {
			return
		}
		if rec := exercise(m); rec != nil {
			t.Fatalf("sipgo accessor panicked on %q: %v", b, rec)
		}
	})
}
