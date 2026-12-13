package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// sipgo draws the tags and Via branches it generates from math/rand (sip.GenerateTagN,
// sip.GenerateBranchN, and the Via that Client.Do, DoDigestAuth and ClientRequestAddVia add).
// The known-dialog bucket (ADR 0042) trusts the edge's own To tag, and a response is matched
// to its transaction by the branch, so both must be unguessable. No production code may use
// those generators: tags and branches come from core.NewSIPTag and core.NewSIPBranch
// (crypto/rand), and a request sent with Client.Do passes sip.WithRandomBranch (red team
// RT-02). Code under test/ (the simulated trunk) is exempt.
func TestNoSIPTagOrBranchFromMathRand(t *testing.T) {
	root := filepath.Join("..", "..")
	bannedPkg := map[string]bool{"GenerateTag": true, "GenerateTagN": true, "GenerateBranch": true, "GenerateBranchN": true}
	bannedMethod := map[string]bool{"DoDigestAuth": true, "TransactionDigestAuth": true, "ClientRequestAddVia": true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if path != root && (strings.HasPrefix(n, ".") || n == "testdata" || n == "bin" || path == filepath.Join(root, "test")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		sipName := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "github.com/emiago/sipgo/sip" {
				sipName = "sip"
				if imp.Name != nil {
					sipName = imp.Name.Name
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				x, ok := n.X.(*ast.Ident)
				if ok && sipName != "" && x.Name == sipName && bannedPkg[n.Sel.Name] {
					t.Errorf("%s: sip.%s uses math/rand; use core.NewSIPTag or core.NewSIPBranch", path, n.Sel.Name)
				}
				if bannedMethod[n.Sel.Name] {
					t.Errorf("%s: %s adds a Via branch from math/rand; use sip.DoDigest", path, n.Sel.Name)
				}
			case *ast.CallExpr:
				// sipgo Client.Do(ctx, req) with no option builds the Via itself.
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Do" && len(n.Args) == 2 {
					t.Errorf("%s: Do(ctx, req) lets sipgo pick the Via branch; pass sip.WithRandomBranch", path)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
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
