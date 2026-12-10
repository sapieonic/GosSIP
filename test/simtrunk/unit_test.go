package simtrunk

import (
	"testing"

	"github.com/emiago/sipgo/sip"
)

func TestFrameLength(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"\r\n\r\n", 4},
		{"OPTIONS sip:a SIP/2.0\r\nContent-Length: 0\r\n\r\n", 44},
		{"OPTIONS sip:a SIP/2.0\r\nl: 3\r\n\r\nabcOPTIONS", 34},
		{"OPTIONS sip:a SIP/2.0\r\nContent-Length: 5\r\n\r\nab", 0},
		{"OPTIONS sip:a SIP/2.0\r\nContent-Length: 0\r\n", 0},
		{"OPTIONS sip:a SIP/2.0\r\nContent-Length: x\r\n\r\nab", 46},
		{"OPTIONS sip:a SIP/2.0\r\n\r\n", 25},
	}
	for _, tc := range cases {
		if got := frameLength([]byte(tc.in)); got != tc.want {
			t.Errorf("frameLength(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func FuzzFrameLength(f *testing.F) {
	f.Add([]byte("INVITE sip:a SIP/2.0\r\nContent-Length: 2\r\n\r\nab"))
	f.Add([]byte("\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if n := frameLength(b); n < 0 || n > len(b) {
			t.Fatalf("frameLength = %d for %d bytes", n, len(b))
		}
	})
}

func TestG711Encode(t *testing.T) {
	cases := []struct {
		s          int16
		alaw, ulaw byte
	}{
		{0, 0xD5, 0xFF},
		{-1, 0x55, 0x7E},
		{32767, 0xAA, 0x80},
		{-32768, 0x2A, 0x00},
		{1000, 0xFA, 0xCE},
	}
	for _, tc := range cases {
		if got := encodeALaw(tc.s); got != tc.alaw {
			t.Errorf("A-law(%d) = %#x, want %#x", tc.s, got, tc.alaw)
		}
		if got := encodeULaw(tc.s); got != tc.ulaw {
			t.Errorf("μ-law(%d) = %#x, want %#x", tc.s, got, tc.ulaw)
		}
	}
}

func TestHeaderHelpers(t *testing.T) {
	if got := Q850Reason(16); got != `Q.850;cause=16;text="Normal call clearing"` {
		t.Errorf("Q850Reason = %q", got)
	}
	if got := Q850Reason(99); got != "Q.850;cause=99" {
		t.Errorf("Q850Reason = %q", got)
	}
	cases := []struct {
		hdr       string
		delta     int
		refresher string
		ok        bool
	}{
		{"1800;refresher=UAC", 1800, "uac", true},
		{" 90 ", 90, "", true},
		{"0", 0, "", false},
		{"abc;refresher=uas", 0, "", false},
	}
	for _, tc := range cases {
		req := sip.NewRequest(sip.INVITE, sip.Uri{Host: "a"})
		req.AppendHeader(sip.NewHeader("Session-Expires", tc.hdr))
		d, r, ok := sessionExpires(req)
		if d != tc.delta || r != tc.refresher || ok != tc.ok {
			t.Errorf("%q: %d %q %v", tc.hdr, d, r, ok)
		}
	}
	req := sip.NewRequest(sip.INVITE, sip.Uri{Host: "a"})
	req.AppendHeader(sip.NewHeader("Supported", "timer, 100REL"))
	if !hasToken(req, "Supported", "100rel") || hasToken(req, "Supported", "path") {
		t.Error("hasToken")
	}
}

func TestParseSDP(t *testing.T) {
	body := "v=0\r\no=- 1 1 IN IP4 10.0.0.1\r\ns=-\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\na=sendonly\r\n" +
		"m=audio 4000 RTP/AVP 0 96\r\nc=IN IP4 10.0.0.2\r\na=rtpmap:96 telephone-event/8000\r\n"
	info, err := parseSDP([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if info.Addr.String() != "10.0.0.2:4000" || info.DTMFPT != 96 || info.Direction != "sendonly" || !info.hasG711() {
		t.Errorf("%+v", info)
	}
	if pt, ok := info.audioPT(); !ok || pt != 0 {
		t.Errorf("audio pt %d", pt)
	}
	if _, err := parseSDP([]byte("v=0\r\n")); err == nil {
		t.Error("no error for SDP without media")
	}
}
