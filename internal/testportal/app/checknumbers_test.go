package app

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/config"
)

// TestSimtrunkCheckNumbersMatchCatalogue guards against the check ids drifting apart: the
// development stack passes `gossip-simtrunk -check-numbers` to the portal as CHECK_NUMBERS,
// so config.Load must accept it and every id must be a check of the catalogue. The portal
// may not import test/ (TestImportRules), and test/simtrunk may not import the portal, so
// the test runs the command instead.
func TestSimtrunkCheckNumbersMatchCatalogue(t *testing.T) {
	if testing.Short() {
		t.Skip("builds gossip-simtrunk")
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go command not found")
	}
	gomod, err := exec.Command(gobin, "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(gobin, "run", "./test/simtrunk/cmd/gossip-simtrunk", "-check-numbers")
	cmd.Dir = filepath.Dir(strings.TrimSpace(string(gomod)))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("gossip-simtrunk -check-numbers: %v\n%s", err, stderr.String())
	}
	raw := strings.TrimSpace(string(out))
	var numbers map[string]string
	if err := json.Unmarshal([]byte(raw), &numbers); err != nil || len(numbers) == 0 {
		t.Fatalf("output %q: %v", raw, err)
	}
	for id := range numbers {
		if _, _, ok := checks.Lookup(id); !ok {
			t.Errorf("gossip-simtrunk has a number for %q, which is not a check of the catalogue", id)
		}
	}
	env := map[string]string{
		"ENABLED": "true", "USERNAME": "tester", "PASSWORD": "test-password-0123456789",
		"PUBLIC_URL": "https://portal.example.com", "EDGE_CONTROL_URL": "http://10.0.1.20:8080",
		"EDGE_TOKEN": "test-edge-token-0123456789abcdef0123", "CALLBACK_SECRETS": "test-callback-secret-0123456789abcdef",
		"ALLOWED_DESTINATION_PREFIXES": "+91", "CHECK_NUMBERS": raw,
	}
	c, err := config.Load(func(k string) (string, bool) {
		v, ok := env[strings.TrimPrefix(k, config.Prefix)]
		return v, ok && strings.HasPrefix(k, config.Prefix)
	})
	if err != nil {
		t.Fatalf("config.Load refuses the simulated trunk's check numbers: %v", err)
	}
	if len(c.CheckNumbers) != len(numbers) {
		t.Fatalf("CheckNumbers = %v", c.CheckNumbers)
	}
}
