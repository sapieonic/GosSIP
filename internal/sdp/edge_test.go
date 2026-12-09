package sdp

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

// TestAnswerTrunkOddities pins how real-world offers are read: rtpmap case
// and spacing, dynamic payload types (also reused across m-lines), ptime
// and maxptime, fmtp oddities, telephone-event event lists, bandwidth
// lines, multiple m-lines with port 0, odd payload numbers.
func TestAnswerTrunkOddities(t *testing.T) {
	t.Parallel()
	remote := netip.MustParseAddrPort("198.51.100.9:4000")
	tests := []struct {
		name  string
		media string
		check func(t *testing.T, ans string, n Negotiated)
		err   error
	}{
		{name: "rtpmap with tab and double space", media: "m=audio 4000 RTP/AVP 97 101\r\na=rtpmap:97\tpcma/8000\r\na=rtpmap:101  Telephone-Event/8000\r\n",
			check: func(t *testing.T, ans string, n Negotiated) {
				if n.Codec != PCMA || n.PT != 97 || n.DTMFPT != 101 {
					t.Errorf("%+v", n)
				}
			}},
		{name: "rtpmap with one channel", media: "m=audio 4000 RTP/AVP 96\r\na=rtpmap:96 PCMU/8000/1\r\n",
			check: func(t *testing.T, _ string, n Negotiated) {
				if n.Codec != PCMU || n.PT != 96 {
					t.Errorf("%+v", n)
				}
			}},
		{name: "rtpmap without rate or with a bad one ignored", media: "m=audio 4000 RTP/AVP 96 97 0\r\na=rtpmap:96 PCMA\r\na=rtpmap:97 PCMA/8k\r\na=rtpmap:x PCMA/8000\r\na=rtpmap:98\r\n",
			check: func(t *testing.T, _ string, n Negotiated) {
				if n.Codec != PCMU || n.PT != 0 {
					t.Errorf("%+v", n)
				}
			}},
		{name: "PCMA at 16 kHz is not G.711", media: "m=audio 4000 RTP/AVP 96 0\r\na=rtpmap:96 PCMA/16000\r\n",
			check: func(t *testing.T, _ string, n Negotiated) {
				if n.Codec != PCMU {
					t.Errorf("%+v", n)
				}
			}},
		{name: "dynamic PT reused across m-lines", media: "m=audio 0 RTP/AVP 96\r\na=rtpmap:96 telephone-event/8000\r\n" +
			"m=audio 4000 RTP/AVP 96 97\r\na=rtpmap:96 PCMA/8000\r\na=rtpmap:97 telephone-event/8000\r\n",
			check: func(t *testing.T, ans string, n Negotiated) {
				if n.Codec != PCMA || n.PT != 96 || n.DTMFPT != 97 || n.Remote != remote {
					t.Errorf("%+v", n)
				}
				if !strings.Contains(ans, "m=audio 0 RTP/AVP 96\r\nm=audio 10002 RTP/AVP 96 97\r\n") {
					t.Errorf("answer:\n%s", ans)
				}
			}},
		{name: "ptime 10", media: "m=audio 4000 RTP/AVP 8\r\na=ptime:10\r\n", check: ptimeIs(10)},
		{name: "ptime 30", media: "m=audio 4000 RTP/AVP 8\r\na=ptime:30\r\n", check: ptimeIs(30)},
		{name: "ptime 40 with maxptime", media: "m=audio 4000 RTP/AVP 8\r\na=ptime:40\r\na=maxptime:60\r\n", check: ptimeIs(40)},
		{name: "ptime out of range ignored", media: "m=audio 4000 RTP/AVP 8\r\na=ptime:0\r\na=ptime:5000\r\na=ptime:x\r\n", check: ptimeIs(0)},
		{name: "fmtp oddities", media: "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\na=fmtp:101\r\na=fmtp:abc 0-15\r\na=fmtp:8 annexb=no\r\n",
			check: func(t *testing.T, ans string, n Negotiated) {
				if n.DTMFPT != 101 || !strings.Contains(ans, "a=fmtp:101 0-15\r\n") {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "telephone-event 0-16 echoed", media: "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-16\r\n",
			check: func(t *testing.T, ans string, _ Negotiated) {
				if !strings.Contains(ans, "a=fmtp:101 0-16\r\n") {
					t.Errorf("answer:\n%s", ans)
				}
			}},
		{name: "telephone-event 0-15 kept", media: "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-15\r\n",
			check: func(t *testing.T, ans string, _ Negotiated) {
				if !strings.Contains(ans, "a=fmtp:101 0-15\r\n") {
					t.Errorf("answer:\n%s", ans)
				}
			}},
		{name: "telephone-event without rtpmap is not DTMF", media: "m=audio 4000 RTP/AVP 8 101\r\n",
			check: func(t *testing.T, ans string, n Negotiated) {
				if n.DTMFPT != 0 || strings.Contains(ans, "telephone-event") {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "bandwidth lines at both levels", media: "b=AS:80\r\nm=audio 4000 RTP/AVP 8\r\nb=TIAS:64000\r\nb=AS:64\r\n",
			check: func(t *testing.T, _ string, n Negotiated) {
				if n.Remote != remote {
					t.Errorf("%+v", n)
				}
			}},
		{name: "payload types out of range skipped", media: "m=audio 4000 RTP/AVP 200 128 8\r\n",
			check: func(t *testing.T, _ string, n Negotiated) {
				if n.PT != 8 {
					t.Errorf("%+v", n)
				}
			}},
		{name: "duplicate format", media: "m=audio 4000 RTP/AVP 8 8\r\n",
			check: func(t *testing.T, ans string, n Negotiated) {
				if n.PT != 8 || strings.Count(ans, "a=rtpmap:8 ") != 1 {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "port range", media: "m=audio 4000/2 RTP/AVP 8\r\n",
			check: func(t *testing.T, _ string, n Negotiated) {
				if n.Remote.Port() != 4000 {
					t.Errorf("%+v", n)
				}
			}},
		{name: "RTP/AVPF accepted", media: "m=audio 4000 RTP/AVPF 8\r\n",
			check: func(t *testing.T, ans string, _ Negotiated) {
				if !strings.Contains(ans, "m=audio 10002 RTP/AVPF 8") {
					t.Errorf("answer:\n%s", ans)
				}
			}},
		{name: "video then fax then audio", media: "m=video 5000 RTP/AVP 96\r\nm=image 6000 udptl t38\r\nm=audio 4000 RTP/AVP 8\r\n",
			check: func(t *testing.T, ans string, n Negotiated) {
				if n.Remote != remote || !strings.Contains(ans, "m=video 0 RTP/AVP 96\r\nm=image 0 udptl t38\r\nm=audio 10002 RTP/AVP 8\r\n") {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "port 0 only", media: "m=audio 0 RTP/AVP 8\r\n", err: ErrNoG711},
		{name: "SAVP only", media: "m=audio 4000 RTP/SAVP 8\r\n", err: ErrNoG711},
		{name: "TCP audio", media: "m=audio 4000 TCP/RTP/AVP 8\r\n", err: ErrNoG711},
		{name: "non-numeric port", media: "m=audio x RTP/AVP 8\r\n", err: ErrMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ans, n, err := Answer([]byte(answerTmpl+tt.media), local, nil)
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Fatalf("err = %v, want %v", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(ans), "a=ptime:20\r\n") {
				t.Errorf("answer without ptime 20:\n%s", ans)
			}
			if _, err := parseRemote(ans); err != nil {
				t.Fatalf("answer does not parse back: %v", err)
			}
			tt.check(t, string(ans), n)
		})
	}
}

func ptimeIs(want int) func(*testing.T, string, Negotiated) {
	return func(t *testing.T, _ string, n Negotiated) {
		t.Helper()
		if n.Ptime != want {
			t.Errorf("Ptime %d, want %d", n.Ptime, want)
		}
	}
}

// TestHoldForms: c=0.0.0.0 (RFC 2543 hold) removes the receive half of the
// stated direction; sendonly and inactive are hold.
func TestHoldForms(t *testing.T) {
	t.Parallel()
	tests := []struct {
		dir, c          string
		wantRemote, our Direction
		hold            bool
	}{
		{"", "0.0.0.0", SendOnly, RecvOnly, true},
		{"a=sendrecv\r\n", "198.51.100.9", SendRecv, SendRecv, false},
		{"a=recvonly\r\n", "0.0.0.0", Inactive, Inactive, true},
		{"a=inactive\r\n", "0.0.0.0", Inactive, Inactive, true},
		{"a=sendonly\r\n", "0.0.0.0", SendOnly, RecvOnly, true},
		{"a=inactive\r\n", "198.51.100.9", Inactive, Inactive, true},
	}
	for _, tt := range tests {
		body := "v=0\r\no=- 1 1 IN IP4 198.51.100.9\r\ns=-\r\nc=IN IP4 " + tt.c + "\r\nt=0 0\r\nm=audio 4000 RTP/AVP 8\r\n" + tt.dir
		ans, n, err := Answer([]byte(body), local, nil)
		if err != nil {
			t.Fatal(err)
		}
		if n.RemoteDirection != tt.wantRemote || n.Direction != tt.our || n.Hold != tt.hold {
			t.Errorf("%q c=%s: %+v", tt.dir, tt.c, n)
		}
		if !strings.Contains(string(ans), "a="+tt.our.String()+"\r\n") {
			t.Errorf("%q c=%s: answer:\n%s", tt.dir, tt.c, ans)
		}
	}
}

// TestConnectionAddressLevels: media-level c= wins; session-level applies
// to m-lines without one; an m-line without either cannot be used; an
// IPv4-mapped address is unmapped.
func TestConnectionAddressLevels(t *testing.T) {
	t.Parallel()
	noSess := "v=0\r\no=- 1 1 IN IP4 198.51.100.9\r\ns=-\r\nt=0 0\r\n"
	tests := []struct {
		name, body string
		want       netip.AddrPort
		err        error
	}{
		{"media only", noSess + "m=audio 4000 RTP/AVP 8\r\nc=IN IP4 203.0.113.5\r\n", netip.MustParseAddrPort("203.0.113.5:4000"), nil},
		{"media overrides session", answerTmpl + "m=audio 4000 RTP/AVP 8\r\nc=IN IP4 203.0.113.5\r\n", netip.MustParseAddrPort("203.0.113.5:4000"), nil},
		{"mapped IPv6", noSess + "m=audio 4000 RTP/AVP 8\r\nc=IN IP6 ::ffff:203.0.113.6\r\n", netip.MustParseAddrPort("203.0.113.6:4000"), nil},
		{"neither level", noSess + "m=audio 4000 RTP/AVP 8\r\n", netip.AddrPort{}, ErrMalformed},
		{"second m-line has it, first is chosen", noSess + "m=audio 4000 RTP/AVP 8\r\nm=audio 4002 RTP/AVP 8\r\nc=IN IP4 203.0.113.5\r\n", netip.AddrPort{}, ErrMalformed},
	}
	for _, tt := range tests {
		_, n, err := Answer([]byte(tt.body), local, nil)
		if tt.err != nil {
			if !errors.Is(err, tt.err) {
				t.Errorf("%s: err = %v", tt.name, err)
			}
			continue
		}
		if err != nil || n.Remote != tt.want {
			t.Errorf("%s: %+v, %v", tt.name, n, err)
		}
		o := NewSession(local, 1)
		o.Offer(nil)
		if n2, err := o.ApplyAnswer([]byte(tt.body)); err != nil || n2.Remote != tt.want {
			t.Errorf("%s ApplyAnswer: %+v, %v", tt.name, n2, err)
		}
	}
	o := NewSession(local, 1)
	o.Offer(nil)
	if _, err := o.ApplyAnswer([]byte(noSess + "m=audio 4000 RTP/AVP 8\r\n")); !errors.Is(err, ErrMalformed) {
		t.Errorf("ApplyAnswer without c=: %v", err)
	}
}

// TestMaxSizeBoundary: a body of exactly MaxSize bytes is parsed, one byte
// more is refused before parsing; a long SDP with many m-lines answers
// every one of them.
func TestMaxSizeBoundary(t *testing.T) {
	t.Parallel()
	head := answerTmpl + "m=audio 4000 RTP/AVP 8\r\n"
	pad := MaxSize - len(head) - len("a=x:\r\n")
	body := head + "a=x:" + strings.Repeat("y", pad) + "\r\n"
	if len(body) != MaxSize {
		t.Fatalf("built %d bytes", len(body))
	}
	if _, _, err := Answer([]byte(body), local, nil); err != nil {
		t.Errorf("MaxSize body: %v", err)
	}
	if _, _, err := Answer([]byte(body+"\n"), local, nil); !errors.Is(err, ErrMalformed) {
		t.Errorf("MaxSize+1 body: %v", err)
	}

	var b strings.Builder
	b.WriteString(answerTmpl)
	const n = 40
	for i := range n - 1 {
		fmt.Fprintf(&b, "m=video %d RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\n", 5000+2*i)
	}
	b.WriteString("m=audio 4000 RTP/AVP 8\r\n")
	if b.Len() > MaxSize {
		t.Fatalf("test body %d bytes over MaxSize", b.Len())
	}
	ans, neg, err := Answer([]byte(b.String()), local, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := bytes.Count(ans, []byte("\r\nm=")); got != n || neg.Remote.Port() != 4000 {
		t.Errorf("%d m-lines in the answer, remote %v", got, neg.Remote)
	}
}

// TestReofferEdgeCases: a re-offer that drops the codec in use switches to
// another offered one; one with a new port and address moves the stream;
// the o= version only changes with the body.
func TestReofferEdgeCases(t *testing.T) {
	t.Parallel()
	s := NewSession(local, 5)
	first, n, err := s.Answer([]byte(answerTmpl+"m=audio 4000 RTP/AVP 0 8\r\n"), []Codec{PCMU, PCMA})
	if err != nil || n.Codec != PCMU {
		t.Fatalf("%+v, %v", n, err)
	}
	same, n, err := s.Answer([]byte(answerTmpl+"m=audio 4000 RTP/AVP 8 0\r\n"), []Codec{PCMA, PCMU})
	if err != nil || n.Codec != PCMU || !bytes.Equal(first, same) {
		t.Errorf("re-offer keeps the codec in use and the same body: %+v\n%s\n%s", n, first, same)
	}
	moved, n, err := s.Answer([]byte("v=0\r\no=- 7 8 IN IP4 203.0.113.7\r\ns=-\r\nc=IN IP4 203.0.113.7\r\nt=0 0\r\nm=audio 4100 RTP/AVP 8\r\n"), nil)
	if err != nil || n.Codec != PCMA || n.Remote != netip.MustParseAddrPort("203.0.113.7:4100") {
		t.Fatalf("%+v, %v", n, err)
	}
	if bytes.Equal(moved, same) || !bytes.Contains(moved, []byte("o=gossip 5 6 ")) {
		t.Errorf("o= version not bumped on a changed body:\n%s", moved)
	}
	if _, _, err := s.Answer([]byte(answerTmpl+"m=audio 4000 RTP/AVP 18\r\n"), nil); !errors.Is(err, ErrNoG711) {
		t.Errorf("G.729 re-offer: %v", err)
	}
	if cur, ok := s.Negotiated(); !ok || cur != n || !bytes.Equal(s.Current(), moved) {
		t.Error("failed re-offer changed the session")
	}
}

func TestSplitPT(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		pt   uint8
		rest string
		ok   bool
	}{
		{"101 telephone-event/8000", 101, "telephone-event/8000", true},
		{"  8\tPCMA/8000", 8, "PCMA/8000", true},
		{"8", 0, "", false},
		{"", 0, "", false},
		{"128 X/8000", 0, "", false},
		{"-1 X/8000", 0, "", false},
	}
	for _, tt := range tests {
		pt, rest, ok := splitPT(tt.in)
		if pt != tt.pt || rest != tt.rest || ok != tt.ok {
			t.Errorf("splitPT(%q) = %d %q %v", tt.in, pt, rest, ok)
		}
	}
}
