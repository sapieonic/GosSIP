package sdp

import (
	"bytes"
	"errors"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden answer files")

var local = netip.MustParseAddrPort("52.66.10.20:10002")

func readGolden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "golden", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// crlf converts the LF test files to the CRLF carriers send.
func crlf(b []byte) []byte {
	return bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("\n"), []byte("\r\n"))
}

func TestAnswerGolden(t *testing.T) {
	tests := []struct {
		name string
		want Negotiated
		err  error
	}{
		{"sonus_pcma_first", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("203.0.113.10:23456"), Direction: SendRecv, RemoteDirection: SendRecv, Ptime: 20}, nil},
		{"g729_first", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("198.51.100.20:31002"), Direction: SendRecv, RemoteDirection: SendRecv, Ptime: 20}, nil},
		{"static_no_rtpmap_pcmu_first", Negotiated{Codec: PCMA, PT: 8, Remote: netip.MustParseAddrPort("192.0.2.44:40000"), Direction: SendRecv, RemoteDirection: SendRecv}, nil},
		{"pcmu_only", Negotiated{Codec: PCMU, PT: 0, DTMFPT: 100, Remote: netip.MustParseAddrPort("198.51.100.7:12000"), Direction: SendRecv, RemoteDirection: SendRecv, Ptime: 20}, nil},
		{"media_level_c", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 96, Remote: netip.MustParseAddrPort("203.0.113.99:6000"), Direction: SendRecv, RemoteDirection: SendRecv, Ptime: 20}, nil},
		{"hold_sendonly", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("203.0.113.10:23456"), Direction: RecvOnly, RemoteDirection: SendOnly, Hold: true, Ptime: 20}, nil},
		{"hold_c0", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("0.0.0.0:18744"), Direction: RecvOnly, RemoteDirection: SendOnly, Hold: true}, nil},
		{"inactive", Negotiated{Codec: PCMA, PT: 8, Remote: netip.MustParseAddrPort("198.51.100.30:18744"), Direction: Inactive, RemoteDirection: Inactive, Hold: true}, nil},
		{"audio_video", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("198.51.100.50:50002"), Direction: SendRecv, RemoteDirection: SendRecv}, nil},
		{"lowercase_names", Negotiated{Codec: PCMA, PT: 8, DTMFPT: 101, Remote: netip.MustParseAddrPort("198.51.100.21:20000"), Direction: SendRecv, RemoteDirection: SendRecv}, nil},
		{"g729_only", Negotiated{}, ErrNoG711},
		{"savp_only", Negotiated{}, ErrNoG711},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			offer := readGolden(t, tc.name+".offer.sdp")
			for _, variant := range []struct {
				name string
				body []byte
			}{{"lf", offer}, {"crlf", crlf(offer)}} {
				s := NewSession(local, 1234)
				ans, neg, err := s.Answer(variant.body, nil)
				if tc.err != nil {
					if !errors.Is(err, tc.err) {
						t.Fatalf("%s: err = %v, want %v", variant.name, err, tc.err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s: %v", variant.name, err)
				}
				if neg != tc.want {
					t.Errorf("%s: negotiated\n got %+v\nwant %+v", variant.name, neg, tc.want)
				}
				path := filepath.Join("testdata", "golden", tc.name+".answer.sdp")
				if *update && variant.name == "lf" {
					if err := os.WriteFile(path, ans, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(ans, want) {
					t.Errorf("%s: answer differs from %s\n got:\n%s\nwant:\n%s", variant.name, path, ans, want)
				}
				// Our answer must itself parse, and carry the external IP.
				if _, err := parseRemote(ans); err != nil {
					t.Errorf("our answer does not parse: %v", err)
				}
				if !strings.Contains(string(ans), "c=IN IP4 52.66.10.20\r\n") || !strings.Contains(string(ans), " IN IP4 52.66.10.20\r\n") {
					t.Errorf("answer lacks external IP in o=/c=:\n%s", ans)
				}
			}
		})
	}
}

func TestAnswerMlineCount(t *testing.T) {
	ans, _, err := NewSession(local, 1).Answer(readGolden(t, "audio_video.offer.sdp"), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Count(string(ans), "\r\nm=")
	if got != 3 {
		t.Fatalf("answer has %d m-lines, want 3:\n%s", got, ans)
	}
	for _, want := range []string{"m=video 0 RTP/AVP 96\r\n", "m=audio 10002 RTP/AVP 8 101\r\n", "m=image 0 udptl t38\r\n"} {
		if !strings.Contains(string(ans), want) {
			t.Errorf("answer lacks %q:\n%s", want, ans)
		}
	}
}
