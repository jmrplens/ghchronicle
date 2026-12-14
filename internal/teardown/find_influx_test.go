package teardown

import (
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// daysAgo is nine in the morning UTC of the day n days before today: the
// Finder questions read from the clock, so rows a test means to fall in two
// thirty-day windows are dated from it.
func daysAgo(n int) time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -n).Add(9 * time.Hour)
}

// questions is every request a fake was sent that holds what is named, its
// query string decoded so that the SQL reads as it was written.
func questions(q *requests, holding string) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []string
	for _, s := range q.seen {
		if decoded, err := url.QueryUnescape(s); err == nil {
			s = decoded
		}
		if strings.Contains(s, holding) {
			out = append(out, s)
		}
	}
	return out
}

// artifactTypes is gh_artifact's columns in the fake InfluxDB 3.
var artifactTypes = map[string]string{
	"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "artifact": "Dictionary(Int32, Utf8)",
	"owner": "Dictionary(Int32, Utf8)", "repo": "Dictionary(Int32, Utf8)", "size": "Int64",
}

// artifactRow is one artifact of o/<repo>.
func artifactRow(at time.Time, repo, artifact string) fakeRow {
	return fakeRow{at, map[string]any{
		"full_name": "o/" + repo, "owner": "o", "repo": repo, "artifact": artifact, "size": json.Number("1"),
	}}
}

var artifactTags = []string{"artifact", "full_name", "owner", "repo"}

// TestAnInfluxDB2IsNeverAskedWhichRowsAPruneRemoves: an InfluxDB 2 keeps no
// copy and cannot remove a chosen row, so every Finder question is refused
// after /ping alone, and a prune or a move of it leaves it as it was.
func TestAnInfluxDB2IsNeverAskedWhichRowsAPruneRemoves(t *testing.T) {
	t.Parallel()
	var q requests
	store := &influx{sink: influx2Ping(t, &q)}
	if _, err := store.Superseded(t.Context(), "gh_workflow_run"); !errors.Is(err, errInfluxV2) {
		t.Errorf("Superseded of an InfluxDB 2 = %v", err)
	}
	if _, _, _, err := store.Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new")); !errors.Is(err, errInfluxV2) {
		t.Errorf("Doubled of an InfluxDB 2 = %v", err)
	}
	if _, err := store.Renamed(t.Context(), time.Time{}); !errors.Is(err, errInfluxV2) {
		t.Errorf("Renamed of an InfluxDB 2 = %v", err)
	}
	dir := t.TempDir()
	_, err := store.Prune(t.Context(), PruneSpec{
		Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
		Spool: filepath.Join(dir, "state-rewrite-gh_workflow_run.lp.gz"),
	}, clearedAt)
	if !errors.Is(err, ErrUntouched) || !strings.Contains(err.Error(), "InfluxDB 2") {
		t.Errorf("a prune of an InfluxDB 2 = %v, want it refused with the store as it was", err)
	}
	spec := runsSpec
	spec.Spool = filepath.Join(dir, "state-move-gh_workflow_run.lp.gz")
	if _, err = store.Move(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Errorf("a move of an InfluxDB 2 = %v, want it refused with the store as it was", err)
	}
	for _, seen := range q.seen {
		if !strings.HasPrefix(seen, "GET /ping") {
			t.Errorf("an InfluxDB 2 was asked %.160s", seen)
		}
	}
}

// TestAnInfluxDB3ThatWillNotSayWhatItIsIsAskedNothingElse: a /ping that
// fails is no answer to which server this is, and nothing is asked or
// changed after it.
func TestAnInfluxDB3ThatWillNotSayWhatItIsIsAskedNothingElse(t *testing.T) {
	t.Parallel()
	s, sink := gatedInflux3(t, refusingEvery("/ping"))
	s.waitingThenFailed()
	store := &influx{sink: sink}
	if _, err := store.Superseded(t.Context(), "gh_workflow_run"); err == nil {
		t.Error("Superseded read a server that did not say what it is")
	}
	if _, _, _, err := store.Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new")); err == nil {
		t.Error("Doubled read a server that did not say what it is")
	}
	if _, err := store.Renamed(t.Context(), time.Time{}); err == nil {
		t.Error("Renamed read a server that did not say what it is")
	}
	_, err := store.Prune(t.Context(), PruneSpec{
		Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
		Spool: filepath.Join(t.TempDir(), "state-rewrite-gh_workflow_run.lp.gz"),
	}, clearedAt)
	if !errors.Is(err, ErrUntouched) {
		t.Errorf("a prune of a server that did not say what it is = %v", err)
	}
	for _, seen := range s.q.seen {
		if !strings.HasPrefix(seen, "GET /ping") {
			t.Errorf("a server that did not say what it is was asked %.160s", seen)
		}
	}
}

// TestAFinderAsksNothingOfATableWithoutWhatItReads: a measurement that is
// not this project's is refused before a question; a table without the
// columns a question names, or not there at all, holds nothing to find and
// is read no further, since InfluxDB 3 refuses a query naming a column a
// table lacks.
func TestAFinderAsksNothingOfATableWithoutWhatItReads(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	at := daysAgo(3)
	noAttempt := maps.Clone(runTypes)
	delete(noAttempt, "attempt")
	s.types["gh_workflow_run"] = noAttempt
	s.tables["gh_workflow_run"] = []fakeRow{{at, map[string]any{"workflow": "ci", "full_name": "o/r", "run_id": json.Number("1")}}}
	fieldName := maps.Clone(artifactTypes)
	fieldName["full_name"] = "Utf8"
	s.types["gh_artifact"] = fieldName
	s.tables["gh_artifact"] = []fakeRow{artifactRow(at, "old", "logs"), artifactRow(at, "new", "logs")}
	s.types["gh_repo_total"] = map[string]string{"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)"}
	s.tables["gh_repo_total"] = []fakeRow{{at, map[string]any{"full_name": "o/r"}}}
	store := &influx{sink: sink}
	if rows, err := store.Superseded(t.Context(), "gh_workflow_run"); err != nil || rows != nil {
		t.Errorf("Superseded of a table without attempt = %v, %v", rows, err)
	}
	if from, to, held, err := store.Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new")); err != nil ||
		from != nil || to != nil || held != 0 {
		t.Errorf("Doubled of a table whose full_name is a field = %v, %v, %d, %v", from, to, held, err)
	}
	if renamed, err := store.Renamed(t.Context(), time.Time{}); err != nil || renamed != nil {
		t.Errorf("Renamed of a store with no repo_id = %v, %v", renamed, err)
	}
	if _, _, _, err := store.Doubled(t.Context(), "repo", artifactTags, RepoNaming("o/old", "o/new")); err == nil {
		t.Error("Doubled asked about a measurement that is not this project's")
	}
	if seen := questions(&s.q, "SELECT"); len(questions(&s.q, "information_schema")) != len(seen) {
		t.Errorf("a table without the columns asked was read: %v", seen)
	}
}

// TestAFinderReadsNothingOfATableWithNoRow: a table the catalog lists that
// holds no row says so to the question of its oldest row, and is asked
// nothing more.
func TestAFinderReadsNothingOfATableWithNoRow(t *testing.T) {
	t.Parallel()
	empty, emptySink := newInflux3Store(t)
	empty.types["gh_workflow_run"] = maps.Clone(runTypes)
	empty.types["gh_artifact"] = maps.Clone(artifactTypes)
	empty.types["gh_repo_total"] = map[string]string{"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "repo_id": "Int64"}
	none := &influx{sink: emptySink}
	if rows, err := none.Superseded(t.Context(), "gh_workflow_run"); err != nil || rows != nil {
		t.Errorf("Superseded of a table with no row = %v, %v", rows, err)
	}
	if from, _, held, err := none.Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new")); err != nil ||
		from != nil || held != 0 {
		t.Errorf("Doubled of a table with no row = %v, %d, %v", from, held, err)
	}
	if renamed, err := none.Renamed(t.Context(), time.Time{}); err != nil || renamed != nil {
		t.Errorf("Renamed of a table with no row = %v, %v", renamed, err)
	}
	for _, seen := range questions(&empty.q, "SELECT") {
		if !strings.Contains(seen, "information_schema") && !strings.Contains(seen, "min(time)") {
			t.Errorf("a table with no row was asked %.160s", seen)
		}
	}
}

// TestAnAttemptOnTwoSecondsInTwoWindowsIsACandidate: each window says one
// second of an attempt, and an attempt whose two windows name two seconds
// is a candidate all the same; its rows are read in both windows and no
// other run's. A table with no conclusion column is not asked about one.
func TestAnAttemptOnTwoSecondsInTwoWindowsIsACandidate(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	types := maps.Clone(runTypes)
	delete(types, "conclusion")
	s.types["gh_workflow_run"] = types
	run := func(at time.Time, id string) fakeRow {
		return fakeRow{at, map[string]any{
			"workflow": "ci", "full_name": "o/r", "run_id": json.Number(id), "attempt": json.Number("1"),
			"duration_seconds": json.Number("60"),
		}}
	}
	s.tables["gh_workflow_run"] = []fakeRow{
		run(daysAgo(50), "303"), run(daysAgo(10), "303"), run(daysAgo(10).Add(time.Minute), "404"),
	}
	rows, err := (&influx{sink: sink}).Superseded(t.Context(), "gh_workflow_run")
	if err != nil || len(rows) != 2 {
		t.Fatalf("Superseded = %v, %v, want both rows of run 303", rows, err)
	}
	for _, r := range rows {
		if r.Columns["run_id"] != int64(303) {
			t.Errorf("Superseded read %v, which no window found on two seconds", r.Columns)
		}
	}
	reads := questions(&s.q, "SELECT * FROM")
	if len(reads) != 2 {
		t.Errorf("the rows of the candidates were read in %d questions, want one per window: %v", len(reads), reads)
	}
	for _, read := range reads {
		if !strings.Contains(read, "run_id IN (303)") {
			t.Errorf("a read of the candidates named another run: %.200s", read)
		}
	}
	for _, c := range questions(&s.q, "SELECT run_id, attempt") {
		if strings.Contains(c, "conclusion") || !strings.Contains(c, "0 AS waiting") {
			t.Errorf("a table with no conclusion column was asked %.200s", c)
		}
	}
}

// TestASupersededQuestionTheServerRefusesIsAFailure: a refused question is
// never read as a table with no candidate, which would leave the superseded
// rows in the store while the plan said none was there.
func TestASupersededQuestionTheServerRefusesIsAFailure(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate influxGate
		want string
	}{
		"the oldest row":       {refusingEvery("SELECT min(time)"), "reading the oldest row"},
		"the attempts":         {refusingNth("SELECT run_id, attempt", 1), "reading the attempts of gh_workflow_run"},
		"the rows of the runs": {refusingNth("SELECT * FROM", 1), "the server refused this one"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := gatedInflux3(t, c.gate)
			s.waitingThenFailed()
			rows, err := (&influx{sink: sink}).Superseded(t.Context(), "gh_workflow_run")
			if err == nil || !strings.Contains(err.Error(), c.want) || rows != nil {
				t.Errorf("Superseded = %v, %v, want a failure saying %q", rows, err, c.want)
			}
		})
	}
}

// TestADoubledNameIsReadOnlyOnTheDaysBothNamesHold: across two windows, only
// a day that holds rows under both names is read, a row under one name alone
// is never compared, and every row under the old name counts in what it
// holds.
func TestADoubledNameIsReadOnlyOnTheDaysBothNamesHold(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.types["gh_artifact"] = maps.Clone(artifactTypes)
	both, oldAlone, newAlone := daysAgo(40), daysAgo(5), daysAgo(3)
	s.tables["gh_artifact"] = []fakeRow{
		artifactRow(both, "old", "logs"), artifactRow(both, "new", "logs"),
		artifactRow(oldAlone, "old", "coverage"), artifactRow(newAlone, "new", "coverage"),
		artifactRow(both, "other", "logs"),
	}
	from, to, held, err := (&influx{sink: sink}).Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new"))
	if err != nil || len(from) != 1 || len(to) != 1 || held != 2 {
		t.Fatalf("Doubled = %v, %v, %d, %v, want the logs under each name and the 2 rows of o/old", from, to, held, err)
	}
	if !from[0].Time.Equal(both) || from[0].Columns["full_name"] != "o/old" || to[0].Columns["full_name"] != "o/new" {
		t.Errorf("Doubled paired %v with %v", from[0], to[0])
	}
	reads := questions(&s.q, "SELECT * FROM")
	day := both.Truncate(24 * time.Hour).Format(time.RFC3339Nano)
	if len(reads) != 1 || !strings.Contains(reads[0], day) {
		t.Errorf("the rows were read in %v, want the one day both names hold, %s", reads, day)
	}
	if n := len(questions(&s.q, "SELECT full_name, date_trunc")); n < 2 {
		t.Errorf("the days were counted in %d questions, want one per window", n)
	}
}

// TestADoubledQuestionTheServerRefusesIsAFailure: a refused count, a refused
// read and a day the server names in a way no day is written are failures,
// never no rename to prune.
func TestADoubledQuestionTheServerRefusesIsAFailure(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate influxGate
		want string
	}{
		"the oldest row": {refusingEvery("SELECT min(time)"), "reading the oldest row"},
		"the days":       {refusingNth("SELECT full_name, date_trunc", 1), "reading the days of gh_artifact under o/old and o/new"},
		"the rows":       {refusingNth("SELECT * FROM", 1), "the server refused this one"},
		"a day that is no date": {
			answeringWith("SELECT full_name, date_trunc",
				`[{"full_name":"o/old","d":"last week","n":1},{"full_name":"o/new","d":"last week","n":1}]`),
			`a day read as "last week"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := gatedInflux3(t, c.gate)
			s.types["gh_artifact"] = maps.Clone(artifactTypes)
			s.tables["gh_artifact"] = []fakeRow{artifactRow(daysAgo(2), "old", "logs"), artifactRow(daysAgo(2), "new", "logs")}
			from, to, held, err := (&influx{sink: sink}).Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new"))
			if err == nil || !strings.Contains(err.Error(), c.want) || from != nil || to != nil || held != 0 {
				t.Errorf("Doubled = %v, %v, %d, %v, want a failure saying %q", from, to, held, err, c.want)
			}
		})
	}
}

// repoTotalTypes is gh_repo_total's columns in the fake InfluxDB 3.
var repoTotalTypes = map[string]string{"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "repo_id": "Int64"}

// TestRenamesAreReadFromTheirSince: a since reads no window before it, so an
// id whose old name is older than it is no rename there, and with no since
// every row from the oldest is read.
func TestRenamesAreReadFromTheirSince(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.types["gh_repo_total"] = maps.Clone(repoTotalTypes)
	total := func(at time.Time, name, id string) fakeRow {
		return fakeRow{at, map[string]any{"full_name": name, "repo_id": json.Number(id)}}
	}
	s.tables["gh_repo_total"] = []fakeRow{
		total(daysAgo(100), "o/old", "7"), total(daysAgo(2), "o/new", "7"),
		total(daysAgo(3), "o/a", "8"), total(daysAgo(1), "o/b", "8"),
	}
	store := &influx{sink: sink}
	since := daysAgo(10)
	renamed, err := store.Renamed(t.Context(), since)
	if err != nil || len(renamed) != 1 || renamed[0].RepoID != 8 || renamed[0].Names[1].FullName != "o/b" {
		t.Fatalf("Renamed since %s = %+v, %v, want 8 alone", since, renamed, err)
	}
	for _, q := range questions(&s.q, "SELECT repo_id, full_name") {
		m := windowOf.FindStringSubmatch(q)
		from, parseErr := time.Parse(time.RFC3339Nano, m[1])
		if parseErr != nil || from.Before(since) {
			t.Errorf("a question since %s read from %s: %.200s", since, m[1], q)
		}
	}
	if n := len(questions(&s.q, "min(time)")); n != 0 {
		t.Errorf("a question with a since asked for the oldest row %d times", n)
	}
	all, err := store.Renamed(t.Context(), time.Time{})
	if err != nil || len(all) != 2 || all[0].RepoID != 7 || all[1].RepoID != 8 ||
		!all[0].Names[0].First.Equal(daysAgo(100)) {
		t.Errorf("Renamed of every row = %+v, %v, want 7 from its first row and then 8", all, err)
	}
}

// TestARenameQuestionTheServerRefusesIsAFailure: a refused question, and a
// first or last row the server dates in a way no time is written, fail the
// question rather than read as no rename.
func TestARenameQuestionTheServerRefusesIsAFailure(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate influxGate
		want string
	}{
		"the oldest row": {refusingEvery("SELECT min(time)"), "reading the oldest row"},
		"the names":      {refusingNth("SELECT repo_id, full_name", 1), "reading the names of gh_repo_total"},
		"a time that is no time": {
			answeringWith("SELECT repo_id, full_name",
				`[{"repo_id":7,"full_name":"o/x","first":"yesterday","last":"2026-12-01T00:00:00"}]`),
			`gh_repo_total: a time read as "yesterday"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := gatedInflux3(t, c.gate)
			s.types["gh_repo_total"] = maps.Clone(repoTotalTypes)
			s.tables["gh_repo_total"] = []fakeRow{{daysAgo(2), map[string]any{"full_name": "o/x", "repo_id": json.Number("7")}}}
			renamed, err := (&influx{sink: sink}).Renamed(t.Context(), time.Time{})
			if err == nil || !strings.Contains(err.Error(), c.want) || renamed != nil {
				t.Errorf("Renamed = %+v, %v, want a failure saying %q", renamed, err, c.want)
			}
		})
	}
}

// TestANumberIsReadWhicheverWayTheStoreWroteIt: a repository id comes back
// as a JSON integer from InfluxDB 3, as a float from a decoder that did not
// keep numbers, or as a string from a store that keeps it as text; anything
// else is no number.
func TestANumberIsReadWhicheverWayTheStoreWroteIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   any
		want int64
		ok   bool
	}{
		{json.Number("7"), 7, true},
		{json.Number("7.0"), 7, true},
		{json.Number("seven"), 0, false},
		{float64(9), 9, true},
		{int64(11), 11, true},
		{"13", 13, true},
		{"o/r", 0, false},
		{true, 0, false},
		{nil, 0, false},
	} {
		if got, ok := numberOf(c.in); got != c.want || ok != c.ok {
			t.Errorf("numberOf(%#v) = %d, %v, want %d, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}
