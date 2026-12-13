package app

import (
	"bufio"
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/sapieonic/gossip"

// portalAllowed are the module packages the portal may import directly (§3), besides its own.
var portalAllowed = []string{
	module + "/internal/signing",
	module + "/internal/control/api",
	module + "/internal/contract",
	module + "/internal/urlpolicy",
	module + "/internal/core",
	module + "/internal/rtp",
	module + "/internal/clips",
	module + "/internal/buildinfo", // cmd/gossip-testportal: the version (standard library only)
	module + "/api",
	module + "/deploy/trunks",
}

// portalForbidden must not be in the portal's dependencies, directly or not (§3).
var portalForbidden = []string{
	module + "/internal/app",
	module + "/internal/session",
	module + "/internal/ws",
	module + "/internal/callbacks",
	module + "/internal/inbound",
	module + "/internal/sip",
	module + "/internal/config",
}

func ownPortal(p string) bool {
	return p == module+"/cmd/gossip-testportal" || under(p, module+"/internal/testportal") || under(p, module+"/test/testportal")
}

func under(p, root string) bool { return p == root || strings.HasPrefix(p, root+"/") }

// goList runs go list with args and returns its output lines.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go command not found")
	}
	cmd := exec.Command(gobin, append([]string{"list"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, stderr.String())
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

var portalPatterns = []string{module + "/internal/testportal/...", module + "/cmd/gossip-testportal/..."}

// TestImportRules checks the import rules of docs/test-portal-design.md §3 with go list.
func TestImportRules(t *testing.T) {
	// 1. Direct imports (including tests) of module packages are the portal's own or allowed.
	direct := goList(t, append([]string{"-f", `{{.ImportPath}}|{{join .Imports ","}},{{join .TestImports ","}},{{join .XTestImports ","}}`}, portalPatterns...)...)
	for _, l := range direct {
		pkg, imps, _ := strings.Cut(l, "|")
		for _, imp := range strings.Split(imps, ",") {
			if !under(imp, module) || ownPortal(imp) {
				continue
			}
			ok := false
			for _, a := range portalAllowed {
				ok = ok || imp == a
			}
			if !ok {
				t.Errorf("%s imports %s, which is not in the allowed list of §3", pkg, imp)
			}
		}
	}

	// 2. Nothing forbidden anywhere in the dependencies (with tests).
	deps := goList(t, append([]string{"-deps", "-test"}, portalPatterns...)...)
	for _, d := range deps {
		d, _, _ = strings.Cut(d, " ") // "pkg [pkg.test]" variants
		for _, f := range portalForbidden {
			if d == f {
				t.Errorf("the portal depends on %s (forbidden by §3)", d)
			}
		}
		if under(d, module+"/test") && !under(d, module+"/test/testportal") {
			t.Errorf("the portal depends on %s (nothing under test/ is allowed)", d)
		}
	}
	if len(deps) == 0 {
		t.Fatal("go list -deps returned nothing")
	}

	// 3. Only the portal imports the portal.
	all := goList(t, "-f", `{{.ImportPath}}|{{join .Imports ","}},{{join .TestImports ","}},{{join .XTestImports ","}}`, module+"/...")
	for _, l := range all {
		pkg, imps, _ := strings.Cut(l, "|")
		if ownPortal(pkg) {
			continue
		}
		for _, imp := range strings.Split(imps, ",") {
			if under(imp, module+"/internal/testportal") {
				t.Errorf("%s imports %s; only the portal may", pkg, imp)
			}
		}
	}
}
