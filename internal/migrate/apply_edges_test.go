package migrate

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// pruningStore is a store that is asked and prunes, each pass answered as
// answer says: a copy kept by the server or by ghchronicle, none, or an
// error. Nil answer keeps a copy the way InfluxDB 3 does.
type pruningStore struct {
	*fakeStore
	fakeClearer
	answer func(spec teardown.PruneSpec, at time.Time) (teardown.Aside, error)
	specs  []teardown.PruneSpec
}

func (p *pruningStore) Name() string { return p.fakeStore.name }

func (p *pruningStore) Prune(_ context.Context, spec teardown.PruneSpec, at time.Time) (teardown.Aside, error) {
	p.specs = append(p.specs, spec)
	if p.answer != nil {
		return p.answer(spec, at)
	}
	return teardown.Aside{Name: spec.Measurement + "-copy", Measurement: spec.Measurement, At: at, ByServer: true}, nil
}

// applyAt is the instant every -migrate -yes here is dated by.
var applyAt = time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)

// applyingIn is -migrate -yes over InfluxDB, whose store is store and whose
// state file and configuration are in's, with the log kept.
func applyingIn(in Input, store teardown.Clearer) (Applying, *bytes.Buffer) {
	var log bytes.Buffer
	return Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return applyAt }}},
		Now:      func() time.Time { return applyAt }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}, &log
}

// registryEntry is the entry of the registry with that ID.
func registryEntry(t *testing.T, id string) Migration {
	t.Helper()
	m, ok := registered(id)
	if !ok {
		t.Fatalf("the registry has no %s", id)
	}
	return m
}

// pruneChosen is the prune of runs chosen in InfluxDB.
func pruneChosen(t *testing.T, in Input) Chosen {
	t.Helper()
	return Chosen{
		Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination,
		Item: Item{Migration: registryEntry(t, runsPruned), Status: Pending},
	}
}

// renameChosen is the rename every test here is about, chosen in InfluxDB as
// a plan found it, with what it counted there.
func renameChosen(in Input, doubled map[string]int) Chosen {
	return Chosen{
		Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination,
		Rename: &RenameItem{
			Rename: run.Rename{RepoID: renameID, From: oldName, To: newName}, Status: Pending, Doubled: doubled,
		},
	}
}

// TestWhatTheStoreCannotReadAgainFailsAlone: the rows a prune or a rename
// removes are read again from the store when they are applied, and a store
// that fails that read fails that item alone, untouched, recorded nowhere,
// and said; so does a rule this build does not have.
func TestWhatTheStoreCannotReadAgainFailsAlone(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	store := &pruningStore{fakeStore: stores["influxdb"]}
	store.supersededErr = errors.New("query timed out")
	store.doubledErr = errors.New("query timed out")
	a, log := applyingIn(in, store)
	unknown := pruneChosen(t, in)
	unknown.Item.Migration.ID, unknown.Item.Migration.Rule = "2.99.0/gh_workflow_run/unknown", "unknown"
	done, err := a.Apply(t.Context(), []Chosen{
		pruneChosen(t, in), renameChosen(in, map[string]int{"gh_commit": 2}), unknown,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.specs) != 0 {
		t.Errorf("the store was handed %d passes", len(store.specs))
	}
	if len(done.Results) != 3 {
		t.Fatalf("results %+v", done.Results)
	}
	for _, r := range done.Results {
		if !errors.Is(r.Err, teardown.ErrUntouched) {
			t.Errorf("%s: %v, want a failure that left the store untouched", r.Label(), r.Err)
		}
	}
	rec := a.State.Stores["influxdb"]
	if _, ok := rec.Applied[runsPruned]; ok || len(rec.Renames) != 0 {
		t.Errorf("a failure was recorded: %+v", rec)
	}
	for _, want := range [][]string{
		{"level=ERROR", `msg="migration failed"`, "migration=" + runsPruned, "reading which rows of gh_workflow_run"},
		{"level=ERROR", `msg="rename failed"`, "from=" + oldName, "reading the rows of gh_commit"},
		{"level=ERROR", `msg="migration failed"`, `this build has no rule \"unknown\"`},
	} {
		if len(linesOf(log.String(), want...)) != 1 {
			t.Errorf("the log does not say %v once:\n%s", want, log.String())
		}
	}
}

// TestAStoppedApplyTouchesNoTableItWouldRewrite: once -migrate -yes is
// stopped, every prune, rename and rewrite still to come fails as stopped,
// each said the way its kind is said, and the store is handed nothing.
func TestAStoppedApplyTouchesNoTableItWouldRewrite(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	store := &pruningStore{fakeStore: stores["influxdb"]}
	a, log := applyingIn(in, store)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rewrite := Chosen{Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination, Rewrite: "gh_commit"}
	done, _ := a.Apply(ctx, []Chosen{pruneChosen(t, in), renameChosen(in, map[string]int{"gh_commit": 2}), rewrite})
	if len(store.specs) != 0 || len(done.Results) != 3 {
		t.Fatalf("handed %d passes, results %+v", len(store.specs), done.Results)
	}
	var labels []string
	for _, r := range done.Results {
		if !errors.Is(r.Err, context.Canceled) {
			t.Errorf("%s ended %v", r.Label(), r.Err)
		}
		labels = append(labels, r.Label())
	}
	if want := []string{
		runsPruned, "rename " + oldName + " to " + newName + " (id 1475026730)",
		"the rewrite of gh_commit left unfinished",
	}; !slices.Equal(labels, want) {
		t.Errorf("the report names %q, want %q", labels, want)
	}
	for _, msg := range []string{`msg="migration failed"`, `msg="rename failed"`, `msg="rewrite not written back"`} {
		if len(linesOf(log.String(), "level=ERROR", msg, "context canceled")) != 1 {
			t.Errorf("the log does not say %s once:\n%s", msg, log.String())
		}
	}
}

// TestARenameWithNothingLeftIsRecordedAndSaysSo: a rename whose doubles a
// store no longer holds when it is applied, removed by hand or never written
// again, is recorded done there, in a record made for the store if the state
// file had none, and says nothing was removed.
func TestARenameWithNothingLeftIsRecordedAndSaysSo(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].doubled = nil
	destination := in.State.Stores["influxdb"].Destination
	c := renameChosen(in, map[string]int{"gh_commit": 2})
	delete(in.State.Stores, "influxdb")
	store := &pruningStore{fakeStore: stores["influxdb"]}
	a, _ := applyingIn(in, store)
	done, err := a.Apply(t.Context(), []Chosen{c})
	if err != nil || len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	if want := "no row of " + oldName + " was also stored under " + newName + " any more, so nothing was removed"; done.Results[0].Outcome.Did != want {
		t.Errorf("the report says %q", done.Results[0].Outcome.Did)
	}
	if len(store.specs) != 0 {
		t.Errorf("a table was rewritten for nothing: %v", store.specs)
	}
	rec := a.State.Stores["influxdb"]
	if rec == nil || rec.Destination != destination || !rec.Renames[renameKeyOf()].Equal(applyAt) {
		t.Errorf("the record is %+v", rec)
	}
}

// TestAStateFileThatWillNotSaveIsSaidAfterEachPass: a removal the state file
// could not record is said, for the table and for the rename, and the
// removal itself stands.
func TestAStateFileThatWillNotSaveIsSaidAfterEachPass(t *testing.T) {
	t.Parallel()
	a, chosen, _, log := applyingRename(t, "")
	a.Save = func() error { return errors.New("no space left on device") }
	done, _ := a.Apply(t.Context(), chosen)
	if len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Fatalf("applied %+v", done.Results)
	}
	if got := linesOf(log.String(), "level=ERROR", `msg="migration not recorded: the state file was not saved"`,
		"no space left on device"); len(got) != 2 {
		t.Errorf("each table's pass does not say it went unrecorded:\n%s", log.String())
	}
	if got := linesOf(log.String(), "level=ERROR", `msg="rename not recorded: the state file was not saved"`,
		"rename="+renameKeyOf()); len(got) != 1 {
		t.Errorf("the rename does not say it went unrecorded:\n%s", log.String())
	}
}

// TestACarryAppliedInAnotherStoreDoesNotReleaseARename: whether the change a
// rename waits for is applied is the record of the store the sink points at,
// never of the one it pointed at before.
func TestACarryAppliedInAnotherStoreDoesNotReleaseARename(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	store := &pruningStore{fakeStore: stores["influxdb"]}
	a, _ := applyingIn(in, store)
	a.Rows = map[string]teardown.RowReader{"influxdb": &fakeRows{name: "influxdb"}}
	rec := in.State.Stores["influxdb"]
	rec.MarkApplied(alerts, renamedAt)
	c := renameChosen(in, map[string]int{"gh_commit": 2})
	c.Rename.Carries = []string{alerts}
	c.Destination = "http://elsewhere:8181/github"
	rec.Destination = "http://another:8181/github"
	done, _ := a.Apply(t.Context(), []Chosen{c})
	if len(store.specs) != 0 || len(done.Results) != 1 || !errors.Is(done.Results[0].Err, teardown.ErrUntouched) ||
		!strings.Contains(done.Results[0].Err.Error(), "the change of gh_dependabot_alert_item is pending in influxdb") {
		t.Errorf("handed %v, ended %+v", store.specs, done.Results)
	}
}

// TestAStoreOwingACarryPrunesAfterTheRefill: in a store whose refill writes a
// copy back, a prune waits for the refill with the renames, and a rename
// whose plan counted nothing reads the carried table once it is written back.
func TestAStoreOwingACarryPrunesAfterTheRefill(t *testing.T) {
	t.Parallel()
	const table = "gh_dependabot_alert_item"
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].superseded = map[string][]teardown.Row{"gh_workflow_run": {closedRow, closedTrue}}
	store := &pruningStore{fakeStore: stores["influxdb"]}
	a, _ := applyingIn(in, store)
	a.Rows = map[string]teardown.RowReader{"influxdb": &fakeRows{name: "influxdb"}}
	in.State.Stores["influxdb"].OweRefill(alerts, table, []string{"security"}, time.Time{})
	passesAtRefill := -1
	a.Refill = func(context.Context, RefillWalk) error {
		passesAtRefill = len(store.specs)
		alert := func(name string) teardown.Row {
			return namedRow(renamedAt.Add(-48*time.Hour), name, map[string]any{"number": "7", "severity": "high"})
		}
		store.doubled[table] = map[string][]teardown.Row{oldName: {alert(oldName)}, newName: {alert(newName)}}
		return nil
	}
	done, err := a.Apply(t.Context(), []Chosen{pruneChosen(t, in), renameChosen(in, nil)})
	if err != nil {
		t.Fatal(err)
	}
	var handed []string
	for _, s := range store.specs {
		handed = append(handed, s.Measurement)
	}
	if passesAtRefill != 0 || !slices.Equal(handed, []string{table, "gh_workflow_run"}) {
		t.Errorf("%d passes before the refill, then %v", passesAtRefill, handed)
	}
	for _, r := range done.Results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Label(), r.Err)
		}
	}
	if !slices.Contains(store.doubledAsked, table) {
		t.Errorf("the carried table was not counted again: %v", store.doubledAsked)
	}
}

// TestARewriteLeftUnfinishedIsReportedByWhatItsPassFound: a table a rewrite
// left set aside is written back by its pass, which reports what the spool's
// steps came to; a pass that fails leaves it unwritten and says so, and one
// that found no spool says there was nothing left.
func TestARewriteLeftUnfinishedIsReportedByWhatItsPassFound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		answer error
		did    string
		failed bool
	}{
		{
			name: "resumed",
			answer: &teardown.ResumedError{
				Measurement: "gh_workflow_run", Steps: []string{runsPruned},
				Unapplied: []string{"rename/7/o/old"}, Left: 3,
			},
			did: "wrote back every row its spool held, which applied " + runsPruned + ", into a table it had not " +
				"set aside, which still holds 3 of the rows it was to remove, so rename/7/o/old is pending still",
		},
		{name: "failed", answer: errors.New("write refused"), failed: true},
		{name: "none", did: "nothing was left to write back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in, stores, _ := renameInput(t, nil)
			store := &pruningStore{fakeStore: stores["influxdb"]}
			store.answer = func(teardown.PruneSpec, time.Time) (teardown.Aside, error) { return teardown.Aside{}, tc.answer }
			a, log := applyingIn(in, store)
			rewrite := Chosen{Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination, Rewrite: "gh_workflow_run"}
			done, _ := a.Apply(t.Context(), []Chosen{rewrite})
			if len(done.Results) != 1 || len(store.specs) != 1 || len(store.specs[0].Drop) != 0 {
				t.Fatalf("handed %+v, results %+v", store.specs, done.Results)
			}
			r := done.Results[0]
			if tc.failed {
				if r.Err == nil || len(linesOf(log.String(), "level=ERROR", `msg="rewrite not written back"`,
					"measurement=gh_workflow_run", "write refused")) != 1 {
					t.Errorf("a failed pass: %+v\n%s", r, log.String())
				}
				return
			}
			if r.Err != nil || r.Outcome.Did != tc.did {
				t.Errorf("the report says %q (%v), want %q", r.Outcome.Did, r.Err, tc.did)
			}
			_, applied := a.State.Stores["influxdb"].Applied[runsPruned]
			if applied != (tc.name == "resumed") {
				t.Errorf("the prune is recorded applied: %v", applied)
			}
		})
	}
}

// TestAPruneSaysWhereEachStoreKeptTheRowsItRemoved: what a pass says follows
// what the store kept: a copy ghchronicle purges after a day, or nothing
// when no row was left to remove; and a store that has no way to remove a
// chosen row is refused untouched. A pass forgets the table for this
// process's sink, and makes the record of a store the state file had none of.
func TestAPruneSaysWhereEachStoreKeptTheRowsItRemoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		aside teardown.Aside
		did   string
	}{
		{
			name: "kept", aside: teardown.Aside{Name: "gh_workflow_run_20261209T093000", Measurement: "gh_workflow_run"},
			did: "removed the 1 row of gh_workflow_run named (" + runsPruned + ": 1); the rows as they were are " +
				"kept as gh_workflow_run_20261209T093000, which ghchronicle purges once 24 hours have passed",
		},
		{name: "none", did: "the store held no row of gh_workflow_run to remove any more, so nothing was set aside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in, stores, _ := renameInput(t, nil)
			stores["influxdb"].superseded = map[string][]teardown.Row{"gh_workflow_run": {closedRow, closedTrue}}
			store := &pruningStore{fakeStore: stores["influxdb"]}
			store.answer = func(teardown.PruneSpec, time.Time) (teardown.Aside, error) { return tc.aside, nil }
			var forgot []string
			a, _ := applyingIn(in, store)
			a.Appliers["influxdb"] = Clearing{
				Store: store, Config: in.Config, Now: func() time.Time { return applyAt },
				Forget: func(m string) { forgot = append(forgot, m) },
			}
			c := pruneChosen(t, in)
			delete(in.State.Stores, "influxdb")
			done, _ := a.Apply(t.Context(), []Chosen{c})
			if len(done.Results) != 1 || done.Results[0].Err != nil || done.Results[0].Outcome.Did != tc.did {
				t.Fatalf("the report says %+v, want %q", done.Results, tc.did)
			}
			if !slices.Equal(forgot, []string{"gh_workflow_run"}) {
				t.Errorf("the sink was told to forget %v", forgot)
			}
			rec := a.State.Stores["influxdb"]
			if rec == nil || rec.Destination != c.Destination {
				t.Fatalf("the record is %+v", rec)
			}
			if kept := slices.ContainsFunc(rec.SetAside, func(s run.Aside) bool {
				return s.Name == tc.aside.Name && s.Migration == runsPruned
			}); kept != (tc.aside.Name != "") {
				t.Errorf("the copies on record are %+v", rec.SetAside)
			}
		})
	}

	in, _, _ := renameInput(t, nil)
	a, _ := applyingIn(in, &fakeClearer{name: "influxdb"})
	done, _ := a.Apply(t.Context(), []Chosen{pruneChosen(t, in)})
	if len(done.Results) != 1 || !errors.Is(done.Results[0].Err, teardown.ErrUntouched) ||
		!strings.Contains(done.Results[0].Err.Error(), "influxdb cannot remove a chosen row") {
		t.Errorf("a store that cannot prune ended %+v", done.Results)
	}
	if _, ok := in.State.Stores["influxdb"].Applied[runsPruned]; ok {
		t.Error("a prune nothing applied is recorded")
	}
}

// failingDropper is a SQL file that cannot be written.
type failingDropper struct{ dropRecorder }

func (*failingDropper) Statement(string) error {
	return errors.New("write points.sql: no space left on device")
}

// TestTheSQLFileRecordsOnlyWhatItWasWritten: a block the file could not take
// fails its item, and is not recorded applied.
func TestTheSQLFileRecordsOnlyWhatItWasWritten(t *testing.T) {
	t.Parallel()
	in, _ := pruneInput(t, nil)
	var log bytes.Buffer
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"sql": Dropping{Sink: &failingDropper{}, Path: "points.sql"}},
		Now:      func() time.Time { return applyAt }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	c := pruneChosen(t, in)
	c.Store, c.Destination = "sql", in.State.Stores["sql"].Destination
	done, _ := a.Apply(t.Context(), []Chosen{c})
	if len(done.Results) != 1 || done.Results[0].Err == nil ||
		!strings.Contains(done.Results[0].Err.Error(), "no space left on device") {
		t.Errorf("a block the file refused ended %+v", done.Results)
	}
	if _, ok := in.State.Stores["sql"].Applied[runsPruned]; ok {
		t.Error("a block never written is recorded applied")
	}
}

// TestNoBlockIsWrittenOfAStatementItsTableDoesNotBound: the SQL file and
// Telegraf's operator are handed only a DELETE of the one measurement; a set
// with anything else, or with nothing to say, is refused untouched.
func TestNoBlockIsWrittenOfAStatementItsTableDoesNotBound(t *testing.T) {
	t.Parallel()
	d := &dropRecorder{}
	set := &dropSet{
		spec:    teardown.PruneSpec{Measurement: "gh_workflow_run", Steps: []string{runsPruned}},
		deletes: []string{`DELETE FROM "gh_workflow_job" o WHERE true`},
	}
	if _, err := (Dropping{Sink: d, Path: "points.sql"}).prune(t.Context(), set); !errors.Is(err, teardown.ErrUntouched) ||
		len(d.statements) != 0 {
		t.Errorf("a DELETE of another table: %v, written %v", err, d.statements)
	}
	empty := &dropSet{spec: teardown.PruneSpec{Measurement: "gh_workflow_run", Steps: []string{runsPruned}}}
	_, err := Instructions{}.prune(t.Context(), empty)
	if !errors.Is(err, teardown.ErrUntouched) ||
		!strings.Contains(err.Error(), "no statement removes the rows of gh_workflow_run this step names") {
		t.Errorf("Telegraf's operator told nothing: %v", err)
	}
}
