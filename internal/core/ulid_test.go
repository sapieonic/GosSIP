package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oklog/ulid/v2"
)

// The ULID package's default entropy is math/rand seeded with the start time (a 31-bit
// seed), so ids drawn from it can be predicted from one observed id, such as the boot id
// that /v1/health returns without a token (audit VOIP-8). No production code may use it:
// ulid.Make, ulid.DefaultEntropy and ulid.MustNewDefault are refused; every id comes from
// core.NewULID (crypto/rand).
func TestNoULIDFromDefaultEntropy(t *testing.T) {
	root := filepath.Join("..", "..")
	banned := map[string]bool{"Make": true, "DefaultEntropy": true, "MustNewDefault": true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (strings.HasPrefix(n, ".") || n == "testdata" || n == "bin") {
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
		name := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "github.com/oklog/ulid/v2" {
				name = "ulid"
				if imp.Name != nil {
					name = imp.Name.Name
				}
			}
		}
		if name == "" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == name && banned[sel.Sel.Name] {
					t.Errorf("%s: ulid.%s uses math/rand entropy; use core.NewULID", path, sel.Sel.Name)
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

// NewULID gives valid, unique ids that sort in issue order, from crypto/rand entropy rather
// than the library's default.
func TestNewULID(t *testing.T) {
	if ulidEntropy == ulid.DefaultEntropy() {
		t.Fatal("NewULID uses the library's math/rand entropy")
	}
	prev := ""
	seen := map[string]bool{}
	for range 10000 {
		s := NewULID()
		if _, err := ulid.ParseStrict(s); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		if seen[s] || s <= prev {
			t.Fatalf("%q after %q: not unique and increasing", s, prev)
		}
		seen[s], prev = true, s
	}
}
