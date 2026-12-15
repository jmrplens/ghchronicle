package migrate

import (
	"bytes"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// missedAtFirst is the four measurements with a full_name tag that the list
// a rename was looked for in lacked until 2.11.0 was released, because the
// sweep identity.json was made from never wrote them. Production found nine
// rows of jmrplens/cxxward under both names in two of them, gh_repo_created
// and gh_contribution_day_repo, after -migrate -yes recorded the rename
// removed.
var missedAtFirst = []string{"gh_contribution_day_repo", "gh_issue_event", "gh_repo_archived", "gh_repo_created"}

// addedSince is the measurements with a full_name tag that releases after
// 2.11.0 added, which no record of those builds names either. A measurement
// added later is not in relisted, so leaving it out of such a record must
// change nothing.
var addedSince = []string{"gh_contributor", "gh_pages", "gh_secret_scanning_alert_item", "gh_tag"}

// lookedAtFirst is every measurement with a full_name tag but those four and
// the ones added since: the 81 a record made by a build that lacked them
// settled.
func lookedAtFirst() []string {
	return slices.DeleteFunc(Named(), func(m string) bool {
		return slices.Contains(missedAtFirst, m) || slices.Contains(addedSince, m)
	})
}

// missedDoubles is what production held of the rename in the two of the four
// that had rows: the day of the repository's creation and its commit days,
// under both names.
func missedDoubles() map[string]map[string][]teardown.Row {
	created := time.Date(2025, 11, 28, 1, 45, 19, 0, time.UTC)
	day := renamedAt.Truncate(24 * time.Hour)
	repoCreated := func(name string) teardown.Row {
		return namedRow(created, name, map[string]any{"fork": "false", "user": "jmrplens", "created": int64(1)})
	}
	commitDay := func(name string, at time.Time) teardown.Row {
		return namedRow(at, name, map[string]any{
			"own": "true", "private": "false", "user": "jmrplens",
			"commits": int64(3),
		})
	}
	return map[string]map[string][]teardown.Row{
		"gh_repo_created": {oldName: {repoCreated(oldName)}, newName: {repoCreated(newName)}},
		"gh_contribution_day_repo": {
			oldName: {commitDay(oldName, day.AddDate(0, 0, -2)), commitDay(oldName, day.AddDate(0, 0, -1))},
			newName: {
				commitDay(newName, day.AddDate(0, 0, -2)), commitDay(newName, day.AddDate(0, 0, -1)),
				commitDay(newName, day.AddDate(0, 0, 1)),
			},
		},
	}
}

// TestAStartSaysARenameRecordedBeforeAMeasurementWasListed: a start trusts a
// record of a rename removed only in the measurements it names. One made by a
// build whose list lacked four is warned of, naming them, and so is one that
// names no measurement at all, which every record 2.11.0 made before its
// release is; a start still counts nothing, and a record naming every
// measurement is settled.
func TestAStartSaysARenameRecordedBeforeAMeasurementWasListed(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.TrustRecord, in.Resolve = true, nil
	key := renameKeyOf()
	in.State.Stores["influxdb"].MarkRenamed(key, lookedAtFirst(), renamedAt)
	in.State.Stores["postgres"].Renames = map[string]time.Time{key: renamedAt}
	in.State.Stores["elasticsearch"].MarkRenamed(key, Named(), renamedAt)
	in.State.Stores["sql"].MarkRenamed(key, lookedAtFirst(), renamedAt)
	p := Make(t.Context(), in)

	// Counted and not written out: every measurement a release adds with a
	// full_name is one more the record names, 81 when 2.11.0 shipped.
	first := len(lookedAtFirst())
	influx := renameOf(t, p, "influxdb")
	if influx.Status != Pending || influx.Recorded || !slices.Equal(influx.Unsettled, missedAtFirst) ||
		!strings.Contains(influx.Evidence, fmt.Sprintf("removed on 2026-12-06 in %d measurements with a full_name tag, and ", first)+
			"gh_contribution_day_repo, gh_issue_event, gh_repo_archived, gh_repo_created were not among them") {
		t.Errorf("the rename settled in %d is %s, unsettled %v: %s", first, influx.Status, influx.Unsettled, influx.Evidence)
	}
	if pg := renameOf(t, p, "postgres"); pg.Status != Pending || !slices.Equal(pg.Unsettled, missedAtFirst) ||
		!strings.Contains(pg.Evidence, "without the measurements they were looked for in, as only builds of "+
			"2.11.0 before its release recorded it, whose list lacked gh_contribution_day_repo, gh_issue_event, "+
			"gh_repo_archived, gh_repo_created, which are looked at now") {
		t.Errorf("the rename recorded with no list is %s, unsettled %v: %s", pg.Status, pg.Unsettled, pg.Evidence)
	}
	if es := renameOf(t, p, "elasticsearch"); es.Status != Applied || !es.Recorded {
		t.Errorf("the rename settled in every measurement is %s: %s", es.Status, es.Evidence)
	}
	sql := renameOf(t, p, "sql")
	if sql.Status != Pending || !slices.Equal(sql.In, missedAtFirst) ||
		!strings.Contains(sql.Action, "for each of the 4 measurements with a full_name tag") {
		t.Errorf("the SQL file settled in %d is %s, in %v: %s", first, sql.Status, sql.In, sql.Action)
	}
	for _, name := range []string{"influxdb", "postgres", "elasticsearch"} {
		if asked := stores[name].doubledAsked; len(asked) > 0 {
			t.Errorf("a start counted %v in %s", asked, name)
		}
	}

	var log bytes.Buffer
	Start{
		Plan: p, Auto: true, State: in.State, Now: in.Now, DryRun: "ghchronicle -migrate",
		Apply: "ghchronicle -migrate -yes", Log: slog.New(slog.NewTextHandler(&log, nil)),
	}.Decide(t.Context())
	if got := linesOf(log.String(), "level=WARN", "sink=influxdb ",
		`msg="repository renamed: the old name's rows were not looked for in every measurement"`,
		`unchecked="gh_contribution_day_repo, gh_issue_event, gh_repo_archived, gh_repo_created"`); len(got) != 1 {
		t.Errorf("the start does not name the four in influxdb once:\n%s", log.String())
	}
	if got := linesOf(log.String(), "level=WARN", "sink=elasticsearch "); len(got) != 0 {
		t.Errorf("a rename settled everywhere is warned of:\n%s", log.String())
	}
}

// TestMigrateYesRemovesWhatAnEarlierRemovalNeverLookedAt is production's
// case: the record says the rename was removed, and the store still holds
// the old name's rows under the new one in gh_repo_created and
// gh_contribution_day_repo. -migrate counts every measurement whatever the
// record says, -migrate -yes removes those three rows and settles the record
// in every measurement, and a start trusts it from then on.
func TestMigrateYesRemovesWhatAnEarlierRemovalNeverLookedAt(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].doubled = missedDoubles()
	key := renameKeyOf()
	in.State.Stores["influxdb"].MarkRenamed(key, lookedAtFirst(), renamedAt)
	store := &renameStore{fakeStore: stores["influxdb"]}
	in.Inspectors[0] = store

	ri := renameOf(t, Make(t.Context(), in), "influxdb")
	if ri.Status != Pending || !maps.Equal(ri.Doubled, map[string]int{"gh_contribution_day_repo": 2, "gh_repo_created": 1}) ||
		len(stores["influxdb"].doubledAsked) != len(Named()) ||
		!strings.HasPrefix(ri.Evidence, "3 rows of "+oldName+" are also stored under "+newName) ||
		!strings.Contains(ri.Evidence, "were not among them") {
		t.Fatalf("the rename is %s with %v after %d counted: %s", ri.Status, ri.Doubled,
			len(stores["influxdb"].doubledAsked), ri.Evidence)
	}

	when := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool { return c.Store != "influxdb" || c.Rename == nil })
	done, err := a.Apply(t.Context(), chosen)
	if err != nil || len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	var pruned []string
	for _, s := range store.specs {
		pruned = append(pruned, s.Measurement)
	}
	if !slices.Equal(pruned, []string{"gh_contribution_day_repo", "gh_repo_created"}) {
		t.Errorf("the store was handed %v, want the two that hold rows under both names", pruned)
	}
	rec := in.State.Stores["influxdb"]
	if !rec.Renames[key].Equal(when) || !slices.Equal(rec.RenamedIn[key], Named()) {
		t.Errorf("the rename is recorded at %v in %d measurements, want %v in all %d", rec.Renames[key],
			len(rec.RenamedIn[key]), when, len(Named()))
	}

	in.TrustRecord, in.Resolve = true, nil
	if again := renameOf(t, Make(t.Context(), in), "influxdb"); again.Status != Applied || !again.Recorded {
		t.Errorf("a start after the removal finds the rename %s: %s", again.Status, again.Evidence)
	}
}

// TestTheSQLFileIsHandedOnlyWhatItsRecordNeverNamed: a store that cannot be
// asked is handed a block for each measurement its record does not name, and
// once handed them, its record names every measurement.
func TestTheSQLFileIsHandedOnlyWhatItsRecordNeverNamed(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	key := renameKeyOf()
	in.State.Stores["sql"].MarkRenamed(key, lookedAtFirst(), renamedAt)
	d := &dropRecorder{}
	when := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"sql": Dropping{Sink: d, Path: "points.sql"}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool { return c.Store != "sql" || c.Rename == nil })
	done, err := a.Apply(t.Context(), chosen)
	if err != nil || len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	if len(d.statements) != len(missedAtFirst) {
		t.Fatalf("the file was written %d blocks, want one for each of the %d its record never named",
			len(d.statements), len(missedAtFirst))
	}
	for i, m := range missedAtFirst {
		if !strings.Contains(d.statements[i], `DELETE FROM "`+m+`" o`) {
			t.Errorf("block %d is not %s's:\n%s", i, m, d.statements[i])
		}
	}
	if did := done.Results[0].Outcome.Did; !strings.Contains(did, "a DO block for each of the 4 measurements") {
		t.Errorf("the report says %q", did)
	}
	if rec := in.State.Stores["sql"]; !slices.Equal(rec.RenamedIn[key], Named()) || !rec.Renames[key].Equal(when) {
		t.Errorf("the SQL file's record is %v in %d measurements", rec.Renames[key], len(rec.RenamedIn[key]))
	}
	if again := renameOf(t, Make(t.Context(), in), "sql"); again.Status != Applied {
		t.Errorf("the SQL file handed every block is %s: %s", again.Status, again.Evidence)
	}
}

// TestTheSQLFileRecordedWithNoListIsHandedTheFourAndSettled: a SQL file
// whose record names no measurement, as the first builds left every record,
// already holds their blocks for every measurement but the four, which
// replay with the file. It is handed those four, and its record then names
// every measurement, so it is not handed anything again.
func TestTheSQLFileRecordedWithNoListIsHandedTheFourAndSettled(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	key := renameKeyOf()
	in.State.Stores["sql"].Renames = map[string]time.Time{key: renamedAt}
	d := &dropRecorder{}
	when := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"sql": Dropping{Sink: d, Path: "points.sql"}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool { return c.Store != "sql" || c.Rename == nil })
	done, err := a.Apply(t.Context(), chosen)
	if err != nil || len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	if len(d.statements) != len(missedAtFirst) {
		t.Errorf("the file was written %d blocks, want one for each of the %d the first builds never looked in",
			len(d.statements), len(missedAtFirst))
	}
	if rec := in.State.Stores["sql"]; !slices.Equal(rec.RenamedIn[key], Named()) {
		t.Errorf("the SQL file's record names %d measurements, want all %d", len(rec.RenamedIn[key]), len(Named()))
	}
	if again := renameOf(t, Make(t.Context(), in), "sql"); again.Status != Applied {
		t.Errorf("the SQL file handed the four is %s: %s", again.Status, again.Evidence)
	}
}

// TestMigrateYesSettlesAnEarlierRemovalFoundClean: a store whose record names
// no measurement, counted clean by -migrate in every one, is settled in all
// of them by -migrate -yes, keeping the date the rows were removed on, so
// that a start stops warning of it.
func TestMigrateYesSettlesAnEarlierRemovalFoundClean(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	key := renameKeyOf()
	in.State.Stores["postgres"].Renames = map[string]time.Time{key: renamedAt}
	p := Make(t.Context(), in)
	ri := renameOf(t, p, "postgres")
	if ri.Status != Applied || !ri.Counted || !strings.Contains(ri.Evidence, "no row both names hold is left in") {
		t.Fatalf("postgres, clean and recorded with no list, is %s: %s", ri.Status, ri.Evidence)
	}
	p.SettleRenames(in.State, in.Now)
	rec := in.State.Stores["postgres"]
	if !rec.Renames[key].Equal(renamedAt) || !slices.Equal(rec.RenamedIn[key], Named()) {
		t.Errorf("postgres is recorded at %v in %d measurements, want %v in all %d", rec.Renames[key],
			len(rec.RenamedIn[key]), renamedAt, len(Named()))
	}
	in.TrustRecord, in.Resolve = true, nil
	if again := renameOf(t, Make(t.Context(), in), "postgres"); again.Status != Applied || !again.Recorded {
		t.Errorf("a start after it finds postgres %s: %s", again.Status, again.Evidence)
	}
	if _, ok := in.State.Stores["influxdb"].RenamedIn[key]; ok {
		t.Errorf("influxdb, still holding the doubles, is settled: %+v", in.State.Stores["influxdb"])
	}
}

// TestARenameRecordNamesEveryMeasurementItIsSettledIn: what -migrate -yes
// records of a rename it found nothing of names the measurements it counted.
func TestARenameRecordNamesEveryMeasurementItIsSettledIn(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	p := Make(t.Context(), in)
	p.SettleRenames(in.State, in.Now)
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	if got := in.State.Stores["postgres"].RenamedIn[key]; !slices.Equal(got, Named()) {
		t.Errorf("postgres is settled in %v, want all %d measurements with a full_name tag", got, len(Named()))
	}
}

// TestAMeasurementListedAfterARemovalReopensNothing: a record that names
// every measurement the first builds missed is settled, whatever else it
// lacks. That is what every record looks like to a later release that adds a
// measurement with a full_name tag, whose rows are written under the name
// GitHub answers with then and so hold nothing of a name given up before:
// a start trusts it without a warning, and a store that cannot be asked is
// handed no block.
func TestAMeasurementListedAfterARemovalReopensNothing(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	in.TrustRecord, in.Resolve = true, nil
	key := renameKeyOf()
	lacking := slices.DeleteFunc(Named(), func(m string) bool { return m == "gh_star_day" })
	stores := []string{"influxdb", "postgres", "elasticsearch", "sql", "telegraf"}
	for _, name := range stores {
		in.State.Stores[name].MarkRenamed(key, lacking, renamedAt)
	}
	p := Make(t.Context(), in)
	for _, name := range stores {
		if ri := renameOf(t, p, name); ri.Status != Applied || !ri.Recorded || len(ri.Unsettled) > 0 {
			t.Errorf("%s, recorded in every measurement but one a later release could add, is %s, unsettled %v: %s",
				name, ri.Status, ri.Unsettled, ri.Evidence)
		}
	}
	var log bytes.Buffer
	Start{
		Plan: p, Auto: true, State: in.State, Now: in.Now, DryRun: "ghchronicle -migrate",
		Apply: "ghchronicle -migrate -yes", Log: slog.New(slog.NewTextHandler(&log, nil)),
	}.Decide(t.Context())
	if got := linesOf(log.String(), "level=WARN", "repository renamed"); len(got) != 0 {
		t.Errorf("a settled rename is warned of:\n%s", log.String())
	}
}

// TestRelistedIsWhatTheFirstBuildsMissed pins the list a recorded removal is
// looked for again in: the four the sweep did not write up to 2.11.0's
// release, each still written with a full_name tag.
func TestRelistedIsWhatTheFirstBuildsMissed(t *testing.T) {
	t.Parallel()
	if !slices.Equal(relisted, missedAtFirst) {
		t.Errorf("relisted is %v, want %v", relisted, missedAtFirst)
	}
	for _, m := range relisted {
		if !slices.Contains(Named(), m) {
			t.Errorf("%s is relisted and has no full_name tag in identity.json", m)
		}
	}
}
