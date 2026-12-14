package config

import (
	"slices"
	"strings"
	"testing"
)

// TestRecordingBucketOwner: GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER is a 12-digit AWS
// account id, only meaningful with RECORDING_BUCKET; a recording bucket without it draws a
// start-up warning (the edge cannot tell a bucket re-created in another account).
func TestRecordingBucketOwner(t *testing.T) {
	withBucket := func() map[string]string {
		env := baseEnv()
		env["GOSSIP_ALLOWED_DESTINATION_PREFIXES"] = "+91"
		env["GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS"] = "10"
		env["GOSSIP_CONSUMER_VOICE_CORE_MAX_CHANNELS"] = "60"
		env["GOSSIP_CONSUMER_AGENCY_RECORDING_BUCKET"] = "agency-call-recordings"
		env["GOSSIP_CONSUMER_AGENCY_RECORDING_REGION"] = "ap-south-1"
		return env
	}
	const v = "GOSSIP_CONSUMER_AGENCY_RECORDING_BUCKET_OWNER"
	for _, bad := range []string{"12345", "1111222233334", "abcdefghijkl", "1111-2222-3333"} {
		env := withBucket()
		env[v] = bad
		if _, cerr := load(t, env); cerr == nil || !strings.Contains(cerr.Error(), v+": ") {
			t.Errorf("%s=%q: %v, want a refusal", v, bad, cerr)
		}
	}
	env := baseEnv()
	env[v] = "111122223333"
	if _, cerr := load(t, env); cerr == nil || !strings.Contains(cerr.Error(), v+": ") || len(cerr.Problems) != 1 {
		t.Errorf("owner without a bucket: %v, want one refusal naming %s", cerr, v)
	}

	cfg, cerr := load(t, withBucket())
	if cerr != nil {
		t.Fatal(cerr)
	}
	if !slices.ContainsFunc(cfg.Warnings(), func(w string) bool { return strings.Contains(w, v+" is not set") }) {
		t.Errorf("no warning for a bucket without an owner: %q", cfg.Warnings())
	}
	env = withBucket()
	env[v] = "111122223333"
	cfg, cerr = load(t, env)
	if cerr != nil {
		t.Fatal(cerr)
	}
	// Other warnings (for example the DID ranges of ADR 0039) are not this test's concern.
	if slices.ContainsFunc(cfg.Warnings(), func(w string) bool { return strings.Contains(w, "RECORDING_BUCKET_OWNER") }) {
		t.Errorf("owner set, still warns about it: %q", cfg.Warnings())
	}
}
