package config

import (
	"fmt"
	"strings"

	"github.com/sapieonic/gossip/internal/core"
)

// Prefix is the prefix of every configuration variable.
const Prefix = "GOSSIP_"

// Var documents one configuration variable.
type Var struct {
	// Name of the environment variable. Per-consumer variables use the
	// placeholder <ID> for the upper-cased consumer id with '-' as '_'.
	Name string
	// Default value, or "" when there is none.
	Default string
	// Description in one sentence.
	Description string
	// Required is true when the variable has no default and must be set.
	Required bool
}

// globalVar is a variable that sets a Config field.
type globalVar struct {
	Var
	parse func(v string, c *Config) error
}

// consumerVar is a per-consumer variable; suffix follows GOSSIP_CONSUMER_<ID>_.
type consumerVar struct {
	Var
	suffix string
	parse  func(v string, cfg *Config, c *Consumer) error
}

// ConsumerVarName returns the variable name for a consumer and suffix, for
// example ("voice-core", "TOKENS") → GOSSIP_CONSUMER_VOICE_CORE_TOKENS.
func ConsumerVarName(id core.ConsumerID, suffix string) string {
	return Prefix + "CONSUMER_" + strings.ToUpper(strings.ReplaceAll(string(id), "-", "_")) + "_" + suffix
}

// Describe returns every configuration variable in documentation order:
// global variables first, then the OpenTelemetry (OTEL_*) variables, then the
// per-consumer variables with <ID> as the consumer placeholder.
func Describe() []Var {
	out := make([]Var, 0, len(globalVars)+len(otelVars)+len(consumerVars))
	for _, g := range globalVars {
		out = append(out, withFileNote(g.Var, fileVariant(g.Name)))
	}
	for _, g := range otelVars {
		out = append(out, withFileNote(g.Var, fileVariant(g.Name)))
	}
	for _, cv := range consumerVars {
		v := cv.Var
		v.Name = Prefix + "CONSUMER_<ID>_" + cv.suffix
		out = append(out, withFileNote(v, fileVariant(cv.suffix)))
	}
	return out
}

// fileVariants are the secret variables (global names, consumer suffixes) that may
// instead be read from the file named by <name>_FILE, for Docker or Kubernetes secrets.
// Trunk passwords arrive through the API, not the environment.
var fileVariants = map[string]bool{
	Prefix + "ADMIN_TOKEN": true,
	"TOKENS":               true,
	"CALLBACK_SECRETS":     true,
	varOTelHeaders:         true,
}

func fileVariant(nameOrSuffix string) bool { return fileVariants[nameOrSuffix] }

func withFileNote(v Var, file bool) Var {
	if file {
		v.Description += fmt.Sprintf(" May instead be read from the file named by %s_FILE (surrounding white space trimmed); setting both is an error.", v.Name)
	}
	return v
}

// Name of the variable listing consumers; validation messages refer to it.
const varConsumers = Prefix + "CONSUMERS"

// maxHTTPConns is the largest GOSSIP_HTTP_MAX_CONNS(_PER_IP): the control and the ops
// server at that cap use 32768 file descriptors, half of the 65536 (docs/operations.md
// §2) the process shares with RTP (two per call) and SIP over TCP (review nit 8).
const maxHTTPConns = 16384

var globalVars = []globalVar{
	{Var{Prefix + "EXTERNAL_IP", "", "Public IPv4 address written into Via, Contact and SDP (the EIP); loopback, private, link-local and shared (CGNAT) addresses are refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is set.", true},
		func(v string, c *Config) (err error) { c.ExternalIP, err = parseExternalIP(v); return }},
	{Var{Prefix + "ALLOW_PRIVATE_EXTERNAL_IP", "false", "Accept a non-public GOSSIP_EXTERNAL_IP (loopback, private); local development and tests only.", false},
		func(v string, c *Config) (err error) { c.AllowPrivateExternalIP, err = parseBool(v); return }},
	{Var{Prefix + "ALLOW_PRIVATE_TRUNK_HOSTS", "false", "Development only: accept loopback and private (RFC 1918, CGNAT, ULA) trunk hosts, inbound source CIDRs and trunk media addresses; refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set.", false},
		func(v string, c *Config) (err error) { c.AllowPrivateTrunkHosts, err = parseBool(v); return }},
	{Var{Prefix + "ALLOW_LOOPBACK_CONSUMER_HOSTS", "false", "Development only: let callbacks, inbound offers and media WebSockets connect to loopback addresses (consumer services on the same machine); refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set.", false},
		func(v string, c *Config) (err error) { c.AllowLoopbackConsumerHosts, err = parseBool(v); return }},
	{Var{Prefix + "BIND_IP", "0.0.0.0", "Local address SIP and RTP sockets bind to.", false},
		func(v string, c *Config) (err error) { c.BindIP, err = parseIP(v); return }},
	{Var{Prefix + "SIP_UDP_PORT", "5060", "SIP UDP listening port.", false},
		func(v string, c *Config) (err error) { c.SIPPortUDP, err = parsePort(v); return }},
	{Var{Prefix + "SIP_TCP_PORT", "5060", "SIP TCP listening port.", false},
		func(v string, c *Config) (err error) { c.SIPPortTCP, err = parsePort(v); return }},
	{Var{Prefix + "SIP_TCP_IDLE_TIMEOUT", "10m", "A SIP TCP connection, accepted or dialled, on which nothing arrives for this long is closed (duration or seconds, at most 24h).", false},
		func(v string, c *Config) (err error) {
			c.SIPTCPIdleTimeout, err = parseDurationMax(v, maxSIPTCPIdleTimeout)
			return
		}},
	{Var{Prefix + "SIP_TCP_FIRST_MESSAGE_TIMEOUT", "30s", "An accepted SIP TCP connection that has not sent a complete SIP message this long after accept is closed (duration or seconds, at most 600s).", false},
		func(v string, c *Config) (err error) {
			c.SIPTCPFirstMessageTimeout, err = parseDurationMax(v, maxSIPTCPFirstMessageTimeout)
			return
		}},
	{Var{Prefix + "SIP_TCP_MAX_CONNS_PER_IP", "32", "Most SIP TCP connections accepted from one source IP at once; more are closed at accept (sip_unknown_source_drops_total reason too_many_connections).", false},
		func(v string, c *Config) (err error) { c.SIPTCPMaxConnsPerIP, err = parseInt(v, 1, 65535); return }},
	{Var{Prefix + "SIP_TCP_MAX_CONNS", "4096", "Most SIP TCP connections accepted at once in total; more are closed at accept.", false},
		func(v string, c *Config) (err error) { c.SIPTCPMaxConns, err = parseInt(v, 1, 1000000); return }},
	{Var{Prefix + "RTP_PORTS", "10000-19999", "Inclusive RTP/RTCP UDP port range MIN-MAX; must hold at least GOSSIP_GLOBAL_CHANNELS even/odd pairs.", false},
		func(v string, c *Config) (err error) { c.RTPPorts, err = parsePortRange(v); return }},
	{Var{Prefix + "CONTROL_ADDR", "127.0.0.1:8080", "Control API listen address (IP:port); must be private or loopback.", false},
		func(v string, c *Config) (err error) { c.ControlAddr, err = parsePrivateAddrPort(v); return }},
	{Var{Prefix + "OPS_ADDR", "127.0.0.1:9090", "Ops listen address for /metrics and /healthz (IP:port); must be private or loopback.", false},
		func(v string, c *Config) (err error) { c.OpsAddr, err = parsePrivateAddrPort(v); return }},
	{Var{Prefix + "HTTP_MAX_CONNS", "1024", "Most connections the control server, and separately the ops server, keeps open at once; more are closed at accept (ADR 0042). At most 16384: both servers at the cap then use half of the 65536 file descriptors the process shares with RTP and SIP TCP.", false},
		func(v string, c *Config) (err error) { c.HTTPMaxConns, err = parseInt(v, 1, maxHTTPConns); return }},
	{Var{Prefix + "HTTP_MAX_CONNS_PER_IP", "256", "Most connections one client IP keeps open at once on the control server, and separately on the ops server; more are closed at accept. Keep it above a consumer's concurrent requests (about its calls per second times GOSSIP_DIAL_RESPONSE_TIMEOUT, plus its keep-alive pool). At most 16384.", false},
		func(v string, c *Config) (err error) { c.HTTPMaxConnsPerIP, err = parseInt(v, 1, maxHTTPConns); return }},
	{Var{Prefix + "ADMIN_TOKEN", "", "Operator token for /v1/admin/* and /v1/health (at least 32 characters).", true},
		func(v string, c *Config) (err error) { c.AdminToken, err = parseSecret(v); return }},
	{Var{Prefix + "GLOBAL_CHANNELS", "100", "Ceiling of simultaneous calls on the edge.", false},
		func(v string, c *Config) (err error) { c.GlobalChannels, err = parseInt(v, 1, 100000); return }},
	{Var{Prefix + "INBOUND_CPS_PER_TRUNK", "10", "New inbound calls per second accepted on each trunk (token bucket, burst max(1, rate)), separate from the trunk's outbound cps; above it an INVITE gets 503 with Retry-After (sip_limit_refusals_total limit inbound_trunk_cps); 0 disables (ADR 0038).", false},
		func(v string, c *Config) (err error) { c.InboundCPSPerTrunk, err = parseFloatOrZero(v, 10000); return }},
	{Var{Prefix + "INBOUND_UNCONFIRMED_PER_TRUNK", "20", "Most inbound calls per trunk that hold a channel before the caller's ACK (offered, or answered and not yet ACKed); more get 503 with Retry-After (limit inbound_unconfirmed_trunk), so spoofed INVITEs that never ACK cannot hold the channel pool; 0 disables (ADR 0038).", false},
		func(v string, c *Config) (err error) {
			c.InboundUnconfirmedPerTrunk, err = parseInt(v, 0, 100000)
			return
		}},
	{Var{Prefix + "INBOUND_UNCONFIRMED_PER_CONSUMER", "50", "Most inbound calls per consumer, over all its trunks, that hold a channel before the caller's ACK; more get 503 with Retry-After (limit inbound_unconfirmed_consumer); 0 disables (ADR 0038).", false},
		func(v string, c *Config) (err error) {
			c.InboundUnconfirmedPerConsumer, err = parseInt(v, 0, 100000)
			return
		}},
	{Var{Prefix + "DIAL_RESPONSE_TIMEOUT", "4s", "How long POST /v1/calls waits for a first 1xx before not_sent (duration or seconds, at most 60s).", false},
		func(v string, c *Config) (err error) {
			c.DialResponseTimeout, err = parseDurationMax(v, maxDialResponseTimeout)
			return
		}},
	{Var{Prefix + "OFFER_BUDGET", "4s", "How long an inbound call waits for the consumer's offer answer (duration or seconds, at most 30s).", false},
		func(v string, c *Config) (err error) {
			c.OfferBudget, err = parseDurationMax(v, maxOfferBudget)
			return
		}},
	{Var{Prefix + "DRAIN_DEADLINE", "600s", "Default time live calls get once draining starts, and the most a SIGTERM waits for them (duration or seconds, at most 86400s).", false},
		func(v string, c *Config) (err error) {
			c.DrainDeadline, err = parseDurationMax(v, MaxDrainDeadline)
			return
		}},
	{Var{Prefix + "SHUTDOWN_CALLBACK_FLUSH", "30s", "How long shutdown waits for queued callbacks to be delivered before dropping them (duration or seconds, at most 600s).", false},
		func(v string, c *Config) (err error) {
			c.ShutdownCallbackFlush, err = parseDurationMax(v, maxShutdownCallbackFlush)
			return
		}},
	{Var{Prefix + "NO_RTP_TIMEOUT", "30s", "An answered call with no RTP for this long ends as media_timeout (duration or seconds, at most 3600s).", false},
		func(v string, c *Config) (err error) {
			c.NoRTPTimeout, err = parseDurationMax(v, maxNoRTPTimeout)
			return
		}},
	{Var{Prefix + "STREAM_RECONNECT_WINDOW", "10s", "How long the edge keeps redialling stream_url after the media WebSocket drops mid-call before the call ends as stream_lost (duration or seconds, at most 300s; 0 disables reconnect).", false},
		func(v string, c *Config) (err error) {
			c.StreamReconnectWindow, err = parseDurationOrZero(v, maxStreamReconnectWindow)
			return
		}},
	{Var{Prefix + "SPOOL_DIR", "/var/spool/gossip", "Directory where recordings wait for upload.", false},
		func(v string, c *Config) error { c.SpoolDir = v; return nil }},
	{Var{Prefix + "DIALOG_JOURNAL", "true", "Journal every answered call under GOSSIP_SPOOL_DIR/journal so that after a crash the next start sends BYE for it and its final callback (reason edge_restart); false disables it.", false},
		func(v string, c *Config) (err error) { c.DialogJournal, err = parseBool(v); return }},
	{Var{Prefix + "RECORDING_PRESIGN_TTL", "5m", "Validity of presigned recording URLs (duration or seconds, at most 168h).", false},
		func(v string, c *Config) (err error) {
			c.RecordingPresignTTL, err = parseDurationMax(v, maxPresignTTL)
			return
		}},
	{Var{Prefix + "RECORDING_MAX_SPOOL_AGE", "168h", "How long a recording upload is retried before it is marked failed (duration or seconds, at most 720h).", false},
		func(v string, c *Config) (err error) {
			c.RecordingMaxSpoolAge, err = parseDurationMax(v, maxRecordingMaxSpoolAge)
			return
		}},
	{Var{Prefix + "CALL_RETENTION", "24h", "How long GET /v1/calls/{id} still finds an ended call (duration or seconds, at most 168h).", false},
		func(v string, c *Config) (err error) {
			c.CallRetention, err = parseDurationMax(v, maxCallRetention)
			return
		}},
	{Var{Prefix + "ENDED_CALLS_PER_CONSUMER", "200000", "Most ended calls kept per consumer for GET; beyond it the consumer's oldest are dropped early.", false},
		func(v string, c *Config) (err error) { c.EndedCallsPerConsumer, err = parseInt(v, 1, 10000000); return }},
	{Var{Prefix + "IDEMPOTENCY_KEYS_PER_CONSUMER", "100000", "Most completed Idempotency-Keys kept per consumer (each for 24 h); beyond it the consumer's oldest are forgotten early.", false},
		func(v string, c *Config) (err error) {
			c.IdempotencyKeysPerConsumer, err = parseInt(v, 1, 10000000)
			return
		}},
	{Var{Prefix + "CLIPS_DIR", "", "Directory of inbound fallback clips by id; empty disables fallback clips.", false},
		func(v string, c *Config) (err error) { c.ClipsDir, err = parseDir(v); return }},
	{Var{Prefix + "LOG_LEVEL", "info", "Minimum log level: debug, info, warn or error.", false},
		func(v string, c *Config) (err error) { c.LogLevel, err = parseLevel(v); return }},
	{Var{varLogStdout, "true", "Write JSON log lines to stdout; false (only with OTEL_ENABLED=true and OTEL_LOGS_EXPORTER=otlp) sends logs over OTLP only, for a host whose agent would otherwise ship them twice (ADR 0033).", false},
		func(v string, c *Config) (err error) { c.LogStdout, err = parseBool(v); return }},
	{Var{Prefix + "SESSION_EXPIRES", "600s", "Session-Expires we ask for on outbound INVITEs (RFC 4028, refresher=uas), 90s to 7200s in whole seconds; it bounds how long a trunk that honours session timers keeps a leg up after the edge dies (see docs/operations.md, \"Edge crash\").", false},
		func(v string, c *Config) (err error) { c.SessionExpires, err = parseSessionExpires(v); return }},
	{Var{Prefix + "ALLOWED_DESTINATION_PREFIXES", "", "Comma-separated E.164 prefixes (for example +91) every outbound call must match, on top of each trunk's allowed_prefixes (403 destination_not_allowed, nothing sent); empty allows any destination and logs a warning at start-up.", false},
		func(v string, c *Config) (err error) {
			c.AllowedDestinationPrefixes, err = parseE164Prefixes(v)
			return
		}},
	{Var{Prefix + "CONSUMER_CA_FILE", "", "PEM file of extra CA certificates trusted, on top of the system roots, for https:// and wss:// consumer URLs (callbacks, offers, media); empty uses the system roots only.", false},
		func(v string, c *Config) (err error) {
			if _, err = ConsumerCAPool(v); err != nil {
				return err
			}
			c.ConsumerCAFile = v
			return nil
		}},
	{Var{Prefix + "ALLOW_INSECURE_URLS", "false", "Development only: allow ws:// and http:// consumer URLs (a warning is logged at start-up); refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set.", false},
		func(v string, c *Config) (err error) { c.AllowInsecureURLs, err = parseBool(v); return }},
	{Var{varConsumers, "", "Comma-separated consumer ids (pattern ^[a-z][a-z0-9-]{1,31}$), e.g. agency,voice-core.", true},
		nil}, // parsed by Load, which then reads the per-consumer variables
}

var consumerVars = []consumerVar{
	{Var{Description: "Comma-separated control API bearer tokens, 1 or 2 (rotation), each at least 32 characters, unique across consumers, the admin token and every callback secret.", Required: true}, "TOKENS",
		func(v string, _ *Config, c *Consumer) (err error) { c.Tokens, err = parseSecrets(v); return }},
	{Var{Description: "Comma-separated callback signing secrets, 1 or 2 (rotation), each at least 32 characters, each different from every token and every other consumer's callback secret.", Required: true}, "CALLBACK_SECRETS",
		func(v string, _ *Config, c *Consumer) (err error) { c.CallbackSecrets, err = parseSecrets(v); return }},
	{Var{Description: "Default callback URL (https, or http with GOSSIP_ALLOW_INSECURE_URLS).", Required: true}, "CALLBACK_URL",
		func(v string, cfg *Config, c *Consumer) (err error) {
			c.CallbackURL, err = parseURL(v, cfg.AllowInsecureURLs, httpSchemes)
			return
		}},
	{Var{Description: "Default inbound offer URL; empty when the consumer takes no inbound calls."}, "INBOUND_OFFER_URL",
		func(v string, cfg *Config, c *Consumer) (err error) {
			c.InboundOfferURL, err = parseURL(v, cfg.AllowInsecureURLs, httpSchemes)
			return
		}},
	{Var{Description: "Comma-separated URL prefixes that every consumer-supplied URL (stream, callbacks, offer) must start with. Paths must be canonical (percent-encoded as sent; no dot segments, ';', backslash, %2F, %2E or %5C), and no two consumers may list the same host and port.", Required: true}, "ALLOWED_URL_PREFIXES",
		func(v string, cfg *Config, c *Consumer) (err error) {
			c.AllowedURLPrefixes, err = parseURLPrefixes(v, cfg.AllowInsecureURLs)
			return
		}},
	{Var{Default: "0", Description: "Channels always available to this consumer; the sum over consumers must not exceed GOSSIP_GLOBAL_CHANNELS."}, "RESERVED_CHANNELS",
		func(v string, _ *Config, c *Consumer) (err error) {
			c.ReservedChannels, err = parseInt(v, 0, 100000)
			return
		}},
	{Var{Default: "GOSSIP_GLOBAL_CHANNELS", Description: "Ceiling of simultaneous calls for this consumer (reserved plus shared pool)."}, "MAX_CHANNELS",
		func(v string, _ *Config, c *Consumer) (err error) {
			c.MaxChannels, err = parseInt(v, 1, 100000)
			return
		}},
	{Var{Default: "5", Description: "New outbound calls per second for this consumer (token bucket, burst max(1, CPS))."}, "CPS",
		func(v string, _ *Config, c *Consumer) (err error) { c.CPS, err = parseFloat(v, 0, 1000); return }},
	{Var{Description: "S3 bucket for recordings; empty disables recording uploads."}, "RECORDING_BUCKET",
		func(v string, _ *Config, c *Consumer) error { c.RecordingBucket = v; return nil }},
	{Var{Description: "Key prefix inside the recording bucket."}, "RECORDING_PREFIX",
		func(v string, _ *Config, c *Consumer) error { c.RecordingPrefix = v; return nil }},
	{Var{Description: "AWS region of the recording bucket; required with RECORDING_BUCKET."}, "RECORDING_REGION",
		func(v string, _ *Config, c *Consumer) error { c.RecordingRegion = v; return nil }},
	{Var{Description: "12-digit AWS account id that owns the recording bucket; stored with each recording when it starts and sent as the expected bucket owner on every upload of it, so S3 refuses it if the bucket name now belongs to another account. Optional; a bucket without it draws a start-up warning."}, "RECORDING_BUCKET_OWNER",
		func(v string, _ *Config, c *Consumer) (err error) {
			c.RecordingBucketOwner, err = parseAWSAccountID(v)
			return
		}},
	{Var{Default: "50", Description: "Most trunks this consumer may create; a PUT creating one more gets 400 invalid_request (problem limit_reached)."}, "MAX_TRUNKS",
		func(v string, _ *Config, c *Consumer) (err error) { c.MaxTrunks, err = parseInt(v, 1, 10000); return }},
	{Var{Default: "10000", Description: "Most DIDs this consumer may claim; a PUT claiming one more gets 400 invalid_request (problem limit_reached)."}, "MAX_DIDS",
		func(v string, _ *Config, c *Consumer) (err error) { c.MaxDIDs, err = parseInt(v, 1, 10000000); return }},
	{Var{Description: "Comma-separated E.164 prefixes (for example +9180001) of the numbers this consumer may claim as DIDs; a PUT /v1/dids/{number} outside them gets 403 destination_not_allowed (details.reason did_outside_consumer_prefixes). Empty allows any number, as before; with two or more consumers a start-up warning names each consumer without it, because after a restart the first PUT of a number wins (ADR 0039)."}, "DID_PREFIXES",
		func(v string, _ *Config, c *Consumer) (err error) { c.DIDPrefixes, err = parseE164Prefixes(v); return }},
	{Var{Default: "256", Description: "Most inbound_source_cidrs entries over all of this consumer's trunks; a trunk PUT going over gets 400 invalid_request (problem limit_reached)."}, "MAX_INBOUND_SOURCE_CIDRS",
		func(v string, _ *Config, c *Consumer) (err error) {
			c.MaxInboundSourceCIDRs, err = parseInt(v, 0, 100000)
			return
		}},
}
