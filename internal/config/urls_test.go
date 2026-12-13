package config

import (
	"strings"
	"testing"
)

// TestConsumerURLsCanonical: configured consumer URLs and allowlist entries must be in the
// canonical form that is signed and sent byte for byte, without path segments that servers
// normalise differently (ADR 0041); anything else refuses to start (exit 2).
func TestConsumerURLsCanonical(t *testing.T) {
	for name, val := range map[string]string{
		"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL":         "https://agency.internal/cb/a b",
		"GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL":    "https://agency.internal/offer/café",
		"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_URL":     "https://core.internal/cb/..;/x",
		"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": "https://agency.internal/a;b/,wss://agency.internal/",
		// An empty fragment: the allowlist never matches such an entry, so it is refused
		// at start-up rather than ignored.
		"GOSSIP_CONSUMER_VOICE_CORE_ALLOWED_URL_PREFIXES": "https://core.internal/#",
	} {
		env := baseEnv()
		env[name] = val
		if _, cerr := load(t, env); cerr == nil || !strings.Contains(cerr.Error(), name+": ") {
			t.Errorf("%s=%q: err %v, want a refusal naming the variable", name, val, cerr)
		}
	}
}

// TestAllowedPrefixHostsNotShared: two consumers' allowlists never name the same host and
// port, so no consumer can be given a URL that the other consumer's server would route to
// its own paths (ADR 0041).
func TestAllowedPrefixHostsNotShared(t *testing.T) {
	env := baseEnv()
	env["GOSSIP_CONSUMER_VOICE_CORE_ALLOWED_URL_PREFIXES"] = "https://core.internal/,https://AGENCY.internal.:443/voice/"
	_, cerr := load(t, env)
	if cerr == nil || !strings.Contains(cerr.Error(), "GOSSIP_CONSUMER_VOICE_CORE_ALLOWED_URL_PREFIXES: ") ||
		!strings.Contains(cerr.Error(), "GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES") {
		t.Fatalf("shared host accepted or not named: %v", cerr)
	}
	// The same host on another port is another server: allowed.
	env["GOSSIP_CONSUMER_VOICE_CORE_ALLOWED_URL_PREFIXES"] = "https://core.internal/,https://agency.internal:8443/voice/"
	if _, cerr := load(t, env); cerr != nil {
		t.Fatalf("another port refused: %v", cerr)
	}
}
