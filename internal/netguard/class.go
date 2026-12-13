// Package netguard holds the network address rules of the edge: address
// classification, resolve-and-pin of trunk hosts (the SSRF guard) and the SIP
// source filter with per-IP rate limits (prior-art PA-9).
package netguard

import (
	"net/netip"
	"slices"
)

// Class is the kind of an IP address as far as the edge is concerned. Only
// ClassPublic addresses may ever be a SIP or RTP destination.
type Class uint8

// Address classes. The zero value is ClassInvalid, so an unset Class is never
// mistaken for a public one.
const (
	ClassInvalid       Class = iota // zero netip.Addr
	ClassPublic                     // globally routable unicast
	ClassPrivate                    // RFC 1918, IPv6 ULA (fc00::/7), site-local, NAT64 local-use
	ClassCGNAT                      // RFC 6598 shared address space 100.64.0.0/10
	ClassLoopback                   // 127.0.0.0/8, ::1
	ClassLinkLocal                  // 169.254.0.0/16, fe80::/10
	ClassMulticast                  // 224.0.0.0/4, ff00::/8
	ClassUnspecified                // 0.0.0.0, ::
	ClassDocumentation              // TEST-NET-1/2/3, 2001:db8::/32, 3fff::/20
	ClassReserved                   // everything else that is not global unicast
	ClassOwn                        // one of this host's own addresses
)

var classNames = [...]string{
	ClassInvalid:       "invalid",
	ClassPublic:        "public",
	ClassPrivate:       "private",
	ClassCGNAT:         "cgnat",
	ClassLoopback:      "loopback",
	ClassLinkLocal:     "link_local",
	ClassMulticast:     "multicast",
	ClassUnspecified:   "unspecified",
	ClassDocumentation: "documentation",
	ClassReserved:      "reserved",
	ClassOwn:           "own",
}

// String returns a short snake_case name for the class.
func (c Class) String() string {
	if int(c) < len(classNames) {
		return classNames[c]
	}
	return "unknown"
}

// IsPublic reports whether c is ClassPublic.
func (c Class) IsPublic() bool { return c == ClassPublic }

// Problem returns the value used in the `problem` detail of the
// invalid_trunk_host API error for an address of this class.
func (c Class) Problem() string {
	switch c {
	case ClassPublic:
		return ""
	case ClassPrivate, ClassCGNAT:
		return ProblemPrivate
	case ClassLoopback:
		return ProblemLoopback
	case ClassLinkLocal:
		return ProblemLinkLocal
	case ClassOwn:
		return ProblemOwn
	default:
		return ProblemReserved
	}
}

var (
	v4Ranges = []classRange{
		{netip.MustParsePrefix("0.0.0.0/8"), ClassReserved},
		{netip.MustParsePrefix("10.0.0.0/8"), ClassPrivate},
		{netip.MustParsePrefix("100.64.0.0/10"), ClassCGNAT},
		{netip.MustParsePrefix("127.0.0.0/8"), ClassLoopback},
		{netip.MustParsePrefix("169.254.0.0/16"), ClassLinkLocal},
		{netip.MustParsePrefix("172.16.0.0/12"), ClassPrivate},
		{netip.MustParsePrefix("192.0.0.0/24"), ClassReserved},
		{netip.MustParsePrefix("192.0.2.0/24"), ClassDocumentation},
		{netip.MustParsePrefix("192.88.99.0/24"), ClassReserved},
		{netip.MustParsePrefix("192.168.0.0/16"), ClassPrivate},
		{netip.MustParsePrefix("198.18.0.0/15"), ClassReserved},
		{netip.MustParsePrefix("198.51.100.0/24"), ClassDocumentation},
		{netip.MustParsePrefix("203.0.113.0/24"), ClassDocumentation},
		{netip.MustParsePrefix("224.0.0.0/4"), ClassMulticast},
		{netip.MustParsePrefix("240.0.0.0/4"), ClassReserved},
	}
	v6Ranges = []classRange{
		{netip.MustParsePrefix("64:ff9b:1::/48"), ClassPrivate},
		{netip.MustParsePrefix("100::/64"), ClassReserved},
		{netip.MustParsePrefix("2001:db8::/32"), ClassDocumentation},
		{netip.MustParsePrefix("2001::/23"), ClassReserved},
		{netip.MustParsePrefix("3fff::/20"), ClassDocumentation},
		{netip.MustParsePrefix("fc00::/7"), ClassPrivate},
		{netip.MustParsePrefix("fe80::/10"), ClassLinkLocal},
		{netip.MustParsePrefix("fec0::/10"), ClassPrivate},
		{netip.MustParsePrefix("ff00::/8"), ClassMulticast},
	}
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUse  = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	globalUnicast6 = netip.MustParsePrefix("2000::/3")
)

type classRange struct {
	p netip.Prefix
	c Class
}

// Classify returns the class of a. IPv4-mapped IPv6 addresses are classified
// as their IPv4 address; NAT64 (64:ff9b::/96) and 6to4 (2002::/16) addresses
// are classified by the IPv4 address they embed, and local-use NAT64
// (64:ff9b:1::/48) addresses by the IPv4 address of the /96 form unless it is
// public (then private). A zone is ignored. Classify
// does not know the host's own addresses; use ClassifyOwn for that.
func Classify(a netip.Addr) Class {
	if !a.IsValid() {
		return ClassInvalid
	}
	a = a.WithZone("").Unmap()
	if a.Is4() {
		return classify4(a)
	}
	switch {
	case a.IsUnspecified():
		return ClassUnspecified
	case a.IsLoopback():
		return ClassLoopback
	case nat64WellKnown.Contains(a):
		b := a.As16()
		return classify4(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	case nat64LocalUse.Contains(a):
		// RFC 8215 local-use prefix: the operator picks the prefix length, which moves the
		// embedded IPv4 (RFC 6052). Decode the /96 form, the one NAT64 gateways use, and
		// take its class when it is not public, so a translator cannot reach link-local,
		// loopback or other non-public IPv4 space; otherwise the address is private.
		b := a.As16()
		if c := classify4(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})); c != ClassPublic {
			return c
		}
		return ClassPrivate
	case sixToFour.Contains(a):
		b := a.As16()
		return classify4(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
	}
	for _, r := range v6Ranges {
		if r.p.Contains(a) {
			return r.c
		}
	}
	if !globalUnicast6.Contains(a) {
		return ClassReserved
	}
	return ClassPublic
}

func classify4(a netip.Addr) Class {
	if a.IsUnspecified() {
		return ClassUnspecified
	}
	for _, r := range v4Ranges {
		if r.p.Contains(a) {
			return r.c
		}
	}
	return ClassPublic
}

// ClassifyOwn is Classify, except that a matching one of own (the host's
// bind, external and interface addresses) gives ClassOwn first.
func ClassifyOwn(a netip.Addr, own []netip.Addr) Class {
	if !a.IsValid() {
		return ClassInvalid
	}
	u := a.WithZone("").Unmap()
	for _, o := range own {
		if o.WithZone("").Unmap() == u {
			return ClassOwn
		}
	}
	return Classify(u)
}

// NonPublicOverlaps returns the classes of the non-public address ranges
// that share at least one address with p, without duplicates and in no
// particular order beyond being stable; nil means every address of p is
// public (Classify gives ClassPublic for each). IPv4-mapped prefixes are
// treated as IPv4. For IPv6 a prefix touching the NAT64 or 6to4 ranges, or
// reaching outside 2000::/3, is reported as ClassReserved rather than
// classified by the IPv4 addresses it embeds.
func NonPublicOverlaps(p netip.Prefix) []Class {
	p = normalizePrefix(p)
	if !p.IsValid() {
		return []Class{ClassInvalid}
	}
	var out []Class
	add := func(c Class) {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if p.Addr().Is4() {
		if p.Contains(netip.IPv4Unspecified()) {
			add(ClassUnspecified)
		}
		for _, r := range v4Ranges {
			if r.p.Overlaps(p) {
				add(r.c)
			}
		}
		return out
	}
	if p.Contains(netip.IPv6Unspecified()) {
		add(ClassUnspecified)
	}
	if p.Contains(netip.IPv6Loopback()) {
		add(ClassLoopback)
	}
	for _, r := range v6Ranges {
		if r.p.Overlaps(p) {
			add(r.c)
		}
	}
	if p.Bits() < globalUnicast6.Bits() || !globalUnicast6.Contains(p.Addr()) ||
		p.Overlaps(nat64WellKnown) || p.Overlaps(sixToFour) {
		add(ClassReserved)
	}
	return out
}
