package sip

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/netguard"
)

// Transport is a SIP transport as written in Via ("UDP", "TCP").
type Transport string

// Supported transports. TLS is reserved for phase 4.
const (
	UDP Transport = "UDP"
	TCP Transport = "TCP"
)

// ParseTransport accepts the API spelling ("udp", "tcp") in any case.
func ParseTransport(s string) (Transport, error) {
	switch strings.ToUpper(s) {
	case "UDP":
		return UDP, nil
	case "TCP":
		return TCP, nil
	}
	return "", fmt.Errorf("sip: unsupported transport %q", s)
}

// Network returns the lower-case network name sipgo uses for t.
func (t Transport) Network() string { return strings.ToLower(string(t)) }

// SourceChecker decides on every packet and every TCP connection before any
// parsing; k is the packet's kind from netguard.ClassifySIP, or
// netguard.TrafficConn for a connection. Allowed is the allowlist alone, which
// the read filter asks first so that an unknown source's bytes are never
// read. *netguard.SourceFilter implements it.
type SourceChecker interface {
	Check(ip netip.Addr, k netguard.Traffic, now time.Time) netguard.Verdict
	Allowed(ip netip.Addr) bool
}

// DropFunc is told about every packet or connection the source check drops.
// reason is a netguard.Verdict label (unknown_source or rate_limited),
// ReasonStray, ReasonTooManyConnections or ReasonTooLarge.
// It runs on a transport read goroutine: it must be fast and must not block.
type DropFunc func(ip netip.Addr, transport Transport, reason string)

// ReasonTooManyConnections is the DropFunc reason for a TCP connection
// closed at accept because its source IP, or the edge, already has the
// most connections allowed (Config.MaxTCPConnsPerIP, Config.MaxTCPConns).
const ReasonTooManyConnections = "too_many_connections"

// ReasonStray is the DropFunc reason for a UDP datagram from an allowed source
// holding a response no client transaction of the edge can match
// (netguard.TrafficStray): it is dropped before parsing (audit DOS-2).
const ReasonStray = "stray_response"

// ReasonTooLarge is the DropFunc reason for a UDP datagram of MaxUDPReceive
// bytes or more from an allowed source: sipgo reads UDP into a buffer of
// that size, so the kernel may have cut it, and it is dropped before
// parsing (ADR 0042).
const ReasonTooLarge = "too_large"

// Config configures a Stack.
type Config struct {
	// BindIP is the local IPv4 address the UDP and TCP listeners bind to,
	// typically the host's private address. Required.
	BindIP netip.Addr
	// ExternalIP is written into Via sent-by and Contact (the AWS EIP of a
	// 1:1 NAT). Required.
	ExternalIP netip.Addr
	// UDPPort and TCPPort are the listening ports (5060 in production). 0
	// picks a free port, for tests. The same port is advertised.
	UDPPort, TCPPort int

	// Filter checks every source before any byte is parsed. Required.
	Filter SourceChecker
	// OnDrop counts drops (sip_unknown_source_drops_total). Optional.
	OnDrop DropFunc

	// UserAgent is the default From display name and user. Default "GosSIP".
	UserAgent string
	// Logger receives sipgo's logs, with its known noise demoted to debug.
	// Default slog.Default().
	Logger *slog.Logger
	// Now is the clock handed to Filter. Default time.Now.
	Now func() time.Time

	// TCPDialTimeout bounds an outbound TCP connect. Requests should also
	// carry a context with the dial budget. Default 4 s.
	TCPDialTimeout time.Duration
	// TCPWriteTimeout bounds one TCP write. Default 5 s.
	TCPWriteTimeout time.Duration

	// KnownDialog reports whether the edge holds a live or pending dialog
	// with this Call-ID whose local tag (the To tag of a request the peer
	// sends in it) is localTag; with an empty localTag, whether it holds any
	// dialog with this Call-ID (dialog.Layer.KnownBytes). When set, in-dialog
	// requests of a known dialog take from their own per-IP bucket
	// (netguard.Limits.KnownRate), and in-dialog-looking requests of an
	// unknown dialog take from the tight per-IP bucket, so a spoofed source
	// that does not know the edge's tags cannot starve a trunk's real
	// in-dialog requests (ADRs 0007, 0042). It runs on a transport read
	// goroutine: it must be fast and must not block or call into the Stack.
	// It gets the bytes of the datagram, so a lookup needs no allocation
	// (dialog.Layer.KnownBytes); it must not retain or change them.
	// Optional; nil keeps the plain netguard.ClassifySIP split.
	KnownDialog func(callID, localTag []byte) bool

	// TCPIdleTimeout closes a TCP connection, accepted or dialled, on which
	// nothing has been read for this long (sipgo's ReadTimeout), unless
	// ConnInUse says it carries a live dialog. Default 10 minutes.
	TCPIdleTimeout time.Duration
	// ConnInUse reports whether the TCP connection to or from remote (the
	// peer's address and port) carries a live dialog (dialog.Layer.ConnInUse).
	// Such a connection is not closed by TCPIdleTimeout: its read deadline is
	// pushed forward a few times per idle period (connkeep.go), so a call on
	// a trunk that sends nothing in-dialog outlives the timeout. It runs on
	// the stack's keeper goroutine: it must be fast and must not call into
	// the Stack. Optional; nil applies TCPIdleTimeout to every connection.
	ConnInUse func(remote netip.AddrPort) bool
	// TCPFirstMessageTimeout closes an accepted TCP connection that has not
	// sent the header section of a first SIP message this long after it was
	// accepted. Default 30 s.
	TCPFirstMessageTimeout time.Duration
	// MaxTCPConnsPerIP bounds the accepted TCP connections open at once from
	// one source IP; more are closed at accept and reported to OnDrop as
	// ReasonTooManyConnections. Default 32.
	MaxTCPConnsPerIP int
	// MaxTCPConns bounds the accepted TCP connections open at once in total.
	// Default 4096.
	MaxTCPConns int
}

// Default TCP connection bounds (Config).
const (
	DefaultTCPIdleTimeout         = 10 * time.Minute
	DefaultTCPFirstMessageTimeout = 30 * time.Second
	DefaultMaxTCPConnsPerIP       = 32
	DefaultMaxTCPConns            = 4096
)

func (c *Config) validate() error {
	var errs []error
	if !c.BindIP.IsValid() || !c.BindIP.Unmap().Is4() {
		errs = append(errs, errors.New("sip: BindIP must be an IPv4 address"))
	}
	if !c.ExternalIP.IsValid() {
		errs = append(errs, errors.New("sip: ExternalIP is required"))
	}
	for name, p := range map[string]int{"UDPPort": c.UDPPort, "TCPPort": c.TCPPort} {
		if p < 0 || p > 65535 {
			errs = append(errs, fmt.Errorf("sip: %s %d out of range", name, p))
		}
	}
	if c.Filter == nil {
		errs = append(errs, errors.New("sip: Filter is required"))
	}
	return errors.Join(errs...)
}

func (c *Config) withDefaults() {
	c.BindIP = c.BindIP.Unmap()
	c.ExternalIP = c.ExternalIP.Unmap()
	if c.UserAgent == "" {
		c.UserAgent = "GosSIP"
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.TCPDialTimeout <= 0 {
		c.TCPDialTimeout = 4 * time.Second
	}
	if c.TCPWriteTimeout <= 0 {
		c.TCPWriteTimeout = 5 * time.Second
	}
	if c.TCPIdleTimeout <= 0 {
		c.TCPIdleTimeout = DefaultTCPIdleTimeout
	}
	if c.TCPFirstMessageTimeout <= 0 {
		c.TCPFirstMessageTimeout = DefaultTCPFirstMessageTimeout
	}
	if c.MaxTCPConnsPerIP <= 0 {
		c.MaxTCPConnsPerIP = DefaultMaxTCPConnsPerIP
	}
	if c.MaxTCPConns <= 0 {
		c.MaxTCPConns = DefaultMaxTCPConns
	}
}
