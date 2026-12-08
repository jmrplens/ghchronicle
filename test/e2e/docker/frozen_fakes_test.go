package docker

// Untagged, unlike every other file of this package but doc.go and
// influx_databases_test.go, so that `make test-race` runs it without Docker:
// it reads the package's source and starts nothing.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// TestEveryFakeOfTheSuiteIsFrozenAtItsInstant holds the containerised suite
// to its one clock (clock_test.go): a fake started or frozen anywhere but in
// newSuiteGitHub would resolve its fixtures at another instant, and a
// collector started with an environment other than collectorEnviron's would
// date its sweep by the wall clock, or not start at all. Either loads one
// store a day apart from another whenever a fixture's time of day falls
// between them, which is what stopped 2.9.0's release on Secret rotation.
func TestEveryFakeOfTheSuiteIsFrozenAtItsInstant(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	commands := 0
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
			commands += checkFrozen(t, fset, fn)
		}
	}
	// A floor, so that a rename of what is looked for fails here rather than
	// leaving this asking nothing.
	if commands < 4 {
		t.Fatalf("only %d runs of the collector found, so this read almost nothing", commands)
	}
}

// programs that are not the collector: the go tool that builds it, and the
// docker CLI that runs the stores.
var notTheCollector = map[string]bool{"goTool": true, "dockerBin": true}

// checkFrozen fails for every fake fn starts or freezes outside
// newSuiteGitHub, and for every collector it starts without the suite's
// environment, and says how many collectors it starts.
func checkFrozen(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl) int {
	t.Helper()
	started := map[string]token.Pos{}
	environ := map[string]bool{}
	followed := map[*ast.CallExpr]bool{}
	// Inspect visits an assignment before the call on its right, so a run
	// noteRun can follow is known by the time the call itself is reached.
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			checkFake(t, fset, fn.Name.Name, node)
			checkFollowed(t, fset, fn.Name.Name, node, followed)
		case *ast.AssignStmt:
			noteRun(node, started, environ, followed)
		}
		return true
	})
	for name, pos := range started {
		if !environ[name] {
			t.Errorf("%s: %s starts the collector as %s without setting its Env to collectorEnviron() or "+
				"collectorEnvironAt(...), so it would not date its sweep by the suite's instant",
				fset.Position(pos), fn.Name.Name, name)
		}
	}
	return len(started)
}

// checkFake fails when call, in the function named fn, starts or freezes a
// fake anywhere but in newSuiteGitHub.
func checkFake(t *testing.T, fset *token.FileSet, fn string, call *ast.CallExpr) {
	t.Helper()
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || fn == "newSuiteGitHub" {
		return
	}
	pkg, _ := sel.X.(*ast.Ident)
	switch {
	case pkg != nil && pkg.Name == "fakegh" && sel.Sel.Name == "New":
		t.Errorf("%s: %s starts a fake with fakegh.New; start it with newSuiteGitHub, which freezes it "+
			"at the suite's instant", fset.Position(call.Pos()), fn)
	case sel.Sel.Name == "FreezeAt":
		t.Errorf("%s: %s freezes a fake at an instant of its own; every fake of the suite is frozen at "+
			"suiteNow, by newSuiteGitHub", fset.Position(call.Pos()), fn)
	}
}

// checkFollowed fails for a run of the collector that is not a variable
// noteRun recorded: one whose command is used where it is made, as in
// exec.Command(binary).CombinedOutput(), or handed to a function, has an Env
// this test cannot see, so a shape it cannot follow is refused rather than
// taken as set.
func checkFollowed(t *testing.T, fset *token.FileSet, fn string, call *ast.CallExpr,
	followed map[*ast.CallExpr]bool,
) {
	t.Helper()
	if program, isExec := execProgram(call); isExec && !notTheCollector[program] && !followed[call] {
		t.Errorf("%s: %s starts the collector without assigning the command to a variable, so whether "+
			"its Env is collectorEnviron() or collectorEnvironAt(...) cannot be checked; assign it and "+
			"set Env before running it", fset.Position(call.Pos()), fn)
	}
}

// noteRun records in started each variable assign makes a run of the
// collector, in followed the call that makes it, and in environ each whose
// Env it sets to the suite's.
func noteRun(assign *ast.AssignStmt, started map[string]token.Pos, environ map[string]bool,
	followed map[*ast.CallExpr]bool,
) {
	for i, rhs := range assign.Rhs {
		if i >= len(assign.Lhs) {
			break
		}
		if program, isExec := execProgram(rhs); isExec && !notTheCollector[program] {
			if v, isIdent := assign.Lhs[i].(*ast.Ident); isIdent {
				started[v.Name] = rhs.Pos()
				followed[rhs.(*ast.CallExpr)] = true
			}
		}
		if sel, isSel := assign.Lhs[i].(*ast.SelectorExpr); isSel && sel.Sel.Name == "Env" {
			if v, isIdent := sel.X.(*ast.Ident); isIdent && suiteEnviron(rhs) {
				environ[v.Name] = true
			}
		}
	}
}

// execProgram is the program an exec.Command or exec.CommandContext call
// runs, when it is named by an identifier.
func execProgram(e ast.Expr) (string, bool) {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if pkg, isIdent := sel.X.(*ast.Ident); !isIdent || pkg.Name != "exec" {
		return "", false
	}
	arg := 0
	switch sel.Sel.Name {
	case "Command":
	case "CommandContext":
		arg = 1
	default:
		return "", false
	}
	if len(call.Args) <= arg {
		return "", true
	}
	if id, isIdent := call.Args[arg].(*ast.Ident); isIdent {
		return id.Name, true
	}
	return "", true
}

// suiteEnviron says e is a call of collectorEnviron or collectorEnvironAt.
func suiteEnviron(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && (id.Name == "collectorEnviron" || id.Name == "collectorEnvironAt")
}
