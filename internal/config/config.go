// Package config loads and validates GosSIP's configuration from environment
// variables prefixed GOSSIP_. Load reports every problem at once, one per
// line, each naming the variable. Describe returns the variable table used
// for the README.
package config

import (
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// PortRange is an inclusive UDP port range for RTP. RTP uses even ports and
// RTCP the next odd port.
type PortRange struct {
	Min, Max int
}

// Pairs returns how many even/odd RTP/RTCP pairs fit in the range.
func (r PortRange) Pairs() int {
	first := r.Min + r.Min%2
	if r.Max < first+1 {
		return 0
	}
	return (r.Max - first + 1) / 2
}

// Config is the validated service configuration.
type Config struct {
	// ExternalIP is written into Via, Contact and SDP (the AWS EIP). Load accepts only a
	// public IPv4 address unless AllowPrivateExternalIP.
	ExternalIP netip.Addr
	// AllowPrivateExternalIP lets ExternalIP be loopback, private, link-local or shared
	// (local development and tests only).
	AllowPrivateExternalIP bool
	// AllowPrivateTrunkHosts lets trunk hosts, inbound source CIDRs and trunk media peers be
	// loopback or private addresses (development only; Load refuses it without
	// AllowPrivateExternalIP). Production trunks must be public (ADR 0007).
	AllowPrivateTrunkHosts bool
	// AllowLoopbackConsumerHosts lets callbacks, inbound offers and media WebSockets connect
	// to loopback addresses (development only; Load refuses it without
	// AllowPrivateExternalIP). Private consumer addresses are always allowed.
	AllowLoopbackConsumerHosts bool
	// BindIP is the local address SIP and RTP sockets bind to.
	BindIP netip.Addr
	// SIPPortUDP and SIPPortTCP are the SIP listening ports.
	SIPPortUDP, SIPPortTCP int
	// SIPTCPIdleTimeout closes a SIP TCP connection idle for this long (sip.Config.TCPIdleTimeout).
	SIPTCPIdleTimeout time.Duration
	// SIPTCPFirstMessageTimeout closes an accepted SIP TCP connection that sent no complete
	// message this long after accept (sip.Config.TCPFirstMessageTimeout).
	SIPTCPFirstMessageTimeout time.Duration
	// SIPTCPMaxConnsPerIP and SIPTCPMaxConns bound accepted SIP TCP connections per source
	// IP and in total (sip.Config.MaxTCPConnsPerIP, MaxTCPConns).
	SIPTCPMaxConnsPerIP, SIPTCPMaxConns int
	// RTPPorts is the RTP/RTCP port range.
	RTPPorts PortRange
	// ControlAddr is the control API listen address; always private.
	ControlAddr netip.AddrPort
	// OpsAddr serves /metrics and /healthz; always private.
	OpsAddr netip.AddrPort
	// HTTPMaxConns and HTTPMaxConnsPerIP bound the connections the control and the ops
	// server each keep open, in total and per client IP (ADR 0042). 0 means the app's
	// default (1024 and 256).
	HTTPMaxConns, HTTPMaxConnsPerIP int
	// AdminToken authorises /v1/admin/* and the admin view of /v1/health.
	AdminToken core.Secret
	// GlobalChannels is the ceiling of simultaneous calls on the edge.
	GlobalChannels int
	// InboundCPSPerTrunk is each trunk's inbound call rate, and InboundUnconfirmedPerTrunk
	// and InboundUnconfirmedPerConsumer cap the inbound calls not yet confirmed by an ACK
	// (ADR 0038); 0 disables each. Load sets the defaults (10, 20, 50); the zero Config has
	// them off.
	InboundCPSPerTrunk                                        float64
	InboundUnconfirmedPerTrunk, InboundUnconfirmedPerConsumer int

	// DialResponseTimeout is how long POST /v1/calls waits for a first 1xx.
	DialResponseTimeout time.Duration
	// OfferBudget is how long an inbound call waits for the consumer's offer answer.
	OfferBudget time.Duration
	// DrainDeadline is the default time live calls get once draining starts, and the
	// longest a shutdown waits for them (at most MaxDrainDeadline).
	DrainDeadline time.Duration
	// ShutdownCallbackFlush bounds how long shutdown waits for queued callbacks to be
	// delivered; zero means 30 s.
	ShutdownCallbackFlush time.Duration
	// NoRTPTimeout ends an answered call when no RTP arrives for this long.
	NoRTPTimeout time.Duration
	// StreamReconnectWindow is how long a dropped media socket is redialled before the call
	// ends as stream_lost (ADR 0027); zero disables reconnect.
	StreamReconnectWindow time.Duration

	// SpoolDir holds recordings until they are uploaded.
	SpoolDir string
	// DialogJournal keeps a crash-recovery journal of answered calls in SpoolDir/journal
	// (ADR 0030). Load sets it from GOSSIP_DIALOG_JOURNAL, true by default; the zero
	// Config has it off.
	DialogJournal bool
	// RecordingPresignTTL is the validity of presigned recording URLs.
	RecordingPresignTTL time.Duration
	// RecordingMaxSpoolAge is how long the uploader retries before giving up.
	RecordingMaxSpoolAge time.Duration

	// CallRetention is how long an ended call stays readable through GET /v1/calls/{id}.
	CallRetention time.Duration
	// EndedCallsPerConsumer caps the ended calls kept per consumer; the oldest go first.
	EndedCallsPerConsumer int
	// IdempotencyKeysPerConsumer caps the completed Idempotency-Keys kept per consumer; the
	// oldest go first.
	IdempotencyKeysPerConsumer int

	// ClipsDir holds inbound fallback clips by id; empty disables fallback clips.
	ClipsDir string
	// LogLevel is the minimum slog level.
	LogLevel slog.Level
	// LogStdout writes JSON log lines to stdout (GOSSIP_LOG_STDOUT, ADR 0033). Load sets
	// it, true by default; the zero Config has it off.
	LogStdout bool
	// OTel is the OpenTelemetry export (ADR 0032); off unless OTEL_ENABLED=true.
	OTel OTel
	// AllowInsecureURLs permits ws:// and http:// consumer URLs (local development only;
	// Load refuses it without AllowPrivateExternalIP).
	AllowInsecureURLs bool
	// SessionExpires is the Session-Expires asked for on outbound INVITEs
	// (dialog.Config.SessionExpires), between MinSessionExpires and MaxSessionExpires.
	SessionExpires time.Duration
	// AllowedDestinationPrefixes is the edge-wide destination allowlist (E.164 prefixes)
	// applied to every outbound dial on top of each trunk's allowed_prefixes; nil allows
	// any destination.
	AllowedDestinationPrefixes []string
	// ConsumerCAFile is a PEM file of CA certificates trusted on top of the system roots for
	// consumer URLs; empty uses the system roots only (which SSL_CERT_FILE and SSL_CERT_DIR
	// can change). See ConsumerCAPool.
	ConsumerCAFile string

	// Consumers by id.
	Consumers map[core.ConsumerID]Consumer
}

// ConsumerIDs returns the configured consumer ids in sorted order.
func (c Config) ConsumerIDs() []core.ConsumerID {
	ids := make([]core.ConsumerID, 0, len(c.Consumers))
	for id := range c.Consumers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Consumer is one product using the edge, with its credentials and quotas.
type Consumer struct {
	ID core.ConsumerID
	// Tokens are the control API bearer tokens (1 or 2, for rotation).
	Tokens []core.Secret
	// CallbackSecrets sign callbacks and media WebSocket upgrades (1 or 2, for rotation).
	CallbackSecrets []core.Secret
	// CallbackURL is the default callback URL.
	CallbackURL string
	// InboundOfferURL is the default inbound offer URL; empty when the consumer takes no inbound calls.
	InboundOfferURL string
	// AllowedURLPrefixes bounds every consumer-supplied URL (stream, callbacks, offer).
	AllowedURLPrefixes []string
	// ReservedChannels are always available to this consumer.
	ReservedChannels int
	// MaxChannels is the consumer's ceiling (reserved plus shared pool).
	MaxChannels int
	// CPS is the consumer's budget of new outbound calls per second.
	CPS float64
	// Recording destination; RecordingBucket empty disables uploads.
	RecordingBucket, RecordingPrefix, RecordingRegion string
	// RecordingBucketOwner is the AWS account id (12 digits) expected to own
	// RecordingBucket; empty sends no expectation.
	RecordingBucketOwner string
	// MaxTrunks bounds the consumer's trunks (each runs probe loops and metric series).
	MaxTrunks int
	// MaxDIDs bounds the consumer's DIDs.
	MaxDIDs int
	// DIDPrefixes, when not empty, are the E.164 prefixes of the numbers the consumer may
	// claim (GOSSIP_CONSUMER_<ID>_DID_PREFIXES, ADR 0039); empty allows any number.
	DIDPrefixes []string
	// MaxInboundSourceCIDRs bounds the inbound_source_cidrs entries over all the consumer's trunks.
	MaxInboundSourceCIDRs int
}
