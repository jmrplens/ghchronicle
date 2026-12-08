//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// What the moves of 2.10.0 do to the real stores: runs as 2.9.0 wrote them,
// each at the second it finished, found by the plan, which changes nothing;
// then moved by each store's own way, PostgreSQL in place in one transaction,
// Elasticsearch writing each document before it deletes the one it came
// from, InfluxDB 3 through a spool; after which every run is at the instant
// sink.Within gives it, no run is lost, the row without an id stays at its
// second, a copy of what each store held is kept, and nothing else, neither
// gh_repo nor the same measurement in a second namespace, has changed. A
// second move moves nothing, and a sink moved since writes a run onto the
// row the move made of it.

const (
	instantsNamespace = "migrate14instants"
	instantsOther     = "migrate14instantsother"
)

// oldRuns is what 2.9.0 wrote: two runs of the account's November that
// finished in different seconds, one written before run_id existed, and a
// repository row beside them.
func oldRuns(now time.Time) []sink.Point {
	at := now.Add(-48 * time.Hour).Truncate(time.Second)
	run := func(id int64, when time.Time) sink.Point {
		return sink.Point{
			Measurement: "gh_workflow_run", Time: when,
			Tags:   map[string]string{"owner": "o", "repo": "r", "full_name": "o/r", "workflow": "ci", "event": "push", "conclusion": "success", "actor": "o"},
			Fields: map[string]any{"run_id": id, "duration_seconds": int64(60), "success": true},
		}
	}
	noID := run(0, at.Add(2*time.Second))
	delete(noID.Fields, "run_id")
	noID.Tags["workflow"] = "old"
	return []sink.Point{
		run(19400000001, at), run(19400000777, at.Add(time.Second)), noID,
		{Measurement: "gh_repo", Time: at, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

func instantsConfig(t *testing.T, s *Stack, ns, state string) *config.Config {
	t.Helper()
	cfg := alertsConfig(t, s, ns)
	cfg.StateFile = state
	return cfg
}

// seedRuns writes 2.9.0's rows into the three stores of a namespace, and
// drops them when the test ends.
func seedRuns(ctx context.Context, t *testing.T, s *Stack, ns string, points []sink.Point) {
	t.Helper()
	cfg := alertsConfig(t, s, ns)
	if _, err := s.Psql(ctx, "DROP SCHEMA IF EXISTS "+ns+" CASCADE; CREATE SCHEMA "+ns+";"); err != nil {
		t.Fatal(err)
	}
	pg := sink.NewPostgres(cfg.Sinks.Postgres.DSN, 10)
	influx := sink.NewInflux(s.InfluxURL, s.InfluxToken, "", ns, 10, 10*time.Second)
	es := sink.NewElasticsearch(s.ElasticsearchURL, ns, "", "", "", 10, 10*time.Second)
	for _, w := range []sink.Sink{pg, influx, es} {
		if _, err := w.Write(ctx, points); err != nil {
			t.Fatalf("seeding %s: %v", w.Name(), err)
		}
		_ = w.Close()
	}
	t.Cleanup(func() {
		bg := context.WithoutCancel(ctx)
		_, _ = s.Psql(bg, "DROP SCHEMA IF EXISTS "+ns+" CASCADE;")
		storeCall(bg, t, "DELETE", s.InfluxURL+"/api/v3/configure/database?db="+ns, "", "")
		for _, index := range refillIndices(bg, t, s, ns) {
			storeCall(bg, t, "DELETE", s.ElasticsearchURL+"/"+index, "", "")
		}
	})
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+ns+"-*/_refresh", "", "")
}

// runsHeld is every instant each store holds a run at, and how many repository
// rows, one string so a before and an after compare in one go.
func runsHeld(ctx context.Context, t *testing.T, s *Stack, ns string) string {
	t.Helper()
	var b strings.Builder
	var influx []struct {
		Time string `json:"time"`
	}
	asideInfluxSQL(ctx, t, s, ns, `SELECT "time" FROM "gh_workflow_run" ORDER BY "time"`, &influx)
	var times []string
	for _, r := range influx {
		times = append(times, r.Time)
	}
	fmt.Fprintf(&b, "influxdb %v repo=%d ", times, asideInfluxCount(ctx, t, s, ns, "gh_repo"))
	fmt.Fprintf(&b, "postgres %v repo=%v ", asidePsql(ctx, t, s,
		`SELECT to_char("time" AT TIME ZONE 'UTC', 'HH24:MI:SS.US') FROM `+ns+`.gh_workflow_run ORDER BY 1`),
		asidePsql(ctx, t, s, "SELECT count(*) FROM "+ns+".gh_repo"))
	fmt.Fprintf(&b, "elasticsearch runs=%d repo=%d", asideESCount(ctx, t, s, ns+"-gh_workflow_run", ""),
		asideESCount(ctx, t, s, ns+"-gh_repo", ""))
	return b.String()
}

func TestTheRunsAreMovedToTheirOwnInstantsInEveryStore(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	now := time.Now().UTC()
	points := oldRuns(now)
	seedRuns(ctx, t, s, instantsNamespace, points)
	seedRuns(ctx, t, s, instantsOther, points)
	cfg := instantsConfig(t, s, instantsNamespace, filepath.Join(t.TempDir(), "state.json"))
	other := runsHeld(ctx, t, s, instantsOther)

	planChangesNothing(ctx, t, s, cfg, now)

	tags, _ := migrate.Tags("gh_workflow_run")
	spec := teardown.MoveSpec{
		Measurement: "gh_workflow_run", Moved: "run_id", Tags: tags, Spool: cfg.MoveFile("gh_workflow_run"),
	}
	movers := teardown.Movers(teardown.Clearers(cfg))
	if names := slices.Sorted(maps.Keys(movers)); !slices.Equal(names, []string{"elasticsearch", "influxdb", "postgres"}) {
		t.Fatalf("the stores that can move are %v", names)
	}
	at := time.Now().UTC()
	for name, m := range movers {
		aside, err := m.Move(ctx, spec, at)
		if err != nil || aside.Name == "" {
			t.Fatalf("%s: %+v, %v", name, aside, err)
		}
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+instantsNamespace+"-*/_refresh", "", "")

	everyRunAtItsInstant(ctx, t, s, points[0].Time)
	if got := runsHeld(ctx, t, s, instantsOther); got != other {
		t.Errorf("the other namespace changed:\nbefore %s\nafter  %s", other, got)
	}
	for _, m := range movers {
		if w, err := m.(teardown.WholeAsker).Whole(ctx, spec); err != nil || w.Movable {
			t.Errorf("%s after the move: %+v, %v", m.Name(), w, err)
		}
	}
	aSecondMoveMovesNothing(ctx, t, s, movers, spec, at.Add(time.Hour))

	// A sink moved since writes the run onto the row the move made of it.
	pg := sink.Settle(sink.NewPostgres(cfg.Sinks.Postgres.DSN, 10), sink.Moved)
	defer pg.Close()
	rewritten := points[0]
	rewritten.Own = 19400000001
	if _, err := pg.Write(ctx, []sink.Point{rewritten}); err != nil {
		t.Fatal(err)
	}
	if got := asidePsql(ctx, t, s, "SELECT count(*) FROM "+instantsNamespace+".gh_workflow_run"); !slices.Equal(got, []string{"3"}) {
		t.Errorf("a run written again at its own instant beside the moved one makes %v rows", got)
	}
}

// planChangesNothing: the plan finds the move pending in every store, by
// nobody's word but somebody's, changes nothing, and tells no store to
// receive runs at their own instants yet.
func planChangesNothing(ctx context.Context, t *testing.T, s *Stack, cfg *config.Config, now time.Time) {
	t.Helper()
	before := runsHeld(ctx, t, s, instantsNamespace)
	plan := migrate.Make(ctx, migrate.Input{
		Config: cfg, State: run.LoadState(cfg.StateFile), Release: "2.10.0", Now: now,
		Repos: []string{"o/r"}, ReposKnown: true,
	})
	const runs = "2.10.0/gh_workflow_run/instant"
	for _, st := range plan.Stores {
		if st.Err != nil {
			t.Fatalf("%s did not answer: %v", st.Name, st.Err)
		}
		for _, it := range st.Items {
			if it.Migration.ID == runs && (it.Status != migrate.Pending || it.Safe || len(it.Refill) > 0) {
				t.Errorf("%s in %s is %s (%s), safe %v, refill %v", runs, st.Name, it.Status, it.Evidence, it.Safe, it.Refill)
			}
		}
	}
	if after := runsHeld(ctx, t, s, instantsNamespace); after != before {
		t.Errorf("the plan changed the stores:\nbefore %s\nafter  %s", before, after)
	}
	if moved := migrate.Instants(plan, run.LoadState(cfg.StateFile)); moved["postgres"]["gh_workflow_run"] {
		t.Errorf("a store holding runs on the second is told to receive them at their own instants")
	}
}

// everyRunAtItsInstant: each run with an id is at the instant sink.Within
// gives it, the one without stays on its second, and nothing was lost.
func everyRunAtItsInstant(ctx context.Context, t *testing.T, s *Stack, first time.Time) {
	t.Helper()
	held := runsHeld(ctx, t, s, instantsNamespace)
	for _, want := range []string{
		sink.Within(first, 19400000001).Format("15:04:05.000000"),
		sink.Within(first.Add(time.Second), 19400000777).Format("15:04:05.000000"),
		first.Add(2 * time.Second).Format("15:04:05.000000"),
	} {
		if !strings.Contains(held, want) {
			t.Errorf("after the move PostgreSQL holds no run at %s: %s", want, held)
		}
	}
	for _, want := range []string{"repo=1 ", "repo=[1] ", "elasticsearch runs=3 repo=1"} {
		if !strings.Contains(held, want) {
			t.Errorf("after the move the namespace holds %s, want %q", held, want)
		}
	}
	if n := asideInfluxCount(ctx, t, s, instantsNamespace, "gh_workflow_run"); n != 3 {
		t.Errorf("InfluxDB holds %d runs after the move, want 3: %s", n, held)
	}
}

// aSecondMoveMovesNothing: every store, moved once, keeps no copy and changes
// nothing when moved again.
func aSecondMoveMovesNothing(ctx context.Context, t *testing.T, s *Stack, movers map[string]teardown.Mover,
	spec teardown.MoveSpec, at time.Time,
) {
	t.Helper()
	before := runsHeld(ctx, t, s, instantsNamespace)
	for name, m := range movers {
		if aside, err := m.Move(ctx, spec, at); err != nil || aside.Name != "" {
			t.Errorf("a second move in %s: %+v, %v", name, aside, err)
		}
	}
	if got := runsHeld(ctx, t, s, instantsNamespace); got != before {
		t.Errorf("a second move changed the stores:\nbefore %s\nafter  %s", before, got)
	}
}
