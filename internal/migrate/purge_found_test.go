package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// TestACopyFoundBeforeItsDayIsPurgedBetweenSweeps: a service started on a new
// state file asks the stores for their copies once, at its start, and the
// purges between its sweeps ask nothing. A copy a rename's removal or a prune
// set aside less than a day before was listed then and forgotten, and stayed
// for good. It is recorded as found, purged by a later purge that asks the
// store nothing, and nothing else is purged or listed.
func TestACopyFoundBeforeItsDayIsPurgedBetweenSweeps(t *testing.T) {
	t.Parallel()
	cfg := planConfig(t, t.TempDir(), nil)
	state := run.LoadState("")
	Stamp(state, cfg, "2.11.0")
	at := time.Date(2026, 12, 9, 11, 19, 11, 0, time.UTC)
	const copyName = "ghchronicle-gh_commit-20261209t111911"
	es := &fakePurger{name: "elasticsearch", listed: []teardown.Aside{
		{Name: copyName, Measurement: "gh_commit", At: at},
	}}
	pg := &fakePurger{name: "postgres"}
	saves := 0
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	started := Purging{
		Config: cfg, State: state, Save: func() error { saves++; return nil },
		Purgers: []teardown.Purger{pg, es}, Ask: true, Now: at.Add(time.Hour), Log: log,
	}
	if next := started.Run(t.Context()); !next.Equal(at.Add(teardown.Grace)) {
		t.Errorf("the next purge is due %s, want a day after the copy was made", next)
	}
	if slices.ContainsFunc(es.calls, func(c string) bool { return strings.HasPrefix(c, "purge ") }) {
		t.Errorf("a copy not yet a day old was purged: %v", es.calls)
	}
	rec := state.Stores["elasticsearch"]
	if len(rec.SetAside) != 1 || rec.SetAside[0].Name != copyName || !rec.SetAside[0].Found ||
		rec.SetAside[0].Migration != "" || !rec.SetAside[0].At.Equal(at) || saves != 1 {
		t.Fatalf("recorded %+v with %d saves, want the copy found, unnamed by any change, saved", rec.SetAside, saves)
	}
	if len(state.Stores["postgres"].SetAside) != 0 {
		t.Errorf("postgres listed nothing and recorded %v", state.Stores["postgres"].SetAside)
	}

	es.calls, pg.calls = nil, nil
	between := started
	between.Ask, between.Now = false, at.Add(teardown.Grace+time.Minute)
	between.Run(t.Context())
	if !slices.Equal(es.calls, []string{"purge " + copyName}) || len(pg.calls) != 0 {
		t.Errorf("between sweeps elasticsearch was sent %v and postgres %v, want the one purge", es.calls, pg.calls)
	}
	if len(rec.SetAside) != 0 || saves != 2 {
		t.Errorf("after the purge the record holds %v, %d saves", rec.SetAside, saves)
	}
}

// TestAFoundCopyIsNoChangesToCarry: a copy recorded as found may be a
// rename's or a prune's, whose rows a carry must not write back, so no refill
// reads from it; a record older than the change's ID still names the change
// by its measurement. The purge keeps it while the measurement's refill is
// owed, since nothing says it is not that change's copy.
func TestAFoundCopyIsNoChangesToCarry(t *testing.T) {
	t.Parallel()
	m, ok := registered("2.10.0/gh_star_given/language")
	if !ok || !m.CarryAll {
		t.Fatalf("the change carries no copy whole: %+v", m)
	}
	at := time.Date(2026, 12, 8, 19, 48, 29, 0, time.UTC)
	found := run.Aside{Name: "gh_star_given-20261209T111939", Measurement: "gh_star_given", At: at.Add(16 * time.Hour), Found: true}
	legacy := run.Aside{Name: "gh_star_given-20261208T194829", Measurement: "gh_star_given", At: at}
	rec := &run.StoreRecord{
		SetAside: []run.Aside{found, legacy},
		Refill:   &run.Refill{Migrations: []string{m.ID}, Measurements: []string{m.Measurement}},
	}
	if got := uncarried(rec, m); len(got) != 1 || got[0].Name != legacy.Name {
		t.Errorf("the refill would carry %v, want the change's own copy alone", got)
	}
	if got, kept := newestAside(rec, m); !kept || got.Name != legacy.Name {
		t.Errorf("the refill would reconcile with %v, want the change's own copy", got)
	}
	if !backs(rec, found) {
		t.Error("a found copy of a measurement whose refill is owed would be purged")
	}
	rec.Refill = nil
	if backs(rec, found) {
		t.Error("a found copy is held back with no refill owed")
	}
}

// listingStore is a store that lists the copies it holds, as PostgreSQL,
// Elasticsearch and InfluxDB 3 do, and counts every question.
type listingStore struct {
	*fakeStore
	listed []teardown.Aside
	asked  [][]string
}

func (l *listingStore) Asides(_ context.Context, ms []string) ([]teardown.Aside, error) {
	l.asked = append(l.asked, ms)
	return slices.DeleteFunc(slices.Clone(l.listed), func(a teardown.Aside) bool {
		return !slices.Contains(ms, a.Measurement)
	}), nil
}

// TestThePlanListsEveryCopyAStoreHolds: -migrate asks each store for every
// copy of every measurement a migration, a prune or a rename's removal sets
// aside, so a copy the state file does not name is listed beside the ones it
// does, and the plan says what purges it. The dry run asks and changes
// nothing: not the state file, and no purge.
func TestThePlanListsEveryCopyAStoreHolds(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	Stamp(in.State, in.Config, in.Release)
	at := time.Date(2026, 9, 27, 11, 19, 11, 0, time.UTC)
	recorded := run.Aside{
		Name: "gh_workflow_run-20260927T111948", Measurement: "gh_workflow_run",
		Migration: "2.11.0/gh_workflow_run/superseded", At: at.Add(37 * time.Second),
	}
	in.State.Stores["postgres"].KeepAside(recorded)
	pg := &listingStore{fakeStore: in.Inspectors[1].(*fakeStore), listed: []teardown.Aside{
		{Name: "gh_commit-20260927T111911", Measurement: "gh_commit", At: at},
		{Name: recorded.Name, Measurement: recorded.Measurement, At: recorded.At},
	}}
	influx := &listingStore{fakeStore: in.Inspectors[0].(*fakeStore), listed: []teardown.Aside{{
		Name: "gh_traffic-20260927T111940", Measurement: "gh_traffic", At: at.Add(29 * time.Second), ByServer: true,
		Until: at.Add(29*time.Second + teardown.ServerKeeps),
	}}}
	in.Inspectors[0], in.Inspectors[1] = influx, pg
	before, err := json.Marshal(in.State)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	plan := Make(t.Context(), in)
	plan.Print(&out)
	for _, s := range []*listingStore{pg, influx} {
		if len(s.asked) != 1 || !slices.Equal(s.asked[0], copied()) {
			t.Errorf("%s was asked about copies of %v, want every measurement a copy can be of", s.name, s.asked)
		}
	}
	for _, want := range []string{
		"  kept aside  gh_commit-20260927T111911, set aside 2026-09-27 11:19 UTC, purged by ghchronicle after " +
			"2026-09-28 11:19 UTC once recorded: the state file does not name it, and -migrate -yes or a start on a " +
			"new state file records it\n",
		"  kept aside  2.11.0/gh_workflow_run/superseded: gh_workflow_run-20260927T111948, set aside " +
			"2026-09-27 11:19 UTC, purged by ghchronicle after 2026-09-28 11:19 UTC\n",
		"  kept aside  gh_traffic-20260927T111940, set aside 2026-09-27 11:19 UTC, purged by the store itself " +
			"after 2026-09-30 11:19 UTC\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan does not say %q:\n%s", want, out.String())
		}
	}
	if n := strings.Count(out.String(), "gh_workflow_run-20260927T111948"); n != 1 {
		t.Errorf("the copy both the record and the store name is listed %d times", n)
	}
	after, err := json.Marshal(in.State)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the dry run changed the state file:\nbefore %s\nafter  %s", before, after)
	}
}
