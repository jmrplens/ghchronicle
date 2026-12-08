package docker

// Untagged, like frozen_fakes_test.go and for the same reason: it reads the
// package's source and starts nothing, so `make test-race` runs it.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// TestEveryPrivateInfluxDatabaseIsDropped holds each test that names a
// database of its own after the suite's (s.InfluxDatabase plus a suffix) to
// dropping it when it ends. InfluxDB 3 Core refuses a sixth database, the
// suite's own stays for the whole run and every migration test holds two at
// once, so one private database left behind is all it takes for a later
// migration test's first write to be refused (dropInfluxDatabaseAtEnd).
func TestEveryPrivateInfluxDatabaseIsDropped(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	named := 0
	for _, name := range files {
		file, parseErr := parser.ParseFile(fset, name, nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			at, drops := privateDatabases(fn.Body)
			named += len(at)
			if len(at) > 0 && !drops {
				t.Errorf("%s: %s names a database of its own and never calls dropInfluxDatabaseAtEnd, "+
					"so it holds one of InfluxDB 3 Core's five for the rest of the run",
					fset.Position(at[0]), fn.Name.Name)
			}
		}
	}
	// The three that exist today: the archived repository, the second sweep
	// and the column that changes kind. Fewer means the shape looked for
	// changed and this would pass reading nothing.
	if named < 3 {
		t.Fatalf("only %d private databases found, so this read almost nothing", named)
	}
}

// privateDatabases says where body names a database as s.InfluxDatabase plus
// a string literal, and whether it calls dropInfluxDatabaseAtEnd.
func privateDatabases(body *ast.BlockStmt) ([]token.Pos, bool) {
	var at []token.Pos
	drops := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			sel, isSel := node.X.(*ast.SelectorExpr)
			lit, isLit := node.Y.(*ast.BasicLit)
			if node.Op == token.ADD && isSel && sel.Sel.Name == "InfluxDatabase" &&
				isLit && lit.Kind == token.STRING {
				at = append(at, node.Pos())
			}
		case *ast.CallExpr:
			if id, isIdent := node.Fun.(*ast.Ident); isIdent && id.Name == "dropInfluxDatabaseAtEnd" {
				drops = true
			}
		}
		return true
	})
	return at, drops
}
