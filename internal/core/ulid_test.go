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

// NewULID gives valid, unique ids whose time part never goes back, from crypto/rand
// entropy rather than the library's default.
func TestNewULID(t *testing.T) {
	prev := ulid.ULID{}
	seen := map[string]bool{}
	for range 10000 {
		s := NewULID()
		id, err := ulid.ParseStrict(s)
		if err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		if seen[s] || id.Time() < prev.Time() {
			t.Fatalf("%q after %q: not unique, or earlier", s, prev)
		}
		seen[s], prev = true, id
	}
}

// Every id carries 80 fresh random bits, also next to an id made in the same millisecond
// (review D6): with a monotonic reader the second id is the first plus a random value
// below 2^32, so its upper 48 bits of entropy repeat the first's and one observed id
// (the boot id, a Call-ID) would narrow its neighbours to 2^32 guesses.
func TestNewULIDFullEntropyWithinOneMillisecond(t *testing.T) {
	sameMS := 0
	prev := ulid.MustParseStrict(NewULID())
	for range 20000 {
		id := ulid.MustParseStrict(NewULID())
		if id.Time() == prev.Time() {
			sameMS++
			if a, b := id.Entropy(), prev.Entropy(); string(a[:6]) == string(b[:6]) {
				t.Fatalf("%s after %s in the same millisecond: upper 48 bits of entropy repeat", id, prev)
			}
		}
		prev = id
	}
	if sameMS == 0 {
		t.Fatal("no two ids in the same millisecond: the test proved nothing")
	}
}
