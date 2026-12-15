//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// What a prune does to the real stores, at the level of teardown: each
// Finder names, in each store, the rows of the run that waited for approval
// and then failed, the rows a renamed repository holds under both names, and
// the id stored under two names, and changes nothing; each Pruner then
// removes exactly the rows named, keeps a copy, and leaves every other row
// and value of the table, every other table and the same tables in a second
// namespace as they were. A second prune finds nothing to remove. The SQL
// file's DO block, replayed into PostgreSQL, removes what its rule names and
// passes over a rule whose column the table lacks.

const (
	pruneNamespace = "migrate15prune"
	pruneOther     = "migrate15pruneother"
	pruneSQLFile   = "migrate15prunesql"
)

// prunable is a run that waited for approval and then failed in place, a run
// that succeeded, an artifact under a repository's old and new names, one
// only under the old, the repository's id under both names, and a row of
// another measurement.
func prunable(now time.Time) []sink.Point {
	at := now.Add(-48 * time.Hour).Truncate(time.Second).Add(123 * time.Millisecond)
	run := func(when time.Time, id int64, conclusion string) sink.Point {
		return sink.Point{
			Measurement: "gh_workflow_run", Time: when,
			Tags: map[string]string{
				"owner": "o", "repo": "r", "full_name": "o/r", "workflow": "ci", "event": "pull_request",
				"conclusion": conclusion, "actor": "o",
			},
			Fields: map[string]any{"run_id": id, "attempt": int64(1), "duration_seconds": int64(60)},
		}
	}
	artifact := func(repo, name string) sink.Point {
		return sink.Point{
			Measurement: "gh_artifact", Time: at,
			Tags:   map[string]string{"owner": "o", "repo": repo, "full_name": "o/" + repo, "artifact": name},
			Fields: map[string]any{"size_bytes": int64(10)},
		}
	}
	total := func(when time.Time, repo string) sink.Point {
		return sink.Point{
			Measurement: "gh_repo_total", Time: when,
			Tags:   map[string]string{"owner": "o", "repo": repo, "full_name": "o/" + repo, "fork": "false"},
			Fields: map[string]any{"repo_id": int64(7), "stars": int64(1)},
		}
	}
	return []sink.Point{
		run(at, 101, "action_required"), run(at.Add(time.Hour), 101, "failure"), run(at.Add(2*time.Hour), 202, "success"),
		artifact("old", "logs"), artifact("new", "logs"), artifact("old", "coverage"),
		total(at, "old"), total(at.Add(time.Hour), "new"),
		{Measurement: "gh_repo", Time: at, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

// prunedHeld is what each store of a namespace holds of the three tables, one
// string so a before and an after compare in one go.
func prunedHeld(ctx context.Context, t *testing.T, s *Stack, ns string) string {
	t.Helper()
	var b strings.Builder
	for _, table := range []string{"gh_workflow_run", "gh_artifact", "gh_repo"} {
		var influx []struct {
			Time       string `json:"time"`
			Conclusion string `json:"conclusion"`
			FullName   string `json:"full_name"`
			Artifact   string `json:"artifact"`
		}
		cols := `"time", full_name`
		switch table {
		case "gh_workflow_run":
			cols += ", conclusion"
		case "gh_artifact":
			cols += ", artifact"
		}
		asideInfluxSQL(ctx, t, s, ns, `SELECT `+cols+` FROM "`+table+`" ORDER BY "time", full_name`, &influx)
		fmt.Fprintf(&b, "influxdb %s %v\n", table, influx)
		fmt.Fprintf(&b, "postgres %s %v\n", table, asidePsql(ctx, t, s, "SELECT "+cols+" FROM "+ns+"."+table+
			` ORDER BY "time", full_name`))
		fmt.Fprintf(&b, "elasticsearch %s %d\n", table, asideESCount(ctx, t, s, ns+"-"+table, ""))
	}
	return b.String()
}

func TestThePrunerRemovesOnlyTheRowsTheFinderNamed(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	points := prunable(time.Now().UTC())
	seedRuns(ctx, t, s, pruneNamespace, points)
	seedRuns(ctx, t, s, pruneOther, points)
	cfg := instantsConfig(t, s, pruneNamespace, filepath.Join(t.TempDir(), "state.json"))
	// A column PostgreSQL holds NULL in: what a tag first seen within one
	// process is, outside the key. The delete has to match it.
	if _, err := s.Psql(ctx, "ALTER TABLE "+pruneNamespace+".gh_workflow_run ADD COLUMN late_tag TEXT;"); err != nil {
		t.Fatal(err)
	}
	other := prunedHeld(ctx, t, s, pruneOther)
	before := prunedHeld(ctx, t, s, pruneNamespace)

	specs := map[string][]teardown.PruneSpec{}
	for name, f := range teardown.Finders(teardown.Clearers(cfg)) {
		specs[name] = whatAFinderNames(ctx, t, cfg, name, f)
	}
	if after := prunedHeld(ctx, t, s, pruneNamespace); after != before {
		t.Fatalf("asking the stores changed them:\nbefore %s\nafter  %s", before, after)
	}

	pruners := teardown.Pruners(teardown.Clearers(cfg))
	at := time.Now().UTC()
	for name, p := range pruners {
		for _, spec := range specs[name] {
			aside, err := p.Prune(ctx, spec, at)
			if err != nil || aside.Name == "" {
				t.Fatalf("%s: Prune %s = %+v, %v", name, spec.Measurement, aside, err)
			}
		}
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+pruneNamespace+"-*/_refresh", "", "")
	onlyTheNamedRowsWent(t, prunedHeld(ctx, t, s, pruneNamespace))
	if n := asideInfluxCount(ctx, t, s, pruneNamespace, "gh_repo"); n != 1 {
		t.Errorf("InfluxDB holds %d repository rows after the prune, want 1", n)
	}
	if got := prunedHeld(ctx, t, s, pruneOther); got != other {
		t.Errorf("the other namespace changed:\nbefore %s\nafter  %s", other, got)
	}
	again := prunedHeld(ctx, t, s, pruneNamespace)
	for name, p := range pruners {
		for _, spec := range specs[name] {
			if aside, err := p.Prune(ctx, spec, at.Add(time.Hour)); err != nil || aside.Name != "" {
				t.Errorf("%s: a second prune of %s = %+v, %v, want nothing to remove", name, spec.Measurement, aside, err)
			}
		}
	}
	if got := prunedHeld(ctx, t, s, pruneNamespace); got != again {
		t.Errorf("a second prune changed the stores:\nbefore %s\nafter  %s", again, got)
	}
}

// whatAFinderNames is the two prunes one store's Finder names: the row run
// 101 waited with, and the artifact the rename left under the old name. It
// holds the Finder to the rename it reports too.
func whatAFinderNames(ctx context.Context, t *testing.T, cfg *config.Config, name string,
	f teardown.Finder,
) []teardown.PruneSpec {
	t.Helper()
	runTags, _ := migrate.Tags("gh_workflow_run")
	artifactTags, _ := migrate.Tags("gh_artifact")
	rows, err := f.Superseded(ctx, "gh_workflow_run")
	if err != nil || len(rows) != 2 {
		t.Fatalf("%s: Superseded = %v, %v, want the two rows of run 101", name, rows, err)
	}
	tags := runTags
	if name == "postgres" {
		tags = append(slices.Clone(runTags), "late_tag")
	}
	runs := teardown.PruneSpec{
		Measurement: "gh_workflow_run", Tags: tags, Spool: cfg.RewriteFile("gh_workflow_run"),
		Steps: []string{"2.11.0/gh_workflow_run/superseded"},
	}
	for _, r := range rows {
		if r.Columns["conclusion"] == "action_required" {
			runs.Drop = append(runs.Drop, teardown.IdentityOf(r, tags))
		}
	}
	fromRows, toRows, held, err := f.Doubled(ctx, "gh_artifact", artifactTags, teardown.RepoNaming("o/old", "o/new"))
	if err != nil || len(fromRows) != 1 || len(toRows) != 1 || fromRows[0].Columns["artifact"] != "logs" || held != 2 {
		t.Fatalf("%s: Doubled = %v, %v, %d, %v, want the logs under each name and the 2 rows of o/old", name,
			fromRows, toRows, held, err)
	}
	artifacts := teardown.PruneSpec{
		Measurement: "gh_artifact", Tags: artifactTags, Spool: cfg.RewriteFile("gh_artifact"),
		Drop: []teardown.Identity{teardown.IdentityOf(fromRows[0], artifactTags)}, Steps: []string{"rename/7/o/old"},
	}
	renamed, err := f.Renamed(ctx, time.Time{})
	if err != nil || len(renamed) != 1 || renamed[0].RepoID != 7 || len(renamed[0].Names) != 2 ||
		renamed[0].Names[1].FullName != "o/new" {
		t.Errorf("%s: Renamed = %+v, %v, want 7 under o/old and then o/new", name, renamed, err)
	}
	return []teardown.PruneSpec{runs, artifacts}
}

// onlyTheNamedRowsWent: each store lost the row run 101 waited with and the
// logs under the old name, and kept the rest.
func onlyTheNamedRowsWent(t *testing.T, after string) {
	t.Helper()
	for line := range strings.SplitSeq(after, "\n") {
		if strings.HasPrefix(line, "elasticsearch ") {
			continue
		}
		if strings.Contains(line, " gh_workflow_run ") && (strings.Contains(line, "action_required") ||
			!strings.Contains(line, "failure") || !strings.Contains(line, "success")) {
			t.Errorf("after the prune %s, want the failure and the success alone", line)
		}
		if strings.Contains(line, " gh_artifact ") && (!strings.Contains(line, "o/old") ||
			!strings.Contains(line, "o/new") || strings.Count(line, "logs") != 1) {
			t.Errorf("after the prune %s, want the logs under o/new and the coverage under o/old", line)
		}
	}
	for _, want := range []string{"elasticsearch gh_workflow_run 2\n", "elasticsearch gh_artifact 2\n", "elasticsearch gh_repo 1\n"} {
		if !strings.Contains(after, want) {
			t.Errorf("after the prune the namespace holds\n%s\nwant %q", after, want)
		}
	}
}

// TestTheSQLFilesPruneRemovesWhatItsRuleNames: the DO block, replayed into a
// schema, removes the row its rule names, passes over a rule whose column the
// table lacks, and does nothing where the table is not there.
func TestTheSQLFilesPruneRemovesWhatItsRuleNames(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	seedRuns(ctx, t, s, pruneSQLFile, prunable(time.Now().UTC()))
	block, err := teardown.PruneBlock("gh_workflow_run", []string{
		`DELETE FROM "gh_workflow_run" WHERE "no_such_column" = 'x'`,
		`DELETE FROM "gh_workflow_run" o WHERE o.conclusion = 'action_required' AND EXISTS (SELECT 1 FROM ` +
			`"gh_workflow_run" n WHERE n.run_id = o.run_id AND n.attempt = o.attempt AND n."time" > o."time")`,
	})
	if err != nil {
		t.Fatal(err)
	}
	missing, err := teardown.PruneBlock("gh_no_such_table", []string{`DELETE FROM "gh_no_such_table" WHERE true`})
	if err != nil {
		t.Fatal(err)
	}
	if out, psqlErr := s.Psql(ctx, "SET search_path TO "+pruneSQLFile+";\n"+block+"\n"+missing); psqlErr != nil {
		t.Fatalf("replaying the prune: %v\n%s", psqlErr, out)
	}
	got := asidePsql(ctx, t, s, "SELECT conclusion FROM "+pruneSQLFile+`.gh_workflow_run ORDER BY "time"`)
	if !slices.Equal(got, []string{"failure", "success"}) {
		t.Errorf("after the replayed prune the table holds %v, want the failure and the success", got)
	}
}
