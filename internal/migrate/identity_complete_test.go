package migrate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// collectDir is the collectors' own source, the one authority on what
// measurements are written.
const collectDir = "../collect"

// TestIdentityHoldsEveryMeasurementACollectorWrites: identity.json is the
// list a renamed repository's rows are looked for in (Named) and the tag
// keys each is compared by (Tags), so a measurement it lacks is one no
// rename is ever looked for in. Up to 2.11.0 it was made from a sweep of the
// suites' own account, which writes no gh_repo_created,
// gh_contribution_day_repo, gh_repo_archived, gh_issue_event or gh_key, and
// production kept nine rows of a renamed repository under both names after
// -migrate -yes recorded the rename removed. The sweep adds what that account
// lacks (fakegh.EveryMeasurement); this fails the day a collector writes a
// measurement the sweep does not reach.
func TestIdentityHoldsEveryMeasurementACollectorWrites(t *testing.T) {
	t.Parallel()
	written := measurementsInCollectors(t)
	for _, m := range written {
		if _, ok := Tags(m); !ok {
			t.Errorf("internal/collect writes %s and identity.json does not hold it, so a rename is never looked "+
				"for in it and no change of its tags is ever seen: make a sweep of the fake write it, in "+
				"fakegh.EveryMeasurement when the suites' own account has none, and run go test ./internal/migrate "+
				"-run TestEveryChangeOfIdentityIsRegistered -update", m)
		}
	}
	for _, m := range slices.Sorted(maps.Keys(identity())) {
		if !slices.Contains(written, m) {
			t.Errorf("identity.json holds %s, which no collector writes any more", m)
		}
	}
}

// TestNamedIsEveryMeasurementWithARepositoryName holds the list a rename is
// looked for in to what it says, counted from the file: the 85 measurements
// that carry full_name, the four that 2.11.0's first list lacked among them.
func TestNamedIsEveryMeasurementWithARepositoryName(t *testing.T) {
	t.Parallel()
	named := Named()
	for m, tags := range identity() {
		if slices.Contains(tags, "full_name") != slices.Contains(named, m) {
			t.Errorf("%s has the tags %v and Named says %v", m, tags, slices.Contains(named, m))
		}
	}
	for _, m := range []string{"gh_repo_created", "gh_contribution_day_repo", "gh_repo_archived", "gh_issue_event"} {
		if !slices.Contains(named, m) {
			t.Errorf("a rename is not looked for in %s, which production found doubled", m)
		}
	}
}

// measurementsInCollectors is every measurement name written as a literal in
// internal/collect, sorted.
func measurementsInCollectors(t *testing.T) []string {
	t.Helper()
	found := map[string]bool{}
	fset := token.NewFileSet()
	walkErr := filepath.WalkDir(collectDir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := filepath.Base(path)
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			if key, isIdent := kv.Key.(*ast.Ident); !isIdent || key.Name != "Measurement" {
				return true
			}
			lit, isLit := kv.Value.(*ast.BasicLit)
			if !isLit || lit.Kind != token.STRING {
				// A name built at run time would leave this test blind
				// without failing it.
				pos := fset.Position(kv.Pos())
				t.Errorf("%s:%d writes a measurement whose name is not a literal", filepath.Base(pos.Filename),
					pos.Line)
				return true
			}
			if v, unquoteErr := strconv.Unquote(lit.Value); unquoteErr == nil {
				found[v] = true
			}
			return true
		})
		return nil
	})
	if walkErr != nil {
		t.Fatalf("cannot read %s: %v", collectDir, walkErr)
	}
	if len(found) == 0 {
		t.Fatalf("no measurement found in %s, so this test proves nothing", collectDir)
	}
	return slices.Sorted(maps.Keys(found))
}
