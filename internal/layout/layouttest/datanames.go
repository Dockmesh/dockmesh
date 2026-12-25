// Package layouttest finds the names Dockmesh gives its files and
// directories in a data directory, so tests can hold the uninstallers
// against them.
package layouttest

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Name is a constant name joined to a data directory in the source.
type Name struct{ Value, Pos string }

// DataNames returns every constant name the packages below dirs put directly
// into a directory isBase accepts, as filepath.Join(<base>, name, …), and the
// value of every constant called …DirName. isBase gets the source text of the
// expression.
func DataNames(t testing.TB, isBase func(expr string) bool, dirs ...string) []Name {
	t.Helper()
	fset := token.NewFileSet()
	files := map[string][]*ast.File{} // by package name
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			files[f.Name.Name] = append(files[f.Name.Name], f)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	var out []Name
	consts := map[string]string{} // by package name + "." + constant name
	for pkg, pkgFiles := range files {
		for _, f := range pkgFiles {
			for _, d := range f.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.CONST {
					continue
				}
				for _, s := range g.Specs {
					v := s.(*ast.ValueSpec)
					for i, id := range v.Names {
						if i >= len(v.Values) {
							continue
						}
						if val, ok := literal(v.Values[i]); ok {
							consts[pkg+"."+id.Name] = val
							if strings.HasSuffix(id.Name, "DirName") {
								out = append(out, Name{val, fset.Position(id.Pos()).String()})
							}
						}
					}
				}
			}
		}
	}

	for pkg, pkgFiles := range files {
		for _, f := range pkgFiles {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 || text(fset, call.Fun) != "filepath.Join" || !isBase(text(fset, call.Args[0])) {
					return true
				}
				val, known := literal(call.Args[1])
				if !known {
					name := text(fset, call.Args[1])
					if !strings.Contains(name, ".") {
						name = pkg + "." + name
					}
					val, known = consts[name]
				}
				if known {
					out = append(out, Name{val, fset.Position(call.Pos()).String()})
				}
				return true
			})
		}
	}
	return out
}

func literal(e ast.Expr) (string, bool) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(l.Value)
	return v, err == nil
}

func text(fset *token.FileSet, e ast.Expr) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, e)
	return b.String()
}
