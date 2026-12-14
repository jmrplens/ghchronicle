package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// commitReshape is the reshape 2.12.0 ships, of gh_commit's author and
// branch, whose new identity names one commit. The other entries below are
// made for the tests alone, under IDs no release uses, and put in the
// registry only by withEntries.
var commitReshape, _ = registered("2.12.0/gh_commit/author_branch")

// runsReshape is a reshape of the run's actor that waits for the move of the
// runs, whose instants are what keeps two runs of one second apart.
var runsReshape = Migration{
	ID: "2.12.0/gh_workflow_run/test_actor", Release: release2120, Measurement: "gh_workflow_run", Kind: Reshape,
	OldTags: []string{"actor"}, Families: []string{"actions"}, Account: "owner", Reach: Current,
	Carry: map[string]string{"actor": "actor_login"}, After: runsMoved,
	Why: "a test's reshape of the run's actor",
}

// commentReshape makes the author of a discussion comment a field, which
// the pinned 2.6.1 entry names as the tag that says who wrote a row.
var commentReshape = Migration{
	ID: "2.12.0/gh_discussion_comment/test_author", Release: release2120, Measurement: "gh_discussion_comment",
	Kind: Reshape, OldTags: []string{"author"}, Families: []string{"discussions", "outbound"}, Account: "user",
	Author: "user", Item: []string{"comment"}, Reach: Current, Carry: map[string]string{"author": "author_login"},
	Why: "a test's reshape of the comment author",
}

// withEntries is the registry with the entries given, for the length of a
// test that is not parallel: the parallel tests of the package run once the
// sequential ones are done, so none of them sees these. An entry the
// registry already holds is not added twice.
func withEntries(t *testing.T, entries ...Migration) {
	t.Helper()
	saved := Registry
	Registry = slices.Clone(saved)
	for _, m := range entries {
		if !slices.ContainsFunc(saved, func(r Migration) bool { return r.ID == m.ID }) {
			Registry = append(Registry, m)
		}
	}
	t.Cleanup(func() { Registry = saved })
}

// withoutEntries is the registry without the entries drop names, for the
// length of a test that is not parallel, as withEntries is.
func withoutEntries(t *testing.T, drop func(Migration) bool) {
	t.Helper()
	saved := Registry
	Registry = slices.DeleteFunc(slices.Clone(saved), drop)
	t.Cleanup(func() { Registry = saved })
}

// newTags is a measurement's tags without the old ones of an entry, which is
// its identity once the entry's release writes it.
func newTags(m Migration) []string {
	tags, _ := Tags(m.Measurement)
	return slices.DeleteFunc(slices.Clone(tags), func(t string) bool { return slices.Contains(m.OldTags, t) })
}

// TestTheReshapeRulesAcceptAndRefuse holds reshapeProblems and carryProblems
// to every rule, an entry that keeps each and one that breaks it.
func TestTheReshapeRulesAcceptAndRefuse(t *testing.T) {
	t.Parallel()
	folded := Migration{
		ID: "2.12.0/gh_notification/test_reason", Release: release2120, Measurement: "gh_notification", Kind: Reshape,
		OldTags: []string{"reason"}, Families: []string{"notifs"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"reason": "thread_reason"}, Why: "a fold",
	}
	ordered := commitReshape
	ordered.Order = map[string][]string{"branch": {"master", "main"}}
	for _, ok := range []Migration{commitReshape, runsReshape, folded, ordered} {
		if problems := reshapeProblems(ok, newTags(ok)); len(problems) > 0 {
			t.Errorf("%s is refused: %v", ok.ID, problems)
		}
	}
	change := func(f func(*Migration)) Migration {
		m := commitReshape
		m.Carry = maps.Clone(m.Carry)
		f(&m)
		return m
	}
	for _, c := range []struct {
		m    Migration
		want string
	}{
		{change(func(m *Migration) { m.Item = nil }), "in 0 ways"},
		{change(func(m *Migration) { m.Measurement, m.Families = "gh_notification", []string{"notifs"} }), "in 2 ways"},
		{change(func(m *Migration) { m.Item = []string{"full_name", "author"} }), `item tag "author"`},
		{change(func(m *Migration) { m.Item, m.After = nil, jobsMoved }), "no move of gh_commit"},
		{change(func(m *Migration) { m.Reach = Whole }), "whole history"},
		{change(func(m *Migration) { m.CarryAll = true }), "whole copy"},
		{change(func(m *Migration) { m.Rule = ruleSupersededRun }), "prune rule"},
		{change(func(m *Migration) { delete(m.Carry, "branch") }), "want every old tag"},
		{change(func(m *Migration) { m.Carry["branch"] = "sha" }), "no field of its own"},
		{change(func(m *Migration) { m.Carry["branch"] = "commit_author" }), "no field of its own"},
		{change(func(m *Migration) { m.CarryBool = []string{"signature"} }), "written as a boolean"},
		{change(func(m *Migration) { m.Order = map[string][]string{"sha": {"a", "b"}} }), "no old tag"},
		{change(func(m *Migration) { m.Order = map[string][]string{"branch": {"main"}} }), "two values or more"},
		{change(func(m *Migration) { m.Order = map[string][]string{"branch": {"main", "main"}} }), "each once"},
		{change(func(m *Migration) { m.Order = map[string][]string{"branch": {"main", "it's"}} }), "no value an order"},
		{change(func(m *Migration) { m.OldTags, m.Carry = nil, nil }), "names no old tag"},
	} {
		problems := reshapeProblems(c.m, newTags(c.m))
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
			t.Errorf("%+v: refused as %v, want a refusal saying %q", c.m, problems, c.want)
		}
	}
	notReshape := commitReshape
	notReshape.Kind, notReshape.Reach = Identity, Whole
	for _, f := range []func(*Migration){
		func(m *Migration) { m.Order = map[string][]string{"author": {"a", "b"}} },
		func(m *Migration) { m.After = runsMoved },
		func(m *Migration) { m.CarryBool = []string{"commit_author"} },
		func(m *Migration) { m.Fold = MigrationFold{Summed: []string{"n"}} },
	} {
		m := notReshape
		f(&m)
		if problems := reshapeProblems(m, newTags(m)); len(problems) != 1 {
			t.Errorf("an identity change naming what only a reshape names is refused as %v", problems)
		}
	}
	// checkCarry, as it was: an identity change read back carries, a value
	// change does not, and a reshape does.
	if problems := carryProblems(notReshape, newTags(notReshape)); len(problems) > 0 {
		t.Errorf("an identity change read back with a carry is refused: %v", problems)
	}
	value := notReshape
	value.Kind, value.Item = Value, nil
	if problems := carryProblems(value, newTags(value)); len(problems) == 0 {
		t.Error("a value change carrying tags over is not refused")
	}
}

// reshapeInput is a plan of commitReshape in every kind of store, with the
// shapes InfluxDB 3, PostgreSQL and Elasticsearch answer.
func reshapeInput(t *testing.T, influx, postgres teardown.Shape, elasticErr error) (Input, map[string]*fakeStore) {
	t.Helper()
	in := upgradeInput(t, nil, nil, nil)
	stores := map[string]*fakeStore{}
	for _, i := range in.Inspectors {
		f, _ := i.(*fakeStore)
		stores[f.name] = f
	}
	stores["influxdb"].shapes = map[string]teardown.Shape{"gh_commit": influx}
	stores["postgres"].shapes = map[string]teardown.Shape{"gh_commit": postgres}
	stores["elasticsearch"].err = elasticErr
	Stamp(in.State, in.Config, "2.12.0")
	in.Release = "2.12.0"
	return in, stores
}

var oldCommits = teardown.Shape{
	Exists: true, Old: []string{"author", "branch"}, Rows: 25831,
	Oldest: time.Date(2017, 9, 13, 0, 0, 0, 0, time.UTC),
}

// TestThePlanSaysAReshapeInEveryStore: pending where the store holds the old
// tags, with what each store's way does and never safe; not needed where it
// holds none; Graphite and InfluxDB 2 a note, keeping the old shape; the SQL
// file and Telegraf decided by the record, Telegraf with the block to run.
func TestThePlanSaysAReshapeInEveryStore(t *testing.T) {
	withEntries(t, commitReshape)
	in, stores := reshapeInput(t, oldCommits, teardown.Shape{Exists: true, Rows: 3}, nil)
	stores["elasticsearch"].shapes = map[string]teardown.Shape{"gh_commit": oldCommits}
	p := Make(t.Context(), in)
	var out bytes.Buffer
	p.Print(&out)
	plan := out.String()
	for store, want := range map[string]Status{
		"influxdb": Pending, "postgres": NotNeeded, "elasticsearch": Pending, "sql": Pending, "telegraf": Pending,
		"graphite": Noted,
	} {
		if it := itemOf(t, p, store, commitReshape.ID); it.Status != want || it.Safe {
			t.Errorf("%s: %s is %s (safe %v), want %s", store, commitReshape.ID, it.Status, it.Safe, want)
		}
	}
	for _, want := range []string{
		"rows of gh_commit carry author and branch as tags: 25831 rows, the oldest dated 2017-09-13",
		"reshape: every row of gh_commit is first written, with author as commit_author and branch as " +
			"default_branch, to ",
		"state-reshape-gh_commit.lp.gz",
		"two rows of one new identity are one, the one whose old tags sort last",
		"reshape: the index is cloned, kept for 24 hours",
		"no row of gh_commit carries author or branch",
		"needs your word: " + reshapedOnlyByYes,
		"Graphite keeps the old shape of every reshape",
		"DO $ghchronicle_reshape$",
		"Nothing was changed.",
	} {
		if !strings.Contains(plan, want) {
			t.Errorf("the plan lacks %q:\n%s", want, plan)
		}
	}
	var item bytes.Buffer
	printItem(&item, itemOf(t, p, "postgres", commitReshape.ID))
	printItem(&item, itemOf(t, p, "influxdb", commitReshape.ID))
	if strings.Contains(item.String(), "carried over: ") || strings.Contains(item.String(), notComingBack) {
		t.Errorf("a reshape is said as a carry from a copy:\n%s", item.String())
	}
	if pg, _ := reshapeAction(in.Config, storeNamed(storesOf(in.Config), "postgres"), "PostgreSQL 18.6",
		commitReshape); !strings.Contains(pg, "reshape in place: one transaction copies the table") {
		t.Errorf("PostgreSQL would %s", pg)
	}
	if it := itemOf(t, p, "telegraf", commitReshape.ID); len(it.Commands) != 1 {
		t.Errorf("Telegraf is handed %v, want the block", it.Commands)
	}

	stores["influxdb"].server = "InfluxDB 2.7.12 OSS"
	if it := itemOf(t, Make(t.Context(), in), "influxdb", commitReshape.ID); it.Status != Noted ||
		!strings.Contains(it.Evidence, "keeps the old shape") {
		t.Errorf("InfluxDB 2 is %s: %s", it.Status, it.Evidence)
	}
}

// TestAReshapeIsNeverAppliedOnItsOwn: under migrate: auto, a start warns of a
// reshape in every store that holds the old shape, with both commands, and
// applies none.
func TestAReshapeIsNeverAppliedOnItsOwn(t *testing.T) {
	withEntries(t, commitReshape)
	for _, service := range []bool{true, false} {
		in, _ := reshapeInput(t, oldCommits, oldCommits, nil)
		in.TrustRecord = true
		var log bytes.Buffer
		s := Start{
			Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true },
			DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes", Service: service, State: in.State,
			Now: in.Now, Log: slog.New(slog.NewTextHandler(&log, nil)),
		}
		if chosen := s.Decide(t.Context()); slices.ContainsFunc(chosen, func(c Chosen) bool {
			return c.Item.Migration.Kind == Reshape
		}) {
			t.Errorf("service %v: a start applies %v", service, chosenIDs(chosen))
		}
		lines := linesOf(log.String(), "level=WARN", `msg="migration pending"`, "migration="+commitReshape.ID,
			`plan="ghchronicle -migrate"`, `apply="ghchronicle -migrate -yes"`, "only -migrate -yes applies one")
		// InfluxDB 3 and PostgreSQL hold it, and the SQL file and Telegraf
		// may; Elasticsearch holds no gh_commit, and Graphite keeps the old
		// shape.
		if len(lines) != 4 {
			t.Errorf("service %v: the reshape is warned of %d times, want once per store that holds it:\n%s",
				service, len(lines), log.String())
		}
	}
}

// TestShapesInEveryKindOfStore: the old shape goes back where the store holds
// it, the record has not settled it, or the store keeps it for good, and the
// new shape where the store holds none or the record says it was reshaped; a
// store that did not answer and has no record is held back.
func TestShapesInEveryKindOfStore(t *testing.T) {
	withEntries(t, commitReshape)
	in, _ := reshapeInput(t, oldCommits, teardown.Shape{Exists: true}, errors.New("connection refused"))
	p := Make(t.Context(), in)
	shapes := Shapes(p, in.State)
	carries := commitReshape.Carry
	for store, old := range map[string]bool{
		"influxdb": true, "postgres": false, "elasticsearch": true, "sql": true, "telegraf": true, "graphite": true,
	} {
		got, named := shapes[store]
		if !named {
			t.Errorf("%s is not named by Shapes", store)
			continue
		}
		if held := maps.Equal(got["gh_commit"], carries); held != old {
			t.Errorf("%s holds the old shape: %v, want %v (%v)", store, held, old, got)
		}
	}
	if _, quiet := shapes["loki"]; quiet {
		t.Error("Loki is given a shape")
	}
	undecided := Undecided(p, in.State)
	if !slices.Contains(undecided["elasticsearch"], "gh_commit") || len(undecided["influxdb"]) > 0 {
		t.Errorf("held back: %v, want Elasticsearch's gh_commit alone", undecided)
	}
	if why := Unanswered(p, in.State)["elasticsearch"]; why == nil || !strings.Contains(why.Error(), "refused") {
		t.Errorf("Elasticsearch is held for %v", why)
	}

	// Recorded: applied in the SQL file and Telegraf, and found not needed
	// by a start in Elasticsearch, whose answer is then not needed.
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	in.State.Stores["sql"].MarkApplied(commitReshape.ID, at)
	in.State.Stores["telegraf"].MarkApplied(commitReshape.ID, at)
	in.State.Stores["elasticsearch"].MarkNotNeeded(commitReshape.ID, at)
	in.State.Stores["graphite"].MarkApplied(commitReshape.ID, at)
	p = Make(t.Context(), in)
	shapes = Shapes(p, in.State)
	for store, old := range map[string]bool{"sql": false, "telegraf": false, "elasticsearch": false, "graphite": true} {
		if held := len(shapes[store]["gh_commit"]) > 0; held != old {
			t.Errorf("recorded, %s holds the old shape: %v, want %v", store, held, old)
		}
	}
	if slices.Contains(Undecided(p, in.State)["elasticsearch"], "gh_commit") {
		t.Error("a store the record settles is still held back")
	}
}

// TestTheSQLFileAndTelegrafKeepTheOldShapeUntilTheReshapeIsRecorded: what
// the file is replayed into, or what Telegraf feeds, may be a table an
// earlier release keyed by the old tags whoever first wrote the sink, so
// neither a record first written by this release nor a state file with no
// record for the sink, which is every run of the Action, hands them the new
// shape; only the reshape recorded applied there does, as for a move.
func TestTheSQLFileAndTelegrafKeepTheOldShapeUntilTheReshapeIsRecorded(t *testing.T) {
	withEntries(t, commitReshape)
	firstWritten, _ := reshapeInput(t, oldCommits, oldCommits, nil)
	firstWritten.State.Stores["sql"].FirstWrittenBy = "2.12.0"
	firstWritten.State.Stores["telegraf"].FirstWrittenBy = "2.12.0"
	unrecorded, _ := reshapeInput(t, oldCommits, oldCommits, nil)
	delete(unrecorded.State.Stores, "sql")
	delete(unrecorded.State.Stores, "telegraf")
	fresh, _ := reshapeInput(t, oldCommits, oldCommits, nil)
	fresh.State.Stores = map[string]*run.StoreRecord{}
	fresh.State.LastRun = nil
	if !fresh.State.Fresh() {
		t.Fatal("the state file is not new")
	}
	for name, in := range map[string]Input{
		"first written by 2.12.0": firstWritten, "no record for the sink": unrecorded, "a new state file": fresh,
	} {
		p := Make(t.Context(), in)
		shapes := Shapes(p, in.State)
		for _, store := range []string{"sql", "telegraf"} {
			if old := shapes[store]["gh_commit"]; !maps.Equal(old, commitReshape.Carry) {
				t.Errorf("%s: %s is handed the old shape %v, want %v", name, store, old, commitReshape.Carry)
			}
			if it := itemOf(t, p, store, commitReshape.ID); it.Status != Pending {
				t.Errorf("%s: %s's reshape is %s (%s), want pending", name, store, it.Status, it.Evidence)
			}
		}
	}
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	firstWritten.State.Stores["sql"].MarkApplied(commitReshape.ID, at)
	if old := Shapes(Make(t.Context(), firstWritten), firstWritten.State)["sql"]["gh_commit"]; len(old) > 0 {
		t.Errorf("a SQL file the reshape is recorded applied in is handed the old shape %v", old)
	}
}

// TestAReshapeWaitsForItsMove: a store that holds no actor any more gets the
// old shape still while the move the reshape waits for is pending there, and
// the new one once the record says the move was applied; -migrate -yes
// refuses the reshape, the store untouched, until then.
func TestAReshapeWaitsForItsMove(t *testing.T) {
	withEntries(t, runsReshape)
	in, stores := reshapeInput(t, teardown.Shape{Exists: true}, teardown.Shape{Exists: true}, nil)
	stores["influxdb"].wholes = map[string]teardown.Whole{"gh_workflow_run": {Exists: true, Movable: true}}
	p := Make(t.Context(), in)
	if old := Shapes(p, in.State)["influxdb"]["gh_workflow_run"]; old["actor"] != "actor_login" {
		t.Errorf("a store whose runs wait for their move is handed %v, want the actor back", old)
	}
	if old := Shapes(p, in.State)["postgres"]["gh_workflow_run"]; len(old) > 0 {
		t.Errorf("a store whose runs hold no row to move is handed %v", old)
	}
	in.State.Stores["influxdb"].MarkApplied(runsMoved, time.Now())
	if old := Shapes(Make(t.Context(), in), in.State)["influxdb"]["gh_workflow_run"]; len(old) > 0 {
		t.Errorf("once the move is applied the store is handed %v", old)
	}

	store := &fakeReshaper{}
	store.name = "influxdb"
	a, _, _ := applyingPrune(t, &store.fakePruner)
	a.Appliers["influxdb"] = Clearing{Store: store, Config: a.Config, Now: time.Now}
	dest := a.State.Stores["influxdb"].Destination
	done, _ := a.Apply(t.Context(), []Chosen{{
		Store: "influxdb", Destination: dest,
		Item: Item{Migration: runsReshape, Status: Pending},
	}})
	if len(done.Results) != 1 || !errors.Is(done.Results[0].Err, teardown.ErrUntouched) || len(store.reshaped) > 0 {
		t.Errorf("a reshape before its move = %+v, and the store reshaped %v", done.Results, store.reshaped)
	}
}

// fakeReshaper is a store that moves, prunes and reshapes, and keeps the order
// it was handed them in.
type fakeReshaper struct {
	fakePruner
	reshaped []teardown.ReshapeSpec
	failMove error
}

func (f *fakeReshaper) Reshape(_ context.Context, spec teardown.ReshapeSpec, at time.Time) (teardown.Aside, error) {
	f.order = append(f.order, "reshape "+spec.Measurement)
	f.reshaped = append(f.reshaped, spec)
	// A second later than the copy a prune of the same table makes, as the
	// stores name two copies of one table in one run.
	at = at.Add(time.Second)
	return teardown.Aside{
		Name:        spec.Measurement + "-" + at.UTC().Format("20060102T150405"),
		Measurement: spec.Measurement, At: at, ByServer: true,
	}, nil
}

func (f *fakeReshaper) Move(ctx context.Context, spec teardown.MoveSpec, at time.Time) (teardown.Aside, error) {
	if f.failMove != nil {
		f.order = append(f.order, "move "+spec.Measurement)
		return teardown.Aside{}, f.failMove
	}
	return f.fakePruner.Move(ctx, spec, at)
}

// TestAReshapeRunsAfterTheMoveAndBeforeThePrune: whatever the order chosen,
// -migrate -yes moves a table, then reshapes it, then prunes it, so a prune
// or a rename compares rows by the identity the reshape left; the reshape is
// handed its old tags, carries, the new identity and its own spool, and is
// recorded applied with its copy.
func TestAReshapeRunsAfterTheMoveAndBeforeThePrune(t *testing.T) {
	t.Parallel()
	store := &fakeReshaper{}
	store.rows = []teardown.Row{closedRow, closedTrue}
	store.name = "influxdb"
	a, chosen, _ := applyingPrune(t, &store.fakePruner)
	a.Appliers["influxdb"] = Clearing{Store: store, Config: a.Config, Now: a.Now}
	dest := a.State.Stores["influxdb"].Destination
	chosen = append([]Chosen{{Store: "influxdb", Destination: dest, Item: Item{Migration: runsReshape, Status: Pending}}},
		chosen...)
	if _, err := a.Apply(t.Context(), chosen); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.order, []string{"move gh_workflow_run", "reshape gh_workflow_run", "prune gh_workflow_run"}) {
		t.Fatalf("the store was handed %v", store.order)
	}
	spec := store.reshaped[0]
	if !slices.Equal(spec.OldTags, []string{"actor"}) || spec.Carry["actor"] != "actor_login" ||
		slices.Contains(spec.Tags, "actor") || !slices.Contains(spec.Tags, "workflow") ||
		!strings.HasSuffix(spec.Spool, "state-reshape-gh_workflow_run.lp.gz") ||
		!slices.Equal(spec.Steps, []string{runsReshape.ID}) {
		t.Errorf("the store was asked to reshape %+v", spec)
	}
	rec := a.State.Stores["influxdb"]
	if _, ok := rec.Applied[runsReshape.ID]; !ok {
		t.Errorf("the reshape is not recorded applied: %+v", rec.Applied)
	}
	if !slices.ContainsFunc(rec.SetAside, func(s run.Aside) bool { return s.Migration == runsReshape.ID }) {
		t.Errorf("the reshape's copy is not kept on record: %+v", rec.SetAside)
	}

	// A move that fails leaves the reshape that waits for it undone.
	failing := &fakeReshaper{failMove: fmt.Errorf("busy: %w", teardown.ErrUntouched)}
	failing.name = "influxdb"
	b, moves, _ := applyingPrune(t, &failing.fakePruner)
	b.Appliers["influxdb"] = Clearing{Store: failing, Config: b.Config, Now: b.Now}
	done, _ := b.Apply(t.Context(), append(moves[1:], Chosen{
		Store: "influxdb", Destination: dest,
		Item: Item{Migration: runsReshape, Status: Pending},
	}))
	if len(failing.reshaped) > 0 || !slices.ContainsFunc(done.Results, func(r Result) bool {
		return r.Item.Migration.ID == runsReshape.ID && errors.Is(r.Err, teardown.ErrUntouched)
	}) {
		t.Errorf("a reshape whose move failed ran: %v, %+v", failing.reshaped, done.Results)
	}
}

// TestTheSQLFileAndTelegrafAreHandedTheReshape: the SQL file is written the
// block, and Telegraf's operator is handed it; each is recorded on that.
func TestTheSQLFileAndTelegrafAreHandedTheReshape(t *testing.T) {
	t.Parallel()
	sql := &dropRecorder{}
	it := Item{Migration: commitReshape, Status: Pending}
	out, err := Dropping{Sink: sql, Path: "/srv/points.sql"}.Reshape(t.Context(), it)
	if err != nil || len(sql.statements) != 1 || !strings.Contains(sql.statements[0], "DO $ghchronicle_reshape$") ||
		!strings.Contains(out.Did, "author as commit_author") {
		t.Errorf("the SQL file was written %v (%+v, %v)", sql.statements, out, err)
	}
	it.Action, it.Commands = "rewrite it", []string{"DO $x$ BEGIN END $x$;"}
	if out, err = (Instructions{}).Reshape(t.Context(), it); err != nil || len(out.Commands) != 1 {
		t.Errorf("Telegraf's operator was handed %+v, %v", out, err)
	}
}

// TestAPinnedTagAReshapeMovedIsAskedAsItsField: the pinned 2.6.1 entry names
// author as the tag that says who wrote a comment; in a store where a
// reshape made it the field author_login, whose rows a store holds is asked
// of the field, so the account's own comments on a repository no longer
// covered are left out of what is lost, as they were before the reshape.
func TestAPinnedTagAReshapeMovedIsAskedAsItsField(t *testing.T) {
	withEntries(t, commentReshape)
	shapes := map[string]teardown.Shape{"gh_discussion_comment": {Exists: true, Old: []string{"is_answer"}, Rows: 2}}
	in := upgradeInput(t, shapes, shapes, shapes)
	Stamp(in.State, in.Config, "2.12.0")
	for _, i := range in.Inspectors {
		f, _ := i.(*fakeStore)
		f.rows = map[string][]map[string]string{"gh_discussion_comment": {
			{"user": "octocat", "author_login": "octocat", "full_name": "octocat/gone"},
			{"user": "octocat", "author_login": "hubot", "full_name": "octocat/hello-world"},
		}}
	}
	in.State.Stores["postgres"].MarkApplied(commentReshape.ID, time.Now())
	p := Make(t.Context(), in)
	if lost := itemOf(t, p, "postgres", comments).Lost; len(lost) > 0 {
		t.Errorf("a store reshaped loses %v, want the account's own comment left out by its field", lost)
	}
	if lost := itemOf(t, p, "influxdb", comments).Lost; len(lost) != 1 {
		t.Errorf("a store not reshaped, asked of the tag it does not hold, loses %v, want the comment on octocat/gone",
			lost)
	}
}

// TestAReshapeLeftUnfinishedIsNeverFrozen: InfluxDB 3's table that a
// reshape set aside and has not written back is pending, to be written back,
// even when nothing this configuration runs writes the measurement any more,
// and the store holds the new shape meanwhile: the table holds only rows
// written back.
func TestAReshapeLeftUnfinishedIsNeverFrozen(t *testing.T) {
	withEntries(t, commitReshape)
	in, _ := reshapeInput(t, oldCommits, oldCommits, nil)
	in.Config.Every = config.Every{Families: map[string]string{"commits": "0"}}
	in.Config.StateFile = filepath.Join(t.TempDir(), "state.json")
	if err := in.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	if it := itemOf(t, Make(t.Context(), in), "influxdb", commitReshape.ID); it.Status != Frozen {
		t.Fatalf("with commits off the reshape is %s, want frozen", it.Status)
	}
	spool := in.Config.ReshapeFile("gh_commit")
	if err := os.WriteFile(spool, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state := []byte(`{"measurement":"gh_commit","kind":"reshape","rows":3,"days":{},"clear_sent":"2026-12-14T09:00:00Z"}`)
	if err := os.WriteFile(spool+".json", state, 0o600); err != nil {
		t.Fatal(err)
	}
	p := Make(t.Context(), in)
	it := itemOf(t, p, "influxdb", commitReshape.ID)
	if it.Status != Pending || !it.Unfinished || !strings.Contains(it.Evidence, "has not written all of") {
		t.Errorf("a reshape left unfinished with commits off is %s: %s", it.Status, it.Evidence)
	}
	if old := Shapes(p, in.State)["influxdb"]["gh_commit"]; len(old) > 0 {
		t.Errorf("a table written back from a reshape's spool is handed the old shape %v", old)
	}
}

// clearReshaper is a store that clears and reshapes, keeping the order it was
// handed them in, and fails the reshape with reshapeErr.
type clearReshaper struct {
	order      []string
	reshapeErr error
}

func (c *clearReshaper) Apply(_ context.Context, it Item) (Outcome, error) {
	c.order = append(c.order, "clear "+it.Migration.ID)
	return Outcome{Did: "set aside", Aside: it.Migration.Measurement + "-20261214T090000"}, nil
}

func (c *clearReshaper) Reshape(_ context.Context, it Item) (Outcome, error) {
	c.order = append(c.order, "reshape "+it.Migration.ID)
	if c.reshapeErr != nil {
		return Outcome{}, c.reshapeErr
	}
	return Outcome{Did: "nothing held an old tag"}, nil
}

// TestARefillIsWrittenInTheShapeTheStoreHoldsOnceTheReshapesAreApplied: a
// clear and a reshape of one measurement chosen in one -migrate -yes. The
// clear sets the table aside and the reshape finds it empty, so the store
// holds the new shape when the refill writes, and Settled, which tells the
// run's sinks so, is called once the reshape is recorded and before the
// refill: written in the old shape, the refill was a second row of every
// comment beside what the next sweep writes. A reshape that failed leaves the
// store in the old shape, and the refill is written in it.
func TestARefillIsWrittenInTheShapeTheStoreHoldsOnceTheReshapesAreApplied(t *testing.T) {
	// The test's own reshape of the author stands for the registry's.
	withoutEntries(t, func(m Migration) bool { return m.ID == "2.12.0/gh_discussion_comment/author" })
	withEntries(t, commentReshape)
	for _, c := range []struct {
		name      string
		reshape   error
		wantShape map[string]string
	}{
		{name: "reshaped", wantShape: nil},
		{
			name: "the reshape failed", reshape: fmt.Errorf("busy: %w", teardown.ErrUntouched),
			wantShape: commentReshape.Carry,
		},
	} {
		shapes := oldShape()
		held := shapes["gh_discussion_comment"]
		held.Old = []string{"is_answer", "author"}
		shapes["gh_discussion_comment"] = held
		in := upgradeInput(t, shapes, shapes, nil, "octocat")
		Stamp(in.State, in.Config, in.Release)
		p := Make(t.Context(), in)
		cleared, reshape := itemOf(t, p, "influxdb", comments), itemOf(t, p, "influxdb", commentReshape.ID)
		if cleared.Status != Pending || reshape.Status != Pending || len(cleared.Refill) == 0 {
			t.Fatalf("%s: the clear is %s and the reshape %s, want both pending", c.name, cleared.Status, reshape.Status)
		}
		if old := Shapes(p, in.State)["influxdb"]["gh_discussion_comment"]; !maps.Equal(old, commentReshape.Carry) {
			t.Fatalf("%s: before anything is applied the store is handed %v", c.name, old)
		}
		store := &clearReshaper{reshapeErr: c.reshape}
		var events []string
		var atRefill map[string]string
		dest := in.State.Stores["influxdb"].Destination
		var log bytes.Buffer
		a := Applying{
			Config: in.Config, State: in.State, Save: func() error { return nil },
			Appliers: map[string]Applier{"influxdb": store},
			Refill: func(context.Context, RefillWalk) error {
				events = append(events, "refill")
				return nil
			},
			Settled: func() {
				events = append(events, "settled")
				atRefill = Shapes(p, in.State)["influxdb"]["gh_discussion_comment"]
			},
			Now: time.Now, Log: slog.New(slog.NewTextHandler(&log, nil)),
		}
		if _, err := a.Apply(t.Context(), []Chosen{
			{Store: "influxdb", Destination: dest, Item: reshape},
			{Store: "influxdb", Destination: dest, Item: cleared},
		}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if want := []string{"clear " + comments, "reshape " + commentReshape.ID}; !slices.Equal(store.order, want) {
			t.Errorf("%s: the store was handed %v, want %v", c.name, store.order, want)
		}
		if !slices.Equal(events, []string{"settled", "refill"}) {
			t.Errorf("%s: %v, want the sinks settled once and before the refill", c.name, events)
		}
		if !maps.Equal(atRefill, c.wantShape) {
			t.Errorf("%s: the refill is written with %v put back, want %v", c.name, atRefill, c.wantShape)
		}
	}
}

// TestACarriedRowTakesTheShapeTheStoreHolds: a row carried back from a copy
// is in the shape the store held when it was set aside; written into a store
// reshaped since, each old tag goes into its field, which a field it already
// holds keeps, a boolean where the entry says so, and into one that keeps the
// old shape it stays a tag.
func TestACarriedRowTakesTheShapeTheStoreHolds(t *testing.T) {
	flag := Migration{
		ID: "2.12.0/gh_contribution_day_repo/test_private", Release: release2120, Measurement: "gh_contribution_day_repo",
		Kind: Reshape, OldTags: []string{"private"}, Families: []string{"account"}, Account: "user", Reach: Current,
		Item: []string{"full_name"}, Carry: map[string]string{"private": "repo_private"},
		CarryBool: []string{"repo_private"}, Why: "a test's boolean carry",
	}
	withEntries(t, commitReshape, flag)
	points := []sink.Point{
		{
			Measurement: "gh_commit", Tags: map[string]string{"sha": "a", "author": "zgy", "branch": "main"},
			Fields: map[string]any{"additions": int64(1)},
		},
		{
			Measurement: "gh_commit", Tags: map[string]string{"sha": "b", "author": "old", "branch": ""},
			Fields: map[string]any{"commit_author": "new"},
		},
		{
			Measurement: "gh_contribution_day_repo", Tags: map[string]string{"full_name": "o/r", "private": "true"},
			Fields: map[string]any{"commits": int64(2)},
		},
		{Measurement: "gh_star_given", Tags: map[string]string{"user": "octocat"}},
	}
	got := InShape(points, nil)
	want := []sink.Point{
		{
			Measurement: "gh_commit", Tags: map[string]string{"sha": "a"},
			Fields: map[string]any{"additions": int64(1), "commit_author": "zgy", "default_branch": "main"},
		},
		{Measurement: "gh_commit", Tags: map[string]string{"sha": "b"}, Fields: map[string]any{"commit_author": "new"}},
		{
			Measurement: "gh_contribution_day_repo", Tags: map[string]string{"full_name": "o/r"},
			Fields: map[string]any{"commits": int64(2), "repo_private": true},
		},
		{Measurement: "gh_star_given", Tags: map[string]string{"user": "octocat"}},
	}
	for i := range want {
		if !maps.Equal(got[i].Tags, want[i].Tags) || fmt.Sprint(got[i].Fields) != fmt.Sprint(want[i].Fields) {
			t.Errorf("point %d became %v %v, want %v %v", i, got[i].Tags, got[i].Fields, want[i].Tags, want[i].Fields)
		}
	}
	if points[0].Tags["author"] != "zgy" || points[0].Fields["commit_author"] != nil {
		t.Errorf("the points handed in were changed: %v %v", points[0].Tags, points[0].Fields)
	}
	kept := InShape(points[:1], map[string]map[string]string{"gh_commit": commitReshape.Carry})
	if kept[0].Tags["author"] != "zgy" || kept[0].Tags["branch"] != "main" {
		t.Errorf("a store in the old shape is handed %v", kept[0].Tags)
	}
}

// TestAReshapeCutShortIsResumedBeforeTheMoveItWaitsFor: a run whose plan
// found the move not needed, which -migrate -yes does not record, spooled the
// reshape, set the table aside and stopped before it wrote it back. Asked
// again the move waits for that spool, so the reshape is written back first,
// not refused for waiting on the move, the store is handed the new shape of
// what the table holds back, and the plan says no wait.
func TestAReshapeCutShortIsResumedBeforeTheMoveItWaitsFor(t *testing.T) {
	withEntries(t, runsReshape)
	in, stores := reshapeInput(t, teardown.Shape{Exists: true}, teardown.Shape{Exists: true}, nil)
	stores["influxdb"].shapes["gh_workflow_run"] = teardown.Shape{Exists: true, Old: []string{"actor"}, Rows: 3}
	stores["influxdb"].wholes = map[string]teardown.Whole{"gh_workflow_run": {Exists: true}}
	in.Config.StateFile = filepath.Join(t.TempDir(), "state.json")
	spool := in.Config.ReshapeFile("gh_workflow_run")
	if err := os.WriteFile(spool, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state := []byte(`{"measurement":"gh_workflow_run","kind":"reshape","rows":3,"days":{},` +
		`"clear_sent":"2026-12-14T09:00:00Z","steps":["` + runsReshape.ID + `"]}`)
	if err := os.WriteFile(spool+".json", state, 0o600); err != nil {
		t.Fatal(err)
	}
	p := Make(t.Context(), in)
	reshape, move := itemOf(t, p, "influxdb", runsReshape.ID), itemOf(t, p, "influxdb", runsMoved)
	if reshape.Status != Pending || !reshape.Unfinished || move.Status != Pending {
		t.Fatalf("the reshape is %s (unfinished %v) and the move %s", reshape.Status, reshape.Unfinished, move.Status)
	}
	if strings.Contains(reshape.Action, "it waits for") {
		t.Errorf("a reshape whose spool waits says it waits for its move: %s", reshape.Action)
	}
	if old := Shapes(p, in.State)["influxdb"]["gh_workflow_run"]; len(old) > 0 {
		t.Errorf("a table written back from a reshape's spool is handed the old shape %v", old)
	}

	store := &fakeReshaper{}
	store.name = "influxdb"
	a, _, _ := applyingPrune(t, &store.fakePruner)
	a.Config, a.State = in.Config, in.State
	a.Appliers["influxdb"] = Clearing{Store: store, Config: in.Config, Now: time.Now}
	dest := in.State.Stores["influxdb"].Destination
	done, _ := a.Apply(t.Context(), []Chosen{
		{Store: "influxdb", Destination: dest, Item: move},
		{Store: "influxdb", Destination: dest, Item: reshape},
	})
	for _, r := range done.Results {
		if r.Err != nil {
			t.Errorf("%s failed: %v", r.Item.Migration.ID, r.Err)
		}
	}
	if want := []string{"reshape gh_workflow_run", "move gh_workflow_run"}; !slices.Equal(store.order, want) {
		t.Errorf("the store was handed %v, want %v", store.order, want)
	}
}

// TestAPinnedAuthorAReshapeMadeAFieldHoldsTogether: once a reshape of a later
// release makes the comment author a field, identity.json no longer lists it,
// and the pinned 2.6.1 entry, which may not be edited, still names it as the
// tag that says who wrote a row. The registry's rule takes it, since the plan
// asks a store the reshape is settled in for the field; a tag no reshape
// made a field is still refused, and so is one a reshape of the same or an
// earlier release made one.
func TestAPinnedAuthorAReshapeMadeAFieldHoldsTogether(t *testing.T) {
	pinned := Registry[slices.IndexFunc(Registry, func(m Migration) bool { return m.ID == comments })]
	tags, _ := Tags(pinned.Measurement)
	without := slices.DeleteFunc(slices.Clone(tags), func(t string) bool { return t == "author" })
	withoutEntries(t, func(m Migration) bool {
		return m.Kind == Reshape && m.Measurement == pinned.Measurement
	})
	if problems := authorProblems(pinned, without); len(problems) != 1 {
		t.Errorf("with no reshape of the author, the rule found %v, want it refused", problems)
	}
	withEntries(t, commentReshape)
	if problems := authorProblems(pinned, without); len(problems) > 0 {
		t.Errorf("the pinned entry whose author a later reshape made a field is refused: %v", problems)
	}
	other := pinned
	other.Author = "user_login"
	if problems := authorProblems(other, without); len(problems) != 1 {
		t.Errorf("an author no reshape made a field gave %v, want it refused", problems)
	}
	same := commentReshape
	same.Author = "author"
	if problems := authorProblems(same, without); len(problems) != 1 {
		t.Errorf("an author its own release made a field gave %v, want it refused", problems)
	}
}
