package trunks

import (
	"context"
	"errors"
	"net/netip"
	"slices"

	"github.com/sapieonic/gossip/internal/netguard"
)

// HostGuard decides which addresses a trunk may use: it resolves and checks
// the host at PUT time (the SSRF guard, ADR 0007), and checks each inbound
// source prefix. PublicGuard is the only production implementation.
type HostGuard interface {
	// ResolveHost returns the addresses to pin for host, or a
	// *netguard.HostError when the host is refused.
	ResolveHost(ctx context.Context, host string) ([]netip.Addr, error)
	// SourceProblem returns "" when p may be an inbound source, otherwise a
	// netguard.Problem* value saying why not.
	SourceProblem(p netip.Prefix) string
	// DestinationProblem returns "" when a may be a SIP destination (an address
	// ResolveHost could have pinned, or an inbound source could have), otherwise a
	// netguard.Problem* value saying why not. Crash recovery checks journal entries
	// with it before sending their BYEs (audit COV-1).
	DestinationProblem(a netip.Addr) string
}

// PublicGuard accepts public addresses only: private, CGNAT, ULA, loopback,
// link-local, multicast, unspecified, documentation and reserved ranges and
// the edge's own addresses are refused (netguard.ResolvePublic).
type PublicGuard struct {
	// Resolver looks host names up; nil uses net.DefaultResolver.
	Resolver netguard.Resolver
	// Own lists the edge's own bind, external and interface addresses.
	Own []netip.Addr

	// testClasses are extra classes accepted by a test guard. There is no
	// way to set them from configuration: only AllowClassesForTests does.
	testClasses []netguard.Class
}

var _ HostGuard = PublicGuard{}

// AllowLoopbackForTests returns g accepting loopback addresses as well, so
// tests can run trunks on 127.0.0.1. Never use it outside tests.
func (g PublicGuard) AllowLoopbackForTests() PublicGuard {
	return g.AllowClassesForTests(netguard.ClassLoopback)
}

// AllowClassesForTests returns g accepting addresses of the given classes as
// well (for example netguard.ClassDocumentation for the API fixtures, which
// use 203.0.113.0/24). Never use it outside tests.
func (g PublicGuard) AllowClassesForTests(classes ...netguard.Class) PublicGuard {
	g.testClasses = append(slices.Clone(g.testClasses), classes...)
	return g
}

// AllowPrivateForDevelopment returns g accepting loopback and private (RFC 1918,
// CGNAT, ULA) addresses as well. It backs GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS, which the
// configuration refuses unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set; the edge's
// own addresses, link-local (cloud metadata), multicast and reserved ranges stay refused.
func (g PublicGuard) AllowPrivateForDevelopment() PublicGuard {
	return g.AllowClassesForTests(netguard.ClassLoopback, netguard.ClassPrivate, netguard.ClassCGNAT)
}

func (g PublicGuard) accepted(a netip.Addr) bool {
	c := netguard.ClassifyOwn(a, g.Own)
	return c.IsPublic() || slices.Contains(g.testClasses, c)
}

// ResolveHost implements HostGuard with netguard.ResolvePublic. Only IPv4
// addresses are pinned, because the SIP stack is IPv4 only; a host with only
// AAAA records is refused as having no addresses.
func (g PublicGuard) ResolveHost(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs, err := netguard.ResolvePublic(ctx, g.Resolver, host, g.Own)
	if err != nil {
		var he *netguard.HostError
		if len(g.testClasses) == 0 || !errors.As(err, &he) || len(he.Addresses) == 0 {
			return nil, err
		}
		for _, a := range he.Addresses {
			if !g.accepted(a) {
				return nil, err
			}
		}
		addrs = he.Addresses
	}
	v4 := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if a.Is4() {
			v4 = append(v4, a)
		}
	}
	if len(v4) == 0 {
		return nil, &netguard.HostError{Host: host, Addresses: addrs, Problem: netguard.ProblemNoAddresses}
	}
	return v4, nil
}

// DestinationProblem implements HostGuard with the classification ResolveHost
// applies to each resolved address.
func (g PublicGuard) DestinationProblem(a netip.Addr) string {
	a = a.WithZone("").Unmap()
	if g.accepted(a) {
		return ""
	}
	return netguard.ClassifyOwn(a, g.Own).Problem()
}

// SourceProblem implements HostGuard: no address of p may be unacceptable,
// so p must overlap no non-public range (netguard.NonPublicOverlaps) and
// must not contain one of the edge's own addresses.
func (g PublicGuard) SourceProblem(p netip.Prefix) string {
	p = p.Masked()
	for _, c := range netguard.NonPublicOverlaps(p) {
		if !slices.Contains(g.testClasses, c) {
			return c.Problem()
		}
	}
	for _, o := range g.Own {
		if p.Contains(o.WithZone("").Unmap()) {
			return netguard.ProblemOwn
		}
	}
	return ""
}
