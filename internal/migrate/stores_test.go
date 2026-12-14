package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// everySink is a configuration with every sink the type has switched on, each
// with the settings its validation asks for.
func everySink(t *testing.T, dir string) *config.Config {
	t.Helper()
	cfg := &config.Config{
		GitHub:  config.GitHub{Token: "t"},
		Targets: config.Targets{User: "octocat"},
		Sinks: config.Sinks{
			Influx:        &config.InfluxSink{URL: "http://influx:8181", Bucket: "github", Token: "secret-token"},
			Prometheus:    &config.PrometheusSink{},
			OTLP:          &config.OTLPSink{Endpoint: "http://otel:4318/v1/metrics"},
			Loki:          &config.LokiSink{URL: "http://loki:3100/loki/api/v1/push"},
			File:          &config.FileSink{Path: filepath.Join(dir, "points.lp")},
			Stdout:        true,
			Telegraf:      &config.TelegrafSink{URL: "http://telegraf:8186/telegraf"},
			Graphite:      &config.GraphiteSink{Addr: "graphite:2003"},
			SQL:           &config.SQLSink{Path: filepath.Join(dir, "points.sql")},
			Postgres:      &config.PostgresSink{DSN: "postgres://gh:hunter2@db:5433/metrics?search_path=gh"},
			Elasticsearch: &config.ElasticsearchSink{URL: "http://es:9200", Password: "hunter2"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestEverySinkIsAStoreThePlannerKnows: a sink added to the configuration and
// left out of storesOf would be a store no migration ever reached, with
// nothing to say so.
func TestEverySinkIsAStoreThePlannerKnows(t *testing.T) {
	t.Parallel()
	cfg := everySink(t, t.TempDir())
	stores := storesOf(cfg)
	want := 0
	for field := range reflect.TypeFor[config.Sinks]().Fields() {
		if field.Type.Kind() == reflect.Pointer || field.Name == "Stdout" {
			want++
		}
	}
	if len(stores) != want {
		t.Fatalf("storesOf knows %d stores of the %d sinks config.Sinks has", len(stores), want)
	}
	for _, s := range stores {
		switch {
		case s.reach == untouched && s.quiet == "":
			t.Errorf("%s is left untouched and says nothing about why", s.name)
		case s.reach != untouched && s.destination == "":
			t.Errorf("%s keeps a record and names no destination to keep it against", s.name)
		case strings.Contains(s.destination, "hunter2") || strings.Contains(s.destination, "secret"):
			t.Errorf("%s names its destination with a credential: %s", s.name, s.destination)
		}
	}
	// Each store that keeps rows says how the rows a prune names leave it,
	// and the stores a teardown.Pruner reaches are exactly the ones that
	// say it does.
	pruners := teardown.Pruners(teardown.Clearers(cfg))
	for _, s := range stores {
		switch {
		case s.reach == untouched && s.prunes != 0:
			t.Errorf("%s keeps no rows, and says how a prune removes them", s.name)
		case s.reach != untouched && (s.prunes == 0 || s.pruneNote == ""):
			t.Errorf("%s keeps rows, and says nothing of how a prune removes them, or why it does not", s.name)
		}
		if _, ok := pruners[s.name]; ok != (s.prunes == byPruner) {
			t.Errorf("%s is pruned by a teardown.Pruner: %v, and says so: %v", s.name, ok, s.prunes == byPruner)
		}
	}
	if got := storeNamed(stores, "postgres").destination; got != "host=db port=5433 database=metrics schema=gh" {
		t.Errorf("the postgres destination is %q", got)
	}
}

// TestEveryStoreSaysHowAReshapeRewritesIt: each store that keeps rows says
// how a reshape rewrites it, or why it keeps the old shape, and the stores a
// teardown.Reshaper reaches are exactly the ones that say one does.
func TestEveryStoreSaysHowAReshapeRewritesIt(t *testing.T) {
	t.Parallel()
	cfg := everySink(t, t.TempDir())
	stores := storesOf(cfg)
	reshapers := teardown.Reshapers(teardown.Clearers(cfg))
	for _, s := range stores {
		switch {
		case s.reach == untouched && s.reshapes != 0:
			t.Errorf("%s keeps no rows, and says how a reshape rewrites them", s.name)
		case s.reach != untouched && (s.reshapes == 0 || s.reshapeNote == ""):
			t.Errorf("%s keeps rows, and says nothing of how a reshape rewrites them, or why it does not", s.name)
		}
		if _, ok := reshapers[s.name]; ok != (s.reshapes == byPruner) {
			t.Errorf("%s is reshaped by a teardown.Reshaper: %v, and says so: %v", s.name, ok, s.reshapes == byPruner)
		}
	}
}

func storeNamed(stores []store, name string) store {
	for _, s := range stores {
		if s.name == name {
			return s
		}
	}
	return store{}
}

// TestAFirstStartRecordsThisReleaseAsTheFirstWriter: a state file that has
// never recorded a run is a first start, and every store it writes is then
// this release's, which is what keeps a fresh install from ever being told a
// store it created holds an old shape.
func TestAFirstStartRecordsThisReleaseAsTheFirstWriter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := everySink(t, dir)
	state := run.LoadState(filepath.Join(dir, "state.json"))
	if warnings := Stamp(state, cfg, "2.6.2"); len(warnings) > 0 {
		t.Errorf("a first start warned: %v", warnings)
	}
	for _, name := range []string{"influxdb", "telegraf", "graphite", "sql", "postgres", "elasticsearch"} {
		rec := state.Stores[name]
		if rec == nil || rec.FirstWrittenBy != "2.6.2" || rec.WrittenBy != "2.6.2" {
			t.Errorf("%s is recorded as %+v, want first and last written by 2.6.2", name, rec)
		}
	}
	for _, name := range []string{"prometheus", "otlp", "loki", "file", "stdout"} {
		if state.Stores[name] != nil {
			t.Errorf("%s keeps nothing a release could reshape, yet has a record", name)
		}
	}
}

// TestAnUpgradeFromAReleaseWithoutTheRecordLeavesTheFirstWriterUnknown is the
// 2.6.1 state file: a history of runs and no stores. A store that cannot be
// asked is then one an earlier release may have written, and only a SQL file
// that is not there yet can be said to be new.
func TestAnUpgradeFromAReleaseWithoutTheRecordLeavesTheFirstWriterUnknown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := everySink(t, dir)
	if err := os.WriteFile(cfg.Sinks.SQL.Path+".1", []byte("-- rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := olderState(t, dir)
	Stamp(state, cfg, "2.6.2")
	for name, rec := range state.Stores {
		if rec.FirstWrittenBy != "" || rec.WrittenBy != "2.6.2" {
			t.Errorf("%s is recorded as %+v, want an unknown first writer and 2.6.2 last", name, rec)
		}
	}
	// Its rotation is gone and the file never was: nothing wrote it.
	if err := os.Remove(cfg.Sinks.SQL.Path + ".1"); err != nil {
		t.Fatal(err)
	}
	again := olderState(t, dir)
	Stamp(again, cfg, "2.6.2")
	if got := again.Stores["sql"].FirstWrittenBy; got != "2.6.2" {
		t.Errorf("a SQL file that is not there is first written by %q, want 2.6.2", got)
	}
}

// olderState is a state file as 2.6.1 left it: runs recorded, no stores.
func olderState(t *testing.T, dir string) *run.State {
	t.Helper()
	path := filepath.Join(dir, "older.json")
	if err := os.WriteFile(path, []byte(`{"last_run":{"repo":"2026-09-27T10:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return run.LoadState(path)
}

// TestASinkAddedLaterOrPointedElsewhere: a state file that already keeps
// records was written by a release that keeps them, so a sink it has no
// record of is new and this release is its first writer; a sink it has a
// record of under another destination is somebody else's store.
func TestASinkAddedLaterOrPointedElsewhere(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := everySink(t, dir)
	state := olderState(t, dir)
	state.Stores["influxdb"] = &run.StoreRecord{
		Destination: "url=http://influx:8181 org=default bucket=github", FirstWrittenBy: "2.6.2", WrittenBy: "2.6.2",
		Applied: map[string]time.Time{"2.6.1/gh_discussion_comment/is_answer": time.Now()},
	}
	state.Stores["graphite"] = &run.StoreRecord{Destination: "addr=old:2003 prefix=github", FirstWrittenBy: "2.6.2"}
	Stamp(state, cfg, "2.6.3")
	if rec := state.Stores["influxdb"]; rec.FirstWrittenBy != "2.6.2" || rec.WrittenBy != "2.6.3" || len(rec.Applied) != 1 {
		t.Errorf("the store it knew is recorded as %+v, want its history kept and 2.6.3 last", rec)
	}
	if rec := state.Stores["telegraf"]; rec.FirstWrittenBy != "2.6.3" {
		t.Errorf("a sink added since is recorded as %+v, want 2.6.3 first", rec)
	}
	if rec := state.Stores["graphite"]; rec.FirstWrittenBy != "" || rec.Destination != "addr=graphite:2003 prefix=github" {
		t.Errorf("a sink pointed elsewhere is recorded as %+v, want a new record with no first writer", rec)
	}
}

// TestASinkPointedElsewhereIsForgottenByTheLedger: a sink pointed at another
// store keeps its name, which is what the write ledger keys by, so the record
// made for the new store gives the ledger a salt of its own: nothing the old
// store took is held back from it. A sink that never moved has none, so the
// identities a ledger already holds stay as they are, and one pointed back at
// a store it owes something keeps the salt that store's rows were written
// under. Retargeted, asked before Stamp, names the store whose sink moved.
func TestASinkPointedElsewhereIsForgottenByTheLedger(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := everySink(t, dir)
	state := olderState(t, dir)
	Stamp(state, cfg, "2.11.0")
	if moved := Retargeted(state, cfg); len(moved) != 0 {
		t.Errorf("nothing moved and Retargeted named %v", moved)
	}
	for name, rec := range state.Stores {
		if rec.Ledger != "" {
			t.Errorf("%s never pointed elsewhere and its ledger salt is %q", name, rec.Ledger)
		}
	}
	home := state.Stores["influxdb"].Destination
	state.Stores["influxdb"].OweRefill(comments, "gh_discussion_comment", []string{"discussions"}, time.Time{})

	cfg.Sinks.Influx.URL = "http://elsewhere:8181"
	if moved := Retargeted(state, cfg); len(moved) != 1 || moved[0] != "influxdb" {
		t.Errorf("Retargeted named %v, want influxdb", moved)
	}
	Stamp(state, cfg, "2.11.0")
	rec := state.Stores["influxdb"]
	if rec.Ledger == "" || rec.Ledger != rec.Destination {
		t.Errorf("pointed elsewhere, the record is %+v, want its destination as the ledger's salt", rec)
	}
	if moved := Retargeted(state, cfg); len(moved) != 0 {
		t.Errorf("once stamped, Retargeted still named %v", moved)
	}
	if again := Stamp(state, cfg, "2.11.0"); state.Stores["influxdb"].Ledger != rec.Ledger {
		t.Errorf("a second start changed the salt to %q (%v)", state.Stores["influxdb"].Ledger, again)
	}

	cfg.Sinks.Influx.URL = "http://influx:8181"
	Stamp(state, cfg, "2.11.0")
	if back := state.Stores["influxdb"]; back.Destination != home || back.Ledger != "" {
		t.Errorf("pointed back at the store it owes, the record is %+v, want its own, unsalted", back)
	}
}

// TestADowngradeIsSaidOnce: the record's last writer newer than the binary.
func TestADowngradeIsSaidOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := everySink(t, dir)
	state := run.LoadState(filepath.Join(dir, "state.json"))
	Stamp(state, cfg, "2.7.0")
	warnings := Stamp(state, cfg, "2.6.2")
	if len(warnings) == 0 || !strings.Contains(warnings[0], "2.7.0") {
		t.Errorf("a downgrade warned %v, want the newer release named", warnings)
	}
	if again := Stamp(state, cfg, "2.6.2"); len(again) > 0 {
		t.Errorf("the same downgrade warned twice: %v", again)
	}
}

// TestARefillOwedWhereASinkNoLongerPointsIsKept: the record of a store a
// sink pointed at before is kept while it owes a refill or names a copy, is
// said at every start, and is taken back when the sink points there again. A
// URL written another way, with a trailing slash or a capital, is the same
// store and changes nothing. Before, a new destination replaced the record,
// and a trailing slash was enough to forget a refill for good.
func TestARefillOwedWhereASinkNoLongerPointsIsKept(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := everySink(t, dir)
	state := olderState(t, dir)
	Stamp(state, cfg, "2.6.2")
	when := time.Date(2026, 9, 29, 9, 0, 0, 0, time.UTC)
	owed := state.Stores["influxdb"]
	owed.MarkApplied(comments, when)
	owed.OweRefill(comments, "gh_discussion_comment", []string{"discussions", "outbound"}, when)
	home := owed.Destination

	cfg.Sinks.Influx.URL = "HTTP://Influx:8181/"
	if warnings := Stamp(state, cfg, "2.6.2"); len(warnings) > 0 || state.Stores["influxdb"].Refill == nil {
		t.Errorf("the same server spelled another way is %+v, warned %v", state.Stores["influxdb"], warnings)
	}

	cfg.Sinks.Influx.URL = "http://elsewhere:8181"
	warnings := Stamp(state, cfg, "2.6.2")
	rec := state.Stores["influxdb"]
	if rec.Refill != nil || rec.FirstWrittenBy != "" || len(rec.Former) != 1 || rec.Former[0].Refill == nil {
		t.Errorf("pointed elsewhere, the record is %+v, want a new one keeping the old one owed", rec)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "refill owed to influxdb at "+home) {
		t.Errorf("a refill owed elsewhere warned %v", warnings)
	}
	if OwedIn(state, cfg) != nil {
		t.Error("a refill owed to the store the sink left is paid into the one it points at now")
	}
	var plan bytes.Buffer
	Make(t.Context(), Input{Config: cfg, State: state, Release: "2.6.2", Inspectors: []teardown.Inspector{
		&fakeStore{name: "influxdb"}, &fakeStore{name: "postgres"}, &fakeStore{name: "elasticsearch"},
	}}).Print(&plan)
	if !strings.Contains(plan.String(), "owed there  discussions and outbound, since 2026-09-29, writing "+
		"gh_discussion_comment: cleared by "+comments+" at "+home+", where this sink no longer points") {
		t.Errorf("the plan does not say the refill owed where the sink no longer points:\n%s", plan.String())
	}

	cfg.Sinks.Influx.URL = "http://influx:8181"
	if warnings = Stamp(state, cfg, "2.6.2"); len(warnings) > 0 {
		t.Errorf("pointed back, it warned %v", warnings)
	}
	if rec = state.Stores["influxdb"]; rec.Destination != home || rec.Refill == nil || len(rec.Applied) != 1 || len(rec.Former) != 0 {
		t.Errorf("pointed back, the record is %+v, want the one it left, owed again", rec)
	}
}
