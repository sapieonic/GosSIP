package config

import (
	"strings"
	"testing"
)

// TestSecretsNotReusedAcrossRoles: every secret value the edge holds (the admin token, each
// consumer's control tokens and callback secrets) is unique, so a value copied into the
// wrong secret file cannot hand one team another team's signing key, control token or the
// admin token. A reuse refuses to start (exit 2), naming only the variables, never the value.
func TestSecretsNotReusedAcrossRoles(t *testing.T) {
	tests := []struct {
		name    string
		set     map[string]string
		wantVar string
		other   string
	}{
		{"callback secret shared by two consumers",
			map[string]string{"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS": agencySec},
			"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS", "GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS"},
		{"rotated callback secret is another consumer's",
			map[string]string{"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS": vcSec + "," + agencySec},
			"GOSSIP_CONSUMER_VOICE_CORE_CALLBACK_SECRETS", "GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS"},
		{"callback secret is another consumer's control token",
			map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS": vcTok},
			"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS", "GOSSIP_CONSUMER_VOICE_CORE_TOKENS"},
		{"callback secret is the consumer's own control token",
			map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS": agencyTok},
			"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS", "GOSSIP_CONSUMER_AGENCY_TOKENS"},
		{"callback secret is the admin token",
			map[string]string{"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS": adminTok},
			"GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS", "GOSSIP_ADMIN_TOKEN"},
		{"control token shared by two consumers",
			map[string]string{"GOSSIP_CONSUMER_VOICE_CORE_TOKENS": agencyTok},
			"GOSSIP_CONSUMER_VOICE_CORE_TOKENS", "GOSSIP_CONSUMER_AGENCY_TOKENS"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := baseEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			_, cerr := load(t, env)
			if cerr == nil {
				t.Fatal("accepted at start-up")
			}
			msg := cerr.Error()
			if !strings.Contains(msg, tc.wantVar+": ") || !strings.Contains(msg, tc.other) {
				t.Errorf("error %q does not name %s and %s", msg, tc.wantVar, tc.other)
			}
			for _, v := range tc.set {
				for _, s := range strings.Split(v, ",") {
					if strings.Contains(msg, s) {
						t.Errorf("error echoes a secret value: %s", msg)
					}
				}
			}
		})
	}
}
