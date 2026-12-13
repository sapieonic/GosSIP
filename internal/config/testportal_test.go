package config

import (
	"slices"
	"strings"
	"testing"
)

// TestTestPortalConsumerWarns: a consumer named testportal (the manual test portal, staging
// only; docs/test-portal.md) draws a start-up warning on any edge that is not a local
// development one, so a production edge that still carries it is flagged in its logs. It is
// not refused: the staging edge runs with it on test days.
func TestTestPortalConsumerWarns(t *testing.T) {
	env := baseEnv()
	env["GOSSIP_CONSUMERS"] = "agency,voice-core,testportal"
	env["GOSSIP_CONSUMER_TESTPORTAL_TOKENS"] = "tp-token-0123456789abcdefghijklmnopqr"
	env["GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_SECRETS"] = "tp-secret-0123456789abcdefghijklmnopq"
	env["GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL"] = "https://portal.example/gossip/callbacks"
	env["GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES"] = "https://portal.example/gossip/,wss://portal.example/gossip/media/"
	warns := func(env map[string]string) bool {
		t.Helper()
		cfg, cerr := load(t, env)
		if cerr != nil {
			t.Fatal(cerr)
		}
		return slices.ContainsFunc(cfg.Warnings(), func(w string) bool { return strings.Contains(w, `consumer "testportal"`) })
	}
	if !warns(env) {
		t.Error("no warning for a testportal consumer on a production-shaped edge")
	}
	env["GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP"] = "true"
	env["GOSSIP_EXTERNAL_IP"] = "10.0.0.5"
	if warns(env) {
		t.Error("warning for a testportal consumer on a local development edge")
	}
	if warns(baseEnv()) {
		t.Error("warning without a testportal consumer")
	}
}
