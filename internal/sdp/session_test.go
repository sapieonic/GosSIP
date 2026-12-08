package sdp

import (
	"bytes"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestOfferDefault(t *testing.T) {
	got := string(Offer(local, nil, 42))
	want := "v=0\r\n" +
		"o=gossip 42 42 IN IP4 52.66.10.20\r\n" +
		"s=gossip\r\n" +
		"c=IN IP4 52.66.10.20\r\n" +
		"t=0 0\r\n" +
		"m=audio 10002 RTP/AVP 8 0 101\r\n" +
		"a=rtpmap:8 PCMA/8000\r\n" +
		"a=rtpmap:0 PCMU/8000\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\n" +
		"a=fmtp:101 0-15\r\n" +
		"a=ptime:20\r\n" +
		"a=sendrecv\r\n"
	if got != want {
		t.Fatalf("offer:\n%s\nwant:\n%s", got, want)
	}
}

func TestOfferCodecFilter(t *testing.T) {
	tests := []struct {
		in   []Codec
		want string
	}{
		{nil, "m=audio 10002 RTP/AVP 8 0 101\r\n"},
		{[]Codec{PCMU}, "m=audio 10002 RTP/AVP 0 101\r\n"},
		{[]Codec{PCMU, PCMA}, "m=audio 10002 RTP/AVP 0 8 101\r\n"},
		{[]Codec{Codec(18), PCMA, PCMA}, "m=audio 10002 RTP/AVP 8 101\r\n"},
		{[]Codec{Codec(18)}, "m=audio 10002 RTP/AVP 8 0 101\r\n"},
	}
	for _, tc := range tests {
		got := string(Offer(local, tc.in, 1))
		if !strings.Contains(got, tc.want) {
			t.Errorf("Offer(%v): missing %q in\n%s", tc.in, tc.want, got)
		}
	}
}

func TestOfferIPv6(t *testing.T) {
	got := string(Offer(netip.MustParseAddrPort("[2001:db8::1]:10000"), nil, 1))
	if !strings.Contains(got, "c=IN IP6 2001:db8::1\r\n") || !strings.Contains(got, "IN IP6 2001:db8::1\r\n") {
		t.Fatalf("IPv6 offer:\n%s", got)
	}
}

const answerTmpl = "v=0\r\no=- 7 7 IN IP4 198.51.100.9\r\ns=-\r\nc=IN IP4 198.51.100.9\r\nt=0 0\r\n"

func TestApplyAnswer(t *testing.T) {
	tests := []struct {
		name   string
		offer  []Codec
		answer string
		want   Negotiated
		err    error
	}{
		{"pcma", nil, "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\n",
			Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("198.51.100.9:4000"), RemoteDirection: SendRecv}, nil},
		{"telephone-event renumbered", nil, "m=audio 4000 RTP/AVP 8 96\r\na=rtpmap:96 telephone-event/8000\r\n",
			Negotiated{Codec: PCMA, PT: 8, DTMFPT: 96, OfferedDTMFPT: 101, Remote: netip.MustParseAddrPort("198.51.100.9:4000"), RemoteDirection: SendRecv}, nil},
		{"pcmu", nil, "m=audio 4000 RTP/AVP 0\r\n",
			Negotiated{Codec: PCMU, PT: 0, Remote: netip.MustParseAddrPort("198.51.100.9:4000"), RemoteDirection: SendRecv}, nil},
		{"answer lists both, first wins", nil, "m=audio 4000 RTP/AVP 0 8\r\n",
			Negotiated{Codec: PCMU, PT: 0, Remote: netip.MustParseAddrPort("198.51.100.9:4000"), RemoteDirection: SendRecv}, nil},
		{"not offered", []Codec{PCMA}, "m=audio 4000 RTP/AVP 0\r\n", Negotiated{}, ErrNoG711},
		{"g729", nil, "m=audio 4000 RTP/AVP 18\r\na=rtpmap:18 G729/8000\r\n", Negotiated{}, ErrNoG711},
		{"rejected", nil, "m=audio 0 RTP/AVP 8\r\n", Negotiated{}, ErrNoG711},
		{"sendonly answer", nil, "m=audio 4000 RTP/AVP 8\r\na=sendonly\r\n",
			Negotiated{Codec: PCMA, PT: 8, Remote: netip.MustParseAddrPort("198.51.100.9:4000"), RemoteDirection: SendOnly, Hold: true}, nil},
		{"garbage", nil, "\x00\x01", Negotiated{}, ErrMalformed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSession(local, 1)
			s.Offer(tc.offer)
			body := answerTmpl + tc.answer
			if tc.name == "garbage" {
				body = tc.answer
			}
			got, err := s.ApplyAnswer([]byte(body))
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				if _, ok := s.Negotiated(); ok {
					t.Fatal("failed answer changed the session")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
			if n, ok := s.Negotiated(); !ok || n != got {
				t.Fatal("Negotiated() not updated")
			}
		})
	}
}

func TestSessionVersioning(t *testing.T) {
	s := NewSession(local, 500)
	offer := s.Offer(nil)
	if !bytes.Contains(offer, []byte("o=gossip 500 500 ")) {
		t.Fatalf("offer version:\n%s", offer)
	}
	if _, err := s.ApplyAnswer([]byte(answerTmpl + "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\n")); err != nil {
		t.Fatal(err)
	}
	reinvite := answerTmpl + "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\na=sendrecv\r\n"
	hold := answerTmpl + "m=audio 4000 RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\na=sendonly\r\n"
	steps := []struct {
		offer   string
		version string
		dir     string
	}{
		// Answering with one codec differs from our two-codec offer: bump.
		{reinvite, "501", "a=sendrecv"},
		// Same re-offer again (session refresh): same body, same version.
		{reinvite, "501", "a=sendrecv"},
		{hold, "502", "a=recvonly"},
		{hold, "502", "a=recvonly"},
		{reinvite, "503", "a=sendrecv"},
	}
	for i, st := range steps {
		ans, _, err := s.Answer([]byte(st.offer), nil)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if !bytes.Contains(ans, []byte("o=gossip 500 "+st.version+" ")) || !bytes.Contains(ans, []byte(st.dir+"\r\n")) {
			t.Fatalf("step %d: want version %s and %s:\n%s", i, st.version, st.dir, ans)
		}
		if !bytes.Equal(s.Current(), ans) {
			t.Fatalf("step %d: Current() differs from the answer", i)
		}
	}
}

func TestReofferKeepsCodecAndFailureKeepsState(t *testing.T) {
	s := NewSession(local, 9)
	_, n, err := s.Answer([]byte(answerTmpl+"m=audio 4000 RTP/AVP 0\r\n"), nil)
	if err != nil || n.Codec != PCMU {
		t.Fatalf("initial: %v %+v", err, n)
	}
	before := s.Current()
	// Re-offer now lists PCMA first: stay on PCMU, nothing changed.
	ans, n, err := s.Answer([]byte(answerTmpl+"m=audio 4000 RTP/AVP 8 0\r\n"), nil)
	if err != nil || n.Codec != PCMU || !bytes.Equal(ans, before) {
		t.Fatalf("re-offer: %v %+v\n%s", err, n, ans)
	}
	// A re-offer without G.711 fails and leaves the session as it was.
	if _, _, err := s.Answer([]byte(answerTmpl+"m=audio 4000 RTP/AVP 18\r\n"), nil); !errors.Is(err, ErrNoG711) {
		t.Fatalf("err = %v", err)
	}
	if got, _ := s.Negotiated(); got.Codec != PCMU || !bytes.Equal(s.Current(), before) {
		t.Fatal("failed re-offer changed the session")
	}
	// A re-offer that moves the media address is reflected in Remote.
	_, n, err = s.Answer([]byte("v=0\r\no=- 7 8 IN IP4 198.51.100.9\r\ns=-\r\nc=IN IP4 198.51.100.77\r\nt=0 0\r\nm=audio 4100 RTP/AVP 0\r\n"), nil)
	if err != nil || n.Remote != netip.MustParseAddrPort("198.51.100.77:4100") {
		t.Fatalf("moved: %v %+v", err, n)
	}
}

func TestAnswerEdgeCases(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		prefs []Codec
		check func(t *testing.T, ans []byte, n Negotiated)
		err   error
	}{
		{name: "pcmu preferred by trunk config", body: answerTmpl + "m=audio 4000 RTP/AVP 8 0\r\n", prefs: []Codec{PCMU, PCMA},
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Codec != PCMU {
					t.Errorf("codec %v", n.Codec)
				}
			}},
		{name: "first audio line without g711 is rejected", body: answerTmpl + "m=audio 4000 RTP/AVP 18\r\nm=audio 4002 RTP/AVP 8\r\n",
			check: func(t *testing.T, ans []byte, n Negotiated) {
				if n.Remote.Port() != 4002 || !bytes.Contains(ans, []byte("m=audio 0 RTP/AVP 18\r\nm=audio 10002 RTP/AVP 8\r\n")) {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "audio port 0 skipped", body: answerTmpl + "m=audio 0 RTP/AVP 8\r\nm=audio 4002 RTP/AVP 8\r\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Remote.Port() != 4002 {
					t.Errorf("%+v", n)
				}
			}},
		{name: "dtmf with full digit range preferred", body: answerTmpl + "m=audio 4000 RTP/AVP 8 100 101\r\na=rtpmap:100 telephone-event/8000\r\na=fmtp:100 0-11\r\na=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-15\r\n",
			check: func(t *testing.T, ans []byte, n Negotiated) {
				if n.DTMFPT != 101 || !bytes.Contains(ans, []byte("m=audio 10002 RTP/AVP 8 101\r\n")) {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "telephone-event at 48 kHz ignored", body: answerTmpl + "m=audio 4000 RTP/AVP 8 110\r\na=rtpmap:110 telephone-event/48000\r\n",
			check: func(t *testing.T, ans []byte, n Negotiated) {
				if n.DTMFPT != 0 || bytes.Contains(ans, []byte("telephone-event")) {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "static pt remapped by rtpmap", body: answerTmpl + "m=audio 4000 RTP/AVP 8 0\r\na=rtpmap:8 G729/8000\r\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Codec != PCMU {
					t.Errorf("%+v", n)
				}
			}},
		{name: "dynamic pt for pcma", body: answerTmpl + "m=audio 4000 RTP/AVP 97\r\na=rtpmap:97 PCMA/8000\r\n",
			check: func(t *testing.T, ans []byte, n Negotiated) {
				if n.PT != 97 || n.Codec != PCMA || !bytes.Contains(ans, []byte("a=rtpmap:97 PCMA/8000\r\n")) {
					t.Errorf("%+v\n%s", n, ans)
				}
			}},
		{name: "session sendonly, media sendrecv wins", body: "v=0\r\no=- 1 1 IN IP4 198.51.100.9\r\ns=-\r\nc=IN IP4 198.51.100.9\r\nt=0 0\r\na=sendonly\r\nm=audio 4000 RTP/AVP 8\r\na=sendrecv\r\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Hold || n.Direction != SendRecv {
					t.Errorf("%+v", n)
				}
			}},
		{name: "session-level sendonly applies", body: "v=0\r\no=- 1 1 IN IP4 198.51.100.9\r\ns=-\r\nc=IN IP4 198.51.100.9\r\nt=0 0\r\na=sendonly\r\nm=audio 4000 RTP/AVP 8\r\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if !n.Hold || n.Direction != RecvOnly {
					t.Errorf("%+v", n)
				}
			}},
		{name: "recvonly offer", body: answerTmpl + "m=audio 4000 RTP/AVP 8\r\na=recvonly\r\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Hold || n.Direction != SendOnly || !n.SendAllowed() {
					t.Errorf("%+v", n)
				}
			}},
		{name: "ipv6 media", body: "v=0\r\no=- 1 1 IN IP6 2001:db8::9\r\ns=-\r\nc=IN IP6 2001:db8::9\r\nt=0 0\r\nm=audio 4000 RTP/AVP 8\r\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Remote != netip.MustParseAddrPort("[2001:db8::9]:4000") {
					t.Errorf("%+v", n)
				}
			}},
		{name: "tolerant: missing s and t, odd line order, unknown lines", body: "v=0\no=- 1 1 IN IP4 198.51.100.9\nx=junk\nm=audio 4000 RTP/AVP 8\na=sendrecv\nc=IN IP4 198.51.100.9\nb=AS:64\n\n\n",
			check: func(t *testing.T, _ []byte, n Negotiated) {
				if n.Remote != netip.MustParseAddrPort("198.51.100.9:4000") {
					t.Errorf("%+v", n)
				}
			}},
		{name: "no connection address", body: "v=0\r\no=- 1 1 IN IP4 198.51.100.9\r\ns=-\r\nt=0 0\r\nm=audio 4000 RTP/AVP 8\r\n", err: ErrMalformed},
		{name: "fqdn connection address", body: "v=0\r\no=- 1 1 IN IP4 198.51.100.9\r\ns=-\r\nc=IN IP4 media.example.com\r\nt=0 0\r\nm=audio 4000 RTP/AVP 8\r\n", err: ErrMalformed},
		{name: "empty", body: "", err: ErrMalformed},
		{name: "too big", body: answerTmpl + "m=audio 4000 RTP/AVP 8\r\n" + strings.Repeat("a=x\r\n", MaxSize/4), err: ErrMalformed},
		{name: "no media", body: answerTmpl, err: ErrNoG711},
		{name: "stereo pcma refused", body: answerTmpl + "m=audio 4000 RTP/AVP 97\r\na=rtpmap:97 PCMA/8000/2\r\n", err: ErrNoG711},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ans, n, err := Answer([]byte(tc.body), local, tc.prefs)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, ans, n)
		})
	}
}

func TestDirection(t *testing.T) {
	tests := []struct {
		d              Direction
		mirror         Direction
		sends, receive bool
		s              string
	}{
		{SendRecv, SendRecv, true, true, "sendrecv"},
		{SendOnly, RecvOnly, true, false, "sendonly"},
		{RecvOnly, SendOnly, false, true, "recvonly"},
		{Inactive, Inactive, false, false, "inactive"},
	}
	for _, tc := range tests {
		if tc.d.Mirror() != tc.mirror || tc.d.Sends() != tc.sends || tc.d.Receives() != tc.receive || tc.d.String() != tc.s {
			t.Errorf("%v: mirror %v sends %v receives %v", tc.d, tc.d.Mirror(), tc.d.Sends(), tc.d.Receives())
		}
		if d, ok := parseDirection(tc.s); !ok || d != tc.d {
			t.Errorf("parseDirection(%q) = %v", tc.s, d)
		}
	}
}

func TestCoversDigits(t *testing.T) {
	tests := map[string]bool{
		"": true, "0-15": true, "0-16": true, "0-15,16": true, "0-9,10-15": true, "0 - 15": true,
		"0-11": false, "1-15": false, "16": false, "x-y": false, "15-0": false,
	}
	for in, want := range tests {
		if got := coversDigits(in); got != want {
			t.Errorf("coversDigits(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestCodec(t *testing.T) {
	if PCMA.String() != "PCMA" || PCMU.String() != "PCMU" || Codec(18).String() != "unknown" {
		t.Fatal("codec names")
	}
	if !PCMA.Valid() || Codec(18).Valid() || PCMA.PT() != 8 {
		t.Fatal("codec validity")
	}
	if FormatPT(Negotiated{Codec: PCMA, PT: 8}) != "8/PCMA" {
		t.Fatal("FormatPT")
	}
}
