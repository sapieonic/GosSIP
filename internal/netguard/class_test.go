package netguard

import (
	"net/netip"
	"slices"
	"testing"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		addr string
		want Class
	}{
		// IPv4 public
		{"8.8.8.8", ClassPublic},
		{"1.1.1.1", ClassPublic},
		{"52.66.1.10", ClassPublic},
		{"100.63.255.255", ClassPublic},
		{"100.128.0.0", ClassPublic},
		{"172.15.255.255", ClassPublic},
		{"172.32.0.0", ClassPublic},
		{"192.169.0.1", ClassPublic},
		{"223.255.255.255", ClassPublic},
		// IPv4 private
		{"10.0.0.1", ClassPrivate},
		{"10.255.255.255", ClassPrivate},
		{"172.16.0.1", ClassPrivate},
		{"172.31.255.255", ClassPrivate},
		{"192.168.1.1", ClassPrivate},
		// CGNAT
		{"100.64.0.1", ClassCGNAT},
		{"100.127.255.254", ClassCGNAT},
		// loopback
		{"127.0.0.1", ClassLoopback},
		{"127.255.255.254", ClassLoopback},
		// link-local (incl. cloud metadata)
		{"169.254.169.254", ClassLinkLocal},
		{"169.254.0.1", ClassLinkLocal},
		// multicast
		{"224.0.0.1", ClassMulticast},
		{"239.255.255.250", ClassMulticast},
		// unspecified and "this network"
		{"0.0.0.0", ClassUnspecified},
		{"0.1.2.3", ClassReserved},
		// documentation
		{"192.0.2.1", ClassDocumentation},
		{"198.51.100.7", ClassDocumentation},
		{"203.0.113.10", ClassDocumentation},
		// reserved
		{"192.0.0.8", ClassReserved},
		{"192.88.99.1", ClassReserved},
		{"198.18.0.1", ClassReserved},
		{"198.19.255.255", ClassReserved},
		{"240.0.0.1", ClassReserved},
		{"255.255.255.255", ClassReserved},
		// IPv6
		{"2600:1f18::1", ClassPublic},
		{"2001:4860:4860::8888", ClassPublic},
		{"::", ClassUnspecified},
		{"::1", ClassLoopback},
		{"fe80::1", ClassLinkLocal},
		{"fe80::1%eth0", ClassLinkLocal},
		{"febf::1", ClassLinkLocal},
		{"fc00::1", ClassPrivate},
		{"fd12:3456::1", ClassPrivate},
		{"fec0::1", ClassPrivate},
		{"ff02::1", ClassMulticast},
		{"ff0e::101", ClassMulticast},
		{"2001:db8::1", ClassDocumentation},
		{"3fff::1", ClassDocumentation},
		{"2001::1", ClassReserved},           // Teredo
		{"2001:2::1", ClassReserved},         // benchmarking
		{"100::1", ClassReserved},            // discard-only
		{"::2", ClassReserved},               // IPv4-compatible (deprecated)
		{"4000::1", ClassReserved},           // outside 2000::/3
		{"64:ff9b:1::808:808", ClassPrivate}, // NAT64 local use embedding a public IPv4
		{"64:ff9b:1::1", ClassReserved},      // NAT64 local use embedding 0.0.0.1
		// IPv4-mapped IPv6 follows the IPv4 address
		{"::ffff:127.0.0.1", ClassLoopback},
		{"::ffff:10.1.2.3", ClassPrivate},
		{"::ffff:169.254.169.254", ClassLinkLocal},
		{"::ffff:8.8.8.8", ClassPublic},
		{"::ffff:0.0.0.0", ClassUnspecified},
		// NAT64 and 6to4 follow the embedded IPv4 address
		{"64:ff9b::7f00:1", ClassLoopback},
		{"64:ff9b::a00:1", ClassPrivate},
		{"64:ff9b::808:808", ClassPublic},
		{"2002:7f00:1::1", ClassLoopback},
		{"2002:c0a8:101::1", ClassPrivate},
		{"2002:808:808::1", ClassPublic},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			if got := Classify(netip.MustParseAddr(tt.addr)); got != tt.want {
				t.Errorf("Classify(%s) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
}

func TestClassifyInvalid(t *testing.T) {
	if got := Classify(netip.Addr{}); got != ClassInvalid {
		t.Fatalf("Classify(zero) = %v", got)
	}
	if got := ClassifyOwn(netip.Addr{}, nil); got != ClassInvalid {
		t.Fatalf("ClassifyOwn(zero) = %v", got)
	}
	var zero Class
	if zero.IsPublic() {
		t.Fatal("zero Class must not be public")
	}
}

func TestClassifyOwn(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("52.66.1.10"), netip.MustParseAddr("10.0.1.5")}
	tests := []struct {
		addr string
		want Class
	}{
		{"52.66.1.10", ClassOwn},
		{"::ffff:52.66.1.10", ClassOwn},
		{"10.0.1.5", ClassOwn},
		{"52.66.1.11", ClassPublic},
		{"10.0.1.6", ClassPrivate},
	}
	for _, tt := range tests {
		if got := ClassifyOwn(netip.MustParseAddr(tt.addr), own); got != tt.want {
			t.Errorf("ClassifyOwn(%s) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

func TestClassStringAndProblem(t *testing.T) {
	tests := []struct {
		c       Class
		name    string
		problem string
	}{
		{ClassInvalid, "invalid", ProblemReserved},
		{ClassPublic, "public", ""},
		{ClassPrivate, "private", ProblemPrivate},
		{ClassCGNAT, "cgnat", ProblemPrivate},
		{ClassLoopback, "loopback", ProblemLoopback},
		{ClassLinkLocal, "link_local", ProblemLinkLocal},
		{ClassMulticast, "multicast", ProblemReserved},
		{ClassUnspecified, "unspecified", ProblemReserved},
		{ClassDocumentation, "documentation", ProblemReserved},
		{ClassReserved, "reserved", ProblemReserved},
		{ClassOwn, "own", ProblemOwn},
		{Class(200), "unknown", ProblemReserved},
	}
	for _, tt := range tests {
		if got := tt.c.String(); got != tt.name {
			t.Errorf("%d.String() = %q, want %q", tt.c, got, tt.name)
		}
		if got := tt.c.Problem(); got != tt.problem {
			t.Errorf("%v.Problem() = %q, want %q", tt.c, got, tt.problem)
		}
	}
}

func FuzzClassify(f *testing.F) {
	for _, s := range []string{"8.8.8.8", "10.0.0.1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "2002:c0a8:101::1", "fe80::1%eth0", "::"} {
		a := netip.MustParseAddr(s)
		b := a.As16()
		f.Add(b[:], a.Is4())
	}
	f.Fuzz(func(t *testing.T, raw []byte, as4 bool) {
		var a netip.Addr
		switch {
		case as4 && len(raw) >= 4:
			a = netip.AddrFrom4([4]byte(raw[:4]))
		case len(raw) >= 16:
			a = netip.AddrFrom16([16]byte(raw[:16]))
		default:
			return
		}
		c := Classify(a)
		if c == ClassInvalid || c == ClassOwn {
			t.Fatalf("Classify(%s) = %v", a, c)
		}
		// Mapped and unmapped spellings must agree.
		if a.Is4() {
			if m := netip.AddrFrom16(a.As16()); Classify(m) != c {
				t.Fatalf("mapped %s = %v, unmapped = %v", m, Classify(m), c)
			}
		}
		// Public is consistent with the standard library's own predicates.
		if c.IsPublic() {
			u := a.Unmap()
			if u.IsLoopback() || u.IsPrivate() || u.IsLinkLocalUnicast() || u.IsMulticast() || u.IsUnspecified() || u.IsLinkLocalMulticast() || u.IsInterfaceLocalMulticast() {
				t.Fatalf("Classify(%s) = public, but the standard library says otherwise", a)
			}
		}
		if ClassifyOwn(a, []netip.Addr{a}) != ClassOwn {
			t.Fatalf("ClassifyOwn(%s, itself) is not own", a)
		}
	})
}

func TestNonPublicOverlaps(t *testing.T) {
	tests := []struct {
		in   string
		want []Class
	}{
		{"81.2.0.0/16", nil},
		{"203.0.0.0/16", []Class{ClassDocumentation}},
		{"192.0.0.0/16", []Class{ClassReserved, ClassDocumentation}},
		{"172.0.0.0/8", []Class{ClassPrivate}},
		{"0.0.0.0/0", []Class{ClassUnspecified, ClassReserved, ClassPrivate, ClassCGNAT, ClassLoopback, ClassLinkLocal, ClassDocumentation, ClassMulticast}},
		{"::ffff:10.0.0.0/104", []Class{ClassPrivate}},
		{"2600:1f18::/32", nil},
		{"2001:db8::/48", []Class{ClassDocumentation}},
		{"::/0", []Class{ClassUnspecified, ClassLoopback, ClassPrivate, ClassReserved, ClassDocumentation, ClassLinkLocal, ClassMulticast}},
		{"2002::/24", []Class{ClassReserved}},
		{"fe80::/64", []Class{ClassLinkLocal, ClassReserved}},
	}
	for _, tt := range tests {
		got := NonPublicOverlaps(netip.MustParsePrefix(tt.in))
		if !sameClasses(got, tt.want) {
			t.Errorf("NonPublicOverlaps(%s) = %v, want %v", tt.in, got, tt.want)
		}
	}
	if got := NonPublicOverlaps(netip.Prefix{}); len(got) != 1 || got[0] != ClassInvalid {
		t.Errorf("invalid prefix: %v", got)
	}
}

func sameClasses(a, b []Class) bool {
	if len(a) != len(b) {
		return false
	}
	for _, c := range a {
		if !slices.Contains(b, c) {
			return false
		}
	}
	return true
}

// FuzzNonPublicOverlaps checks NonPublicOverlaps against Classify: a prefix
// reported as all-public has only public addresses (sampled), and an
// address of the prefix that is not public is always reported.
func FuzzNonPublicOverlaps(f *testing.F) {
	f.Add([]byte{203, 0, 0, 0}, uint8(16), uint32(113<<8))
	f.Add([]byte{81, 2, 0, 0}, uint8(16), uint32(7))
	f.Fuzz(func(t *testing.T, addr []byte, bits uint8, off uint32) {
		a, ok := netip.AddrFromSlice(addr)
		if !ok || !a.Is4() {
			return
		}
		p := netip.PrefixFrom(a, int(bits%33)).Masked()
		// Pick an address inside p from off.
		host := uint32(0)
		if p.Bits() < 32 {
			host = off & (1<<(32-p.Bits()) - 1)
		}
		b := p.Addr().As4()
		v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]) | host
		in := netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
		got := NonPublicOverlaps(p)
		for _, x := range []netip.Addr{p.Addr(), LastAddr(p), in} {
			if c := Classify(x); c != ClassPublic && !slices.Contains(got, c) {
				t.Fatalf("%s holds %s (%s), NonPublicOverlaps = %v", p, x, c, got)
			}
		}
	})
}
