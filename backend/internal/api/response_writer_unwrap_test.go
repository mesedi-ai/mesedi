package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every type that wraps http.ResponseWriter must have an Unwrap method.
// Without one, http.ResponseController cannot reach the connection, so
// the upload speed floor cannot set its read deadline and a stalled
// upload is never cut off. Two wrappers lacked it and the floor's unit
// tests, which ran without them, passed; only the live suite showed it
// (18 December 2026). This reads every non-test source file of the
// backend, so a wrapper added anywhere later is held to the same rule.
func TestEveryResponseWriterWrapperUnwraps(t *testing.T) {
	root := filepath.Join("..", "..")
	wrappers := map[string]string{} // "pkgdir.Type" -> file
	unwraps := map[string]bool{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if name := info.Name(); name == "node_modules" || name == ".venv" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			return perr
		}
		dir := filepath.Dir(path)
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						continue
					}
					for _, field := range st.Fields.List {
						sel, ok := field.Type.(*ast.SelectorExpr)
						if ok && len(field.Names) == 0 && sel.Sel.Name == "ResponseWriter" {
							if x, ok := sel.X.(*ast.Ident); ok && x.Name == "http" {
								wrappers[dir+"."+ts.Name.Name] = path
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil || d.Name.Name != "Unwrap" || len(d.Recv.List) != 1 {
					continue
				}
				recv := d.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if id, ok := recv.(*ast.Ident); ok {
					unwraps[dir+"."+id.Name] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(wrappers) < 2 {
		t.Fatalf("found only %d response writer wrappers; the scan is not reading the backend", len(wrappers))
	}
	for key, file := range wrappers {
		if !unwraps[key] {
			t.Errorf("%s wraps http.ResponseWriter without an Unwrap method (%s): the upload speed floor cannot set its deadline through it",
				key[strings.LastIndex(key, ".")+1:], file)
		}
	}
}
