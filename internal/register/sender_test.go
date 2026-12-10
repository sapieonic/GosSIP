package register

import (
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

var ourContact = siplib.Uri{Scheme: "sip", User: "918047112233", Host: "198.51.100.7", Port: 5062}

func response(t testing.TB, status string, headers ...string) *siplib.Response {
	t.Helper()
	raw := "SIP/2.0 " + status + "\r\n" +
		"Via: SIP/2.0/UDP 198.51.100.7:5062;branch=z9hG4bK1\r\n" +
		"From: <sip:acct_1@carrier.test>;tag=a\r\nTo: <sip:acct_1@carrier.test>;tag=b\r\n" +
		"Call-ID: c1\r\nCSeq: 2 REGISTER\r\n"
	for _, h := range headers {
		raw += h + "\r\n"
	}
	raw += "Content-Length: 0\r\n\r\n"
	msg, err := sip.ParseMessage([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return msg.(*siplib.Response)
}

func TestParseResponse(t *testing.T) {
	const asked = 300 * time.Second
	tests := []struct {
		name    string
		status  string
		headers []string
		want    Result
	}{
		{"contact expires wins", "200 OK", []string{
			"Contact: <sip:other@203.0.113.9>;expires=999",
			"Contact: <sip:918047112233@198.51.100.7:5062>;expires=120",
			"Expires: 60",
		}, Result{Status: 200, Granted: 120 * time.Second}},
		{"contact list in one header", "200 OK", []string{
			"Contact: <sip:other@203.0.113.9>;expires=999, <sip:918047112233@198.51.100.7:5062>;expires=90",
		}, Result{Status: 200, Granted: 90 * time.Second}},
		{"expires header", "200 OK", []string{"Contact: <sip:other@203.0.113.9>;expires=999", "Expires: 60"},
			Result{Status: 200, Granted: 60 * time.Second}},
		{"nothing granted: what we asked", "200 OK", nil, Result{Status: 200, Granted: asked}},
		{"contact expires=0: removed", "200 OK", []string{
			"Contact: <sip:918047112233@198.51.100.7:5062>;expires=0", "Expires: 60",
		}, Result{Status: 200}},
		{"expires header 0: removed", "200 OK", []string{"Expires: 0"}, Result{Status: 200}},
		{"bad expires ignored", "200 OK", []string{"Expires: soon"}, Result{Status: 200, Granted: asked}},
		{"423", "423 Interval Too Brief", []string{"Min-Expires: 600"}, Result{Status: 423, MinExpires: 600 * time.Second}},
		{"423 without Min-Expires", "423 Interval Too Brief", nil, Result{Status: 423}},
		{"503 retry-after", "503 Service Unavailable", []string{"Retry-After: 42 (maintenance);duration=60"},
			Result{Status: 503, RetryAfter: 42 * time.Second}},
		{"403 is auth", "403 Forbidden", nil, Result{Status: 403, AuthFailed: true}},
		{"second 401 is auth", "401 Unauthorized", nil, Result{Status: 401, AuthFailed: true}}, //nolint:misspell // SIP reason phrase
		{"404", "404 Not Found", nil, Result{Status: 404}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseResponse(response(t, tt.status, tt.headers...), ourContact, asked)
			got.Err = nil
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSameContact(t *testing.T) {
	a := siplib.Uri{Scheme: "sip", User: "u", Host: "198.51.100.7"}
	b := siplib.Uri{Scheme: "sip", User: "u", Host: "198.51.100.7", Port: 5060}
	if !sameContact(a, b) {
		t.Fatal("default port not matched")
	}
	b.Port = 5062
	if sameContact(a, b) {
		t.Fatal("different port matched")
	}
}

func TestErrorText(t *testing.T) {
	long := Result{Status: 500, Err: errorString(strings.Repeat("x", 400))}
	if n := len(errorText(long)); n != 256 {
		t.Fatalf("last_error length %d", n)
	}
	if s := errorText(Result{Status: 404}); s != "registrar answered 404" {
		t.Fatalf("%q", s)
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

// FuzzParseResponse feeds arbitrary responses to the REGISTER response
// reader: it must never panic and never grant a negative expiry.
func FuzzParseResponse(f *testing.F) {
	f.Add([]byte("SIP/2.0 200 OK\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\nCall-ID: c\r\nCSeq: 1 REGISTER\r\n" +
		"Contact: <sip:918047112233@198.51.100.7:5062>;expires=120\r\nExpires: 60\r\nContent-Length: 0\r\n\r\n"))
	f.Add([]byte("SIP/2.0 423 Interval Too Brief\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\nCall-ID: c\r\nCSeq: 1 REGISTER\r\n" +
		"Min-Expires: -5\r\nRetry-After: 99999999999999999999\r\nContent-Length: 0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		msg, err := sip.ParseMessage(b)
		if err != nil {
			return
		}
		res, ok := msg.(*siplib.Response)
		if !ok {
			return
		}
		r := parseResponse(res, ourContact, time.Minute)
		if r.Granted < 0 || r.MinExpires < 0 || r.RetryAfter < 0 {
			t.Fatalf("negative duration in %+v", r)
		}
	})
}
