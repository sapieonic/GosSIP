package core

import (
	"go/ast"
	"strings"
	"testing"
)

// sipgo draws the tags and Via branches it generates from math/rand. The known-dialog
// bucket (ADR 0042) trusts the edge's own To tag, and a response is matched to its
// transaction by the branch, so both must be unguessable (red team RT-02). The linter
// (forbidigo, .golangci.yml) refuses sipgo's generators in production code; this test
// covers what it cannot express: a request sent with sipgo's Client.Do(ctx, req) and no
// option gets a Via branch from math/rand, so every Do passes sip.WithRandomBranch. Code
// under test/ (the simulated trunk) is exempt.
func TestNoSIPDoWithoutRandomBranch(t *testing.T) {
	forEachProdGoFile(t, func(path, pkg string, f *ast.File) {
		if strings.HasPrefix(pkg, modulePath+"/test/") {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Do" && len(call.Args) == 2 {
					t.Errorf("%s: Do(ctx, req) lets sipgo pick the Via branch; pass sip.WithRandomBranch", path)
				}
			}
			return true
		})
	})
}

// NewSIPTag and NewSIPBranch give distinct values of crypto/rand length; a branch keeps the
// RFC 3261 magic cookie.
func TestNewSIPTagAndBranch(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		tag, br := NewSIPTag(), NewSIPBranch()
		if len(tag) != 26 || seen[tag] {
			t.Fatalf("tag %q", tag)
		}
		if !strings.HasPrefix(br, "z9hG4bK.") || len(br) != len("z9hG4bK.")+26 || seen[br] {
			t.Fatalf("branch %q", br)
		}
		seen[tag], seen[br] = true, true
	}
}
