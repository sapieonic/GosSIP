package egress

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"

	"github.com/sapieonic/gossip/internal/netguard"
)

// Dialer defaults.
const (
	DialTimeout = 10 * time.Second
	KeepAlive   = 30 * time.Second
)

// metadataAddrs are cloud instance metadata endpoints outside the link-local range, refused
// even though their class (ULA, shared address space) is otherwise allowed.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IMDS over IPv6
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud metadata
}

// Policy decides which addresses consumer-facing clients may connect to. The zero value
// is the production policy without knowledge of the edge's own addresses.
type Policy struct {
	// Own lists the edge's own bind, external and interface addresses.
	Own []netip.Addr
	// AllowLoopback also accepts loopback addresses (own or not), for tests whose consumer
	// services listen on 127.0.0.1. Never set it in production.
	AllowLoopback bool
}

// RefusedError is returned (wrapped in the dial error) for a refused address.
type RefusedError struct {
	Addr  netip.Addr
	Class string // netguard class name, or "metadata"
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("egress: connection to %s refused (%s address)", e.Addr, e.Class)
}

// Check returns a *RefusedError when a may not be connected to.
func (p Policy) Check(a netip.Addr) error {
	a = a.WithZone("").Unmap()
	if p.AllowLoopback && a.IsLoopback() {
		return nil
	}
	if slices.Contains(metadataAddrs, a) {
		return &RefusedError{Addr: a, Class: "metadata"}
	}
	switch c := netguard.ClassifyOwn(a, p.Own); c {
	case netguard.ClassPublic, netguard.ClassPrivate, netguard.ClassCGNAT, netguard.ClassDocumentation:
		return nil
	default:
		return &RefusedError{Addr: a, Class: c.String()}
	}
}

// Control is a net.Dialer Control function applying Check to the address being dialled.
func (p Policy) Control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("egress: unexpected dial address %q: %w", address, err)
	}
	return p.Check(ap.Addr())
}

// Dialer returns a dialer that refuses what Check refuses.
func (p Policy) Dialer() *net.Dialer {
	return &net.Dialer{Timeout: DialTimeout, KeepAlive: KeepAlive, Control: p.Control}
}

// Transport returns an HTTP transport dialling through Dialer. It never uses a proxy, so
// the address checked is always the consumer's own.
func (p Policy) Transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	d := p.Dialer()
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return d.DialContext(ctx, network, addr)
	}
	return t
}

// Client returns an HTTP client using Transport.
func (p Policy) Client() *http.Client {
	return &http.Client{Transport: p.Transport()}
}
