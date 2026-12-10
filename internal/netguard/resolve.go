package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// Values of HostError.Problem, used as `details.problem` of the
// invalid_trunk_host API error.
const (
	ProblemPrivate      = "private_address"
	ProblemLoopback     = "loopback_address"
	ProblemLinkLocal    = "link_local_address"
	ProblemOwn          = "own_address"
	ProblemReserved     = "reserved_address" // multicast, unspecified, documentation, other reserved ranges
	ProblemInvalidHost  = "invalid_host"     // not an IP literal nor a valid DNS name
	ProblemUnresolvable = "unresolvable"     // lookup failed
	ProblemNoAddresses  = "no_addresses"     // lookup returned nothing
)

// HostError says why a trunk host was refused. It maps onto the
// invalid_trunk_host API error, whose details are Host and Problem only;
// Addresses is for the edge's own logs and checks and never goes into an
// API response.
type HostError struct {
	Host      string
	Addresses []netip.Addr // every address the host resolved to (empty when unresolvable)
	Problem   string       // one of the Problem* constants
	Err       error        // underlying resolver error, if any
}

func (e *HostError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("trunk host %q: %s: %v", e.Host, e.Problem, e.Err)
	}
	return fmt.Sprintf("trunk host %q: %s %v", e.Host, e.Problem, e.Addresses)
}

func (e *HostError) Unwrap() error { return e.Err }

// Resolver looks a host name up. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// ResolvePublic resolves host (a DNS name or an IP literal) with r (A and
// AAAA; net.DefaultResolver when r is nil) and returns the addresses to pin.
// It refuses the host with a *HostError if it resolves to nothing, or if ANY
// resolved address is not public or is one of own (the edge's own bind,
// external and interface addresses). Returned addresses are unmapped and
// de-duplicated, in resolver order.
func ResolvePublic(ctx context.Context, r Resolver, host string, own []netip.Addr) ([]netip.Addr, error) {
	host = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), ".")
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		if !validDNSName(host) {
			return nil, &HostError{Host: host, Problem: ProblemInvalidHost}
		}
		if r == nil {
			r = net.DefaultResolver
		}
		addrs, err = r.LookupNetIP(ctx, "ip", host)
		if err != nil {
			var dnsErr *net.DNSError
			if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
				return nil, &HostError{Host: host, Problem: ProblemNoAddresses, Err: err}
			}
			return nil, &HostError{Host: host, Problem: ProblemUnresolvable, Err: err}
		}
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		a = a.WithZone("").Unmap()
		if a.IsValid() && !containsAddr(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, &HostError{Host: host, Problem: ProblemNoAddresses}
	}
	for _, a := range out {
		if c := ClassifyOwn(a, own); !c.IsPublic() {
			return nil, &HostError{Host: host, Addresses: out, Problem: c.Problem()} // guard:M5
		}
	}
	return out, nil
}

func containsAddr(s []netip.Addr, a netip.Addr) bool {
	for _, x := range s {
		if x == a {
			return true
		}
	}
	return false
}

// validDNSName reports whether s is a syntactically valid host name:
// 1..253 characters, labels of 1..63 letters, digits and hyphens that do not
// start or end with a hyphen, and a last label that is not all digits (so
// numeric IPv4 spellings such as "2130706433" or "127.1" never reach a
// resolver that might accept them). Underscores are refused (no SRV in v1).
func validDNSName(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	last := s[strings.LastIndexByte(s, '.')+1:]
	if strings.Trim(last, "0123456789") == "" {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !isHostChar(c) {
				return false
			}
		}
	}
	return true
}

func isHostChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}
