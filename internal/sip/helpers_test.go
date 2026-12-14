package sip

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"
)

func TestFormatNumber(t *testing.T) {
	tests := []struct {
		in   string
		f    NumberFormat
		cc   string
		want string
	}{
		{"+919812345678", FormatE164Plus, "91", "+919812345678"},
		{"+919812345678", FormatE164Digits, "91", "919812345678"},
		{"+919812345678", FormatNational0, "91", "09812345678"},
		{"+919812345678", FormatNational, "91", "9812345678"},
		{"+14155550100", FormatNational0, "1", "04155550100"},
		{"+14155550100", FormatNational, "1", "4155550100"},
		// foreign numbers cannot be national: international prefix
		{"+14155550100", FormatNational0, "91", "0014155550100"},
		{"+14155550100", FormatNational, "91", "0014155550100"},
		{"+919812345678", FormatNational, "", "00919812345678"},
		{"+91", FormatNational, "91", "0091"},
		// unknown format falls back to e164_plus
		{"+919812345678", NumberFormat("weird"), "91", "+919812345678"},
		// not E.164: unchanged
		{"9812345678", FormatNational, "91", "9812345678"},
		{"+91-98", FormatE164Digits, "91", "+91-98"},
		{"+", FormatE164Digits, "91", "+"},
		{"", FormatE164Plus, "91", ""},
	}
	for _, tt := range tests {
		if got := formatNumber(tt.in, tt.f, tt.cc); got != tt.want {
			t.Errorf("formatNumber(%q, %s, %q) = %q, want %q", tt.in, tt.f, tt.cc, got, tt.want)
		}
	}
}

func TestParseNumber(t *testing.T) {
	tests := []struct {
		in   string
		f    NumberFormat
		cc   string
		want string
		ok   bool
	}{
		{"+919812345678", FormatNational, "91", "+919812345678", true},
		{"919812345678", FormatE164Digits, "91", "+919812345678", true},
		{"919812345678", FormatE164Plus, "91", "+919812345678", true},
		{"09812345678", FormatNational0, "91", "+919812345678", true},
		{"919812345678", FormatNational0, "91", "+919812345678", true},
		{"9812345678", FormatNational, "91", "+919812345678", true},
		{"09812345678", FormatNational, "91", "+919812345678", true},
		{"0014155550100", FormatNational0, "91", "+14155550100", true},
		{"+91 (98) 123-456.78", FormatE164Plus, "91", "+919812345678", true},
		{"9812345678", FormatNational, "", "", false},
		{"09812345678", FormatNational0, "", "", false},
		{"anonymous", FormatE164Plus, "91", "", false},
		{"", FormatE164Plus, "91", "", false},
		{"+", FormatE164Plus, "91", "", false},
		{"+1234567890123456", FormatE164Plus, "91", "", false},
		{"98123*45", FormatNational, "91", "", false},
	}
	for _, tt := range tests {
		got, ok := ParseNumber(tt.in, tt.f, tt.cc)
		if got != tt.want || ok != tt.ok {
			t.Errorf("ParseNumber(%q, %s, %q) = %q, %v; want %q, %v", tt.in, tt.f, tt.cc, got, ok, tt.want, tt.ok)
		}
	}
	// Formatting then parsing with the same rule gives the number back.
	for _, f := range []NumberFormat{FormatE164Plus, FormatE164Digits, FormatNational0, FormatNational} {
		for _, n := range []string{"+919812345678", "+14155550100"} {
			if got, ok := ParseNumber(formatNumber(n, f, "91"), f, "91"); !ok || got != n {
				t.Errorf("%s round trip of %s = %q, %v", f, n, got, ok)
			}
		}
	}
}

// DialString accepts exactly the numbers a carrier with the same format reads back
// unchanged (ADR 0037): a national format must not turn +91 0… into the international
// "00…".
func TestDialString(t *testing.T) {
	tests := []struct {
		e164 string
		f    NumberFormat
		wire string
		ok   bool
	}{
		{"+919812345678", FormatE164Plus, "+919812345678", true},
		{"+919812345678", FormatE164Digits, "919812345678", true},
		{"+919812345678", FormatNational0, "09812345678", true},
		{"+919812345678", FormatNational, "9812345678", true},
		{"+447700900123", FormatNational0, "00447700900123", true},
		{"+447700900123", FormatNational, "00447700900123", true},
		{"+910441234567", FormatNational0, "00441234567", false},
		{"+91088212345678", FormatNational0, "0088212345678", false},
		{"+9100441234567", FormatNational, "00441234567", false},
		{"+910441234567", FormatNational, "0441234567", false},
		{"anonymous", FormatE164Plus, "anonymous", false},
		{"919812345678", FormatE164Digits, "919812345678", false},
	}
	for _, tt := range tests {
		wire, ok := DialString(tt.e164, tt.f, "91")
		if wire != tt.wire || ok != tt.ok {
			t.Errorf("DialString(%s, %s) = %q, %v; want %q, %v", tt.e164, tt.f, wire, ok, tt.wire, tt.ok)
		}
	}
}

func TestParseEnums(t *testing.T) {
	for _, s := range []string{"e164_plus", "e164_digits", "national_0", "national"} {
		if f, err := ParseNumberFormat(s); err != nil || string(f) != s {
			t.Errorf("ParseNumberFormat(%q) = %q, %v", s, f, err)
		}
	}
	if _, err := ParseNumberFormat("E164"); err == nil {
		t.Error("bad number format accepted")
	}
	for _, s := range []string{"from", "p_asserted_identity", "p_preferred_identity"} {
		if h, err := ParseCallerIDHeader(s); err != nil || string(h) != s {
			t.Errorf("ParseCallerIDHeader(%q) = %q, %v", s, h, err)
		}
	}
	if _, err := ParseCallerIDHeader("pai"); err == nil {
		t.Error("bad caller id header accepted")
	}
	for in, want := range map[string]Transport{"udp": UDP, "TCP": TCP, "Udp": UDP} {
		if got, err := ParseTransport(in); err != nil || got != want {
			t.Errorf("ParseTransport(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseTransport("tls"); err == nil {
		t.Error("tls accepted")
	}
	if TCP.Network() != "tcp" {
		t.Error("Network()")
	}
}

func TestSetCallerID(t *testing.T) {
	newReq := func() *siplib.Request {
		return siplib.NewRequest(siplib.INVITE, siplib.Uri{Scheme: "sip", User: "9812345678", Host: "sip.carrier.example"})
	}
	t.Run("from only, new From", func(t *testing.T) {
		req := newReq()
		SetCallerID(req, CallerIDFrom, "08000000000", "203.0.113.10")
		from := req.From()
		if from == nil || from.Address.User != "08000000000" || from.Address.Host != "203.0.113.10" {
			t.Fatalf("From = %v", from)
		}
		if tag, ok := from.Params.Get("tag"); !ok || tag == "" {
			t.Fatal("From without tag")
		}
		if req.GetHeader(HeaderPAI) != nil || req.GetHeader(HeaderPPI) != nil {
			t.Fatal("identity header added for from")
		}
	})
	t.Run("existing From keeps tag", func(t *testing.T) {
		req := newReq()
		f := &siplib.FromHeader{DisplayName: "X", Address: siplib.Uri{Scheme: "sip", User: "old", Host: "h", Port: 5060}, Params: siplib.NewParams()}
		f.Params.Add("tag", "keep")
		req.AppendHeader(f)
		SetCallerID(req, CallerIDFrom, "+918000000000", "203.0.113.10")
		if got := req.From(); got.Address.User != "+918000000000" || got.Address.Port != 0 || got.DisplayName != "X" {
			t.Fatalf("From = %v", got)
		}
		if tag, _ := req.From().Params.Get("tag"); tag != "keep" {
			t.Fatalf("tag = %q", tag)
		}
	})
	for _, tc := range []struct {
		h    CallerIDHeader
		name string
	}{{CallerIDPAssertedIdentity, HeaderPAI}, {CallerIDPPreferredIdentity, HeaderPPI}} {
		t.Run(string(tc.h), func(t *testing.T) {
			req := newReq()
			req.AppendHeader(siplib.NewHeader(tc.name, "<sip:stale@x>"))
			SetCallerID(req, tc.h, "+918000000000", "203.0.113.10")
			hs := req.GetHeaders(tc.name)
			if len(hs) != 1 || hs[0].Value() != "<sip:+918000000000@203.0.113.10>" {
				t.Fatalf("%s = %v", tc.name, hs)
			}
			if req.From().Address.User != "+918000000000" {
				t.Fatalf("From = %v", req.From())
			}
		})
	}
}

func TestCallerID(t *testing.T) {
	base := "INVITE sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\n" +
		"From: \"Anon\" <sip:anonymous@anonymous.invalid>;tag=1\r\nTo: <sip:a@b>\r\nCall-ID: x\r\nCSeq: 1 INVITE\r\n"
	tests := []struct {
		extra string
		want  Identity
	}{
		{"", Identity{User: "anonymous", Display: "Anon", Header: "From"}},
		{"P-Asserted-Identity: \"Bob\" <sip:+919800000000@carrier.example;user=phone>\r\n", Identity{User: "+919800000000", Display: "Bob", Header: HeaderPAI}},
		{"P-Asserted-Identity: <tel:+919800000001;cpc=ordinary>\r\n", Identity{User: "+919800000001", Header: HeaderPAI}},
		{"P-Asserted-Identity: <sip:carrier.example>, <tel:+919800000002>\r\n", Identity{User: "+919800000002", Header: HeaderPAI}},
		{"P-Preferred-Identity: <sip:+919800000003@x>\r\n", Identity{User: "+919800000003", Header: HeaderPPI}},
		{"P-Preferred-Identity: <sip:+919800000003@x>\r\nP-Asserted-Identity: <sip:+919800000004@x>\r\n", Identity{User: "+919800000004", Header: HeaderPAI}},
		{"P-Asserted-Identity: garbage <<<\r\n", Identity{User: "anonymous", Display: "Anon", Header: "From"}},
	}
	for _, tt := range tests {
		m, err := ParseMessage([]byte(base + tt.extra + "Content-Length: 0\r\n\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := CallerID(m.(*siplib.Request))
		if !ok || got != tt.want {
			t.Errorf("CallerID with %q = %+v, %v; want %+v", tt.extra, got, ok, tt.want)
		}
	}
	if _, ok := CallerID(siplib.NewRequest(siplib.INVITE, siplib.Uri{Scheme: "sip", Host: "x"})); ok {
		t.Error("CallerID without any identity")
	}
}

func msgWith(t *testing.T, headers string) siplib.Message {
	t.Helper()
	m, err := ParseMessage([]byte("SIP/2.0 200 OK\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\n" +
		"From: <sip:a@b>;tag=1\r\nTo: <sip:c@d>;tag=2\r\nCall-ID: x\r\nCSeq: 1 INVITE\r\n" + headers + "Content-Length: 0\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSessionExpires(t *testing.T) {
	tests := []struct {
		in   string
		want SessionExpires
		err  bool
	}{
		{"1800", SessionExpires{Delta: 1800}, false},
		{"1800;refresher=uac", SessionExpires{1800, "uac"}, false},
		{" 90 ; Refresher = UAS ", SessionExpires{90, "uas"}, false},
		{"1800;x=1;refresher=uas", SessionExpires{1800, "uas"}, false},
		{"1800;refresher=both", SessionExpires{}, true},
		{"", SessionExpires{}, true},
		{"abc", SessionExpires{}, true},
		{"-5", SessionExpires{}, true},
		{"99999999999", SessionExpires{}, true},
	}
	for _, tt := range tests {
		got, err := ParseSessionExpires(tt.in)
		if (err != nil) != tt.err || got != tt.want {
			t.Errorf("ParseSessionExpires(%q) = %v, %v", tt.in, got, err)
		}
	}
	if s := (SessionExpires{1800, "uac"}).String(); s != "1800;refresher=uac" {
		t.Errorf("String = %q", s)
	}
	if s := (SessionExpires{Delta: 90}).String(); s != "90" {
		t.Errorf("String = %q", s)
	}

	se, ok, err := SessionExpiresFromMessage(msgWith(t, "x: 600;refresher=uas\r\nMin-SE: 120;foo\r\n"))
	if err != nil || !ok || se != (SessionExpires{600, "uas"}) {
		t.Errorf("SessionExpiresFromMessage = %v, %v, %v", se, ok, err)
	}
	if n, ok, err := MinSEFromMessage(msgWith(t, "Min-SE: 120;foo\r\n")); err != nil || !ok || n != 120 {
		t.Errorf("MinSEFromMessage = %d, %v, %v", n, ok, err)
	}
	if _, ok, err := SessionExpiresFromMessage(msgWith(t, "")); ok || err != nil {
		t.Error("absent Session-Expires")
	}
	if _, ok, err := SessionExpiresFromMessage(msgWith(t, "Session-Expires: soon\r\n")); ok || err == nil {
		t.Error("bad Session-Expires accepted")
	}
	if _, ok, err := MinSEFromMessage(msgWith(t, "")); ok || err != nil {
		t.Error("absent Min-SE")
	}
	if _, err := ParseMinSE("x"); err == nil {
		t.Error("bad Min-SE accepted")
	}
}

func TestOptionTags(t *testing.T) {
	m := msgWith(t, "Supported: timer, 100rel\r\nk: Replaces,timer\r\nRequire: 100rel, Precondition\r\n")
	if got := OptionTags(m, HeaderSupported); !reflect.DeepEqual(got, []string{"timer", "100rel", "replaces"}) {
		t.Errorf("Supported = %v", got)
	}
	if !HasOptionTag(m, HeaderRequire, "100REL") || HasOptionTag(m, HeaderRequire, "timer") {
		t.Error("HasOptionTag")
	}
	if got := UnsupportedTags(m, "100rel", "timer"); !reflect.DeepEqual(got, []string{"precondition"}) {
		t.Errorf("UnsupportedTags = %v", got)
	}
	if got := OptionTags(msgWith(t, "Require: , ,\r\n"), HeaderRequire); len(got) != 0 {
		t.Errorf("empty Require = %v", got)
	}
}

func TestRetryAfter(t *testing.T) {
	tests := []struct {
		in   string
		want time.Duration
		err  bool
	}{
		{"30", 30 * time.Second, false},
		{"120 (I'm in a meeting)", 2 * time.Minute, false},
		{"18000;duration=3600", 5 * time.Hour, false},
		{"0", 0, false},
		{" 5 ", 5 * time.Second, false},
		{"", 0, true},
		{"soon", 0, true},
		{"0-10", 0, true},
		{"5x", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseRetryAfter(tt.in)
		if (err != nil) != tt.err || got != tt.want {
			t.Errorf("ParseRetryAfter(%q) = %v, %v", tt.in, got, err)
		}
	}
	if d, ok := RetryAfterFromMessage(msgWith(t, "Retry-After: 30\r\n")); !ok || d != 30*time.Second {
		t.Errorf("RetryAfterFromMessage = %v, %v", d, ok)
	}
	if _, ok := RetryAfterFromMessage(msgWith(t, "")); ok {
		t.Error("absent Retry-After")
	}
}

func TestRSeqRAck(t *testing.T) {
	if n, err := ParseRSeq("9880"); err != nil || n != 9880 {
		t.Errorf("ParseRSeq = %d, %v", n, err)
	}
	for _, bad := range []string{"0", "", "x", "4294967296"} {
		if _, err := ParseRSeq(bad); err == nil {
			t.Errorf("ParseRSeq(%q) accepted", bad)
		}
	}
	r, err := ParseRAck("1 9880 INVITE")
	if err != nil || r != (RAck{1, 9880, siplib.INVITE}) {
		t.Fatalf("ParseRAck = %v, %v", r, err)
	}
	if r.String() != "1 9880 INVITE" {
		t.Errorf("String = %q", r.String())
	}
	if r, err := ParseRAck("  2   10  invite "); err != nil || r.Method != siplib.INVITE {
		t.Errorf("ParseRAck spaces = %v, %v", r, err)
	}
	for _, bad := range []string{"", "1 2", "1 2 INVITE x", "0 1 INVITE", "1 x INVITE", "1 2 IN-VITE"} {
		if _, err := ParseRAck(bad); err == nil {
			t.Errorf("ParseRAck(%q) accepted", bad)
		}
	}
}

func TestChallengeErrors(t *testing.T) {
	res := msgWith(t, "").(*siplib.Response)
	res.StatusCode = 401
	if _, err := CheckRealm(res, "x"); !errors.Is(err, ErrNoChallenge) {
		t.Errorf("no header: %v", err)
	}
	res.AppendHeader(siplib.NewHeader("WWW-Authenticate", "Basic realm=x"))
	if _, err := CheckRealm(res, "x"); !errors.Is(err, ErrNoChallenge) {
		t.Errorf("basic: %v", err)
	}
	res2 := msgWith(t, "WWW-Authenticate: Digest realm=\"trunk\", nonce=\"n\"\r\n").(*siplib.Response)
	res2.StatusCode = 401
	if realm, err := CheckRealm(res2, ""); err != nil || realm != "trunk" {
		t.Errorf("any realm: %q, %v", realm, err)
	}
}

func TestLogHandlerDemotesNoise(t *testing.T) {
	var buf bytes.Buffer
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	l := slog.New(NewLogHandler(base)).With("k", "v").WithGroup("g")
	l.Warn("TCP ref went negative", "ref", -1)
	l.Info("Client transaction created")
	l.Error("Read filter error")
	l.Warn("client transport error detected. Waiting for retransmission")
	l.Error("SIP listener stopped")
	out := buf.String()
	for _, hidden := range []string{"ref went negative", "transaction created", "Read filter error"} {
		if strings.Contains(out, hidden) {
			t.Errorf("noise %q logged:\n%s", hidden, out)
		}
	}
	for _, shown := range []string{"Waiting for retransmission", "SIP listener stopped", "k=v"} {
		if !strings.Contains(out, shown) {
			t.Errorf("%q missing:\n%s", shown, out)
		}
	}

	buf.Reset()
	debug := slog.New(NewLogHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	debug.Warn("TCP ref went negative")
	if !strings.Contains(buf.String(), "level=DEBUG") {
		t.Errorf("demoted record not at debug: %s", buf.String())
	}
	if !NewLogHandler(base).Enabled(context.Background(), slog.LevelWarn) {
		t.Error("Enabled(warn)")
	}
}
