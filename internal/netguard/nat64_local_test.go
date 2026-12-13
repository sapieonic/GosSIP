package netguard

import (
	"net/netip"
	"testing"
)

// TestClassifyNAT64LocalUseEmbedsIPv4: an address in the local-use NAT64 prefix
// 64:ff9b:1::/48 (RFC 8215) is classified by the IPv4 address it embeds in the /96 form
// (RFC 6052) when that address is not public, so a NAT64 that translates it cannot reach
// link-local (instance metadata), loopback or other non-public IPv4 space. One that embeds
// a public IPv4 address stays private (the prefix is not globally routed).
func TestClassifyNAT64LocalUseEmbedsIPv4(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want Class
	}{
		{"64:ff9b:1::a9fe:a9fe", ClassLinkLocal}, // 169.254.169.254
		{"64:ff9b:1::7f00:1", ClassLoopback},     // 127.0.0.1
		{"64:ff9b:1::a00:1", ClassPrivate},       // 10.0.0.1
		{"64:ff9b:1::6440:101", ClassCGNAT},      // 100.64.1.1
		{"64:ff9b:1::", ClassUnspecified},        // 0.0.0.0
		{"64:ff9b:1::e000:1", ClassMulticast},    // 224.0.0.1
		{"64:ff9b:1::808:808", ClassPrivate},     // 8.8.8.8: public, but the prefix is local
		{"64:ff9b:1:ffff::a9fe:a9fe", ClassLinkLocal},
	} {
		if got := Classify(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("Classify(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}
