//go:build testportal

package testportal

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBrowser runs the Playwright specs in browser/ (docs/test-portal-design.md §9.3)
// against a stack of their own, started from the binaries. It skips when node or
// playwright is missing, unless GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1 (CI), which makes that
// a failure. GOSSIP_TESTPORTAL_SCREENSHOTS=<dir> saves a screenshot of each main page.
func TestBrowser(t *testing.T) {
	t.Parallel()
	require := os.Getenv("GOSSIP_TESTPORTAL_REQUIRE_BROWSER") == "1"
	missing := func(format string, args ...any) {
		t.Helper()
		if require {
			t.Fatalf(format+" (GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1)", args...)
		}
		t.Skipf(format, args...)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		missing("node not found: %v", err)
	}
	probe := exec.Command(node, "-e", "require('playwright')")
	if b, err := probe.CombinedOutput(); err != nil {
		missing("playwright cannot be loaded (install it globally and set NODE_PATH): %v\n%s", err, b)
	}
	specs, err := filepath.Glob(filepath.Join("browser", "*.test.cjs"))
	if err != nil || len(specs) == 0 {
		t.Fatalf("no specs in browser/: %v", err)
	}
	shots := os.Getenv("GOSSIP_TESTPORTAL_SCREENSHOTS")
	if shots != "" {
		if shots, err = filepath.Abs(shots); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(shots, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	buildBinaries(t)
	st, err := startStack("browser")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(st.logTails(80))
		}
		st.close()
		if r := st.raceReports(); r != "" {
			t.Errorf("a process of the browser stack reported a data race:\n%s", r)
		}
	})

	for i, s := range specs {
		if specs[i], err = filepath.Abs(s); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	args := append([]string{"--test", "--test-reporter=spec", "--test-concurrency=3", "--test-timeout=120000"}, specs...)
	cmd := exec.CommandContext(ctx, node, args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PORTAL_URL="+st.PortalURL,
		"PORTAL_USER="+portalUser,
		"PORTAL_PASSWORD="+st.Password,
		"SIMTRUNK_HOOK="+st.HookURL,
		fmt.Sprintf("SIMTRUNK_SIP=%s:%d", trunkIP, st.TrunkPort),
		"SCREENSHOT_DIR="+shots,
	)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	t.Logf("node --test (%v):\n%s", time.Since(start).Round(time.Millisecond), out)
	if err != nil {
		t.Fatalf("browser specs failed: %v", err)
	}
	if !strings.Contains(string(out), "fail 0") {
		t.Fatalf("browser specs: no 'fail 0' in the summary")
	}
}
