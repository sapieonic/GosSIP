// Package egress guards the edge's outgoing connections to consumer services: callbacks,
// inbound offers and media WebSockets.
//
// Consumer URLs are checked against the consumer's allowed URL prefixes when they are
// given, but the host names in them are resolved only when the edge connects, and DNS can
// change in between (rebinding). Policy therefore checks the address actually being
// connected to, in the dialer's Control hook, after resolution: loopback, link-local
// (including the cloud metadata address 169.254.169.254), unspecified, multicast, reserved
// and the edge's own addresses are refused. Private addresses (RFC 1918, ULA, RFC 6598) are
// allowed, because consumer services normally live on private networks (plan §2.2).
package egress
