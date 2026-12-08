package conformance

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/trunks"
)

const trunksDir = "../../deploy/trunks"

// TestDeployTrunkExamples checks the example trunk PUT bodies in deploy/trunks: each is
// valid against the TrunkPutRequest schema and the trunk registry's own validation, and
// carries only placeholders where a provider value belongs, so that pushing an unfilled
// file is refused (documentation addresses, the .invalid TLD, REPLACE_ME credentials).
func TestDeployTrunkExamples(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(trunksDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"vobiz-digest.json": true, "telco-ip-auth.json": true, "plivo-zentrunk.json": true}
	if len(files) != len(want) {
		t.Errorf("deploy/trunks has %d JSON files, want %d: %v", len(files), len(want), files)
	}
	readme, err := os.ReadFile(filepath.Join(trunksDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := filepath.Base(f)
		t.Run(strings.TrimSuffix(name, ".json"), func(t *testing.T) {
			if !want[name] {
				t.Errorf("unexpected example %s", name)
			}
			if !bytes.Contains(readme, []byte(name)) {
				t.Errorf("README.md does not describe %s", name)
			}
			body, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if err := contract.ValidateComponent("TrunkPutRequest", body); err != nil {
				t.Fatalf("schema: %v", err)
			}
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			var spec trunks.Spec
			if err := dec.Decode(&spec); err != nil {
				t.Fatal(err)
			}
			if _, err := trunks.Validate(spec); err != nil {
				t.Fatalf("trunks.Validate: %v", err)
			}
			checkPlaceholders(t, spec)
		})
	}
}

func checkPlaceholders(t *testing.T, spec trunks.Spec) {
	t.Helper()
	guard := trunks.PublicGuard{}
	if a, err := netip.ParseAddr(spec.Host); err == nil {
		if p := guard.SourceProblem(netip.PrefixFrom(a, 32)); p == "" {
			t.Errorf("host %s is a usable address; examples must use a documentation address", spec.Host)
		}
	} else if !strings.HasSuffix(spec.Host, ".invalid") || !strings.HasPrefix(spec.Host, "REPLACE-ME.") {
		t.Errorf("host %q is not a REPLACE-ME.*.invalid placeholder", spec.Host)
	}
	for _, c := range spec.InboundSourceCIDRs {
		if p := guard.SourceProblem(netip.MustParsePrefix(c)); p == "" {
			t.Errorf("inbound_source_cidrs %s is a usable prefix; examples must use documentation ranges", c)
		}
	}
	if u := spec.Auth.Username; u != nil && !strings.HasPrefix(*u, "REPLACE_ME_") {
		t.Errorf("auth.username %q is not a placeholder", *u)
	}
	if pw := spec.Auth.Password.Reveal(); pw != "" && !strings.HasPrefix(pw, "REPLACE_ME_") {
		t.Error("auth.password is not a placeholder")
	}
	if r := spec.Register; r != nil && r.ContactUser != nil && !strings.HasPrefix(*r.ContactUser, "REPLACE_ME_") {
		t.Errorf("register.contact_user %q is not a placeholder", *r.ContactUser)
	}
}
