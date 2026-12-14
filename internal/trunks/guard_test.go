package trunks

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/sapieonic/gossip/internal/netguard"
)

// TestPutRefusesNonPublicHosts is the trunk side of mutation guard M5: a
// trunk host that resolves to anything but public addresses is refused by
// Put, nothing is stored and the source filter is not touched.
func TestPutRefusesNonPublicHosts(t *testing.T) {
	ap := netip.MustParseAddr
	tests := []struct {
		name    string
		host    string
		addrs   []netip.Addr // what the fake DNS answers for host
		problem string
	}{
		{"rfc1918", "pbx.corp.test", []netip.Addr{ap("10.0.0.1")}, netguard.ProblemPrivate},
		{"loopback", "localhost.test", []netip.Addr{ap("127.0.0.1")}, netguard.ProblemLoopback},
		{"metadata link-local", "metadata.test", []netip.Addr{ap("169.254.169.254")}, netguard.ProblemLinkLocal},
		{"own address", "self.test", []netip.Addr{ownIP}, netguard.ProblemOwn},
		{"mixed public and private", "mixed.test", []netip.Addr{pubA, ap("192.168.1.10")}, netguard.ProblemPrivate},
		{"cgnat", "cgnat.test", []netip.Addr{ap("100.64.0.1")}, netguard.ProblemPrivate},
		{"ula", "ula.test", []netip.Addr{ap("fd00::1")}, netguard.ProblemPrivate},
		{"mapped loopback", "mapped.test", []netip.Addr{ap("::ffff:127.0.0.1")}, netguard.ProblemLoopback},
		{"unspecified", "zero.test", []netip.Addr{ap("0.0.0.0")}, netguard.ProblemReserved},
		{"ipv6 only", "v6.test", []netip.Addr{ap("2a00:1450:4001::1")}, netguard.ProblemNoAddresses},
		{"nxdomain", "missing.test", nil, netguard.ProblemNoAddresses},
		{"literal private", "10.1.2.3", nil, netguard.ProblemPrivate},
		{"literal loopback", "127.0.0.1", nil, netguard.ProblemLoopback},
		{"literal metadata", "169.254.169.254", nil, netguard.ProblemLinkLocal},
		{"literal own", ownIP.String(), nil, netguard.ProblemOwn},
		{"numeric spelling", "2130706433", nil, netguard.ProblemInvalidHost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := newResolver()
			if tt.addrs != nil {
				res.set(tt.host, tt.addrs...)
			}
			r, src := newTestRegistry(t, res, nil)
			spec := validSpec()
			spec.Host = tt.host
			_, _, err := r.Put(context.Background(), agency, "main", spec)
			var he *netguard.HostError
			if !errors.As(err, &he) {
				t.Fatalf("Put = %v, want *netguard.HostError", err)
			}
			if he.Problem != tt.problem {
				t.Fatalf("problem = %s, want %s (%v)", he.Problem, tt.problem, err)
			}
			if _, ok := r.Get(agency, "main"); ok {
				t.Fatal("refused trunk was stored")
			}
			if src.count() != 0 {
				t.Fatal("source filter updated for a refused trunk")
			}
		})
	}
}

// TestRePutRefusedKeepsOldTrunk: a re-PUT whose host now resolves to a
// private address is refused and the stored trunk stays as it was.
func TestRePutRefusedKeepsOldTrunk(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, nil)
	mustPut(t, r, agency, "main", validSpec())
	res.set("sip.carrier.test", netip.MustParseAddr("10.0.0.1"))
	if _, _, err := r.Put(context.Background(), agency, "main", validSpec()); err == nil {
		t.Fatal("re-PUT to a private address accepted")
	}
	got, ok := r.Get(agency, "main")
	if !ok || got.ResolvedAddresses[0] != pubA.String() {
		t.Fatalf("stored trunk changed: %+v", got.ResolvedAddresses)
	}
}

func TestPutRefusesNonPublicSources(t *testing.T) {
	tests := []struct {
		cidr    string
		problem string
	}{
		{"10.0.0.0/24", netguard.ProblemPrivate},
		{"127.0.0.1/32", netguard.ProblemLoopback},
		{"169.254.0.0/16", netguard.ProblemLinkLocal},
		{"192.168.0.0/16", netguard.ProblemPrivate},
		{"100.64.0.0/16", netguard.ProblemPrivate},
		{"203.0.113.0/24", netguard.ProblemReserved}, // documentation
		{"52.1.2.0/24", netguard.ProblemOwn},         // contains our own address
		{"52.1.2.3/32", netguard.ProblemOwn},
		{"172.31.255.0/24", netguard.ProblemPrivate},
	}
	for _, tt := range tests {
		t.Run(tt.cidr, func(t *testing.T) {
			r, _ := newTestRegistry(t, newResolver("sip.carrier.test", []netip.Addr{pubA}), nil)
			spec := validSpec()
			spec.InboundSourceCIDRs = []string{"45.10.20.0/24", tt.cidr}
			_, _, err := r.Put(context.Background(), agency, "main", spec)
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.First().Field != "inbound_source_cidrs[1]" || ve.First().Problem != tt.problem {
				t.Fatalf("Put = %v, want inbound_source_cidrs[1] %s", err, tt.problem)
			}
		})
	}
}

func TestTestGuardsStayNarrow(t *testing.T) {
	res := newResolver("loop.test", []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		"mixed.test", []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.0.0.1")})
	g := PublicGuard{Resolver: res, Own: []netip.Addr{netip.MustParseAddr("127.0.0.5")}}.AllowLoopbackForTests()
	ctx := context.Background()
	if got, err := g.ResolveHost(ctx, "loop.test"); err != nil || got[0] != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("loopback with test guard: %v %v", got, err)
	}
	if _, err := g.ResolveHost(ctx, "127.0.0.1"); err != nil {
		t.Fatalf("loopback literal with test guard: %v", err)
	}
	for _, host := range []string{"mixed.test", "10.0.0.1", "127.0.0.5", "169.254.169.254"} {
		if _, err := g.ResolveHost(ctx, host); err == nil {
			t.Errorf("test guard accepted %s", host)
		}
	}
	if p := g.SourceProblem(netip.MustParsePrefix("127.0.0.1/32")); p != "" {
		t.Errorf("loopback source with test guard: %s", p)
	}
	if p := g.SourceProblem(netip.MustParsePrefix("127.0.0.0/24")); p != netguard.ProblemOwn {
		t.Errorf("source containing own address: %q", p)
	}
	// The production guard refuses loopback; the test option does not leak
	// into a copy made before it was applied.
	plain := PublicGuard{Resolver: res}
	_ = plain.AllowLoopbackForTests()
	if _, err := plain.ResolveHost(ctx, "loop.test"); err == nil {
		t.Fatal("plain guard accepted loopback")
	}
}

// A source prefix that overlaps a non-public range anywhere, not only at its
// first or last address, is refused (SEC-L1).
func TestSourceProblemOverlap(t *testing.T) {
	g := PublicGuard{}
	for in, want := range map[string]string{
		"203.0.0.0/16":   netguard.ProblemReserved, // holds TEST-NET-3 203.0.113.0/24
		"198.51.0.0/16":  netguard.ProblemReserved, // holds TEST-NET-2
		"192.88.0.0/16":  netguard.ProblemReserved, // holds 192.88.99.0/24
		"192.0.0.0/16":   netguard.ProblemReserved, // 192.0.0.0/24 and TEST-NET-1
		"198.18.0.0/16":  netguard.ProblemReserved,
		"100.64.0.0/16":  netguard.ProblemPrivate,
		"172.16.0.0/16":  netguard.ProblemPrivate,
		"81.2.0.0/16":    "",
		"203.0.112.0/24": "",
		"45.10.20.30/32": "",
	} {
		if got := g.SourceProblem(netip.MustParsePrefix(in)); got != want {
			t.Errorf("SourceProblem(%s) = %q, want %q", in, got, want)
		}
	}
	// A class a test guard accepts is not refused for overlapping either.
	tg := g.AllowClassesForTests(netguard.ClassDocumentation)
	if p := tg.SourceProblem(netip.MustParsePrefix("203.0.113.0/24")); p != "" {
		t.Errorf("documentation source with test guard: %q", p)
	}
	if p := tg.SourceProblem(netip.MustParsePrefix("192.0.0.0/16")); p != netguard.ProblemReserved {
		t.Errorf("192.0.0.0/16 with documentation allowed: %q", p)
	}
}

// TestDevelopmentGuard: the GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS guard accepts loopback and
// private trunk hosts and sources, but still refuses the edge's own addresses, link-local
// (cloud metadata) and multicast.
func TestDevelopmentGuard(t *testing.T) {
	res := newResolver("lab.test", []netip.Addr{netip.MustParseAddr("10.0.0.1")})
	own := netip.MustParseAddr("127.0.0.1")
	g := PublicGuard{Resolver: res, Own: []netip.Addr{own}}.AllowPrivateForDevelopment()
	ctx := context.Background()
	for _, host := range []string{"lab.test", "127.0.0.2", "192.168.1.9", "100.64.0.1"} {
		if _, err := g.ResolveHost(ctx, host); err != nil {
			t.Errorf("development guard refused %s: %v", host, err)
		}
	}
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "224.0.0.1", "0.0.0.0"} {
		if _, err := g.ResolveHost(ctx, host); err == nil {
			t.Errorf("development guard accepted %s", host)
		}
	}
	if p := g.SourceProblem(netip.MustParsePrefix("127.0.0.2/32")); p != "" {
		t.Errorf("loopback source: %q", p)
	}
	if p := g.SourceProblem(netip.MustParsePrefix("127.0.0.0/8")); p != netguard.ProblemOwn {
		t.Errorf("source containing the own address: %q", p)
	}
	if p := g.SourceProblem(netip.MustParsePrefix("169.254.0.0/16")); p == "" {
		t.Error("link-local source accepted")
	}
	if _, err := (PublicGuard{Resolver: res}).ResolveHost(ctx, "lab.test"); err == nil {
		t.Error("production guard accepted a private host")
	}
}

// TestDestinationProblem: a single address (a recovered BYE's destination, audit COV-1)
// is classified as ResolveHost classifies each resolved address: the production guard
// accepts public addresses only; the development guard adds loopback and private ones, but
// never link-local, the edge's own addresses, multicast or unspecified.
func TestDestinationProblem(t *testing.T) {
	own := netip.MustParseAddr("203.0.113.10")
	prod := PublicGuard{Own: []netip.Addr{own}}
	dev := prod.AllowPrivateForDevelopment()
	for _, tc := range []struct {
		addr      string
		prod, dev string
	}{
		{"8.8.8.8", "", ""},
		{"::ffff:8.8.8.8", "", ""},
		{"10.0.0.1", netguard.ProblemPrivate, ""},
		{"127.0.0.2", netguard.ProblemLoopback, ""},
		{"169.254.169.254", netguard.ProblemLinkLocal, netguard.ProblemLinkLocal},
		{"203.0.113.10", netguard.ProblemOwn, netguard.ProblemOwn},
		{"192.0.2.10", netguard.ProblemReserved, netguard.ProblemReserved},
		{"224.0.0.1", netguard.ProblemReserved, netguard.ProblemReserved},
		{"0.0.0.0", netguard.ProblemReserved, netguard.ProblemReserved},
	} {
		a := netip.MustParseAddr(tc.addr)
		if got := prod.DestinationProblem(a); got != tc.prod {
			t.Errorf("production guard, %s: %q, want %q", tc.addr, got, tc.prod)
		}
		if got := dev.DestinationProblem(a); got != tc.dev {
			t.Errorf("development guard, %s: %q, want %q", tc.addr, got, tc.dev)
		}
	}
}
