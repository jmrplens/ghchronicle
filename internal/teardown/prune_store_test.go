package teardown

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// listOf is a condition of a question that names a column's values with IN.
var listOf = regexp.MustCompile(`"?([a-z_]+)"? IN \(([^)]*)\)`)

// inList says whether a row is one every IN of a question names.
func inList(q string, r fakeRow) bool {
	for _, m := range listOf.FindAllStringSubmatch(q, -1) {
		held := fmt.Sprint(r.cols[m[1]])
		named := false
		for v := range strings.SplitSeq(m[2], ", ") {
			if strings.Trim(v, "'") == held {
				named = true
			}
		}
		if !named {
			return false
		}
	}
	return true
}

// found answers the questions a Finder asks of InfluxDB 3, grouped as the
// server groups them.
func (s *influx3Store) found(q string, rows []fakeRow) []map[string]any {
	type group struct {
		key     []any
		lo, hi  time.Time
		waiting int
		n       int
	}
	groups := map[string]*group{}
	var order []string
	add := func(key []any, at time.Time, waiting bool) {
		k := fmt.Sprint(key...)
		g := groups[k]
		if g == nil {
			g = &group{key: key, lo: at, hi: at}
			groups[k] = g
			order = append(order, k)
		}
		if at.Before(g.lo) {
			g.lo = at
		}
		if at.After(g.hi) {
			g.hi = at
		}
		g.n++
		if waiting {
			g.waiting = 1
		}
	}
	for _, r := range rows {
		switch {
		case strings.HasPrefix(q, "SELECT run_id, attempt"):
			if r.cols["run_id"] != nil {
				add([]any{r.cols["run_id"], r.cols["attempt"]}, r.at.Truncate(time.Second), r.cols["conclusion"] == "action_required")
			}
		case strings.HasPrefix(q, "SELECT full_name, date_trunc"):
			if inList(q, r) {
				add([]any{r.cols["full_name"], r.at.Format(time.DateOnly) + "T00:00:00"}, r.at, false)
			}
		default:
			if r.cols["repo_id"] != nil {
				add([]any{r.cols["repo_id"], r.cols["full_name"]}, r.at, false)
			}
		}
	}
	const stamp = "2006-01-02T15:04:05.999999999"
	out := []map[string]any{}
	for _, k := range order {
		g := groups[k]
		switch {
		case strings.HasPrefix(q, "SELECT run_id, attempt"):
			out = append(out, map[string]any{
				"run_id": json.Number(fmt.Sprint(g.key[0])), "attempt": json.Number(fmt.Sprint(g.key[1])),
				"lo": g.lo.Format(stamp), "hi": g.hi.Format(stamp), "waiting": g.waiting,
			})
		case strings.HasPrefix(q, "SELECT full_name, date_trunc"):
			out = append(out, map[string]any{"full_name": g.key[0], "d": g.key[1], "n": g.n})
		default:
			out = append(out, map[string]any{
				"repo_id": json.Number(fmt.Sprint(g.key[0])), "full_name": g.key[1],
				"first": g.lo.Format(stamp), "last": g.hi.Format(stamp),
			})
		}
	}
	return out
}

// runTypes is gh_workflow_run's columns in the fake InfluxDB 3.
var runTypes = map[string]string{
	"time": "Timestamp(ns)", "workflow": "Dictionary(Int32, Utf8)", "full_name": "Dictionary(Int32, Utf8)",
	"conclusion": "Dictionary(Int32, Utf8)", "run_id": "Int64", "attempt": "Int64", "duration_seconds": "Int64",
}

// waitingThenFailed fills the store with a run that waited for approval and
// then failed in place, a run that succeeded, and a table of something else.
func (s *influx3Store) waitingThenFailed() {
	s.types["gh_workflow_run"] = maps.Clone(runTypes)
	asked := time.Date(2026, 10, 16, 9, 0, 0, 123000, time.UTC)
	run := func(at time.Time, id, attempt int64, conclusion string, lasted int64) fakeRow {
		return fakeRow{at, map[string]any{
			"workflow": "ci", "full_name": "o/r", "conclusion": conclusion, "run_id": json.Number(strconv.FormatInt(id, 10)),
			"attempt": json.Number(strconv.FormatInt(attempt, 10)), "duration_seconds": json.Number(strconv.FormatInt(lasted, 10)),
		}}
	}
	s.tables["gh_workflow_run"] = []fakeRow{
		run(asked, 101, 1, "action_required", 0),
		run(asked.Add(time.Hour), 101, 1, "failure", 3600),
		run(asked.Add(24*time.Hour), 202, 1, "success", 58),
	}
	s.types["gh_repo"] = map[string]string{"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "stars": "Int64"}
	s.tables["gh_repo"] = []fakeRow{{asked, map[string]any{"full_name": "o/r", "stars": json.Number("3")}}}
}

// waitingRow is the identity of the row waitingThenFailed's first run waited
// with.
func waitingRow() Identity {
	return Identity{
		Time: time.Date(2026, 10, 16, 9, 0, 0, 123000, time.UTC),
		Tags: map[string]string{"workflow": "ci", "full_name": "o/r", "conclusion": "action_required"},
	}
}

var runTags = []string{"conclusion", "full_name", "workflow"}

// heldRows is every row of a table as one string per row, its instant and
// each column, so that two reads compare value by value.
func heldRows(s *influx3Store, table string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.tables[table] {
		var cols []string
		for _, k := range slices.Sorted(maps.Keys(r.cols)) {
			cols = append(cols, k+"="+fmt.Sprint(r.cols[k]))
		}
		out = append(out, r.at.Format(time.RFC3339Nano)+" "+strings.Join(cols, ","))
	}
	slices.Sort(out)
	return out
}

// TestAPruneTouchesNothingElse: of InfluxDB 3, the row named and nothing else
// goes; every other row of the table comes back with every value it had, the
// other table is not written to or set aside, and the spool goes once every
// day is back. A second prune of the same row finds nothing and changes
// nothing.
func TestAPruneTouchesNothingElse(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	before := heldRows(s, "gh_workflow_run")
	repo := heldRows(s, "gh_repo")
	spec := PruneSpec{
		Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
		Spool: filepath.Join(t.TempDir(), "state-rewrite-gh_workflow_run.lp.gz"), Steps: []string{"2.11.0/gh_workflow_run/superseded"},
	}
	store := &influx{sink: sink}
	aside, err := store.Prune(t.Context(), spec, clearedAt)
	if err != nil || !aside.ByServer || !strings.HasPrefix(aside.Name, "gh_workflow_run-") {
		t.Fatalf("Prune = %+v, %v", aside, err)
	}
	after := heldRows(s, "gh_workflow_run")
	if want := before[1:]; !slices.Equal(after, want) {
		t.Errorf("after the prune the table holds\n%s\nwant\n%s", strings.Join(after, "\n"), strings.Join(want, "\n"))
	}
	if got := heldRows(s, "gh_repo"); !slices.Equal(got, repo) {
		t.Errorf("the other table holds %v after the prune, want %v", got, repo)
	}
	for _, c := range s.q.changes() {
		if c != "DELETE /api/v3/configure/table?db=github&table=gh_workflow_run" &&
			!strings.HasPrefix(c, "POST /api/v2/write?bucket=github&org=o&precision=ns gh_workflow_run,") {
			t.Errorf("the prune sent %.160s", c)
		}
	}
	if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spool is still there after a prune that ended: %v", err)
	}
	changed := len(s.q.changes())
	again, err := store.Prune(t.Context(), spec, clearedAt.Add(time.Hour))
	if err != nil || again.Name != "" || len(s.q.changes()) != changed {
		t.Errorf("a second prune = %+v, %v, and sent %v", again, err, s.q.changes()[changed:])
	}
}

// TestATableWithNothingToDropIsNeverSpooled: a prune whose rows the table
// does not hold, or that names none, reads the days it names and nothing
// more, and neither spools nor sets anything aside.
func TestATableWithNothingToDropIsNeverSpooled(t *testing.T) {
	t.Parallel()
	gone := waitingRow()
	gone.Tags["conclusion"] = "skipped"
	for name, drop := range map[string][]Identity{"absent": {gone}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := newInflux3Store(t)
			s.waitingThenFailed()
			spec := PruneSpec{
				Measurement: "gh_workflow_run", Tags: runTags, Drop: drop,
				Spool: filepath.Join(t.TempDir(), "state-rewrite-gh_workflow_run.lp.gz"),
			}
			aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
			if err != nil || aside.Name != "" {
				t.Errorf("Prune = %+v, %v", aside, err)
			}
			if c := s.q.changes(); len(c) > 0 {
				t.Errorf("a prune with nothing to drop sent %v", c)
			}
			for _, seen := range s.q.seen {
				if strings.Contains(seen, "date_trunc") {
					t.Errorf("a prune with nothing to drop counted the table: %.160s", seen)
				}
			}
			if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a prune with nothing to drop left a spool: %v", err)
			}
		})
	}
}

// TestAnIdentityThatNamesTwoRowsIsRefused: a table that holds a tag the
// prune does not name, one a release dropped, can hold two rows an identity
// names, and nothing is changed rather than both removed.
func TestAnIdentityThatNamesTwoRowsIsRefused(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	s.types["gh_workflow_run"]["is_old"] = "Dictionary(Int32, Utf8)"
	twin := s.tables["gh_workflow_run"][0]
	twin.cols = maps.Clone(twin.cols)
	twin.cols["is_old"] = "true"
	s.tables["gh_workflow_run"] = append(s.tables["gh_workflow_run"], twin)
	spec := PruneSpec{
		Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
		Spool: filepath.Join(t.TempDir(), "state-rewrite-gh_workflow_run.lp.gz"),
	}
	aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if !errors.Is(err, ErrUntouched) || aside.Name != "" {
		t.Errorf("Prune = %+v, %v, want it refused with the store as it was", aside, err)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("a refused prune sent %v", c)
	}
}

// TestAnInfluxRewriteResumes: a prune cut short after the table was set
// aside, before any write and after half its rows were written, keeps its
// spool with the steps it applies; the next prune writes that spool back,
// whatever it is handed now, says so with the steps the spool recorded, and
// every kept row is in the table once and the row removed is not.
func TestAnInfluxRewriteResumes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		failWrite int
		extra     int
	}{
		"killed after the table was set aside": {failWrite: 1},
		"killed after half the rows":           {failWrite: 2, extra: replayBatch + 10},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := newInflux3Store(t)
			s.waitingThenFailed()
			for n := range c.extra {
				s.tables["gh_workflow_run"] = append(s.tables["gh_workflow_run"], fakeRow{
					time.Date(2026, 10, 17+n%2, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second),
					map[string]any{
						"workflow": "ci", "full_name": "o/r", "conclusion": "success",
						"run_id": json.Number(strconv.Itoa(1000 + n)), "attempt": json.Number("1"),
					},
				})
			}
			before := heldRows(s, "gh_workflow_run")
			s.failWrite = c.failWrite
			spec := PruneSpec{
				Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
				Spool: filepath.Join(t.TempDir(), "state-rewrite-gh_workflow_run.lp.gz"),
				Steps: []string{"2.11.0/gh_workflow_run/superseded", "rename/1/o/old"},
			}
			store := &influx{sink: sink}
			aside, err := store.Prune(t.Context(), spec, clearedAt)
			if err == nil || errors.Is(err, ErrUntouched) || aside.Name == "" {
				t.Fatalf("a prune whose write was refused = %+v, %v", aside, err)
			}
			st, err := readSpoolState(spec.Spool, spec.Measurement)
			if err != nil || !slices.Equal(st.Steps, spec.Steps) || st.ClearSent.IsZero() || len(st.Drop) != 1 {
				t.Fatalf("the spool's state = %+v, %v, want the steps it applies and the row it removes", st, err)
			}
			later := spec
			later.Steps = []string{"rename/2/o/other"}
			later.Drop = nil
			_, err = store.Prune(t.Context(), later, clearedAt.Add(time.Hour))
			var resumed *ResumedError
			if !errors.As(err, &resumed) || !slices.Equal(resumed.Steps, spec.Steps) {
				t.Fatalf("the resumed prune = %v, want it to say it applied %v", err, spec.Steps)
			}
			if got, want := heldRows(s, "gh_workflow_run"), before[1:]; !slices.Equal(got, want) {
				t.Errorf("after the resumed prune the table holds %d rows, want the %d kept, each once", len(got), len(want))
			}
			if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the spool is still there after the prune ended: %v", err)
			}
		})
	}
}

// TestAPruneKilledBeforeItsDeleteAppliesNothing: a run killed after the
// spool's state recorded ClearSent and before the delete reached the server
// left the table whole. The next prune writes the spool back into it, which
// removes nothing, and says its steps were not applied rather than applied;
// the prune after that, which reads the whole table, removes the row. A state
// that names steps and no rows cannot say what it removed, and says the same.
func TestAPruneKilledBeforeItsDeleteAppliesNothing(t *testing.T) {
	t.Parallel()
	steps := []string{"2.11.0/gh_workflow_run/superseded"}
	for name, named := range map[string]bool{"the state names its rows": true, "the state names none": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := newInflux3Store(t)
			s.waitingThenFailed()
			before := heldRows(s, "gh_workflow_run")
			spec := PruneSpec{
				Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
				Spool: filepath.Join(t.TempDir(), "state-rewrite-gh_workflow_run.lp.gz"), Steps: steps,
			}
			store := &influx{sink: sink}
			killedBeforeDelete(t, store, spec, named)
			later := spec
			later.Steps = []string{"rename/2/o/other"}
			_, err := store.Prune(t.Context(), later, clearedAt)
			var resumed *ResumedError
			if !errors.As(err, &resumed) || len(resumed.Steps) > 0 || !slices.Equal(resumed.Unapplied, steps) {
				t.Fatalf("the resumed prune = %#v, want it to say it applied nothing of %v", err, steps)
			}
			if named && resumed.Left != 1 {
				t.Errorf("the resumed prune says %d rows are left, want the one it was to remove", resumed.Left)
			}
			if got := heldRows(s, "gh_workflow_run"); !slices.Equal(got, before) {
				t.Errorf("after the resumed prune the table holds\n%s\nwant every row it held\n%s",
					strings.Join(got, "\n"), strings.Join(before, "\n"))
			}
			if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the spool is still there once it was written back: %v", err)
			}
			if _, err = store.Prune(t.Context(), spec, clearedAt.Add(time.Hour)); err != nil {
				t.Fatalf("the prune after it = %v", err)
			}
			if got, want := heldRows(s, "gh_workflow_run"), before[1:]; !slices.Equal(got, want) {
				t.Errorf("after the prune that read the whole table it holds %v, want %v", got, want)
			}
		})
	}
}

// killedBeforeDelete leaves what rewriteLive leaves when the process ends
// right after it saved ClearSent: the spool of every kept row and its state,
// with the steps and, when named, the rows the prune removes, and the table
// as it was.
func killedBeforeDelete(t *testing.T, store *influx, spec PruneSpec, named bool) {
	t.Helper()
	drops := newDropSet(spec)
	st, err := store.spool(t.Context(), rewrite{
		measurement: spec.Measurement, spool: spec.Spool,
		lines: func(types map[string]string, rows []Row) ([]string, error) {
			return keptLines(spec.Measurement, types, rows, drops.names)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Steps = spec.Steps
	if named {
		st.DropTags = spec.Tags
		for _, id := range spec.Drop {
			st.Drop = append(st.Drop, spooledIdentity{Time: id.Time, Tags: id.Tags})
		}
	}
	st.ClearSent = time.Now().UTC()
	if err = st.save(spec.Spool); err != nil {
		t.Fatal(err)
	}
}

// TestARewriteWaitsForTheOtherKind: a move and a prune of one table spool to
// two files beside the state file, and neither reads the table while the
// other has set it aside and not written it back.
func TestARewriteWaitsForTheOtherKind(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{StateFile: filepath.Join(t.TempDir(), "state.json")}
	move, prune := cfg.MoveFile("gh_workflow_run"), cfg.RewriteFile("gh_workflow_run")
	reshape := cfg.ReshapeFile("gh_workflow_run")
	for spool, want := range map[string][]string{move: {prune, reshape}, prune: {move, reshape}, reshape: {move, prune}} {
		if got := siblingSpools(spool, "gh_workflow_run"); !slices.Equal(got, want) {
			t.Fatalf("the spools beside %s are %v, want %v", spool, got, want)
		}
	}
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	st := &spoolState{Measurement: "gh_workflow_run", Rows: 3, ClearSent: clearedAt}
	if err := writeDurably(move, func(f io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.save(move); err != nil {
		t.Fatal(err)
	}
	store := &influx{sink: sink}
	_, err := store.Prune(t.Context(), PruneSpec{
		Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()}, Spool: prune,
	}, clearedAt)
	if !errors.Is(err, ErrUntouched) || !strings.Contains(err.Error(), move) {
		t.Errorf("a prune beside an unfinished move = %v, want it refused naming %s", err, move)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("the refused prune sent %v", c)
	}
}

// TestAPruneDryRunChangesNothing: every question a Finder asks InfluxDB 3 is
// a read, and the answers name what the store holds: the run that waited and
// then failed, the rows under both names of a rename, and the id stored
// under two names.
func TestAPruneDryRunChangesNothing(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	at := time.Date(2026, 11, 28, 1, 45, 19, 0, time.UTC)
	s.types["gh_repo_total"] = map[string]string{"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "repo_id": "Int64"}
	s.tables["gh_repo_total"] = []fakeRow{
		{at, map[string]any{"full_name": "o/old", "repo_id": json.Number("7")}},
		{at.Add(48 * time.Hour), map[string]any{"full_name": "o/new", "repo_id": json.Number("7")}},
		{at, map[string]any{"full_name": "o/other", "repo_id": json.Number("8")}},
	}
	s.types["gh_artifact"] = map[string]string{
		"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "artifact": "Dictionary(Int32, Utf8)",
		"owner": "Dictionary(Int32, Utf8)", "repo": "Dictionary(Int32, Utf8)", "size": "Int64",
	}
	art := func(at time.Time, repo, artifact string) fakeRow {
		return fakeRow{at, map[string]any{"full_name": "o/" + repo, "owner": "o", "repo": repo, "artifact": artifact, "size": json.Number("1")}}
	}
	s.tables["gh_artifact"] = []fakeRow{
		art(at, "old", "logs"), art(at, "new", "logs"), art(at, "old", "coverage"), art(at.Add(time.Hour), "new", "coverage"),
	}
	store := &influx{sink: sink}
	rows, err := store.Superseded(t.Context(), "gh_workflow_run")
	if err != nil || len(rows) != 2 || rows[0].Columns["run_id"] != int64(101) || rows[1].Columns["run_id"] != int64(101) {
		t.Errorf("Superseded = %v, %v, want the two rows of run 101", rows, err)
	}
	fromRows, toRows, held, err := store.Doubled(t.Context(), "gh_artifact",
		[]string{"artifact", "full_name", "owner", "repo"}, RepoNaming("o/old", "o/new"))
	if err != nil || len(fromRows) != 1 || len(toRows) != 1 || fromRows[0].Columns["artifact"] != "logs" ||
		toRows[0].Columns["full_name"] != "o/new" || held != 2 {
		t.Errorf("Doubled = %v, %v, %d, %v, want the logs of each name and the 2 rows of o/old", fromRows, toRows,
			held, err)
	}
	renamed, err := store.Renamed(t.Context(), time.Time{})
	if err != nil || len(renamed) != 1 || renamed[0].RepoID != 7 || len(renamed[0].Names) != 2 ||
		renamed[0].Names[1].FullName != "o/new" || !slices.Equal(renamed[0].In, []string{"gh_repo_total"}) {
		t.Errorf("Renamed = %+v, %v, want 7 under o/old and then o/new", renamed, err)
	}
	if _, err = store.Superseded(t.Context(), "gh_artifact"); err == nil {
		t.Error("a measurement with no candidate read was read")
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("a Finder sent %v", c)
	}
}

// TestPruneBlock: the prune written into the SQL file is one DO block that
// does nothing without the table, runs each rule in a block a missing column
// ends alone, and refuses a rule that names another table.
func TestPruneBlock(t *testing.T) {
	t.Parallel()
	rename := `DELETE FROM "gh_star_day" o WHERE o.full_name = 'o/old' AND EXISTS (SELECT 1 FROM "gh_star_day" n ` +
		`WHERE n.full_name = 'o/new' AND n."time" = o."time" AND n."x" IS NOT DISTINCT FROM o."x")`
	block, err := PruneBlock("gh_star_day", []string{rename, `DELETE FROM "gh_star_day" WHERE "stars" < 0`})
	if err != nil {
		t.Fatal(err)
	}
	want := "DO $ghchronicle_prune$\nBEGIN\n" +
		"IF to_regclass('\"gh_star_day\"') IS NULL THEN RETURN; END IF;\n" +
		"BEGIN\n" + rename + ";\nEXCEPTION WHEN undefined_column THEN NULL;\nEND;\n" +
		"BEGIN\nDELETE FROM \"gh_star_day\" WHERE \"stars\" < 0;\nEXCEPTION WHEN undefined_column THEN NULL;\nEND;\n" +
		"END\n$ghchronicle_prune$;"
	if block != want {
		t.Errorf("PruneBlock =\n%s\nwant\n%s", block, want)
	}
	// What a rule of the superseded runs and a rename of a repository named
	// with two hyphens look like: a subquery of the same table, a list of
	// columns, a comment marker inside a literal.
	for _, taken := range []string{
		`DELETE FROM "gh_workflow_run" WHERE run_id IN (SELECT run_id FROM "gh_workflow_run" WHERE conclusion = 'action_required' ` +
			`UNION SELECT run_id FROM "gh_workflow_run" GROUP BY run_id, attempt HAVING count(DISTINCT date_trunc('second', "time")) > 1)`,
		`DELETE FROM "gh_workflow_run" o USING "gh_workflow_run" AS n WHERE n.run_id = o.run_id AND n."x" IS DISTINCT FROM o."x"`,
		`DELETE FROM "gh_workflow_run" WHERE full_name = 'o/a--b' OR full_name = 'o/a/*b'`,
	} {
		if _, err = PruneBlock("gh_workflow_run", []string{taken}); err != nil {
			t.Errorf("PruneBlock refused %s: %v", taken, err)
		}
	}
	for _, refused := range []string{
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM "gh_repo")`,
		`DELETE FROM "gh_star_day" o USING gh_repo r WHERE true`,
		`DELETE FROM "gh_star_day" WHERE true; DROP TABLE "gh_repo"`,
		`DELETE FROM "gh_repo" WHERE true`,
		// A second table in a list, and one a comment stands between a
		// keyword and: PostgreSQL reads /**/ as white space.
		`DELETE FROM "gh_star_day" USING "gh_star_day" a, gh_repo b WHERE a.stars = b.stars`,
		`DELETE FROM "gh_star_day" USING "gh_star_day", "gh_repo" WHERE true`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM/**/gh_repo)`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM "gh_star_day" a, "gh_repo" b)`,
		"DELETE FROM \"gh_star_day\" WHERE full_name IN (SELECT full_name FROM --\n gh_repo)",
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM "public"."gh_repo")`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM "gh_star_day"."x")`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT n FROM (SELECT full_name AS n FROM "gh_star_day") s, "gh_repo" r)`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM "gh_star_day" JOIN "gh_repo" USING (full_name))`,
		`DELETE FROM "gh_star_day" WHERE EXISTS (SELECT DISTINCT FROM gh_repo)`,
		`DELETE FROM "gh_star_day" USING "gh_star_day" AS a (x, y), "gh_repo" WHERE true`,
		`DELETE FROM "gh_star_day" USING "gh_star_day" TABLESAMPLE SYSTEM (10), "gh_repo" WHERE true`,
		// What would end the DO block's quoting, or hide a name behind an
		// escape, and a literal left open.
		`DELETE FROM "gh_star_day" WHERE full_name = '$ghchronicle_prune$'`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM U&"gh_r!0065po" UESCAPE '!')`,
		`DELETE FROM "gh_star_day" WHERE full_name = E'\'' OR full_name IN (SELECT full_name FROM gh_repo) OR '' = ''`,
		`DELETE FROM "gh_star_day" WHERE full_name = 'o/r`,
	} {
		if _, err = PruneBlock("gh_star_day", []string{refused}); err == nil {
			t.Errorf("PruneBlock took %s", refused)
		}
	}
	if block, err = PruneBlock("gh_star_day", nil); block != "" || err != nil {
		t.Errorf("a prune with no rule = %q, %v", block, err)
	}
}

// TestAPostgresDeleteMatchesANullTag: each row is deleted by its instant and
// every tag it is held to with IS NOT DISTINCT FROM, so a tag the row lacks
// is NULL and matches a NULL column, a tag holding the empty string matches
// the empty string, and an identity naming a value of a column the table
// does not have names no row there.
func TestAPostgresDeleteMatchesANullTag(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 5, 23, 28, 55, 838385000, time.UTC)
	spec := PruneSpec{Measurement: "gh_workflow_run", Tags: []string{"conclusion", "full_name", "workflow"}, Drop: []Identity{
		{Time: at, Tags: map[string]string{"full_name": "o/r", "conclusion": ""}},
		{Time: at, Tags: map[string]string{"full_name": "o/r", "conclusion": "", "dropped_tag": "x"}},
		{Time: at, Tags: map[string]string{"full_name": "o/r", "conclusion": ""}},
	}}
	cols := map[string]bool{"time": true, "full_name": true, "conclusion": true, "workflow": true}
	drops := pgDrops(spec, newDropSet(spec), cols)
	if len(drops) != 1 {
		t.Fatalf("pgDrops = %+v, want one delete: the same identity twice is one, and a column the table lacks names nothing", drops)
	}
	wantWhere := `"time" = $1 AND "conclusion" IS NOT DISTINCT FROM $2 AND "full_name" IS NOT DISTINCT FROM $3 ` +
		`AND "workflow" IS NOT DISTINCT FROM $4`
	if drops[0].where != wantWhere || len(drops[0].args) != 4 || drops[0].args[1] != "" ||
		drops[0].args[2] != "o/r" || drops[0].args[3] != nil || !drops[0].args[0].(time.Time).Equal(at) {
		t.Errorf("the delete is %s with %v, want %s with the empty string, the name and NULL", drops[0].where,
			drops[0].args, wantWhere)
	}
}

// TestElasticsearchDeletesTheIDItRead: the index is cloned first, then the
// document is deleted by the _id it was read with, and nothing else; a row
// named without one is refused before anything is changed.
func TestElasticsearchDeletesTheIDItRead(t *testing.T) {
	t.Parallel()
	es := &elasticDocs{blocked: map[string]bool{}, indices: map[string]map[string]map[string]any{
		"ghchronicle-gh_workflow_run": {
			"read-a": {"@timestamp": "2026-10-16T09:00:00.123Z", "conclusion": "action_required", "run_id": json.Number("101")},
			"read-b": {"@timestamp": "2026-10-16T10:00:00.123Z", "conclusion": "failure", "run_id": json.Number("101")},
		},
		"ghchronicle-gh_repo": {"c": {"@timestamp": "2026-11-14T10:00:00Z", "stars": json.Number("3")}},
	}}
	store := &elastic{sink: es.serve(t)}
	id := waitingRow()
	unread := PruneSpec{Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{id}}
	if _, err := store.Prune(t.Context(), unread, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Errorf("a prune of a row read without its _id = %v, want it refused", err)
	}
	id.ID = "read-a"
	aside, err := store.Prune(t.Context(), PruneSpec{Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{id}}, clearedAt)
	if err != nil || aside.Name != "ghchronicle-gh_workflow_run-20260929t101010" {
		t.Fatalf("Prune = %+v, %v", aside, err)
	}
	if index := es.indices["ghchronicle-gh_workflow_run"]; len(index) != 1 || index["read-b"] == nil {
		t.Errorf("after the prune the index holds %v, want read-b alone", slices.Collect(maps.Keys(index)))
	}
	if len(es.indices[aside.Name]) != 2 || len(es.indices["ghchronicle-gh_repo"]) != 1 {
		t.Errorf("the copy holds %d documents and the other index %d", len(es.indices[aside.Name]),
			len(es.indices["ghchronicle-gh_repo"]))
	}
	var order []string
	for _, c := range es.q.changes() {
		switch {
		case strings.Contains(c, `"delete"`):
			order = append(order, "delete")
			if strings.Count(c, `"_id"`) != 1 || !strings.Contains(c, `"_id":"read-a"`) {
				t.Errorf("the prune deleted %.200s, want read-a alone", c)
			}
		case strings.Contains(c, "_clone/"):
			order = append(order, "clone")
		}
		if strings.Contains(c, "gh_repo") {
			t.Errorf("the prune reached another index: %.160s", c)
		}
	}
	if !slices.Equal(order, []string{"clone", "delete"}) {
		t.Errorf("the prune cloned and deleted in the order %v", order)
	}
}

// TestTheRenamesAStoreHoldsAreOrderedByTheirNewestRow: the last name of an id
// is the one its newest row carries, an id under one name is no rename, and
// a measurement holding the id under two names is said.
func TestTheRenamesAStoreHoldsAreOrderedByTheirNewestRow(t *testing.T) {
	t.Parallel()
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	r := newRenamedIDs()
	r.add("gh_repo_total", 7, "o/new", day(6), day(8))
	r.add("gh_repo_total", 7, "o/old", day(1), day(6))
	r.add("gh_star_given", 7, "o/old", day(2), day(3))
	r.add("gh_star_given", 9, "x/y", day(2), day(3))
	r.add("gh_star_given", 0, "x/unknown", day(2), day(3))
	got := r.result()
	if len(got) != 1 || got[0].RepoID != 7 || got[0].Names[0].FullName != "o/old" || got[0].Names[1].FullName != "o/new" ||
		!got[0].Names[0].First.Equal(day(1)) || !slices.Equal(got[0].In, []string{"gh_repo_total"}) {
		t.Errorf("result = %+v", got)
	}
}
