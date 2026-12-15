package teardown

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// What of movers.go is PostgreSQL through pgx (Move, Prune, pgNamed, pgDelete,
// freeAside) runs only against a real server: a fake of the wire protocol
// would test the fake. The containerised suite runs them against PostgreSQL;
// here is what they decide before they connect, and what they say of a
// database they cannot reach.

// unreachablePostgres is a PostgreSQL store nothing listens for: a connection
// to it is refused at once.
func unreachablePostgres() *postgres {
	return &postgres{sink: &config.PostgresSink{DSN: "postgres://u:p@127.0.0.1:1/d?sslmode=disable&connect_timeout=1"}}
}

// TestEveryStoreThatKeepsACopyMovesPrunesAndIsAsked: InfluxDB, PostgreSQL and
// Elasticsearch are each a Mover, a Pruner and a Finder, under the name the
// configuration gives them, and no other sink is; InfluxDB is one whatever its
// release, since only the server says whether it is a 2, which then refuses.
func TestEveryStoreThatKeepsACopyMovesPrunesAndIsAsked(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Sinks: config.Sinks{
		Influx: &config.InfluxSink{URL: "http://influx"}, Postgres: &config.PostgresSink{DSN: "postgres://x"},
		Elasticsearch: &config.ElasticsearchSink{URL: "http://es"}, SQL: &config.SQLSink{Path: "/tmp/x.sql"},
		Graphite: &config.GraphiteSink{Addr: "graphite:2003"}, Stdout: true,
	}}
	clearers := Clearers(cfg)
	want := []string{"elasticsearch", "influxdb", "postgres"}
	for name, got := range map[string][]string{
		"Movers":    slices.Sorted(maps.Keys(Movers(clearers))),
		"Pruners":   slices.Sorted(maps.Keys(Pruners(clearers))),
		"Finders":   slices.Sorted(maps.Keys(Finders(clearers))),
		"Reshapers": slices.Sorted(maps.Keys(Reshapers(clearers))),
	} {
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	for name, m := range Movers(clearers) {
		if m.Name() != name {
			t.Errorf("the mover under %s says it is %s", name, m.Name())
		}
	}
	if got := Movers(Clearers(&config.Config{})); len(got) != 0 {
		t.Errorf("a configuration with no store has movers %v", got)
	}
}

// TestAnIDIsReadWhicheverWayTheStoreTypedIt: a run's id comes back as an
// integer from InfluxDB 3 and PostgreSQL, as a float from a JSON decoder that
// did not keep numbers, or as a string from a store that keeps it as text,
// and none of zero, a negative or a word is an id a row can be moved by.
func TestAnIDIsReadWhicheverWayTheStoreTypedIt(t *testing.T) {
	t.Parallel()
	spec := MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"}
	for _, c := range []struct {
		v    any
		want int64
		ok   bool
	}{
		{int64(19400000001), 19400000001, true},
		{float64(19400000001), 19400000001, true},
		{"19400000001", 19400000001, true},
		{int64(0), 0, false},
		{float64(-3), -3, false},
		{"0", 0, false},
		{"run", 0, false},
		{nil, 0, false},
	} {
		if got, ok := IDOf(spec, map[string]any{"run_id": c.v}); got != c.want || ok != c.ok {
			t.Errorf("IDOf(%#v) = %d, %v, want %d, %v", c.v, got, ok, c.want, c.ok)
		}
	}
}

// TestThePostgresRewritesRefuseBeforeConnecting: a measurement that is not
// this project's, one whose copy would be longer than PostgreSQL keeps a
// name, and a prune that names no row are decided without a connection, and
// a database that cannot be reached leaves the store as it was rather than
// read as holding nothing.
func TestThePostgresRewritesRefuseBeforeConnecting(t *testing.T) {
	t.Parallel()
	p := unreachablePostgres()
	runs := MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"}
	for name, spec := range map[string]MoveSpec{
		"not ours": {Measurement: "workflow_run", Moved: "run_id"},
		"too long": {Measurement: "gh_" + strings.Repeat("x", identifierMax), Moved: "run_id"},
	} {
		if _, err := p.Move(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
			strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("a move %s = %v, want it refused before connecting", name, err)
		}
	}
	if aside, err := p.Prune(t.Context(), PruneSpec{Measurement: "gh_workflow_run", Tags: runTags}, clearedAt); err != nil ||
		aside.Name != "" {
		t.Errorf("a prune that names no row = %+v, %v, want nothing done", aside, err)
	}
	if _, err := p.Prune(t.Context(), PruneSpec{Measurement: "workflow_run", Drop: []Identity{waitingRow()}}, clearedAt); !errors.Is(err, ErrUntouched) ||
		strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("a prune of a table that is not ours = %v, want it refused before connecting", err)
	}
	if _, err := p.Move(t.Context(), runs, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Errorf("a move of a database that cannot be reached = %v, want the store left as it was", err)
	}
	prune := PruneSpec{Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()}}
	if _, err := p.Prune(t.Context(), prune, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Errorf("a prune of a database that cannot be reached = %v, want the store left as it was", err)
	}
}

// TestThePostgresFinderRefusesBeforeConnecting: a measurement with no
// candidate read or not this project's is refused without a connection, and
// a database that cannot be reached is a failure, never no row to remove.
func TestThePostgresFinderRefusesBeforeConnecting(t *testing.T) {
	t.Parallel()
	p := unreachablePostgres()
	if _, err := p.Superseded(t.Context(), "gh_artifact"); err == nil || !strings.Contains(err.Error(), "only gh_workflow_run") {
		t.Errorf("Superseded of gh_artifact = %v, want it refused before connecting", err)
	}
	if _, _, _, err := p.Doubled(t.Context(), "artifact", artifactTags, RepoNaming("o/old", "o/new")); err == nil ||
		strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("Doubled of a table that is not ours = %v, want it refused before connecting", err)
	}
	if rows, err := p.Superseded(t.Context(), "gh_workflow_run"); err == nil {
		t.Errorf("Superseded of a database that cannot be reached = %v, want a failure", rows)
	}
	if from, _, _, err := p.Doubled(t.Context(), "gh_artifact", artifactTags, RepoNaming("o/old", "o/new")); err == nil {
		t.Errorf("Doubled of a database that cannot be reached = %v, want a failure", from)
	}
	if renamed, err := p.Renamed(t.Context(), time.Time{}); err == nil {
		t.Errorf("Renamed of a database that cannot be reached = %v, want a failure", renamed)
	}
}

// TestANameStoredInTwoMeasurementsSpansBoth: the same name of an id in two
// measurements is one name from the oldest row of either to the newest, and
// two names whose newest rows share an instant are ordered by name, so the
// name said to be current does not depend on the order the stores answered.
func TestANameStoredInTwoMeasurementsSpansBoth(t *testing.T) {
	t.Parallel()
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	r := newRenamedIDs()
	r.add("gh_star_given", 7, "o/b", day(3), day(5))
	r.add("gh_repo_total", 7, "o/b", day(1), day(8))
	r.add("gh_repo_total", 7, "o/a", day(2), day(8))
	r.add("gh_star_given", 7, "o/b", day(2), day(4))
	got := r.result()
	if len(got) != 1 || len(got[0].Names) != 2 {
		t.Fatalf("result = %+v", got)
	}
	a, b := got[0].Names[0], got[0].Names[1]
	if a.FullName != "o/a" || b.FullName != "o/b" || !b.First.Equal(day(1)) || !b.Last.Equal(day(8)) {
		t.Errorf("the names are %+v and %+v, want o/a and then o/b from the 1st to the 8th", a, b)
	}
	if !slices.Equal(got[0].In, []string{"gh_repo_total"}) {
		t.Errorf("the id is under two names in %v, want gh_repo_total alone", got[0].In)
	}
}

// TestAMoveOfATableWithoutTheIDColumnAddsIt: a table from before the id field
// gains it before the moved rows, which carry it, are inserted; a table with
// no column that can carry an id moves nothing and is not altered.
func TestAMoveOfATableWithoutTheIDColumnAddsIt(t *testing.T) {
	t.Parallel()
	spec := MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id", MovedFrom: "url"}
	got := moveStatements(`"s"."gh_workflow_job"`, spec, map[string]bool{"time": true, "url": true})
	if len(got) < 2 || got[0] != `ALTER TABLE "s"."gh_workflow_job" ADD COLUMN IF NOT EXISTS "job_id" BIGINT` ||
		!strings.Contains(got[1], `WHERE date_trunc('second', "time") = "time" AND (("url" ~ '/job/[0-9]+$'))`) {
		t.Errorf("the move of a table without job_id is\n%s", strings.Join(got, "\n"))
	}
	if strings.Contains(strings.Join(got, "\n"), `"job_id" IS NULL AND`) {
		t.Errorf("the move names a job_id the table does not have yet in its condition:\n%s", strings.Join(got, "\n"))
	}
	if got = moveStatements(`"s"."gh_workflow_job"`, spec, map[string]bool{"time": true}); got != nil {
		t.Errorf("the move of a table with no id column is %v, want nothing", got)
	}
}

// TestPruneBlockReadsQuotesAndListsAsPostgreSQLDoes: a quote doubled inside a
// literal does not end it, so a name inside one is the literal's; a FROM
// closed by the subquery around it, or at the end of the statement, lists one
// table; a keyword with nothing after it names none; and a measurement that
// is not this project's is refused.
func TestPruneBlockReadsQuotesAndListsAsPostgreSQLDoes(t *testing.T) {
	t.Parallel()
	for _, taken := range []string{
		`DELETE FROM "gh_star_day" WHERE full_name = 'o''r FROM gh_repo'`,
		`DELETE FROM "gh_star_day" WHERE "we""ird" = 'x'`,
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM "gh_star_day")`,
		`DELETE FROM "gh_star_day" AS o`,
	} {
		if _, err := PruneBlock("gh_star_day", []string{taken}); err != nil {
			t.Errorf("PruneBlock refused %s: %v", taken, err)
		}
	}
	for _, refused := range []string{
		`DELETE FROM "gh_star_day" WHERE full_name IN (SELECT full_name FROM`,
		`DELETE FROM "gh_star_day" WHERE full_name = 'o'' FROM gh_repo`,
	} {
		if _, err := PruneBlock("gh_star_day", []string{refused}); err == nil {
			t.Errorf("PruneBlock took %s", refused)
		}
	}
	if _, err := PruneBlock("star_day", []string{`DELETE FROM "star_day" WHERE true`}); err == nil {
		t.Error("PruneBlock took a measurement that is not this project's")
	}
}
