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

const modulePath = "github.com/sapieonic/gossip"

// forEachProdGoFile parses every non-test Go file of the module and calls fn with its
// path, its package's import path and its syntax tree. It skips test files and the
// directories that hold no module code: dot-directories (such as .claude/worktrees, whole
// copies of the repository), testdata, bin, vendor and node_modules.
func forEachProdGoFile(t *testing.T, fn func(path, pkg string, f *ast.File)) {
	t.Helper()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			switch {
			case path == root:
			case strings.HasPrefix(name, "."), name == "testdata", name == "bin", name == "vendor", name == "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		pkg := modulePath
		if rel != "." {
			pkg += "/" + filepath.ToSlash(rel)
		}
		fn(path, pkg, f)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
