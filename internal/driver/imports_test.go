package driver

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// engineImports maps an engine library's import path prefix to the only
// directory allowed to import it. Add a line when a driver is added.
var engineImports = map[string]string{
	"github.com/jackc/": "internal/driver/postgres",
}

// TestEngineLibrariesStayInTheirDriver enforces the modularity rule that the
// core never imports a database library directly.
func TestEngineLibrariesStayInTheirDriver(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", "bin", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		checked++
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			for prefix, allowed := range engineImports {
				if strings.HasPrefix(p, prefix) && !strings.HasPrefix(rel, allowed+"/") {
					t.Errorf("%s imports %s; only %s may", rel, p, allowed)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 5 {
		t.Fatalf("only %d Go files checked; is the repository root right?", checked)
	}
}
