package config

import (
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

const (
	adminTok  = "admin-token-0123456789abcdefghijklmnop"
	agencyTok = "agency-token-0123456789abcdefghijklmno"
	agencySec = "agency-secret-0123456789abcdefghijklmn"
	vcTok     = "vc-token-0123456789abcdefghijklmnopqrs"
	vcSec     = "vc-secret-0123456789abcdefghijklmnopqr"
)

// baseEnv is a minimal valid configuration with two consumers.
func baseEnv() map[string]string {
	return map[string]string{
		"GOSSIP_EXTERNAL_IP":                              "203.0.113.10",
		"GOSSIP_ADMIN_TOKEN":                              adminTok,
		"GOSSIP_CONSUMERS":                                "agency,voice-core",
		"GOSSIP_CONSUMER_AGENCY_TOKENS":                   agencyTok,
		"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS":         agencySec,
		"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL":             "https://agency.internal/cb",
		"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES":     "https://agency.internal/,wss://agency.internal/",
		"GOSSIP_CONSUMER_VOICE_CORE_TOKENS":               vcTok,
		"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS":     vcSec,
		"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_URL":         "https://core.internal/cb",
		"GOSSIP_CONSUMER_VOICE_CORE_ALLOWED_URL_PREFIXES": "https://core.internal/",
	}
}

func lookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func load(t *testing.T, env map[string]string) (Config, *Error) {
	t.Helper()
	cfg, err := Load(lookup(env))
	if err == nil {
		return cfg, nil
	}
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("Load returned %T, want *Error", err)
	}
	return cfg, ce
}

func TestLoadDefaults(t *testing.T) {
	cfg, cerr := load(t, baseEnv())
	if cerr != nil {
		t.Fatalf("unexpected error:\n%v", cerr)
	}
	want := map[string]any{
		"ExternalIP":           netip.MustParseAddr("203.0.113.10"),
		"BindIP":               netip.MustParseAddr("0.0.0.0"),
		"SIPPortUDP":           5060,
		"SIPPortTCP":           5060,
		"RTPPorts":             PortRange{10000, 19999},
		"ControlAddr":          netip.MustParseAddrPort("127.0.0.1:8080"),
		"OpsAddr":              netip.MustParseAddrPort("127.0.0.1:9090"),
		"GlobalChannels":       100,
		"DialResponseTimeout":  4 * time.Second,
		"OfferBudget":          4 * time.Second,
		"DrainDeadline":        600 * time.Second,
		"NoRTPTimeout":         30 * time.Second,
		"ReconnectWindow":      10 * time.Second,
		"SpoolDir":             "/var/spool/gossip",
		"RecordingPresignTTL":  5 * time.Minute,
		"RecordingMaxSpoolAge": 168 * time.Hour,
		"ClipsDir":             "",
		"LogLevel":             slog.LevelInfo,
		"AllowInsecureURLs":    false,
		"CallRetention":        24 * time.Hour,
		"EndedCalls":           200000,
		"AllowPrivateExtIP":    false,
		"CallbackFlush":        30 * time.Second,
		"IdempotencyKeys":      100000,
		"TCPIdle":              10 * time.Minute,
		"TCPFirstMessage":      30 * time.Second,
		"TCPMaxPerIP":          32,
		"TCPMax":               4096,
	}
	got := map[string]any{
		"ExternalIP": cfg.ExternalIP, "BindIP": cfg.BindIP, "SIPPortUDP": cfg.SIPPortUDP,
		"SIPPortTCP": cfg.SIPPortTCP, "RTPPorts": cfg.RTPPorts, "ControlAddr": cfg.ControlAddr,
		"OpsAddr": cfg.OpsAddr, "GlobalChannels": cfg.GlobalChannels,
		"DialResponseTimeout": cfg.DialResponseTimeout, "OfferBudget": cfg.OfferBudget,
		"DrainDeadline": cfg.DrainDeadline, "NoRTPTimeout": cfg.NoRTPTimeout, "SpoolDir": cfg.SpoolDir,
		"ReconnectWindow":     cfg.StreamReconnectWindow,
		"RecordingPresignTTL": cfg.RecordingPresignTTL, "RecordingMaxSpoolAge": cfg.RecordingMaxSpoolAge,
		"ClipsDir": cfg.ClipsDir, "LogLevel": cfg.LogLevel, "AllowInsecureURLs": cfg.AllowInsecureURLs,
		"CallRetention": cfg.CallRetention, "EndedCalls": cfg.EndedCallsPerConsumer,
		"AllowPrivateExtIP": cfg.AllowPrivateExternalIP, "CallbackFlush": cfg.ShutdownCallbackFlush,
		"IdempotencyKeys": cfg.IdempotencyKeysPerConsumer,
		"TCPIdle":         cfg.SIPTCPIdleTimeout, "TCPFirstMessage": cfg.SIPTCPFirstMessageTimeout,
		"TCPMaxPerIP": cfg.SIPTCPMaxConnsPerIP, "TCPMax": cfg.SIPTCPMaxConns,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %v, want %v", k, got[k], w)
		}
	}
	if !cfg.AdminToken.Matches(adminTok) {
		t.Error("admin token not loaded")
	}
	if ids := cfg.ConsumerIDs(); !slices.Equal(ids, []core.ConsumerID{"agency", "voice-core"}) {
		t.Errorf("consumers = %v", ids)
	}
	a := cfg.Consumers["agency"]
	if a.ID != "agency" || len(a.Tokens) != 1 || !a.Tokens[0].Matches(agencyTok) ||
		len(a.CallbackSecrets) != 1 || a.CallbackURL != "https://agency.internal/cb" ||
		!slices.Equal(a.AllowedURLPrefixes, []string{"https://agency.internal/", "wss://agency.internal/"}) ||
		a.ReservedChannels != 0 || a.MaxChannels != 100 || a.CPS != 5 || a.InboundOfferURL != "" {
		t.Errorf("agency consumer = %+v", a)
	}
}

func TestLoadVariables(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		set     map[string]string
		unset   []string
		wantErr string // substring of the problem, "" when valid
		check   func(t *testing.T, c Config)
	}{
		// EXTERNAL_IP
		{name: "external ip missing", unset: []string{"GOSSIP_EXTERNAL_IP"}, wantErr: "GOSSIP_EXTERNAL_IP: required"},
		{name: "external ip malformed", set: map[string]string{"GOSSIP_EXTERNAL_IP": "1.2.3"}, wantErr: "GOSSIP_EXTERNAL_IP: \"1.2.3\" is not an IP"},
		{name: "external ip unspecified", set: map[string]string{"GOSSIP_EXTERNAL_IP": "0.0.0.0"}, wantErr: "GOSSIP_EXTERNAL_IP: 0.0.0.0 cannot"},
		{name: "external ip v6 refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "2001:db8::1"}, wantErr: "GOSSIP_EXTERNAL_IP: 2001:db8::1 is not an IPv4 address"},
		{name: "external ip v4-mapped v6 is v4", set: map[string]string{"GOSSIP_EXTERNAL_IP": "::ffff:198.51.100.7"},
			check: func(t *testing.T, c Config) { want(t, c.ExternalIP.String(), "198.51.100.7") }},
		{name: "external ip loopback refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "127.0.0.1"}, wantErr: "GOSSIP_EXTERNAL_IP: 127.0.0.1 is a loopback address"},
		{name: "external ip private refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "10.0.0.5"}, wantErr: "GOSSIP_EXTERNAL_IP: 10.0.0.5 is a private address"},
		{name: "external ip private 172 refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "172.20.1.1"}, wantErr: "GOSSIP_EXTERNAL_IP: 172.20.1.1 is a private address"},
		{name: "external ip private 192 refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "192.168.1.10"}, wantErr: "GOSSIP_EXTERNAL_IP: 192.168.1.10 is a private address"},
		{name: "external ip link-local refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "169.254.169.254"}, wantErr: "GOSSIP_EXTERNAL_IP: 169.254.169.254 is a link-local address"},
		{name: "external ip cgnat refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "100.64.0.1"}, wantErr: "GOSSIP_EXTERNAL_IP: 100.64.0.1 is a shared (CGNAT) address"},
		{name: "external ip broadcast refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "255.255.255.255"}, wantErr: "GOSSIP_EXTERNAL_IP: 255.255.255.255 is a non-unicast address"},
		{name: "external ip multicast refused", set: map[string]string{"GOSSIP_EXTERNAL_IP": "224.0.0.1"}, wantErr: "GOSSIP_EXTERNAL_IP: 224.0.0.1 cannot"},
		{name: "external ip loopback with dev override", set: map[string]string{"GOSSIP_EXTERNAL_IP": "127.0.0.1", "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP": "true"},
			check: func(t *testing.T, c Config) {
				want(t, c.ExternalIP.String(), "127.0.0.1")
				want(t, c.AllowPrivateExternalIP, true)
			}},
		{name: "external ip private with dev override", set: map[string]string{"GOSSIP_EXTERNAL_IP": "10.0.0.5", "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP": "1"},
			check: func(t *testing.T, c Config) { want(t, c.ExternalIP.String(), "10.0.0.5") }},
		{name: "external ip v6 refused even with override", set: map[string]string{"GOSSIP_EXTERNAL_IP": "::1", "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP": "true"}, wantErr: "GOSSIP_EXTERNAL_IP: ::1 is not an IPv4 address"},
		{name: "allow private external ip malformed", set: map[string]string{"GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP": "perhaps"}, wantErr: "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP: \"perhaps\" is not a boolean"},
		{name: "external ip whitespace trimmed", set: map[string]string{"GOSSIP_EXTERNAL_IP": " 198.51.100.1 "},
			check: func(t *testing.T, c Config) { want(t, c.ExternalIP.String(), "198.51.100.1") }},
		// BIND_IP
		{name: "bind ip", set: map[string]string{"GOSSIP_BIND_IP": "10.0.0.5"},
			check: func(t *testing.T, c Config) { want(t, c.BindIP.String(), "10.0.0.5") }},
		{name: "bind ip malformed", set: map[string]string{"GOSSIP_BIND_IP": "eth0"}, wantErr: "GOSSIP_BIND_IP:"},
		// SIP ports
		{name: "sip udp port", set: map[string]string{"GOSSIP_SIP_UDP_PORT": "5080"},
			check: func(t *testing.T, c Config) { want(t, c.SIPPortUDP, 5080) }},
		{name: "sip udp port malformed", set: map[string]string{"GOSSIP_SIP_UDP_PORT": "x"}, wantErr: "GOSSIP_SIP_UDP_PORT: \"x\" is not an integer"},
		{name: "sip udp port range", set: map[string]string{"GOSSIP_SIP_UDP_PORT": "70000"}, wantErr: "GOSSIP_SIP_UDP_PORT: 70000 is out of range"},
		{name: "sip udp port inside rtp", set: map[string]string{"GOSSIP_SIP_UDP_PORT": "10002"}, wantErr: "GOSSIP_SIP_UDP_PORT: port 10002 lies inside"},
		{name: "sip tcp port", set: map[string]string{"GOSSIP_SIP_TCP_PORT": "5061"},
			check: func(t *testing.T, c Config) { want(t, c.SIPPortTCP, 5061) }},
		{name: "sip tcp port zero", set: map[string]string{"GOSSIP_SIP_TCP_PORT": "0"}, wantErr: "GOSSIP_SIP_TCP_PORT: 0 is out of range"},
		// SIP TCP connection bounds
		{name: "sip tcp limits", set: map[string]string{"GOSSIP_SIP_TCP_IDLE_TIMEOUT": "120", "GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT": "5s",
			"GOSSIP_SIP_TCP_MAX_CONNS_PER_IP": "8", "GOSSIP_SIP_TCP_MAX_CONNS": "100"},
			check: func(t *testing.T, c Config) {
				want(t, c.SIPTCPIdleTimeout, 2*time.Minute)
				want(t, c.SIPTCPFirstMessageTimeout, 5*time.Second)
				want(t, c.SIPTCPMaxConnsPerIP, 8)
				want(t, c.SIPTCPMaxConns, 100)
			}},
		{name: "sip tcp idle timeout zero", set: map[string]string{"GOSSIP_SIP_TCP_IDLE_TIMEOUT": "0"}, wantErr: "GOSSIP_SIP_TCP_IDLE_TIMEOUT: \"0\" must be positive"},
		{name: "sip tcp idle timeout too long", set: map[string]string{"GOSSIP_SIP_TCP_IDLE_TIMEOUT": "25h"}, wantErr: "GOSSIP_SIP_TCP_IDLE_TIMEOUT: 25h0m0s exceeds the maximum"},
		{name: "sip tcp first message too long", set: map[string]string{"GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT": "11m"}, wantErr: "GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT: 11m0s exceeds the maximum"},
		{name: "sip tcp max conns per ip zero", set: map[string]string{"GOSSIP_SIP_TCP_MAX_CONNS_PER_IP": "0"}, wantErr: "GOSSIP_SIP_TCP_MAX_CONNS_PER_IP: 0 is out of range"},
		{name: "sip tcp max conns malformed", set: map[string]string{"GOSSIP_SIP_TCP_MAX_CONNS": "lots"}, wantErr: "GOSSIP_SIP_TCP_MAX_CONNS: \"lots\" is not an integer"},
		// RTP_PORTS
		{name: "rtp ports", set: map[string]string{"GOSSIP_RTP_PORTS": "20000-20399"},
			check: func(t *testing.T, c Config) {
				want(t, c.RTPPorts, PortRange{20000, 20399})
				want(t, c.RTPPorts.Pairs(), 200)
			}},
		{name: "rtp ports malformed", set: map[string]string{"GOSSIP_RTP_PORTS": "10000"}, wantErr: "GOSSIP_RTP_PORTS: \"10000\" is not a range"},
		{name: "rtp ports low", set: map[string]string{"GOSSIP_RTP_PORTS": "80-200"}, wantErr: "GOSSIP_RTP_PORTS: \"80-200\": ports must be"},
		{name: "rtp ports reversed", set: map[string]string{"GOSSIP_RTP_PORTS": "20000-10000"}, wantErr: "GOSSIP_RTP_PORTS: \"20000-10000\" holds no"},
		{name: "rtp ports too few for channels", set: map[string]string{"GOSSIP_RTP_PORTS": "10000-10019"}, wantErr: "GOSSIP_RTP_PORTS: range holds 10 port pairs, fewer than GOSSIP_GLOBAL_CHANNELS (100)"},
		// CONTROL_ADDR / OPS_ADDR
		{name: "control addr private", set: map[string]string{"GOSSIP_CONTROL_ADDR": "10.1.2.3:8443"},
			check: func(t *testing.T, c Config) { want(t, c.ControlAddr.String(), "10.1.2.3:8443") }},
		{name: "control addr ula", set: map[string]string{"GOSSIP_CONTROL_ADDR": "[fd00::1]:8443"},
			check: func(t *testing.T, c Config) { want(t, c.ControlAddr.String(), "[fd00::1]:8443") }},
		{name: "control addr public refused", set: map[string]string{"GOSSIP_CONTROL_ADDR": "203.0.113.10:8080"}, wantErr: "GOSSIP_CONTROL_ADDR: 203.0.113.10 is not a private"},
		{name: "control addr all interfaces refused", set: map[string]string{"GOSSIP_CONTROL_ADDR": "0.0.0.0:8080"}, wantErr: "GOSSIP_CONTROL_ADDR: 0.0.0.0 is not a private"},
		{name: "control addr malformed", set: map[string]string{"GOSSIP_CONTROL_ADDR": "localhost:8080"}, wantErr: "GOSSIP_CONTROL_ADDR: \"localhost:8080\" is not IP:port"},
		{name: "control addr port zero", set: map[string]string{"GOSSIP_CONTROL_ADDR": "127.0.0.1:0"}, wantErr: "GOSSIP_CONTROL_ADDR: \"127.0.0.1:0\": port must not be 0"},
		{name: "ops addr public refused", set: map[string]string{"GOSSIP_OPS_ADDR": "8.8.8.8:9090"}, wantErr: "GOSSIP_OPS_ADDR: 8.8.8.8 is not a private"},
		{name: "ops addr equals control", set: map[string]string{"GOSSIP_OPS_ADDR": "127.0.0.1:8080"}, wantErr: "GOSSIP_OPS_ADDR: must differ"},
		// ADMIN_TOKEN
		{name: "admin token missing", unset: []string{"GOSSIP_ADMIN_TOKEN"}, wantErr: "GOSSIP_ADMIN_TOKEN: required"},
		{name: "admin token empty", set: map[string]string{"GOSSIP_ADMIN_TOKEN": "  "}, wantErr: "GOSSIP_ADMIN_TOKEN: required"},
		{name: "admin token short", set: map[string]string{"GOSSIP_ADMIN_TOKEN": "short"}, wantErr: "GOSSIP_ADMIN_TOKEN: must be at least 32 characters (got 5)"},
		{name: "admin token space", set: map[string]string{"GOSSIP_ADMIN_TOKEN": "admin token 0123456789abcdefghijklmnop"}, wantErr: "GOSSIP_ADMIN_TOKEN: must be printable ASCII"},
		// GLOBAL_CHANNELS
		{name: "global channels", set: map[string]string{"GOSSIP_GLOBAL_CHANNELS": "300"},
			check: func(t *testing.T, c Config) {
				want(t, c.GlobalChannels, 300)
				want(t, c.Consumers["agency"].MaxChannels, 300)
			}},
		{name: "global channels zero", set: map[string]string{"GOSSIP_GLOBAL_CHANNELS": "0"}, wantErr: "GOSSIP_GLOBAL_CHANNELS: 0 is out of range"},
		{name: "global channels malformed", set: map[string]string{"GOSSIP_GLOBAL_CHANNELS": "many"}, wantErr: "GOSSIP_GLOBAL_CHANNELS: \"many\" is not an integer"},
		// durations
		{name: "dial timeout seconds", set: map[string]string{"GOSSIP_DIAL_RESPONSE_TIMEOUT": "6"},
			check: func(t *testing.T, c Config) { want(t, c.DialResponseTimeout, 6*time.Second) }},
		{name: "dial timeout duration", set: map[string]string{"GOSSIP_DIAL_RESPONSE_TIMEOUT": "2500ms"},
			check: func(t *testing.T, c Config) { want(t, c.DialResponseTimeout, 2500*time.Millisecond) }},
		{name: "dial timeout malformed", set: map[string]string{"GOSSIP_DIAL_RESPONSE_TIMEOUT": "soon"}, wantErr: "GOSSIP_DIAL_RESPONSE_TIMEOUT: \"soon\" is not a duration"},
		{name: "dial timeout negative", set: map[string]string{"GOSSIP_DIAL_RESPONSE_TIMEOUT": "-1s"}, wantErr: "GOSSIP_DIAL_RESPONSE_TIMEOUT: \"-1s\" must be positive"},
		{name: "offer budget", set: map[string]string{"GOSSIP_OFFER_BUDGET": "3s"},
			check: func(t *testing.T, c Config) { want(t, c.OfferBudget, 3*time.Second) }},
		{name: "offer budget zero", set: map[string]string{"GOSSIP_OFFER_BUDGET": "0"}, wantErr: "GOSSIP_OFFER_BUDGET: \"0\" must be positive"},
		{name: "drain deadline", set: map[string]string{"GOSSIP_DRAIN_DEADLINE": "120"},
			check: func(t *testing.T, c Config) { want(t, c.DrainDeadline, 2*time.Minute) }},
		{name: "drain deadline malformed", set: map[string]string{"GOSSIP_DRAIN_DEADLINE": "1x"}, wantErr: "GOSSIP_DRAIN_DEADLINE:"},
		{name: "drain deadline overflow", set: map[string]string{"GOSSIP_DRAIN_DEADLINE": "99999999999999999"}, wantErr: "GOSSIP_DRAIN_DEADLINE: \"99999999999999999\" is too large"},
		{name: "drain deadline at the cap", set: map[string]string{"GOSSIP_DRAIN_DEADLINE": "86400"},
			check: func(t *testing.T, c Config) { want(t, c.DrainDeadline, MaxDrainDeadline) }},
		{name: "drain deadline above the cap", set: map[string]string{"GOSSIP_DRAIN_DEADLINE": "86401"}, wantErr: "GOSSIP_DRAIN_DEADLINE: 24h0m1s exceeds the maximum 24h0m0s"},
		{name: "drain deadline duration above the cap", set: map[string]string{"GOSSIP_DRAIN_DEADLINE": "2562047h"}, wantErr: "GOSSIP_DRAIN_DEADLINE: 2562047h0m0s exceeds the maximum"},
		{name: "shutdown callback flush", set: map[string]string{"GOSSIP_SHUTDOWN_CALLBACK_FLUSH": "45"},
			check: func(t *testing.T, c Config) { want(t, c.ShutdownCallbackFlush, 45*time.Second) }},
		{name: "shutdown callback flush zero", set: map[string]string{"GOSSIP_SHUTDOWN_CALLBACK_FLUSH": "0"}, wantErr: "GOSSIP_SHUTDOWN_CALLBACK_FLUSH: \"0\" must be positive"},
		{name: "shutdown callback flush too long", set: map[string]string{"GOSSIP_SHUTDOWN_CALLBACK_FLUSH": "1h"}, wantErr: "GOSSIP_SHUTDOWN_CALLBACK_FLUSH: 1h0m0s exceeds the maximum"},
		{name: "no rtp timeout for tests", set: map[string]string{"GOSSIP_NO_RTP_TIMEOUT": "200ms"},
			check: func(t *testing.T, c Config) { want(t, c.NoRTPTimeout, 200*time.Millisecond) }},
		{name: "stream reconnect window", set: map[string]string{"GOSSIP_STREAM_RECONNECT_WINDOW": "3s"},
			check: func(t *testing.T, c Config) { want(t, c.StreamReconnectWindow, 3*time.Second) }},
		{name: "stream reconnect window zero disables", set: map[string]string{"GOSSIP_STREAM_RECONNECT_WINDOW": "0"},
			check: func(t *testing.T, c Config) { want(t, c.StreamReconnectWindow, time.Duration(0)) }},
		{name: "stream reconnect window 0s", set: map[string]string{"GOSSIP_STREAM_RECONNECT_WINDOW": "0s"},
			check: func(t *testing.T, c Config) { want(t, c.StreamReconnectWindow, time.Duration(0)) }},
		{name: "stream reconnect window negative", set: map[string]string{"GOSSIP_STREAM_RECONNECT_WINDOW": "-1s"}, wantErr: "GOSSIP_STREAM_RECONNECT_WINDOW: \"-1s\" must be positive"},
		{name: "stream reconnect window too long", set: map[string]string{"GOSSIP_STREAM_RECONNECT_WINDOW": "301"}, wantErr: "GOSSIP_STREAM_RECONNECT_WINDOW: 5m1s exceeds the maximum"},
		// inbound admission (ADR 0038)
		{name: "inbound admission defaults", check: func(t *testing.T, c Config) {
			want(t, c.InboundCPSPerTrunk, 10.0)
			want(t, c.InboundUnconfirmedPerTrunk, 20)
			want(t, c.InboundUnconfirmedPerConsumer, 50)
		}},
		{name: "inbound admission zero disables", set: map[string]string{"GOSSIP_INBOUND_CPS_PER_TRUNK": "0",
			"GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK": "0", "GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER": "0"},
			check: func(t *testing.T, c Config) {
				want(t, c.InboundCPSPerTrunk, 0.0)
				want(t, c.InboundUnconfirmedPerTrunk, 0)
				want(t, c.InboundUnconfirmedPerConsumer, 0)
			}},
		{name: "inbound cps 0.0", set: map[string]string{"GOSSIP_INBOUND_CPS_PER_TRUNK": "0.0"},
			check: func(t *testing.T, c Config) { want(t, c.InboundCPSPerTrunk, 0.0) }},
		{name: "inbound cps below one", set: map[string]string{"GOSSIP_INBOUND_CPS_PER_TRUNK": "0.5"},
			check: func(t *testing.T, c Config) { want(t, c.InboundCPSPerTrunk, 0.5) }},
		{name: "inbound cps negative", set: map[string]string{"GOSSIP_INBOUND_CPS_PER_TRUNK": "-1"}, wantErr: "GOSSIP_INBOUND_CPS_PER_TRUNK: -1 is out of range 0-10000"},
		{name: "inbound cps too high", set: map[string]string{"GOSSIP_INBOUND_CPS_PER_TRUNK": "10001"}, wantErr: "GOSSIP_INBOUND_CPS_PER_TRUNK: 10001 is out of range 0-10000"},
		{name: "inbound cps malformed", set: map[string]string{"GOSSIP_INBOUND_CPS_PER_TRUNK": "NaN"}, wantErr: "GOSSIP_INBOUND_CPS_PER_TRUNK: \"NaN\" is not a number"},
		{name: "no rtp timeout malformed", set: map[string]string{"GOSSIP_NO_RTP_TIMEOUT": "abc"}, wantErr: "GOSSIP_NO_RTP_TIMEOUT:"},
		// ended-call retention
		{name: "call retention", set: map[string]string{"GOSSIP_CALL_RETENTION": "2h"},
			check: func(t *testing.T, c Config) { want(t, c.CallRetention, 2*time.Hour) }},
		{name: "call retention zero", set: map[string]string{"GOSSIP_CALL_RETENTION": "0"}, wantErr: "GOSSIP_CALL_RETENTION: \"0\" must be positive"},
		{name: "ended calls per consumer", set: map[string]string{"GOSSIP_ENDED_CALLS_PER_CONSUMER": "5000"},
			check: func(t *testing.T, c Config) { want(t, c.EndedCallsPerConsumer, 5000) }},
		{name: "ended calls per consumer zero", set: map[string]string{"GOSSIP_ENDED_CALLS_PER_CONSUMER": "0"}, wantErr: "GOSSIP_ENDED_CALLS_PER_CONSUMER: 0 is out of range"},
		{name: "idempotency keys per consumer", set: map[string]string{"GOSSIP_IDEMPOTENCY_KEYS_PER_CONSUMER": "5000"},
			check: func(t *testing.T, c Config) { want(t, c.IdempotencyKeysPerConsumer, 5000) }},
		{name: "idempotency keys per consumer zero", set: map[string]string{"GOSSIP_IDEMPOTENCY_KEYS_PER_CONSUMER": "0"}, wantErr: "GOSSIP_IDEMPOTENCY_KEYS_PER_CONSUMER: 0 is out of range"},
		// per-consumer store limits
		{name: "store limits default", check: func(t *testing.T, c Config) {
			a := c.Consumers["agency"]
			want(t, a.MaxTrunks, 50)
			want(t, a.MaxDIDs, 10000)
			want(t, a.MaxInboundSourceCIDRs, 256)
		}},
		{name: "store limits set", set: map[string]string{
			"GOSSIP_CONSUMER_AGENCY_MAX_TRUNKS":               "3",
			"GOSSIP_CONSUMER_AGENCY_MAX_DIDS":                 "7",
			"GOSSIP_CONSUMER_AGENCY_MAX_INBOUND_SOURCE_CIDRS": "0",
		}, check: func(t *testing.T, c Config) {
			a := c.Consumers["agency"]
			want(t, a.MaxTrunks, 3)
			want(t, a.MaxDIDs, 7)
			want(t, a.MaxInboundSourceCIDRs, 0)
		}},
		{name: "max trunks zero", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_MAX_TRUNKS": "0"}, wantErr: "GOSSIP_CONSUMER_AGENCY_MAX_TRUNKS: 0 is out of range"},
		{name: "max dids malformed", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_MAX_DIDS": "x"}, wantErr: "GOSSIP_CONSUMER_AGENCY_MAX_DIDS:"},
		// spool and recording
		{name: "spool dir", set: map[string]string{"GOSSIP_SPOOL_DIR": "/data/spool"},
			check: func(t *testing.T, c Config) { want(t, c.SpoolDir, "/data/spool") }},
		{name: "presign ttl", set: map[string]string{"GOSSIP_RECORDING_PRESIGN_TTL": "10m"},
			check: func(t *testing.T, c Config) { want(t, c.RecordingPresignTTL, 10*time.Minute) }},
		{name: "presign ttl too long", set: map[string]string{"GOSSIP_RECORDING_PRESIGN_TTL": "200h"}, wantErr: "GOSSIP_RECORDING_PRESIGN_TTL: 200h0m0s exceeds the maximum"},
		{name: "max spool age", set: map[string]string{"GOSSIP_RECORDING_MAX_SPOOL_AGE": "48h"},
			check: func(t *testing.T, c Config) { want(t, c.RecordingMaxSpoolAge, 48*time.Hour) }},
		{name: "max spool age malformed", set: map[string]string{"GOSSIP_RECORDING_MAX_SPOOL_AGE": "forever"}, wantErr: "GOSSIP_RECORDING_MAX_SPOOL_AGE:"},
		// clips
		{name: "clips dir", set: map[string]string{"GOSSIP_CLIPS_DIR": dir},
			check: func(t *testing.T, c Config) { want(t, c.ClipsDir, dir) }},
		{name: "clips dir missing", set: map[string]string{"GOSSIP_CLIPS_DIR": filepath.Join(dir, "nope")}, wantErr: "does not exist"},
		{name: "clips dir is a file", set: map[string]string{"GOSSIP_CLIPS_DIR": file}, wantErr: "is not a directory"},
		// log level
		{name: "log level debug", set: map[string]string{"GOSSIP_LOG_LEVEL": "DEBUG"},
			check: func(t *testing.T, c Config) { want(t, c.LogLevel, slog.LevelDebug) }},
		{name: "log level warn", set: map[string]string{"GOSSIP_LOG_LEVEL": "warn"},
			check: func(t *testing.T, c Config) { want(t, c.LogLevel, slog.LevelWarn) }},
		{name: "log level error", set: map[string]string{"GOSSIP_LOG_LEVEL": "error"},
			check: func(t *testing.T, c Config) { want(t, c.LogLevel, slog.LevelError) }},
		{name: "log level malformed", set: map[string]string{"GOSSIP_LOG_LEVEL": "loud"}, wantErr: "GOSSIP_LOG_LEVEL: \"loud\" is not one of"},
		// insecure URLs
		{name: "insecure urls", set: map[string]string{"GOSSIP_ALLOW_INSECURE_URLS": "true", "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP": "true",
			"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL":         "http://127.0.0.1:9000/cb",
			"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": "http://127.0.0.1:9000/,ws://127.0.0.1:9000/"},
			check: func(t *testing.T, c Config) { want(t, c.AllowInsecureURLs, true) }},
		{name: "insecure urls malformed", set: map[string]string{"GOSSIP_ALLOW_INSECURE_URLS": "maybe"}, wantErr: "GOSSIP_ALLOW_INSECURE_URLS: \"maybe\" is not a boolean"},
		{name: "http callback without insecure", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL": "http://agency.internal/cb"}, wantErr: "GOSSIP_CONSUMER_AGENCY_CALLBACK_URL: \"http://agency.internal/cb\": scheme must be one of https"},
		{name: "ws prefix without insecure", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": "ws://agency.internal/"}, wantErr: "GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES: \"ws://agency.internal/\": scheme must be one of https, wss"},
		// CONSUMERS
		{name: "consumers missing", unset: []string{"GOSSIP_CONSUMERS"}, wantErr: "GOSSIP_CONSUMERS: required"},
		{name: "consumers empty list", set: map[string]string{"GOSSIP_CONSUMERS": ", ,"}, wantErr: "GOSSIP_CONSUMERS: lists no consumer"},
		{name: "consumers bad id", set: map[string]string{"GOSSIP_CONSUMERS": "agency,Voice_Core"}, wantErr: "GOSSIP_CONSUMERS: \"Voice_Core\" is not a valid consumer id"},
		{name: "consumers duplicate", set: map[string]string{"GOSSIP_CONSUMERS": "agency,agency"}, wantErr: "GOSSIP_CONSUMERS: \"agency\" is listed twice"},
		{name: "single consumer", set: map[string]string{"GOSSIP_CONSUMERS": "agency"},
			check: func(t *testing.T, c Config) { want(t, len(c.Consumers), 1) }},
		// per consumer: TOKENS
		{name: "tokens missing", unset: []string{"GOSSIP_CONSUMER_AGENCY_TOKENS"}, wantErr: "GOSSIP_CONSUMER_AGENCY_TOKENS: required"},
		{name: "tokens two", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_TOKENS": agencyTok + ", " + agencyTok + "-next"},
			check: func(t *testing.T, c Config) { want(t, len(c.Consumers["agency"].Tokens), 2) }},
		{name: "tokens three", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_TOKENS": agencyTok + "1," + agencyTok + "2," + agencyTok + "3"}, wantErr: "GOSSIP_CONSUMER_AGENCY_TOKENS: lists 3 values; at most 2"},
		{name: "tokens empty list", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_TOKENS": ","}, wantErr: "GOSSIP_CONSUMER_AGENCY_TOKENS: must list at least one value"},
		{name: "tokens short", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_TOKENS": agencyTok + ",tiny"}, wantErr: "GOSSIP_CONSUMER_AGENCY_TOKENS: value 2 must be at least 32"},
		{name: "tokens identical", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_TOKENS": agencyTok + "," + agencyTok}, wantErr: "GOSSIP_CONSUMER_AGENCY_TOKENS: the two values are identical"},
		{name: "tokens shared across consumers", set: map[string]string{"GOSSIP_CONSUMER_VOICE_CORE_TOKENS": agencyTok}, wantErr: "GOSSIP_CONSUMER_VOICE_CORE_TOKENS: a token is also used by GOSSIP_CONSUMER_AGENCY_TOKENS"},
		{name: "token equals admin", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_TOKENS": adminTok}, wantErr: "GOSSIP_CONSUMER_AGENCY_TOKENS: a token is also used by GOSSIP_ADMIN_TOKEN"},
		// CALLBACK_SECRETS
		{name: "callback secrets missing", unset: []string{"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS"}, wantErr: "GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS: required"},
		{name: "callback secrets short", set: map[string]string{"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS": "abc"}, wantErr: "GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS: value 1 must be at least 32"},
		{name: "callback secrets rotation", set: map[string]string{"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS": vcSec + "," + vcSec + "2"},
			check: func(t *testing.T, c Config) { want(t, len(c.Consumers["voice-core"].CallbackSecrets), 2) }},
		// CALLBACK_URL
		{name: "callback url missing", unset: []string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL"}, wantErr: "GOSSIP_CONSUMER_AGENCY_CALLBACK_URL: required"},
		{name: "callback url relative", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL": "/cb"}, wantErr: "GOSSIP_CONSUMER_AGENCY_CALLBACK_URL: \"/cb\" is not an absolute URL"},
		{name: "callback url credentials", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL": "https://u:p@agency.internal/cb"}, wantErr: "must not carry credentials"},
		{name: "callback url fragment", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL": "https://agency.internal/cb#x"}, wantErr: "must not have a fragment"},
		// INBOUND_OFFER_URL
		{name: "offer url", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL": "https://agency.internal/offer"},
			check: func(t *testing.T, c Config) {
				want(t, c.Consumers["agency"].InboundOfferURL, "https://agency.internal/offer")
			}},
		{name: "offer url malformed", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL": "ftp://agency.internal/offer"}, wantErr: "GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL:"},
		// ALLOWED_URL_PREFIXES
		{name: "prefixes missing", unset: []string{"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES"}, wantErr: "GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES: required"},
		{name: "prefixes without path", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": "https://agency"}, wantErr: "must include a path after the host"},
		{name: "prefixes empty list", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": ","}, wantErr: "must list at least one prefix"},
		// RESERVED / MAX channels
		{name: "reserved and max", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS": "20", "GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS": "60"},
			check: func(t *testing.T, c Config) {
				want(t, c.Consumers["agency"].ReservedChannels, 20)
				want(t, c.Consumers["agency"].MaxChannels, 60)
			}},
		{name: "reserved malformed", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS": "-1"}, wantErr: "GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS: -1 is out of range"},
		{name: "reserved above max", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS": "30", "GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS": "20"}, wantErr: "GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS: 30 exceeds the consumer's MAX_CHANNELS (20)"},
		{name: "max above global", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS": "101"}, wantErr: "GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS: 101 exceeds GOSSIP_GLOBAL_CHANNELS (100)"},
		{name: "max zero", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS": "0"}, wantErr: "GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS: 0 is out of range"},
		{name: "sum of reservations above global", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS": "60", "GOSSIP_CONSUMER_VOICE_CORE_RESERVED_CHANNELS": "41"}, wantErr: "GOSSIP_CONSUMER_<ID>_RESERVED_CHANNELS: sum of reservations (101) exceeds GOSSIP_GLOBAL_CHANNELS (100)"},
		{name: "sum of reservations equal global", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS": "60", "GOSSIP_CONSUMER_VOICE_CORE_RESERVED_CHANNELS": "40"},
			check: func(t *testing.T, c Config) { want(t, c.Consumers["voice-core"].ReservedChannels, 40) }},
		// CPS
		{name: "cps", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CPS": "0.5"},
			check: func(t *testing.T, c Config) { want(t, c.Consumers["agency"].CPS, 0.5) }},
		{name: "cps zero", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CPS": "0"}, wantErr: "GOSSIP_CONSUMER_AGENCY_CPS: 0 must be greater than 0"},
		{name: "cps malformed", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_CPS": "NaN"}, wantErr: "GOSSIP_CONSUMER_AGENCY_CPS: \"NaN\" is not a number"},
		// recording
		{name: "recording", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RECORDING_BUCKET": "agency-rec", "GOSSIP_CONSUMER_AGENCY_RECORDING_PREFIX": "calls/", "GOSSIP_CONSUMER_AGENCY_RECORDING_REGION": "ap-south-1"},
			check: func(t *testing.T, c Config) {
				a := c.Consumers["agency"]
				want(t, a.RecordingBucket+"|"+a.RecordingPrefix+"|"+a.RecordingRegion, "agency-rec|calls/|ap-south-1")
			}},
		{name: "recording bucket without region", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RECORDING_BUCKET": "agency-rec"}, wantErr: "GOSSIP_CONSUMER_AGENCY_RECORDING_REGION: required when RECORDING_BUCKET is set"},
		{name: "recording prefix without bucket", set: map[string]string{"GOSSIP_CONSUMER_AGENCY_RECORDING_PREFIX": "x/"}, wantErr: "GOSSIP_CONSUMER_AGENCY_RECORDING_BUCKET: required when"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := baseEnv()
			maps.Copy(env, tt.set)
			for _, k := range tt.unset {
				delete(env, k)
			}
			cfg, cerr := load(t, env)
			if tt.wantErr == "" {
				if cerr != nil {
					t.Fatalf("unexpected error:\n%v", cerr)
				}
				if tt.check != nil {
					tt.check(t, cfg)
				}
				return
			}
			if cerr == nil {
				t.Fatalf("want error containing %q, got none", tt.wantErr)
			}
			if !strings.Contains(cerr.Error(), tt.wantErr) {
				t.Fatalf("want error containing %q, got:\n%v", tt.wantErr, cerr)
			}
			for _, p := range cerr.Problems {
				if !strings.HasPrefix(p, "GOSSIP_") {
					t.Errorf("problem does not start with a variable name: %q", p)
				}
			}
		})
	}
}

func want[T comparable](t *testing.T, got, w T) {
	t.Helper()
	if got != w {
		t.Errorf("got %v, want %v", got, w)
	}
}

func TestLoadReportsAllProblems(t *testing.T) {
	env := baseEnv()
	delete(env, "GOSSIP_EXTERNAL_IP")
	env["GOSSIP_ADMIN_TOKEN"] = "short-admin"
	env["GOSSIP_CONTROL_ADDR"] = "203.0.113.1:8080"
	env["GOSSIP_GLOBAL_CHANNELS"] = "zero"
	env["GOSSIP_CONSUMER_AGENCY_TOKENS"] = "tiny-agency-token"
	delete(env, "GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_URL")
	_, cerr := load(t, env)
	if cerr == nil {
		t.Fatal("want error")
	}
	wantVars := []string{
		"GOSSIP_EXTERNAL_IP", "GOSSIP_ADMIN_TOKEN", "GOSSIP_CONTROL_ADDR", "GOSSIP_GLOBAL_CHANNELS",
		"GOSSIP_CONSUMER_AGENCY_TOKENS", "GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_URL",
	}
	lines := strings.Split(cerr.Error(), "\n")
	if len(lines) != len(wantVars) {
		t.Errorf("got %d problems, want %d:\n%v", len(lines), len(wantVars), cerr)
	}
	for _, v := range wantVars {
		found := false
		for _, l := range lines {
			if strings.HasPrefix(l, v+": ") {
				found = true
			}
		}
		if !found {
			t.Errorf("no problem reported for %s:\n%v", v, cerr)
		}
	}
}

func TestLoadNeverEchoesSecrets(t *testing.T) {
	env := baseEnv()
	badTok := "secretive-but-short"
	env["GOSSIP_ADMIN_TOKEN"] = badTok
	env["GOSSIP_CONSUMER_AGENCY_TOKENS"] = agencyTok + "," + badTok + "2"
	env["GOSSIP_CONSUMER_VOICE_CORE_TOKENS"] = agencyTok
	env["GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS"] = "has a space in it 0123456789abcdefghijkl"
	_, cerr := load(t, env)
	if cerr == nil {
		t.Fatal("want error")
	}
	for _, s := range []string{badTok, agencyTok, "has a space"} {
		if strings.Contains(cerr.Error(), s) {
			t.Errorf("error echoes a secret %q:\n%v", s, cerr)
		}
	}
}

func TestDescribeCoversEveryVariable(t *testing.T) {
	vars := Describe()
	names := map[string]Var{}
	for _, v := range vars {
		if _, dup := names[v.Name]; dup {
			t.Errorf("duplicate variable %s", v.Name)
		}
		names[v.Name] = v
		if v.Description == "" {
			t.Errorf("%s has no description", v.Name)
		}
		if v.Required && v.Default != "" {
			t.Errorf("%s is required but has a default", v.Name)
		}
		if !strings.HasPrefix(v.Name, Prefix) && !strings.HasPrefix(v.Name, "OTEL_") {
			t.Errorf("%s lacks the prefix", v.Name)
		}
	}
	// Every variable Load reads must be documented.
	read := map[string]bool{}
	env := baseEnv()
	_, _ = Load(func(k string) (string, bool) {
		read[k] = true
		v, ok := env[k]
		return v, ok
	})
	for k := range read {
		doc := strings.Replace(strings.Replace(k, "CONSUMER_AGENCY_", "CONSUMER_<ID>_", 1), "CONSUMER_VOICE_CORE_", "CONSUMER_<ID>_", 1)
		if base, ok := strings.CutSuffix(doc, "_FILE"); ok && strings.Contains(names[base].Description, doc) {
			doc = base // the file variant of a secret, documented with it
		}
		if _, ok := names[doc]; !ok {
			t.Errorf("Load reads %s but Describe does not list %s", k, doc)
		}
	}
	for name := range names {
		concrete := strings.Replace(name, "<ID>", "AGENCY", 1)
		if !read[concrete] {
			t.Errorf("Describe lists %s but Load never reads it", name)
		}
	}
	// Every default parses: a config built only from required values loads.
	if _, cerr := load(t, baseEnv()); cerr != nil {
		t.Fatal(cerr)
	}
}

func TestConsumerVarName(t *testing.T) {
	want(t, ConsumerVarName("voice-core", "TOKENS"), "GOSSIP_CONSUMER_VOICE_CORE_TOKENS")
	want(t, ConsumerVarName("agency", "CPS"), "GOSSIP_CONSUMER_AGENCY_CPS")
}

func TestPortRangePairs(t *testing.T) {
	tests := []struct {
		r    PortRange
		want int
	}{
		{PortRange{10000, 19999}, 5000},
		{PortRange{10001, 10004}, 1}, // 10002/10003
		{PortRange{10000, 10000}, 0},
		{PortRange{10000, 10001}, 1},
		{PortRange{10001, 10002}, 0},
	}
	for _, tt := range tests {
		if got := tt.r.Pairs(); got != tt.want {
			t.Errorf("%+v.Pairs() = %d, want %d", tt.r, got, tt.want)
		}
	}
}

// TestDevelopmentAddressOverrides: GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS and
// GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS default to off, and each is refused (naming the
// variable) unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set, so a production
// configuration can never relax the trunk or consumer address guards.
func TestDevelopmentAddressOverrides(t *testing.T) {
	cfg, cerr := load(t, baseEnv())
	if cerr != nil {
		t.Fatal(cerr)
	}
	if cfg.AllowPrivateTrunkHosts || cfg.AllowLoopbackConsumerHosts {
		t.Fatalf("development overrides on by default: %+v", cfg)
	}
	for _, name := range []string{"GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS", "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS"} {
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			env[name] = "true"
			_, cerr := load(t, env)
			if cerr == nil || len(cerr.Problems) != 1 || !strings.HasPrefix(cerr.Problems[0], name+": ") ||
				!strings.Contains(cerr.Problems[0], "GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP") {
				t.Fatalf("without the private external IP override: %v", cerr)
			}
			env["GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP"] = "false"
			if _, cerr := load(t, env); cerr == nil {
				t.Fatal("accepted with GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=false")
			}
			env["GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP"] = "true"
			env["GOSSIP_EXTERNAL_IP"] = "127.0.0.1"
			cfg, cerr := load(t, env)
			if cerr != nil {
				t.Fatalf("with the private external IP override: %v", cerr)
			}
			got := cfg.AllowPrivateTrunkHosts
			if name == "GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS" {
				got = cfg.AllowLoopbackConsumerHosts
			}
			if !got {
				t.Error("override not loaded")
			}
			env[name] = "maybe"
			if _, cerr := load(t, env); cerr == nil || !strings.HasPrefix(cerr.Problems[0], name+": ") {
				t.Errorf("bad boolean: %v", cerr)
			}
		})
	}
}
