//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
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

// What the migration of 2.9.0 does to the real stores: the Dependabot alerts
// as 2.8.1 wrote them, severity, relationship and scope among their tags, and
// so two rows at one instant for an alert GitHub re-rated or whose
// relationship it resolved late, found in each store by the plan, which
// changes nothing; then set aside by the clear, which takes that one table,
// index or measurement and leaves gh_dependabot_alert, whose name begins the
// same, and the same measurement in a second namespace; then written in the
// new shape, one row an alert, by a sink that had written the old table; and
// the copy purged after its day, with nothing else.

const (
	alertsNamespace = "migrate13alerts"
	alertsOther     = "migrate13alertsother"
)

const alertItems = "gh_dependabot_alert_item"

// oldAlerts is what 2.8.1 wrote for three alerts, measured in production on
// 2026-12-08: jmrplens 65 open twice, once with relationship unknown and once
// direct, jmrp.io 115 fixed twice, as high and as medium, and one alert once;
// and the open count beside them, stamped now, whose name begins the same.
func oldAlerts(now time.Time) []sink.Point {
	alert := func(number, severity, relationship, state string, at int64) sink.Point {
		return sink.Point{
			Measurement: alertItems,
			Tags: map[string]string{
				"ecosystem": "npm", "full_name": "o/r", "ghsa": "GHSA-a" + number, "manifest": "package-lock.json",
				"number": number, "owner": "o", "package": "vite", "relationship": relationship, "repo": "r",
				"scope": "runtime", "severity": severity,
			},
			Fields: map[string]any{"alerts": 1, "alert_state": state, "summary": "s"},
			Time:   time.Unix(at, 0).UTC(),
		}
	}
	return []sink.Point{
		alert("65", "high", "unknown", "open", 1762858293),
		alert("65", "high", "direct", "open", 1762858293),
		alert("115", "high", "direct", "fixed", 1750374304),
		alert("115", "medium", "direct", "fixed", 1750374304),
		alert("7", "low", "transitive", "open", 1740000000),
		{
			Measurement: "gh_dependabot_alert",
			Tags:        map[string]string{"ecosystem": "npm", "full_name": "o/r", "owner": "o", "repo": "r", "severity": "high"},
			Fields:      map[string]any{"open": 1}, Time: now,
		},
	}
}

// newAlerts is the same three alerts as this release writes them: the
// tags identity.json records for the measurement, and the three that moved
// as fields under their new names.
func newAlerts(t *testing.T) []sink.Point {
	t.Helper()
	var out []sink.Point
	seen := map[string]bool{}
	for _, p := range oldAlerts(time.Now()) {
		if p.Measurement != alertItems || seen[p.Tags["number"]] {
			continue
		}
		seen[p.Tags["number"]] = true
		fields := maps.Clone(p.Fields)
		for _, moved := range []string{"severity", "relationship", "scope"} {
			fields["alert_"+moved] = p.Tags[moved]
			delete(p.Tags, moved)
		}
		p.Fields = fields
		out = append(out, p)
	}
	want, _ := migrate.Tags(alertItems)
	if got := slices.Sorted(maps.Keys(out[0].Tags)); !slices.Equal(got, want) {
		t.Fatalf("the new shape here is %v, the collector's %v", got, want)
	}
	return out
}

// alertsConfig is a configuration writing the three stores in a namespace.
func alertsConfig(t *testing.T, s *Stack, ns string) *config.Config {
	t.Helper()
	cfg := &config.Config{GitHub: config.GitHub{Token: "t"}, Targets: config.Targets{User: "o"}, Sinks: config.Sinks{
		Influx:        &config.InfluxSink{URL: s.InfluxURL, Token: s.InfluxToken, Bucket: ns},
		Postgres:      &config.PostgresSink{DSN: pgSinkDSN(s) + "&search_path=" + ns},
		Elasticsearch: &config.ElasticsearchSink{URL: s.ElasticsearchURL, Prefix: ns},
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// seedAlerts writes 2.8.1's rows into the three stores of a namespace, the
// PostgreSQL table made by the sink itself, keyed on every tag, and drops
// them when the test ends. The PostgreSQL sink is returned open: it has
// declared the table, which is what a running process holds across a clear.
func seedAlerts(ctx context.Context, t *testing.T, s *Stack, ns string) *sink.Postgres {
	t.Helper()
	cfg := alertsConfig(t, s, ns)
	points := oldAlerts(time.Now().UTC())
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
	}
	_ = influx.Close()
	_ = es.Close()
	t.Cleanup(func() {
		_ = pg.Close()
		bg := context.WithoutCancel(ctx)
		_, _ = s.Psql(bg, "DROP SCHEMA IF EXISTS "+ns+" CASCADE;")
		storeCall(bg, t, "DELETE", s.InfluxURL+"/api/v3/configure/database?db="+ns, "", "")
		for _, index := range refillIndices(bg, t, s, ns) {
			storeCall(bg, t, "DELETE", s.ElasticsearchURL+"/"+index, "", "")
		}
	})
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+ns+"-*/_refresh", "", "")
	return pg
}

// alertsHeld is what each store holds of both measurements in a namespace,
// one string so a before and an after compare in one go.
func alertsHeld(ctx context.Context, t *testing.T, s *Stack, ns string) string {
	t.Helper()
	var b strings.Builder
	influxTables := asideInfluxTables(ctx, t, s, ns)
	pgTables := asidePsql(ctx, t, s, "SELECT tablename FROM pg_tables WHERE schemaname = '"+ns+"'")
	for _, m := range []string{alertItems, "gh_dependabot_alert"} {
		influx, pg := -1, []string{"none"}
		if slices.Contains(influxTables, m) {
			influx = asideInfluxCount(ctx, t, s, ns, m)
		}
		if slices.Contains(pgTables, m) {
			pg = asidePsql(ctx, t, s, "SELECT count(*) FROM "+ns+"."+m)
		}
		fmt.Fprintf(&b, "influxdb %s=%d ", m, influx)
		fmt.Fprintf(&b, "postgres %s=%v ", m, pg)
		fmt.Fprintf(&b, "elasticsearch %s=%d ", m, asideESCount(ctx, t, s, ns+"-"+m, ""))
	}
	return b.String()
}

// alertsPlanned: every store, asked, finds the old shape, and the change is
// safe to apply unattended and reads security alone again.
func alertsPlanned(ctx context.Context, t *testing.T, cfg *config.Config) {
	t.Helper()
	plan := migrate.Make(ctx, migrate.Input{
		Config: cfg, State: run.LoadState(filepath.Join(t.TempDir(), "state.json")), Release: "2.9.0",
		Now: time.Now(), Repos: []string{"o/r"}, ReposKnown: true,
	})
	const id = "2.9.0/gh_dependabot_alert_item/severity_relationship_scope"
	var planned []string
	for _, st := range plan.Stores {
		if st.Err != nil {
			t.Fatalf("%s did not answer: %v", st.Name, st.Err)
		}
		for _, it := range st.Items {
			if it.Migration.ID != id {
				continue
			}
			planned = append(planned, st.Name)
			if it.Status != migrate.Pending || !it.Safe || !slices.Equal(it.Refill, []string{"security"}) {
				t.Errorf("%s in %s is %s (%s), safe %v %v, refill %v", id, st.Name, it.Status, it.Evidence,
					it.Safe, it.Unsafe, it.Refill)
			}
		}
	}
	if slices.Sort(planned); !slices.Equal(planned, []string{"elasticsearch", "influxdb", "postgres"}) {
		t.Errorf("the plan names %s in %v, want the three stores", id, planned)
	}
}

func TestTheAlertMigrationTakesTheAlertsAloneInEveryStore(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	pg := seedAlerts(ctx, t, s, alertsNamespace)
	seedAlerts(ctx, t, s, alertsOther)
	cfg := alertsConfig(t, s, alertsNamespace)
	other := alertsHeld(ctx, t, s, alertsOther)
	before := alertsHeld(ctx, t, s, alertsNamespace)
	if !strings.Contains(before, "influxdb "+alertItems+"=5 ") || !strings.Contains(before, "elasticsearch "+alertItems+"=5 ") {
		t.Fatalf("the seed holds %s, want five rows for three alerts", before)
	}

	alertsPlanned(ctx, t, cfg)
	if after := alertsHeld(ctx, t, s, alertsNamespace); after != before {
		t.Errorf("the dry run changed the stores:\nbefore %s\nafter  %s", before, after)
	}

	at := time.Now().UTC()
	asides := map[string]teardown.Aside{}
	for _, store := range teardown.Clearers(cfg) {
		aside, held, err := store.Clear(ctx, alertItems, at)
		if err != nil || !held || aside.Name == "" {
			t.Fatalf("%s: %+v, held %v, %v", store.Name(), aside, held, err)
		}
		asides[store.Name()] = aside
	}
	t.Logf("set aside as %v", asides)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+alertsNamespace+"-*/_refresh", "", "")
	for store, table := range map[string]int{
		"influxdb":      asideInfluxCount(ctx, t, s, alertsNamespace, asides["influxdb"].Name),
		"postgres":      atoi(t, asidePsql(ctx, t, s, `SELECT count(*) FROM `+alertsNamespace+`."`+asides["postgres"].Name+`"`)),
		"elasticsearch": asideESCount(ctx, t, s, asides["elasticsearch"].Name, ""),
	} {
		if table != 5 {
			t.Errorf("%s's copy holds %d rows, want the five it held", store, table)
		}
	}
	held := alertsHeld(ctx, t, s, alertsNamespace)
	for _, want := range []string{
		"influxdb gh_dependabot_alert=1 ", "postgres gh_dependabot_alert=[1] ", "elasticsearch gh_dependabot_alert=1",
		"influxdb " + alertItems + "=-1 ", "postgres " + alertItems + "=[none] ", "elasticsearch " + alertItems + "=-1 ",
	} {
		if !strings.Contains(held, want) {
			t.Errorf("after the clear the namespace holds %s, want %q", held, want)
		}
	}
	if got := alertsHeld(ctx, t, s, alertsOther); got != other {
		t.Errorf("the other namespace changed:\nbefore %s\nafter  %s", other, got)
	}

	t.Run("written in the new shape", func(t *testing.T) { alertsWrittenAgain(ctx, t, s, cfg, pg, at, asides) })
	t.Run("purged after a day", func(t *testing.T) { alertsPurged(ctx, t, s, cfg, at, asides, other) })
}

// alertsWrittenAgain: the refill writes back alerts 65 and 115, a stand-in
// for the security walk through the sink that had declared the old table,
// which writes on after it was set aside into a table keyed without the
// three; alert 7 is the one GitHub no longer lists, and is carried over from
// each store's own copy in the new shape. Every store then holds one row an
// alert, the refill is paid, and InfluxDB's table carries none of the three
// as a tag.
func alertsWrittenAgain(ctx context.Context, t *testing.T, s *Stack, cfg *config.Config, pg *sink.Postgres,
	at time.Time, asides map[string]teardown.Aside,
) {
	t.Helper()
	influx := sink.NewInflux(s.InfluxURL, s.InfluxToken, "", alertsNamespace, 10, 10*time.Second)
	es := sink.NewElasticsearch(s.ElasticsearchURL, alertsNamespace, "", "", "", 10, 10*time.Second)
	defer influx.Close()
	defer es.Close()
	alertsRefilled(ctx, t, cfg, map[string]sink.Sink{"influxdb": influx, "postgres": pg, "elasticsearch": es}, at, asides)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+alertsNamespace+"-"+alertItems+"/_refresh", "", "")
	if n := asideInfluxCount(ctx, t, s, alertsNamespace, alertItems); n != 3 {
		t.Errorf("InfluxDB holds %d rows for three alerts", n)
	}
	if got := asidePsql(ctx, t, s, "SELECT count(*) FROM "+alertsNamespace+"."+alertItems); !slices.Equal(got, []string{"3"}) {
		t.Errorf("PostgreSQL holds %v rows for three alerts", got)
	}
	if n := asideESCount(ctx, t, s, alertsNamespace+"-"+alertItems, ""); n != 3 {
		t.Errorf("Elasticsearch holds %d documents for three alerts", n)
	}
	alertSevenCarried(ctx, t, s)
	key := asidePsql(ctx, t, s, `SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid `+
		`AND a.attnum = ANY(i.indkey) WHERE i.indisprimary AND i.indrelid = '`+alertsNamespace+`.`+alertItems+`'::regclass`)
	for _, moved := range []string{"severity", "relationship", "scope"} {
		if slices.Contains(key, moved) {
			t.Errorf("the table written again is keyed on %s: %v", moved, key)
		}
	}
	var cols []struct {
		Name string `json:"column_name"`
		Type string `json:"data_type"`
	}
	asideInfluxSQL(ctx, t, s, alertsNamespace, "SELECT column_name, data_type FROM information_schema.columns "+
		"WHERE table_schema = 'iox' AND table_name = '"+alertItems+"'", &cols)
	for _, c := range cols {
		if c.Name == "severity" || c.Name == "relationship" || c.Name == "scope" {
			t.Errorf("InfluxDB's table written again has %s as %s", c.Name, c.Type)
		}
	}
}

// alertsRefilled applies what a start owes once the three stores were cleared:
// the refill, which writes 65 and 115 through each store's sink, and the carry
// of 7 from each store's copy, which the reconciliation finds gone.
func alertsRefilled(ctx context.Context, t *testing.T, cfg *config.Config, sinks map[string]sink.Sink, at time.Time,
	asides map[string]teardown.Aside,
) {
	t.Helper()
	const id = "2.9.0/gh_dependabot_alert_item/severity_relationship_scope"
	state := run.LoadState("")
	migrate.Stamp(state, cfg, "2.9.0")
	for store, aside := range asides {
		rec := state.Stores[store]
		rec.MarkApplied(id, at)
		rec.OweRefill(id, alertItems, []string{"security"}, time.Time{})
		rec.KeepAside(run.Aside{
			Name: aside.Name, Measurement: alertItems, Migration: id, At: aside.At, ByServer: store == "influxdb",
		})
	}
	served := slices.DeleteFunc(newAlerts(t), func(p sink.Point) bool { return p.Tags["number"] == "7" })
	readers, rows := map[string]teardown.ItemReader{}, map[string]teardown.RowReader{}
	for _, r := range teardown.ItemReaders(cfg) {
		readers[r.Name()] = r
	}
	for _, r := range teardown.RowReaders(cfg) {
		rows[r.Name()] = r
	}
	done, err := migrate.Applying{
		Config: cfg, State: state, Save: func() error { return nil },
		Refill: func(ctx context.Context, w migrate.RefillWalk) error {
			for store := range w.Keep {
				if _, err := sinks[store].Write(ctx, served); err != nil {
					return err
				}
			}
			return nil
		},
		Readers: readers, Rows: rows,
		Carry: func(ctx context.Context, store string, points []sink.Point) error {
			_, err := sinks[store].Write(ctx, points)
			return err
		},
		Now: func() time.Time { return at.Add(time.Hour) }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}.Apply(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range done.Refill.Reconciled {
		if r.Err != nil || r.Carried != 1 || !slices.Equal(r.Gone, []string{"o/r 7"}) || r.Before != 3 || r.After != 2 {
			t.Errorf("%s reconciled as %+v, want alert 7 carried over", r.Store, r)
		}
	}
	if len(done.Refill.Reconciled) != 3 {
		t.Errorf("reconciled %+v, want the three stores", done.Refill.Reconciled)
	}
	for store, rec := range state.Stores {
		if rec.Refill != nil {
			t.Errorf("%s still owes the refill", store)
		}
	}
}

// alertSevenCarried: the alert carried over holds what the copy held, its
// severity, relationship and scope as fields, its count still an integer.
func alertSevenCarried(ctx context.Context, t *testing.T, s *Stack) {
	t.Helper()
	var influxRows []map[string]any
	asideInfluxSQL(ctx, t, s, alertsNamespace, `SELECT alert_severity, alert_relationship, alert_scope, alert_state, alerts `+
		`FROM "`+alertItems+`" WHERE number = '7'`, &influxRows)
	if len(influxRows) != 1 || influxRows[0]["alert_severity"] != "low" || influxRows[0]["alert_relationship"] != "transitive" ||
		influxRows[0]["alert_scope"] != "runtime" || influxRows[0]["alert_state"] != "open" {
		t.Errorf("InfluxDB holds alert 7 as %v", influxRows)
	}
	pgRow := asidePsql(ctx, t, s, `SELECT alert_severity, alert_relationship, alert_scope, alert_state, alerts FROM `+
		alertsNamespace+`.`+alertItems+` WHERE number = '7'`)
	// psql's unaligned output: one line, its columns between bars.
	if !slices.Equal(pgRow, []string{"low|transitive|runtime|open|1"}) {
		t.Errorf("PostgreSQL holds alert 7 as %v", pgRow)
	}
	if n := asideESCount(ctx, t, s, alertsNamespace+"-"+alertItems,
		`number:7 AND alert_severity:low AND alert_relationship:transitive AND alert_scope:runtime AND alerts:1`); n != 1 {
		t.Errorf("Elasticsearch holds %d documents of alert 7 in the new shape", n)
	}
}

// alertsPurged: once the day is over, PostgreSQL's copy and Elasticsearch's
// clone go, and nothing else does: not the counts, not the alerts written
// again, not the other namespace.
func alertsPurged(ctx context.Context, t *testing.T, s *Stack, cfg *config.Config, at time.Time,
	asides map[string]teardown.Aside, other string,
) {
	t.Helper()
	state := run.LoadState("")
	migrate.Stamp(state, cfg, "2.9.0")
	purge := migrate.Purging{
		Config: cfg, State: state, Ask: true, Now: at.Add(teardown.Grace + time.Minute),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	purge.Run(ctx)
	tables := asidePsql(ctx, t, s, `SELECT tablename FROM pg_tables WHERE schemaname = '`+alertsNamespace+`' ORDER BY 1`)
	if !slices.Equal(tables, []string{"gh_dependabot_alert", alertItems}) {
		t.Errorf("postgres holds %v after the purge", tables)
	}
	if n := asideESCount(ctx, t, s, asides["elasticsearch"].Name, ""); n != -1 {
		t.Errorf("the clone still answers with %d documents", n)
	}
	for index, want := range map[string]int{
		alertsNamespace + "-" + alertItems: 3, alertsNamespace + "-gh_dependabot_alert": 1,
	} {
		if n := asideESCount(ctx, t, s, index, ""); n != want {
			t.Errorf("%s holds %d documents after the purge, want %d", index, n, want)
		}
	}
	if got := alertsHeld(ctx, t, s, alertsOther); got != other {
		t.Errorf("the purge changed the other namespace:\nbefore %s\nafter  %s", other, got)
	}
}

func atoi(t *testing.T, rows []string) int {
	t.Helper()
	var n int
	if len(rows) != 1 {
		t.Fatalf("one count wanted, got %v", rows)
	}
	if _, err := fmt.Sscan(rows[0], &n); err != nil {
		t.Fatal(err)
	}
	return n
}
