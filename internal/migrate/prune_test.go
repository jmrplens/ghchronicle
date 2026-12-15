package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// runRowAt is a row of gh_workflow_run as a store hands it back, its fields
// as InfluxDB 3 answers them: integers.
func runRowAt(run, attempt int64, conclusion string, at time.Time, fullName string, lasted int64) teardown.Row {
	owner, repo, _ := strings.Cut(fullName, "/")
	return teardown.Row{Time: at, Columns: map[string]any{
		"owner": owner, "repo": repo, "full_name": fullName, "workflow": "ci", "event": "pull_request",
		"conclusion": conclusion, "actor": "octocat",
		"run_id": run, "attempt": attempt, "duration_seconds": lasted,
	}}
}

// The rows of supersededShapes the rule removes, and the instant each shape
// is built around.
var (
	shapesAt   = time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC).Add(123456 * time.Microsecond)
	closedRow  = runRowAt(101, 1, "action_required", shapesAt, "octocat/hello-world", 0)
	waitedRow  = runRowAt(102, 1, "action_required", shapesAt, "octocat/hello-world", 0)
	movedRow   = runRowAt(103, 1, "success", time.Date(2026, 12, 5, 23, 28, 55, 838385000, time.UTC), "octocat/hello-world", 15568722)
	movedTrue  = runRowAt(103, 1, "success", time.Date(2026, 6, 8, 18, 51, 11, 838385000, time.UTC), "octocat/hello-world", 58)
	closedTrue = runRowAt(101, 1, "failure", shapesAt.Add(13*time.Hour), "octocat/hello-world", 49479)
)

// supersededShapes is one run of every shape the rule meets: the three it
// removes a row of, and those it keeps whole.
func supersededShapes() []teardown.Row {
	whole := shapesAt.Truncate(time.Second)
	return []teardown.Row{
		// Closed while it waited: the same attempt ended failure at the close.
		closedRow, closedTrue,
		// Approved: the request ran nothing, and attempt 2 ran.
		waitedRow, runRowAt(102, 2, "success", shapesAt.Add(2*time.Hour), "octocat/hello-world", 300),
		// Moved: GitHub moved updated_at months later, and 2.9.0 wrote both ends.
		movedRow, movedTrue,
		// Waiting still, or deleted while it waited: the only record of it.
		runRowAt(104, 1, "action_required", shapesAt, "octocat/hello-world", 0),
		// Re-run: each attempt is a row of its own.
		runRowAt(105, 1, "failure", shapesAt, "octocat/hello-world", 60),
		runRowAt(105, 2, "success", shapesAt.Add(time.Hour), "octocat/hello-world", 61),
		// One second under two names, a renamed repository's.
		runRowAt(106, 1, "success", shapesAt, "octocat/old-name", 60),
		runRowAt(106, 1, "success", shapesAt.Add(400*time.Millisecond), "octocat/hello-world", 60),
		// A whole-second row beside its own instant, in a store not moved yet.
		runRowAt(107, 1, "success", whole, "octocat/hello-world", 60),
		runRowAt(107, 1, "success", whole.Add(time.Millisecond+107*time.Microsecond), "octocat/hello-world", 60),
		// Two final conclusions of one attempt: which is real is not known.
		runRowAt(108, 1, "action_required", shapesAt, "octocat/hello-world", 0),
		runRowAt(108, 1, "success", shapesAt.Add(time.Hour), "octocat/hello-world", 60),
		runRowAt(108, 1, "failure", shapesAt.Add(2*time.Hour), "octocat/hello-world", 60),
	}
}

// TestTheSupersededRule: P1, P1b and P2 are removed, each with the row that
// replaces it, and nothing else: not a re-run's earlier attempt, not two rows
// in one second under two names or at two instants, not a row waiting with
// nothing after it, which is kept and counted, and nothing of a run with two
// final conclusions in one attempt, which is named.
func TestTheSupersededRule(t *testing.T) {
	t.Parallel()
	found := supersededRuns(supersededShapes())
	type gone struct {
		run  int64
		part string
		by   time.Time
	}
	var got []gone
	for _, s := range found.Pruned {
		id, _ := wholeNumber(s.Row.Columns["run_id"])
		got = append(got, gone{id, s.Part, s.By.Time})
	}
	want := []gone{
		{101, partClosed, closedTrue.Time},
		{102, partApproved, shapesAt.Add(2 * time.Hour)},
		{103, partMoved, movedTrue.Time},
	}
	if !slices.Equal(got, want) {
		t.Errorf("the rule removes %v, want %v", got, want)
	}
	if !found.Pruned[0].Row.Time.Equal(closedRow.Time) || !found.Pruned[2].Row.Time.Equal(movedRow.Time) {
		t.Errorf("the rule removes the wrong row of a run: %+v", found.Pruned)
	}
	if len(found.Kept) != 1 || found.Kept[0].Columns["run_id"] != int64(104) {
		t.Errorf("kept %v, want the lone row of run 104", found.Kept)
	}
	if !slices.Equal(found.Unknown, []int64{108}) {
		t.Errorf("left whole %v, want run 108", found.Unknown)
	}
	if n := found.count(partClosed) + found.count(partApproved) + found.count(partMoved); n != 3 {
		t.Errorf("the parts count %d rows", n)
	}
}

// TestTheSupersededRuleReadsEveryStoresNumbers: a run's id and attempt read
// the same whether a store answers them as integers, floats, JSON numbers
// or text, and a row with no run_id is never compared.
func TestTheSupersededRuleReadsEveryStoresNumbers(t *testing.T) {
	t.Parallel()
	waiting := runRowAt(0, 0, "action_required", shapesAt, "o/r", 0)
	waiting.Columns["run_id"], waiting.Columns["attempt"] = float64(9), "1"
	failed := runRowAt(0, 0, "failure", shapesAt.Add(time.Hour), "o/r", 0)
	failed.Columns["run_id"], failed.Columns["attempt"] = "9", float64(1)
	noID := runRowAt(0, 1, "action_required", shapesAt, "o/r", 0)
	delete(noID.Columns, "run_id")
	found := supersededRuns([]teardown.Row{waiting, failed, noID, runRowAt(0, 1, "failure", shapesAt.Add(time.Hour), "o/r", 0)})
	if len(found.Pruned) != 1 || found.Pruned[0].Part != partClosed || found.Pruned[0].Row.Time != shapesAt {
		t.Errorf("the rule removes %+v, want run 9's waiting row alone", found.Pruned)
	}
}

// TestTheRuleIsOneDeleteTheSQLFileTakes: the SQL form is one statement that
// names gh_workflow_run alone, which is what PruneBlock holds the file's
// prune to, and it carries every part and both guards.
func TestTheRuleIsOneDeleteTheSQLFileTakes(t *testing.T) {
	t.Parallel()
	stmt := pruneRules[ruleSupersededRun].sql(`"gh_workflow_run"`)
	block, err := teardown.PruneBlock("gh_workflow_run", []string{stmt})
	if err != nil {
		t.Fatalf("PruneBlock refused the rule: %v\n%s", err, stmt)
	}
	if strings.Count(block, "DELETE FROM") != 1 {
		t.Errorf("the block deletes more than once:\n%s", block)
	}
	for _, want := range []string{
		`coalesce(n.attempt, 0) > coalesce(o.attempt, 0)`,
		`date_trunc('second', n."time") > date_trunc('second', o."time")`,
		`date_trunc('second', n."time") < date_trunc('second', o."time")`,
		`HAVING count(DISTINCT coalesce(u.conclusion, '')) > 1`,
		`coalesce(n.conclusion, '') <> 'action_required'`,
	} {
		if !strings.Contains(stmt, want) {
			t.Errorf("the rule lacks %s:\n%s", want, stmt)
		}
	}
	if _, err = teardown.PruneBlock("gh_workflow_job", []string{stmt}); err == nil {
		t.Error("the rule of gh_workflow_run was taken as a prune of gh_workflow_job")
	}
}

// pruneInput is a plan of the prune alone in every kind of store: InfluxDB 3
// and PostgreSQL answer with rows, Elasticsearch through a start's narrower
// question too, and the state file is an older one.
func pruneInput(t *testing.T, rows []teardown.Row) (Input, map[string]*fakeStore) {
	t.Helper()
	dir := t.TempDir()
	cfg := planConfig(t, dir, func(c *config.Config) { c.StateFile = filepath.Join(dir, "state.json") })
	stores := map[string]*fakeStore{
		"influxdb": {name: "influxdb", server: "InfluxDB 3 Core 3.11.2"},
		"postgres": {name: "postgres", server: "PostgreSQL 18.6"},
	}
	es := &waitingStore{fakeStore: &fakeStore{name: "elasticsearch", server: "Elasticsearch 9.5.3"}}
	stores["elasticsearch"] = es.fakeStore
	for _, s := range stores {
		s.superseded = map[string][]teardown.Row{"gh_workflow_run": rows}
	}
	state := olderState(t, dir)
	Stamp(state, cfg, "2.11.0")
	return Input{
		Config: cfg, State: state, Release: "2.11.0", Now: time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC),
		Inspectors: []teardown.Inspector{stores["influxdb"], stores["postgres"], es},
		Repos:      []string{"octocat/hello-world"}, ReposKnown: true,
	}, stores
}

// waitingStore is an Elasticsearch: a store a start asks only for the runs
// with a row waiting for approval.
type waitingStore struct {
	*fakeStore
	waited int
}

func (w *waitingStore) Waiting(_ context.Context, m string) ([]teardown.Row, error) {
	w.waited++
	var out []teardown.Row
	waiting := map[any]bool{}
	for _, r := range w.superseded[m] {
		if r.Columns["conclusion"] == waitingForApproval {
			waiting[r.Columns["run_id"]] = true
		}
	}
	for _, r := range w.superseded[m] {
		if waiting[r.Columns["run_id"]] {
			out = append(out, r)
		}
	}
	return out, w.supersededErr
}

// TestThePlanCountsThePruneByPart: every store that can be asked says how
// many rows each part removes, with examples, the rows kept and the run left
// whole; pending, never safe, and never to be applied by a start. Graphite
// is a note, and the SQL file and Telegraf, which cannot be asked, follow
// the record.
func TestThePlanCountsThePruneByPart(t *testing.T) {
	t.Parallel()
	in, _ := pruneInput(t, supersededShapes())
	p := Make(t.Context(), in)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch", "sql", "telegraf"} {
		it := itemOf(t, p, store, runsPruned)
		if it.Status != Pending || it.Safe || !slices.Equal(it.Unsafe, []string{prunedOnlyByYes}) || it.shared() ||
			len(it.Refill) > 0 {
			t.Errorf("the prune in %s is %s, safe %v (%v), shared %v, refill %v", store, it.Status, it.Safe,
				it.Unsafe, it.shared(), it.Refill)
		}
	}
	it := itemOf(t, p, "influxdb", runsPruned)
	const want = "3 rows of gh_workflow_run are replaced by a row of the same run the store holds: 1 waited for " +
		"approval and then ended in the same attempt, 1 waited for an approval that started another attempt, 1 " +
		"ended again where GitHub later moved the end of an attempt already stored"
	if it.Evidence != want {
		t.Errorf("the evidence reads\n%s\nwant\n%s", it.Evidence, want)
	}
	if g := itemOf(t, p, "graphite", runsPruned); g.Status != Noted || !strings.Contains(g.Evidence, "whisper") {
		t.Errorf("Graphite is %s: %s", g.Status, g.Evidence)
	}
	var out bytes.Buffer
	p.Print(&out)
	for _, line := range []string{
		"e.g. run 103 attempt 1 in octocat/hello-world: success at 2026-12-05T23:28:55.838Z lasting 15,568,722 s, " +
			"replaced by success at 2026-06-08T18:51:11.838Z lasting 58 s\n",
		"e.g. run 102 attempt 1 in octocat/hello-world: action_required at 2026-10-16T09:00:00.123Z lasting 0 s, " +
			"replaced by success at 2026-10-16T11:00:00.123Z lasting 300 s in attempt 2\n",
		"kept: 1 row that waited for approval with no later row; each is the only record of its run",
		"left whole: 1 run with two final conclusions in one attempt, which the rule cannot choose between: 108",
		"needs your word: " + prunedOnlyByYes,
	} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("the plan does not say %q:\n%s", line, out.String())
		}
	}
}

// TestAPruneIsNotTurnedIntoANote: a prune's reach is Current, which for a
// change of tags makes a note, since a drop would lose history; a prune drops
// nothing GitHub would have to serve again, so it stays pending.
func TestAPruneIsNotTurnedIntoANote(t *testing.T) {
	t.Parallel()
	m := Registry[slices.IndexFunc(Registry, func(m Migration) bool { return m.ID == runsPruned })]
	if m.Reach != Current || m.noteOnly() {
		t.Fatalf("the prune's reach is %v, note only %v", m.Reach, m.noteOnly())
	}
	in, _ := pruneInput(t, supersededShapes())
	if it := itemOf(t, Make(t.Context(), in), "postgres", runsPruned); it.Status != Pending {
		t.Errorf("the prune is %s: %s; %s", it.Status, it.Evidence, it.Action)
	}
}

// TestAPruneIsNeverAppliedOnItsOwn: under migrate: auto, in the service and
// in a one-shot run on a new state file alike, a start applies no prune; it
// says each at WARN with the reason and both commands, every start.
func TestAPruneIsNeverAppliedOnItsOwn(t *testing.T) {
	t.Parallel()
	for _, service := range []bool{true, false} {
		in, _ := pruneInput(t, supersededShapes())
		in.TrustRecord = true
		var log bytes.Buffer
		s := Start{
			Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true },
			DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes", Service: service, State: in.State,
			Now: in.Now, Log: slog.New(slog.NewTextHandler(&log, nil)),
		}
		if chosen := s.Decide(t.Context()); slices.ContainsFunc(chosen, func(c Chosen) bool {
			return c.Item.Migration.Kind == Prune
		}) {
			t.Errorf("service %v: a start applies %v", service, chosenIDs(chosen))
		}
		lines := linesOf(log.String(), "level=WARN", `msg="migration pending"`, "migration="+runsPruned,
			`plan="ghchronicle -migrate"`, `apply="ghchronicle -migrate -yes"`, "only -migrate -yes applies one")
		if len(lines) != 5 {
			t.Errorf("service %v: the prune is warned of %d times, want once per store that holds it:\n%s",
				service, len(lines), log.String())
		}
	}
}

// TestAPruneReopensInAStoreThatCanBeAsked: a store the record says was pruned
// is asked again by -migrate, and rows a later row replaces since make it
// pending once more; with none it is applied. A start takes the record's word.
func TestAPruneReopensInAStoreThatCanBeAsked(t *testing.T) {
	t.Parallel()
	in, stores := pruneInput(t, supersededShapes())
	when := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	in.State.Stores["postgres"].MarkApplied(runsPruned, when)
	if it := itemOf(t, Make(t.Context(), in), "postgres", runsPruned); it.Status != Pending ||
		!strings.Contains(it.Evidence, "records it as applied on 2026-12-09") {
		t.Errorf("rows superseded since the prune are %s: %s", it.Status, it.Evidence)
	}
	stores["postgres"].superseded = nil
	if it := itemOf(t, Make(t.Context(), in), "postgres", runsPruned); it.Status != Applied {
		t.Errorf("a store pruned and holding nothing more to prune is %s: %s", it.Status, it.Evidence)
	}
	stores["postgres"].superseded = map[string][]teardown.Row{"gh_workflow_run": supersededShapes()}
	asked := stores["postgres"].candidates
	in.TrustRecord = true
	if it := itemOf(t, Make(t.Context(), in), "postgres", runsPruned); it.Status != Applied ||
		stores["postgres"].candidates != asked {
		t.Errorf("a start did not take the record's word: %s, asked %d more times", it.Status,
			stores["postgres"].candidates-asked)
	}
}

// TestAPruneIsClosedByTheRecordWhereNothingCanBeAsked: the SQL file and
// Telegraf are pending until the record says the prune was applied there,
// whoever first wrote them, and applied from then on.
func TestAPruneIsClosedByTheRecordWhereNothingCanBeAsked(t *testing.T) {
	t.Parallel()
	in, _ := pruneInput(t, nil)
	for _, store := range []string{"sql", "telegraf"} {
		in.State.Stores[store].FirstWrittenBy = "2.11.0"
		if it := itemOf(t, Make(t.Context(), in), store, runsPruned); it.Status != Pending {
			t.Errorf("%s first written by this release is %s: %s", store, it.Status, it.Evidence)
		}
		in.State.Stores[store].MarkApplied(runsPruned, in.Now)
		if it := itemOf(t, Make(t.Context(), in), store, runsPruned); it.Status != Applied {
			t.Errorf("%s with the prune recorded is %s: %s", store, it.Status, it.Evidence)
		}
	}
	in.State.Stores["graphite"].FirstWrittenBy = "2.11.0"
	if it := itemOf(t, Make(t.Context(), in), "graphite", runsPruned); it.Status != NotNeeded {
		t.Errorf("a Graphite this release first wrote is %s: %s", it.Status, it.Evidence)
	}
}

// TestAPruneHoldsNothingBack: a store that cannot say what a prune would
// remove holds no item of any sink back. Which instant a store receives runs
// at is the moves' alone.
func TestAPruneHoldsNothingBack(t *testing.T) {
	t.Parallel()
	in, stores := pruneInput(t, supersededShapes())
	for _, s := range stores {
		s.supersededErr = errors.New("the candidate read timed out")
		s.wholes = map[string]teardown.Whole{"gh_workflow_run": {Exists: true}, "gh_workflow_job": {Exists: true}}
	}
	p := Make(t.Context(), in)
	if it := itemOf(t, p, "influxdb", runsPruned); it.Status != Unreachable {
		t.Fatalf("a store whose candidate read failed is %s", it.Status)
	}
	if undecided := Undecided(p, in.State); len(undecided) > 0 {
		t.Errorf("a failed prune question leaves %v undecided", undecided)
	}
	if moved := Instants(p, in.State); !moved["influxdb"]["gh_workflow_run"] || !moved["postgres"]["gh_workflow_run"] {
		t.Errorf("a failed prune question changed which stores receive runs at their instants: %v", moved)
	}
}

// TestAStartNeverScansAnIndex: a start asks Elasticsearch only for the runs
// with a row waiting for approval; -migrate asks for every candidate, and
// finds the run a start cannot.
func TestAStartNeverScansAnIndex(t *testing.T) {
	t.Parallel()
	in, stores := pruneInput(t, []teardown.Row{movedRow, movedTrue})
	in.TrustRecord = true
	p := Make(t.Context(), in)
	es := in.Inspectors[2].(*waitingStore)
	if es.waited != 1 || stores["elasticsearch"].candidates != 0 {
		t.Errorf("a start asked Elasticsearch for the waiting runs %d times and for every candidate %d", es.waited,
			stores["elasticsearch"].candidates)
	}
	es1 := itemOf(t, p, "elasticsearch", runsPruned)
	if es1.Status != NotNeeded || !strings.Contains(es1.Evidence, "-migrate also looks for a run stored at two ends") {
		t.Errorf("a start's answer from Elasticsearch is %s: %s", es1.Status, es1.Evidence)
	}
	if influx := itemOf(t, p, "influxdb", runsPruned); influx.Status != Pending {
		t.Errorf("InfluxDB, asked whole at a start, is %s: %s", influx.Status, influx.Evidence)
	}
	in.TrustRecord = false
	if es2 := itemOf(t, Make(t.Context(), in), "elasticsearch", runsPruned); es2.Status != Pending ||
		stores["elasticsearch"].candidates != 1 {
		t.Errorf("-migrate's answer from Elasticsearch is %s, asked for every candidate %d times", es2.Status,
			stores["elasticsearch"].candidates)
	}
}

// TestInfluxDB2IsOnlyToldOfAPrune: InfluxDB 2 cannot remove a row because
// another is there, so the prune is a note and the store is not asked.
func TestInfluxDB2IsOnlyToldOfAPrune(t *testing.T) {
	t.Parallel()
	in, stores := pruneInput(t, supersededShapes())
	stores["influxdb"].server = "InfluxDB 2.7.12"
	if it := itemOf(t, Make(t.Context(), in), "influxdb", runsPruned); it.Status != Noted ||
		stores["influxdb"].candidates != 0 {
		t.Errorf("InfluxDB 2 is %s (%s), asked %d times", it.Status, it.Evidence, stores["influxdb"].candidates)
	}
}

// fakePruner is a store that prunes, and keeps what it was handed: each
// spec, and what it moved before.
type fakePruner struct {
	fakeMover
	rows  []teardown.Row
	specs []teardown.PruneSpec
	order []string
	err   error
	reads int
	// doubledFrom and doubledTo are what Doubled answers of every
	// measurement.
	doubledFrom, doubledTo []teardown.Row
}

func (f *fakePruner) Superseded(context.Context, string) ([]teardown.Row, error) {
	f.reads++
	return f.rows, nil
}

func (f *fakePruner) Doubled(context.Context, string, []string, teardown.Naming) (fromRows, toRows []teardown.Row,
	held int, err error,
) {
	return f.doubledFrom, f.doubledTo, len(f.doubledFrom), nil
}

func (f *fakePruner) Renamed(context.Context, time.Time) ([]teardown.RenamedID, error) {
	return nil, nil
}

func (f *fakePruner) Move(ctx context.Context, spec teardown.MoveSpec, at time.Time) (teardown.Aside, error) {
	f.order = append(f.order, "move "+spec.Measurement)
	return f.fakeMover.Move(ctx, spec, at)
}

func (f *fakePruner) Prune(_ context.Context, spec teardown.PruneSpec, at time.Time) (teardown.Aside, error) {
	f.order = append(f.order, "prune "+spec.Measurement)
	f.specs = append(f.specs, spec)
	if f.err != nil {
		return teardown.Aside{}, f.err
	}
	return teardown.Aside{
		Name:        spec.Measurement + "-" + at.UTC().Format("20060102T150405"),
		Measurement: spec.Measurement, At: at, ByServer: true,
	}, nil
}

// applyingPrune is -migrate -yes over one store that moves and prunes, the
// chosen items being what the plan says is pending there.
func applyingPrune(t *testing.T, store *fakePruner) (Applying, []Chosen, *bytes.Buffer) {
	t.Helper()
	in, _ := pruneInput(t, supersededShapes())
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	var log bytes.Buffer
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	byID := func(id string) Migration {
		return Registry[slices.IndexFunc(Registry, func(m Migration) bool { return m.ID == id })]
	}
	dest := in.State.Stores["influxdb"].Destination
	chosen := []Chosen{
		{Store: "influxdb", Destination: dest, Item: Item{Migration: byID(runsPruned), Status: Pending}},
		{Store: "influxdb", Destination: dest, Item: Item{Migration: byID(runsMoved), Status: Pending}},
	}
	return a, chosen, &log
}

// TestAPruneIsOnePassAfterTheMoves: the prune is applied after the move of
// the same measurement whatever the order chosen, the rows it removes are
// read again from the store when it is applied, every one of them by its
// whole identity, in one spec that names its step and spools beside the
// state file, and the record says it applied and keeps the copy.
func TestAPruneIsOnePassAfterTheMoves(t *testing.T) {
	t.Parallel()
	store := &fakePruner{rows: []teardown.Row{closedRow, closedTrue, movedRow, movedTrue}}
	store.name = "influxdb"
	a, chosen, _ := applyingPrune(t, store)
	done, err := a.Apply(t.Context(), chosen)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.order, []string{"move gh_workflow_run", "prune gh_workflow_run"}) || store.reads != 1 {
		t.Fatalf("the store was handed %v and read %d times", store.order, store.reads)
	}
	spec := store.specs[0]
	if len(spec.Drop) != 2 || !spec.Drop[0].Time.Equal(closedRow.Time) || spec.Drop[0].Tags["conclusion"] != "action_required" ||
		!spec.Drop[1].Time.Equal(movedRow.Time) || spec.Drop[1].Tags["full_name"] != "octocat/hello-world" ||
		!slices.Equal(spec.Steps, []string{runsPruned}) || !strings.HasSuffix(spec.Spool, "state-rewrite-gh_workflow_run.lp.gz") ||
		!slices.Contains(spec.Tags, "workflow") {
		t.Errorf("the store was asked to prune %+v", spec)
	}
	if _, has := spec.Drop[0].Tags["duration_seconds"]; has {
		t.Errorf("a field is part of the identity a prune names: %v", spec.Drop[0].Tags)
	}
	rec := a.State.Stores["influxdb"]
	if _, ok := rec.Applied[runsPruned]; !ok {
		t.Errorf("the prune is not recorded applied: %+v", rec)
	}
	if !slices.ContainsFunc(rec.SetAside, func(s run.Aside) bool {
		return strings.HasPrefix(s.Name, "gh_workflow_run-") && s.Migration == runsPruned && s.ByServer
	}) {
		t.Errorf("the copy is not kept on record: %+v", rec.SetAside)
	}
	last := done.Results[len(done.Results)-1]
	if last.Item.Migration.ID != runsPruned || last.Err != nil ||
		!strings.Contains(last.Outcome.Did, "removed the 2 rows of gh_workflow_run named ("+runsPruned+": 2)") {
		t.Errorf("the prune's result is %+v", last)
	}
}

// TestAPruneTheStoreRefusedRecordsNothing: a store left as it was records
// nothing, and the item fails.
func TestAPruneTheStoreRefusedRecordsNothing(t *testing.T) {
	t.Parallel()
	store := &fakePruner{rows: []teardown.Row{closedRow, closedTrue}, err: fmt.Errorf("busy: %w", teardown.ErrUntouched)}
	store.name = "influxdb"
	a, chosen, log := applyingPrune(t, store)
	done, _ := a.Apply(t.Context(), chosen[:1])
	rec := a.State.Stores["influxdb"]
	if _, ok := rec.Applied[runsPruned]; ok || len(done.Results) != 1 || done.Results[0].Err == nil {
		t.Errorf("a refused prune: record %+v, results %+v", rec, done.Results)
	}
	if len(linesOf(log.String(), "level=ERROR", "migration="+runsPruned)) != 1 {
		t.Errorf("the failure is not said:\n%s", log.String())
	}
}

// TestAResumedRewriteRecordsTheStepsItsSpoolNamed: a rewrite an earlier run
// left unfinished is finished instead of this one, which applied what its
// spool named and not what is asked now. A rename it named is not recorded:
// its rows are in other tables too, which only the plan read again says.
func TestAResumedRewriteRecordsTheStepsItsSpoolNamed(t *testing.T) {
	t.Parallel()
	store := &fakePruner{
		rows: []teardown.Row{closedRow, closedTrue},
		err:  &teardown.ResumedError{Measurement: "gh_workflow_run", Steps: []string{runsPruned, "rename/7/o/old"}},
	}
	store.name = "influxdb"
	a, chosen, _ := applyingPrune(t, store)
	done, _ := a.Apply(t.Context(), chosen[:1])
	rec := a.State.Stores["influxdb"]
	if _, ok := rec.Applied[runsPruned]; !ok || !rec.Renames["rename/7/o/old"].IsZero() || done.Results[0].Err == nil {
		t.Errorf("a resumed rewrite: record %+v, results %+v", rec, done.Results)
	}
}

// TestTheSQLFileAndTelegrafAreHandedTheRule: the file is written one DO block
// holding the rule, and Telegraf's operator is given the same statement; both
// recorded applied, neither asked anything.
func TestTheSQLFileAndTelegrafAreHandedTheRule(t *testing.T) {
	t.Parallel()
	in, _ := pruneInput(t, nil)
	d := &dropRecorder{}
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"sql": Dropping{Sink: d, Path: "points.sql"}, "telegraf": Instructions{}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool {
		return c.Item.Migration.Kind != Prune || c.Store != "sql" && c.Store != "telegraf"
	})
	done, err := a.Apply(t.Context(), chosen)
	if err != nil || len(done.Results) != 2 {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	stmt := pruneRules[ruleSupersededRun].sql(`"gh_workflow_run"`)
	block, _ := teardown.PruneBlock("gh_workflow_run", []string{stmt})
	if !slices.Equal(d.statements, []string{block}) {
		t.Errorf("the file was written %v, want the one block", d.statements)
	}
	for _, r := range done.Results {
		if r.Err != nil || !in.State.Stores[r.Store].Applied[runsPruned].Equal(when) {
			t.Errorf("%s: %+v, record %+v", r.Store, r, in.State.Stores[r.Store])
		}
		if r.Store == "telegraf" && !slices.Equal(r.Outcome.Commands, []string{stmt}) {
			t.Errorf("Telegraf's operator is told %v", r.Outcome.Commands)
		}
	}
}

// TestADropSetIsOnePassPerMeasurement: two steps of one measurement in one
// store, a prune and a rename, are one spec, so the table is set aside once.
// The pass records the prune; the rename is recorded once every table of it
// is done, which one set cannot say (see TestARenameIsRecordedOnceEveryTableIsDone).
func TestADropSetIsOnePassPerMeasurement(t *testing.T) {
	t.Parallel()
	store := &fakePruner{rows: []teardown.Row{closedRow, closedTrue}}
	store.name = "influxdb"
	a, chosen, _ := applyingPrune(t, store)
	sets, failed := a.dropSets(t.Context(), a.Appliers["influxdb"].(pruning), chosen[:1])
	if len(failed) > 0 || len(sets) != 1 {
		t.Fatalf("drop sets %v, failed %v", sets, failed)
	}
	renamed := runRowAt(101, 1, "failure", closedTrue.Time, "octocat/old-name", 49479)
	set := a.setFor(sets, "gh_workflow_run")
	set.spec.Drop = append(set.spec.Drop, teardown.IdentityOf(renamed, set.spec.Tags))
	set.spec.Steps = append(set.spec.Steps, "rename/7/octocat/old-name")
	a.drop(t.Context(), "influxdb", chosen[0].Destination, a.Appliers["influxdb"].(pruning), set)
	if len(store.specs) != 1 || len(store.specs[0].Drop) != 2 || len(store.specs[0].Steps) != 2 {
		t.Errorf("the store was handed %+v", store.specs)
	}
	rec := a.State.Stores["influxdb"]
	if _, ok := rec.Applied[runsPruned]; !ok || !rec.Renames["rename/7/octocat/old-name"].IsZero() {
		t.Errorf("the record of the pass: %+v", rec)
	}
}

// TestAStartRecordsAPruneNotNeededOnlyForGood: a store a start found nothing
// to prune in is recorded as not needed, and not asked again, only when it
// keeps no row a later one can still replace and was asked the whole
// question: a row kept waiting for approval is replaced once its run ends,
// and Elasticsearch is asked about those runs alone.
func TestAStartRecordsAPruneNotNeededOnlyForGood(t *testing.T) {
	t.Parallel()
	lone := runRowAt(104, 1, "action_required", shapesAt, "octocat/hello-world", 0)
	done := runRowAt(105, 1, "success", shapesAt, "octocat/hello-world", 60)
	for _, c := range []struct {
		rows     []teardown.Row
		recorded []string
	}{
		{[]teardown.Row{lone, done}, nil},
		{[]teardown.Row{done}, []string{"influxdb", "postgres"}},
	} {
		in, _ := pruneInput(t, c.rows)
		in.TrustRecord = true
		s := Start{
			Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true },
			Service: true, State: in.State, Now: in.Now, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		}
		s.Decide(t.Context())
		var recorded []string
		for _, store := range []string{"elasticsearch", "influxdb", "postgres"} {
			if rec := in.State.Stores[store]; rec != nil {
				if _, ok := rec.NotNeeded[runsPruned]; ok {
					recorded = append(recorded, store)
				}
			}
		}
		if !slices.Equal(recorded, c.recorded) {
			t.Errorf("of %d rows a start recorded the prune not needed in %v, want %v", len(c.rows), recorded,
				c.recorded)
		}
	}
}

// TestARewriteStoppedPartwayKeepsThePrunePending: a -migrate -yes stopped
// after InfluxDB 3's table was set aside, by a prune or by a move, leaves the
// table without every row its spool has not written back, and with none the
// rule removes. The plan says so and keeps the prune pending there, so the
// next -migrate -yes reaches the rewrite and finishes it, and a start never
// records it not needed; PostgreSQL, which spools nothing, is asked as ever.
func TestARewriteStoppedPartwayKeepsThePrunePending(t *testing.T) {
	t.Parallel()
	done := runRowAt(105, 1, "success", shapesAt, "octocat/hello-world", 60)
	for _, spoolOf := range []func(*config.Config, string) string{
		(*config.Config).RewriteFile, (*config.Config).MoveFile,
	} {
		in, _ := pruneInput(t, []teardown.Row{done})
		spool := spoolOf(in.Config, "gh_workflow_run")
		if err := os.WriteFile(spool, []byte("gzip of the rows kept"), 0o600); err != nil {
			t.Fatal(err)
		}
		state := `{"measurement":"gh_workflow_run","rows":91,"clear_sent":"2026-12-09T08:30:00Z"}`
		if err := os.WriteFile(spool+".json", []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
		it := itemOf(t, Make(t.Context(), in), "influxdb", runsPruned)
		if it.Status != Pending || !strings.Contains(it.Evidence, "has not written all of "+spool+" back yet") {
			t.Errorf("a table %s set aside is %s: %s", filepath.Base(spool), it.Status, it.Evidence)
		}
		in.TrustRecord = true
		s := Start{
			Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true },
			Service: true, State: in.State, Now: in.Now, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		}
		s.Decide(t.Context())
		if _, recorded := in.State.Stores["influxdb"].NotNeeded[runsPruned]; recorded {
			t.Errorf("a start recorded the prune not needed in a table %s set aside", filepath.Base(spool))
		}
		if _, recorded := in.State.Stores["postgres"].NotNeeded[runsPruned]; !recorded {
			t.Errorf("a start did not record the prune not needed in PostgreSQL, which spools nothing")
		}
	}
}

// TestARunLeftWholeIsNamedWhateverTheStatus: a run whose attempt ended two
// ways is left whole, and the plan names it in a store found to hold nothing
// to remove and in one the prune was applied to, not only where rows go.
func TestARunLeftWholeIsNamedWhateverTheStatus(t *testing.T) {
	t.Parallel()
	twoEnds := []teardown.Row{
		runRowAt(108, 1, "success", shapesAt.Add(time.Hour), "octocat/hello-world", 60),
		runRowAt(108, 1, "failure", shapesAt.Add(2*time.Hour), "octocat/hello-world", 60),
	}
	in, _ := pruneInput(t, twoEnds)
	in.State.Stores["postgres"].MarkApplied(runsPruned, in.Now)
	p := Make(t.Context(), in)
	const said = "1 run with two final conclusions in one attempt, which the rule cannot choose between: 108"
	for store, status := range map[string]Status{"influxdb": NotNeeded, "postgres": Applied} {
		if it := itemOf(t, p, store, runsPruned); it.Status != status || !strings.Contains(it.Evidence, said) {
			t.Errorf("%s is %s: %s", store, it.Status, it.Evidence)
		}
	}
	var out bytes.Buffer
	p.Print(&out)
	if n := strings.Count(out.String(), said); n < 2 {
		t.Errorf("the plan names the run left whole %d times:\n%s", n, out.String())
	}
}

// TestAMoveWaitsForARewriteOfItsTable: a prune's rewrite of the runs stopped
// after InfluxDB 3 set the table aside leaves it short or missing, and the
// rows still in its spool come back on the second where nothing moved them.
// The move reads only its own spool, so it is kept pending there rather than
// found not needed, a start records nothing and keeps sending the second,
// and -migrate -yes moves the table only once the prune's pass has written
// it back. A move already applied stays applied.
func TestAMoveWaitsForARewriteOfItsTable(t *testing.T) {
	t.Parallel()
	in, _ := pruneInput(t, nil)
	spool := in.Config.RewriteFile("gh_workflow_run")
	unfinishedSpool(t, spool, "gh_workflow_run")
	it := itemOf(t, Make(t.Context(), in), "influxdb", runsMoved)
	if it.Status != Pending || it.Unfinished || !strings.Contains(it.Evidence, "has not written all of "+spool+" back yet") {
		t.Errorf("a move of a table a prune set aside is %s (unfinished %v): %s", it.Status, it.Unfinished, it.Evidence)
	}
	in.TrustRecord = true
	s := Start{
		Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true },
		Service: true, State: in.State, Now: in.Now, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	s.Decide(t.Context())
	if _, recorded := in.State.Stores["influxdb"].NotNeeded[runsMoved]; recorded {
		t.Error("a start recorded the move not needed in a table a prune set aside")
	}
	if Instants(s.Plan, in.State)["influxdb"]["gh_workflow_run"] {
		t.Error("a table a prune set aside is sent each run at its own instant")
	}
	in.State.Stores["influxdb"].MarkApplied(runsMoved, in.Now)
	if it = itemOf(t, Make(t.Context(), in), "influxdb", runsMoved); it.Status != Applied {
		t.Errorf("a move applied before the prune set the table aside is %s: %s", it.Status, it.Evidence)
	}

	store := &fakePruner{rows: []teardown.Row{closedRow, closedTrue}}
	store.name = "influxdb"
	a, chosen, _ := applyingPrune(t, store)
	unfinishedSpool(t, a.Config.RewriteFile("gh_workflow_run"), "gh_workflow_run")
	if _, err := a.Apply(t.Context(), []Chosen{chosen[1], chosen[0]}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.order, []string{"prune gh_workflow_run", "move gh_workflow_run"}) {
		t.Errorf("with the table set aside by a prune the store was handed %v, want the prune's pass first", store.order)
	}
}

// TestARowTwoStepsNameIsRemovedAndCountedOnce: a run's row the prune removes
// that is also a row of a rename's old name is named once in the set, so the
// report counts the rows removed and not the reasons.
func TestARowTwoStepsNameIsRemovedAndCountedOnce(t *testing.T) {
	t.Parallel()
	store := &fakePruner{rows: []teardown.Row{closedRow, closedTrue}}
	store.name = "influxdb"
	store.doubledFrom = []teardown.Row{closedRow}
	store.doubledTo = []teardown.Row{runRowAt(101, 1, "action_required", shapesAt, "octocat/new-name", 0)}
	a, chosen, _ := applyingPrune(t, store)
	rename := Chosen{Store: "influxdb", Destination: chosen[0].Destination, Rename: &RenameItem{
		Rename: run.Rename{RepoID: 7, From: "octocat/hello-world", To: "octocat/new-name"}, Status: Pending,
		Doubled: map[string]int{"gh_workflow_run": 1},
	}}
	done, err := a.Apply(t.Context(), []Chosen{chosen[0], rename})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.specs) != 1 || len(store.specs[0].Drop) != 1 || len(store.specs[0].Steps) != 2 {
		t.Fatalf("the store was handed %+v", store.specs)
	}
	for _, r := range done.Results {
		if r.Err != nil {
			t.Errorf("%s failed: %v", r.Label(), r.Err)
		}
		if r.Rename == nil && !strings.Contains(r.Outcome.Did, "removed the 1 row of gh_workflow_run named") {
			t.Errorf("the prune's report says %q", r.Outcome.Did)
		}
	}
}
