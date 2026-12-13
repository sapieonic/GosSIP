package core_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const modulePath = "github.com/sapieonic/gossip"

// structInfo is a struct type of the module, as written in its source.
type structInfo struct {
	pkg     string // import path
	file    string
	imports map[string]string // local name → import path
	fields  []fieldInfo
}

type fieldInfo struct {
	name     string
	exported bool
	typ      ast.Expr
}

// TestNoSecretInUnexportedField guards CRYPTO-6 (ADR 0040). fmt (%v, %+v) and
// slog.TextHandler cannot call methods on a value reached through an unexported struct
// field, so a core.Secret stored there (directly, or inside a struct, slice, array or map
// stored there) prints raw: core.Secret's Format and LogValue never run. The JSON and
// OTLP log paths skip unexported fields, so the default logs are safe, but a %+v in an
// error or a debug line would not be. This test parses every non-test Go file of the
// module and fails for any struct with such a field, unless the struct itself implements
// both fmt.Formatter (Format) and slog.LogValuer (LogValue), which replace the
// reflective printing. Pointers stop the walk: below the top level fmt prints a pointer
// as an address.
func TestNoSecretInUnexportedField(t *testing.T) {
	root := filepath.Join("..", "..")
	structs := map[string]*structInfo{} // "pkg.Type"
	methods := map[string]map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" || name == "node_modules") {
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
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		pkg := modulePath
		if rel != "." {
			pkg += "/" + filepath.ToSlash(rel)
		}
		imports := map[string]string{}
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			local := p[strings.LastIndex(p, "/")+1:]
			if im.Name != nil {
				local = im.Name.Name
			}
			imports[local] = p
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					ts, ok := sp.(*ast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						continue
					}
					si := &structInfo{pkg: pkg, file: path, imports: imports}
					for _, fl := range st.Fields.List {
						if len(fl.Names) == 0 { // embedded: promoted like an exported field only if exported
							id := embeddedName(fl.Type)
							si.fields = append(si.fields, fieldInfo{name: id, exported: ast.IsExported(id), typ: fl.Type})
							continue
						}
						for _, n := range fl.Names {
							si.fields = append(si.fields, fieldInfo{name: n.Name, exported: n.IsExported(), typ: fl.Type})
						}
					}
					structs[pkg+"."+ts.Name.Name] = si
				}
			case *ast.FuncDecl:
				if d.Recv == nil || len(d.Recv.List) != 1 {
					continue
				}
				recv := d.Recv.List[0].Type
				if s, ok := recv.(*ast.StarExpr); ok {
					recv = s.X
				}
				if id, ok := recv.(*ast.Ident); ok {
					key := pkg + "." + id.Name
					if methods[key] == nil {
						methods[key] = map[string]bool{}
					}
					methods[key][d.Name.Name] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := structs[modulePath+"/internal/control.authenticator"]; !ok {
		t.Fatal("source walk found no control.authenticator: the test no longer sees the module")
	}

	// holds reports whether a value of type e (written in si's file) holds a core.Secret
	// that fmt reaches by reflection.
	memo := map[string]bool{}
	var holds func(si *structInfo, e ast.Expr, seen map[string]bool) bool
	holdsStruct := func(key string, seen map[string]bool) bool {
		if v, ok := memo[key]; ok {
			return v
		}
		s, ok := structs[key]
		if !ok || seen[key] {
			return false
		}
		seen[key] = true
		// A struct's own Format does not help here: reached through an unexported field,
		// fmt cannot call it and prints the fields.
		res := false
		for _, f := range s.fields {
			if holds(s, f.typ, seen) {
				res = true
				break
			}
		}
		memo[key] = res
		return res
	}
	holds = func(si *structInfo, e ast.Expr, seen map[string]bool) bool {
		switch x := e.(type) {
		case *ast.Ident:
			if si.pkg == modulePath+"/internal/core" && x.Name == "Secret" {
				return true
			}
			return holdsStruct(si.pkg+"."+x.Name, seen)
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok {
				return false
			}
			p := si.imports[id.Name]
			if p == modulePath+"/internal/core" && x.Sel.Name == "Secret" {
				return true
			}
			return holdsStruct(p+"."+x.Sel.Name, seen)
		case *ast.ArrayType:
			return holds(si, x.Elt, seen)
		case *ast.MapType:
			return holds(si, x.Key, seen) || holds(si, x.Value, seen)
		case *ast.StructType:
			for _, f := range x.Fields.List {
				if holds(si, f.Type, seen) {
					return true
				}
			}
		case *ast.ParenExpr:
			return holds(si, x.X, seen)
		}
		return false // pointers, channels, funcs, interfaces, generics: not printed by value
	}

	var bad []string
	for key, s := range structs {
		m := methods[key]
		if m["Format"] && m["LogValue"] {
			continue
		}
		for _, f := range s.fields {
			if !f.exported && holds(s, f.typ, map[string]bool{}) {
				bad = append(bad, key+"."+f.name+" ("+s.file+")")
			}
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("core.Secret reachable through unexported field %s: fmt and slog text print it raw; "+
			"export the field, store a pointer, or give the struct Format and LogValue methods", b)
	}
}

func embeddedName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return embeddedName(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return embeddedName(x.X)
	}
	return ""
}
