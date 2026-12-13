package netguard

import (
	"bytes"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"
)

const (
	byeKnown  = "BYE sip:a@x SIP/2.0\r\n" + via + "\r\nTo: <sip:b@x>;tag=1\r\nCall-ID: live-1\r\nCSeq: 2 BYE\r\nContent-Length: 0\r\n\r\n"
	byeForged = "BYE sip:a@x SIP/2.0\r\n" + via + "\r\nTo: <sip:b@x>;tag=1\r\nCall-ID: forged\r\nCSeq: 2 BYE\r\nContent-Length: 0\r\n\r\n"
)

var callIDCases = []struct {
	name string
	in   string
	want string // "" means not found
}{
	{"full name", msg("BYE sip:a@x SIP/2.0", via, "Call-ID: abc@host"), "abc@host"},
	{"compact", msg("BYE sip:a@x SIP/2.0", "i: abc"), "abc"},
	{"case and spaces", msg("BYE sip:a@x SIP/2.0", " cAlL-iD  :\t abc \t"), "abc"},
	{"leading crlf", "\r\n\r\n" + msg("ACK sip:a@x SIP/2.0", "Call-ID: x"), "x"},
	{"response", msg("SIP/2.0 200 OK", "Call-ID: r"), "r"},
	{"no header", msg("BYE sip:a@x SIP/2.0", via), ""},
	{"empty value", msg("BYE sip:a@x SIP/2.0", "Call-ID:  "), ""},
	{"two headers", msg("BYE sip:a@x SIP/2.0", "Call-ID: live-1", "i: other"), ""},
	{"folded", msg("BYE sip:a@x SIP/2.0", "Call-ID: live-1", " more"), ""},
	{"comma", msg("BYE sip:a@x SIP/2.0", "Call-ID: a,b"), ""},
	{"inner space", msg("BYE sip:a@x SIP/2.0", "Call-ID: a b"), ""},
	{"non ascii", msg("BYE sip:a@x SIP/2.0", "Call-ID: a\x80"), ""},
	{"in body only", "BYE sip:a@x SIP/2.0\r\nContent-Length: 12\r\n\r\nCall-ID: x\r\n", ""},
	{"start line only", "Call-ID: x", ""},
	{"no colon header", msg("BYE sip:a@x SIP/2.0", "Call-ID x"), ""},
	{"call-id-ish name", msg("BYE sip:a@x SIP/2.0", "Call-IDs: x"), ""},
	{"empty", "", ""},
}

func TestSIPCallID(t *testing.T) {
	for _, tt := range callIDCases {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := SIPCallID([]byte(tt.in))
			if ok != (tt.want != "") || string(got) != tt.want {
				t.Fatalf("SIPCallID = %q, %v; want %q", got, ok, tt.want)
			}
		})
	}
}

// knownSet holds one dialog per Call-ID in ids, each with local tag "1" (the To tag of
// byeKnown).
func knownSet(ids ...string) func(callID, toTag []byte) bool {
	return func(b, tag []byte) bool {
		if len(tag) > 0 && string(tag) != "1" {
			return false
		}
		for _, id := range ids {
			if string(b) == id {
				return true
			}
		}
		return false
	}
}

func TestClassifySIPKnown(t *testing.T) {
	known := knownSet("live-1")
	tests := []struct {
		name string
		in   string
		want Traffic
	}{
		{"known BYE", byeKnown, TrafficKnown},
		{"forged BYE goes to the tight bucket", byeForged, TrafficNew},
		// A live Call-ID with a To tag the edge did not issue is not a known dialog (DOS-1).
		{"forged To tag on a live Call-ID", msg("BYE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=2", "Call-ID: live-1"), TrafficNew},
		{"forged To tag on a live re-INVITE", msg("INVITE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=2", "Call-ID: live-1"), TrafficNew},
		{"tag sipgo reads with a trailing space", msg("BYE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1 ;x=y", "Call-ID: live-1"), TrafficNew},
		{"known BYE, tag then other parameter", msg("BYE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1;x=y", "Call-ID: live-1"), TrafficKnown},
		// Any request a peer may send inside a dialog the edge holds is known with the
		// edge's tag: an in-dialog OPTIONS keep-alive must not take from the bucket new
		// INVITEs need (ADR 0042). REGISTER and PUBLISH never belong to a dialog.
		{"in-dialog OPTIONS keep-alive", msg("OPTIONS sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"in-dialog MESSAGE", msg("MESSAGE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"in-dialog NOTIFY", msg("NOTIFY sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"in-dialog REFER", msg("REFER sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"in-dialog SUBSCRIBE", msg("SUBSCRIBE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"OPTIONS with a forged To tag on a live Call-ID", msg("OPTIONS sip:a@x SIP/2.0", "To: <sip:b@x>;tag=2", "Call-ID: live-1"), TrafficNew},
		{"tagged OPTIONS with an unknown Call-ID", msg("OPTIONS sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: gone"), TrafficNew},
		{"tagged REGISTER with a live Call-ID", msg("REGISTER sip:x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficNew},
		{"tagged PUBLISH with a live Call-ID", msg("PUBLISH sip:x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficNew},
		{"known INFO", msg("INFO sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"known UPDATE", msg("UPDATE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"known PRACK", msg("PRACK sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		// Two To headers: sipgo reads the last (untagged) one, so this is a new INVITE.
		{"two To headers with a live Call-ID", msg("INVITE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1", "To: <sip:b@x>"), TrafficNew},
		{"two To headers on a known BYE", msg("BYE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficNew},
		{"unknown ACK", msg("ACK sip:a@x SIP/2.0", "Call-ID: gone"), TrafficNew},
		// A CANCEL (and an ACK without a To tag) names no dialog: with a live Call-ID it
		// takes from the dialog bucket, not from none.
		{"known CANCEL", msg("CANCEL sip:a@x SIP/2.0", "Call-ID: live-1"), TrafficDialog},
		{"new INVITE", msg("INVITE sip:a@x SIP/2.0", "To: <sip:b@x>", "Call-ID: fresh"), TrafficNew},
		// A live Call-ID exempts only in-dialog requests (VOIP-2): anything that could start
		// a dialog or is out of dialog takes the tight bucket whatever its Call-ID.
		{"new INVITE reusing a live Call-ID", msg("INVITE sip:a@x SIP/2.0", "To: <sip:b@x>", "Call-ID: live-1"), TrafficNew},
		{"OPTIONS reusing a live Call-ID", msg("OPTIONS sip:a@x SIP/2.0", "To: <sip:b@x>", "Call-ID: live-1"), TrafficNew},
		{"REGISTER reusing a live Call-ID", msg("REGISTER sip:x SIP/2.0", "To: <sip:b@x>", "Call-ID: live-1"), TrafficNew},
		{"BYE without To tag reusing a live Call-ID", msg("BYE sip:a@x SIP/2.0", "To: <sip:b@x>", "Call-ID: live-1"), TrafficNew},
		{"known re-INVITE", msg("INVITE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"known ACK without To tag", msg("ACK sip:a@x SIP/2.0", "To: <sip:b@x>", "Call-ID: live-1"), TrafficDialog},
		{"known ACK", msg("ACK sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1"), TrafficKnown},
		{"duplicate Call-ID never known", msg("BYE sip:a@x SIP/2.0", "To: <sip:b@x>;tag=1", "Call-ID: live-1", "Call-ID: x"), TrafficNew},
		{"response untouched", msg("SIP/2.0 200 OK", via, "Call-ID: x"), TrafficResponse},
		{"keep-alive untouched", "\r\n\r\n", TrafficDialog},
		{"garbage with known Call-ID", msg("garbage", "Call-ID: live-1"), TrafficNew},
		{"known behind forged", byeKnown + byeForged, TrafficNew},
		{"forged behind known", byeForged + byeKnown, TrafficNew},
		{"response then known", msg("SIP/2.0 200 OK", via, "Content-Length: 0") + byeKnown, TrafficKnown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifySIPKnown([]byte(tt.in), known); got != tt.want {
				t.Fatalf("ClassifySIPKnown = %v, want %v", got, tt.want)
			}
			if got := ClassifySIPDatagram([]byte(tt.in), known); got != tt.want {
				t.Fatalf("ClassifySIPDatagram = %v, want %v", got, tt.want)
			}
		})
	}
	// Without a lookup nothing changes.
	for _, tt := range classifyCases {
		if got := ClassifySIPDatagram([]byte(tt.in), nil); got != tt.want {
			t.Errorf("%s: ClassifySIPDatagram(nil) = %v, want %v", tt.name, got, tt.want)
		}
		if got, want := ClassifySIPKnown([]byte(tt.in), nil), ClassifySIP([]byte(tt.in)); got != want {
			t.Errorf("%s: ClassifySIPKnown(nil) = %v, ClassifySIP %v", tt.name, got, want)
		}
	}
}

// A spoofed source floods forged in-dialog requests: they drain only the
// tight bucket, and the trunk's real in-dialog requests still pass (D4).
func TestKnownDialogSurvivesSpoofedFlood(t *testing.T) {
	f := NewSourceFilter(Limits{})
	ip := netip.MustParseAddr("81.2.69.10")
	f.Update([]netip.Prefix{netip.PrefixFrom(ip, 32)})
	known := knownSet("live-1")
	now := time.Unix(1000, 0)
	for range 3000 {
		f.Check(ip, ClassifySIPKnown([]byte(byeForged), known), now)
	}
	if v := f.Check(ip, ClassifySIPKnown([]byte(byeForged), known), now); v != DropRateLimited {
		t.Fatalf("forged BYE after flood = %v, want rate_limited", v)
	}
	for i := range 100 {
		if v := f.Check(ip, ClassifySIPKnown([]byte(byeKnown), known), now); v != Allowed {
			t.Fatalf("real BYE %d after flood = %v, want allowed", i, v)
		}
	}
	if v := f.Check(netip.MustParseAddr("81.2.69.11"), TrafficKnown, now); v != DropUnknown {
		t.Fatalf("known dialog from an unknown source = %v, want unknown_source", v)
	}
}

// Requests of a known dialog take from a bucket of their own (DOS-1, ADR 0042): a source
// that floods them in a dialog it holds is limited, and neither the tight nor the dialog
// bucket pays for it.
func TestKnownDialogBucket(t *testing.T) {
	f := NewSourceFilter(Limits{Rate: 1, Burst: 3, DialogRate: 1, DialogBurst: 3, KnownRate: 1, KnownBurst: 10})
	ip := netip.MustParseAddr("81.2.69.10")
	f.Update([]netip.Prefix{netip.PrefixFrom(ip, 32)})
	now := time.Unix(1000, 0)
	k := ClassifySIPKnown([]byte(byeKnown), knownSet("live-1"))
	if k != TrafficKnown {
		t.Fatalf("known BYE = %v", k)
	}
	for i := range 10 {
		if v := f.Check(ip, k, now); v != Allowed {
			t.Fatalf("known request %d = %v, want allowed", i, v)
		}
	}
	if v := f.Check(ip, k, now); v != DropRateLimited {
		t.Fatalf("known request over the bucket = %v, want rate_limited", v)
	}
	for _, other := range []Traffic{TrafficNew, TrafficDialog} {
		if v := f.Check(ip, other, now); v != Allowed {
			t.Fatalf("%v after the known bucket ran dry = %v, want allowed", other, v)
		}
	}
	if v := f.Check(ip, k, now.Add(time.Second)); v != Allowed {
		t.Fatalf("known request after refill = %v, want allowed", v)
	}
}

func TestSIPStreamKnownAndMessages(t *testing.T) {
	s := SIPStream{Known: knownSet("live-1")}
	var got []Traffic
	in := byeKnown + byeForged + "\r\n"
	if !s.Feed([]byte(in[:40]), func(k Traffic) bool { got = append(got, k); return true }) {
		t.Fatal("stream broken")
	}
	if s.Messages() != 0 {
		t.Fatalf("Messages = %d before a complete header section", s.Messages())
	}
	if !s.Feed([]byte(in[40:]), func(k Traffic) bool { got = append(got, k); return true }) {
		t.Fatal("stream broken")
	}
	want := []Traffic{TrafficDialog, TrafficKnown, TrafficNew}
	if !slices.Equal(got, want) {
		t.Fatalf("charged %v, want %v", got, want)
	}
	if s.Messages() != 2 {
		t.Fatalf("Messages = %d, want 2", s.Messages())
	}
}

// The allowlist answers like a plain scan of its prefixes, however many
// there are, and merges them into few ranges.
func TestAllowSetMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var ps []netip.Prefix
	for range 5000 {
		var b [4]byte
		for i := range b {
			b[i] = byte(rng.IntN(256))
		}
		ps = append(ps, netip.PrefixFrom(netip.AddrFrom4(b), 8+rng.IntN(25)).Masked())
	}
	ps = append(ps, netip.MustParsePrefix("2600:1f18::/64"), netip.MustParsePrefix("2600:1f18::/32"))
	f := NewSourceFilter(Limits{})
	f.Update(ps)
	set := f.set.Load()
	for i := 1; i < len(set.ranges); i++ {
		if set.ranges[i-1].hi.Compare(set.ranges[i].lo) >= 0 {
			t.Fatalf("ranges %v and %v overlap or are unsorted", set.ranges[i-1], set.ranges[i])
		}
	}
	scan := func(ip netip.Addr) bool {
		for _, p := range ps {
			if p.Contains(ip) {
				return true
			}
		}
		return false
	}
	probe := func(ip netip.Addr) {
		if got, want := f.Allowed(ip), scan(ip); got != want {
			t.Fatalf("Allowed(%s) = %v, scan says %v", ip, got, want)
		}
	}
	for range 20000 {
		var b [4]byte
		for i := range b {
			b[i] = byte(rng.IntN(256))
		}
		probe(netip.AddrFrom4(b))
	}
	for _, p := range ps { // edges of every prefix and their neighbours
		lo, hi := p.Addr(), LastAddr(p)
		probe(lo)
		probe(hi)
		probe(lo.Prev())
		probe(hi.Next())
	}
}

func BenchmarkAllowedLargeList(b *testing.B) {
	var ps []netip.Prefix
	for i := range 10000 {
		ps = append(ps, netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(20 + i/256), byte(i), 0, 0}), 24))
	}
	f := NewSourceFilter(Limits{})
	f.Update(ps)
	ip := netip.MustParseAddr("81.2.69.10")
	for b.Loop() {
		f.Allowed(ip)
	}
}

func TestLastAddr(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.0/24": "203.0.113.255", "0.0.0.0/0": "255.255.255.255",
		"52.66.1.20/32": "52.66.1.20", "2600:1f18::/32": "2600:1f18:ffff:ffff:ffff:ffff:ffff:ffff",
		"10.1.2.3/8": "10.255.255.255",
	} {
		if got := LastAddr(netip.MustParsePrefix(in)); got.String() != want {
			t.Errorf("LastAddr(%s) = %s, want %s", in, got, want)
		}
	}
}

// FuzzSIPCallID checks that SIPCallID never panics, returns a sub-slice of
// its input, and never disagrees with sipgo: whenever sipgo parses the same
// bytes, the Call-ID it reports is the one SIPCallID found.
func FuzzSIPCallID(f *testing.F) {
	for _, tt := range callIDCases {
		f.Add([]byte(tt.in))
	}
	f.Add([]byte(byeKnown))
	f.Fuzz(func(t *testing.T, b []byte) {
		id, ok := SIPCallID(b)
		if !ok {
			if id != nil {
				t.Fatal("id without ok")
			}
			return
		}
		if !validCallID(id) || !bytes.Contains(b, id) {
			t.Fatalf("invalid id %q", id)
		}
		m, err := parse(b)
		if err != nil || m == nil {
			return
		}
		h := m.CallID()
		if h == nil || h.Value() != string(id) {
			t.Fatalf("SIPCallID = %q, sipgo parsed Call-ID %v", id, h)
		}
	})
}

// FuzzClassifySIPKnown checks the dialog lookup never loosens a message
// sipgo reads differently: with no dialog known nothing is in-dialog, and a
// TrafficKnown message is a request whose Call-ID sipgo sees the same.
func FuzzClassifySIPKnown(f *testing.F) {
	for _, tt := range classifyCases {
		f.Add([]byte(tt.in))
	}
	f.Add([]byte(byeKnown + byeForged))
	f.Fuzz(func(t *testing.T, b []byte) {
		if k := ClassifySIPKnown(b, func(_, _ []byte) bool { return false }); k == TrafficKnown ||
			k == TrafficDialog && len(bytes.Trim(b, "\r\n")) > 0 && ClassifySIP(b) != TrafficDialog {
			t.Fatalf("nothing known, classified %v", k)
		}
		var seen, seenTag []byte // the first message's Call-ID and To tag: the ones sipgo parses
		k := ClassifySIPKnown(b, func(id, tag []byte) bool {
			if seen == nil {
				seen = append([]byte{}, id...)
				seenTag = append([]byte{}, tag...)
			}
			return true
		})
		if k != TrafficKnown {
			return
		}
		m, err := parse(b)
		if err != nil || m == nil {
			return
		}
		req, ok := m.(*siplib.Request)
		if !ok {
			t.Fatalf("known dialog, sipgo parsed %T", m)
		}
		if h := req.CallID(); h == nil || h.Value() != string(seen) {
			t.Fatalf("known Call-ID %q, sipgo parsed %v", seen, h)
		}
		// Only an in-dialog request of a dialog-layer method, named by the To tag sipgo
		// sees, takes the known bucket (VOIP-2, DOS-1).
		switch req.Method {
		case siplib.ACK, siplib.BYE, siplib.INVITE, siplib.UPDATE, siplib.INFO, siplib.PRACK:
		default:
			t.Fatalf("known %s", req.Method)
		}
		if n := len(req.GetHeaders("To")); n != 1 {
			t.Fatalf("known %s with %d To headers", req.Method, n)
		}
		if to := req.To(); to == nil {
			t.Fatalf("known %s without To", req.Method)
		} else if tag, _ := to.Params.Get("tag"); tag == "" || tag != string(seenTag) {
			t.Fatalf("known %s with tag %q, sipgo sees To tag %q in %q", req.Method, seenTag, tag, to.Value())
		}
	})
}
