//go:build dockere2e

package docker

import (
	"bytes"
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

// What the migration of 2.10.0 does to the real stores: the stars given as
// 2.9.0 wrote them, the starred repository's language a tag, and so two rows
// at one instant for a repository whose language GitHub detected again,
// found in each store by the plan, which changes nothing; then set aside by
// the clear, which takes that one table, index or measurement and leaves
// gh_star and gh_star_day, whose names begin the same, and the same
// measurement in a second namespace; then the whole copy written back in the
// new shape before the walk, which keeps the star taken back and the earlier
// star of a repository starred again, neither of which GitHub lists any more;
// then the walk, which rewrites what GitHub still serves at the same
// identity; and the copy purged after its day, with nothing else.

const (
	starsNamespace = "migrate210stars"
	starsOther     = "migrate210starsother"
	starsGiven     = "gh_star_given"
	starsID        = "2.10.0/gh_star_given/language"
	starsUser      = "octocat"
)

var (
	starsGitbutler = time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	starsTakenBack = time.Date(2024, 6, 2, 11, 0, 0, 0, time.UTC)
	starsFirst     = time.Date(2023, 1, 5, 12, 0, 0, 0, time.UTC)
	starsAgain     = time.Date(2026, 2, 7, 13, 0, 0, 0, time.UTC)
)

// starGiven is one star as a release wrote it: with the language as the tag
// 2.9.0 wrote, or as the field 2.10.0 writes when tagged is false.
func starGiven(full, language string, at time.Time, repoStars int, tagged bool) sink.Point {
	owner, repo, _ := strings.Cut(full, "/")
	p := sink.Point{
		Measurement: starsGiven, Time: at,
		Tags: map[string]string{"user": starsUser, "full_name": full, "owner": owner, "repo": repo},
		Fields: map[string]any{
			"stars": 1, "repo_stars": repoStars, "url": "https://github.com/" + full,
		},
	}
	if tagged {
		p.Tags["language"] = language
	} else {
		p.Fields["repo_language"] = language
	}
	return p
}

// oldStars is production's three cases as 2.9.0 wrote them, measured on
// 2026-12-08: gitbutler twice at one instant, as (none) and as Rust; a star
// taken back since; and a repository starred, taken back and starred again,
// both stars stored. Beside them a star received and a day of star history,
// whose names begin the same.
func oldStars(now time.Time) []sink.Point {
	return []sink.Point{
		starGiven("gitbutlerapp/gitbutler", "(none)", starsGitbutler, 10, true),
		starGiven("gitbutlerapp/gitbutler", "Rust", starsGitbutler, 12, true),
		starGiven("gone-owner/taken-back", "Go", starsTakenBack, 300, true),
		starGiven("octo/again", "Python", starsFirst, 40, true),
		starGiven("octo/again", "Python", starsAgain, 55, true),
		{
			Measurement: "gh_star",
			Tags:        map[string]string{"full_name": "o/r", "owner": "o", "repo": "r", "user": "hubot"},
			Fields:      map[string]any{"stars": 1}, Time: now.Add(-time.Hour),
		},
		{
			Measurement: "gh_star_day",
			Tags:        map[string]string{"full_name": "o/r", "owner": "o", "repo": "r"},
			Fields:      map[string]any{"stars": 2}, Time: now.Truncate(24 * time.Hour),
		},
	}
}

// servedStars is what the outbound walk reads back: GitHub lists only the
// stars still given, and of a repository starred again only the newest, with
// today's language and count.
func servedStars(t *testing.T) []sink.Point {
	t.Helper()
	out := []sink.Point{
		starGiven("gitbutlerapp/gitbutler", "Rust", starsGitbutler, 13, false),
		starGiven("octo/again", "Python", starsAgain, 56, false),
	}
	want, _ := migrate.Tags(starsGiven)
	if got := slices.Sorted(maps.Keys(out[0].Tags)); !slices.Equal(got, want) {
		t.Fatalf("the new shape here is %v, the collector's %v", got, want)
	}
	return out
}

// starsConfig is a configuration writing the three stores in a namespace.
func starsConfig(t *testing.T, s *Stack, ns string) *config.Config {
	t.Helper()
	cfg := &config.Config{GitHub: config.GitHub{Token: "t"}, Targets: config.Targets{User: starsUser}, Sinks: config.Sinks{
		Influx:        &config.InfluxSink{URL: s.InfluxURL, Token: s.InfluxToken, Bucket: ns},
		Postgres:      &config.PostgresSink{DSN: pgSinkDSN(s) + "&search_path=" + ns},
		Elasticsearch: &config.ElasticsearchSink{URL: s.ElasticsearchURL, Prefix: ns},
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// seedStars writes 2.9.0's rows into the three stores of a namespace and
// drops them when the test ends. The PostgreSQL sink is returned open, the
// old table declared, which is what a running process holds across a clear.
func seedStars(ctx context.Context, t *testing.T, s *Stack, ns string) *sink.Postgres {
	t.Helper()
	cfg := starsConfig(t, s, ns)
	points := oldStars(time.Now().UTC())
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

// starsHeld is what each store holds of the three measurements in a
// namespace, one string so a before and an after compare in one go.
func starsHeld(ctx context.Context, t *testing.T, s *Stack, ns string) string {
	t.Helper()
	var b strings.Builder
	influxTables := asideInfluxTables(ctx, t, s, ns)
	pgTables := asidePsql(ctx, t, s, "SELECT tablename FROM pg_tables WHERE schemaname = '"+ns+"'")
	for _, m := range []string{starsGiven, "gh_star", "gh_star_day"} {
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

// starsPlanned: every store, asked, finds the old shape; the change is safe
// to apply unattended, reads outbound alone again, and says it writes the
// whole copy back before the walk.
func starsPlanned(ctx context.Context, t *testing.T, cfg *config.Config) {
	t.Helper()
	plan := migrate.Make(ctx, migrate.Input{
		Config: cfg, State: run.LoadState(filepath.Join(t.TempDir(), "state.json")), Release: "2.10.0",
		Now: time.Now(), Repos: []string{"o/r"}, ReposKnown: true,
	})
	var planned []string
	for _, st := range plan.Stores {
		if st.Err != nil {
			t.Fatalf("%s did not answer: %v", st.Name, st.Err)
		}
		for _, it := range st.Items {
			if it.Migration.ID != starsID {
				continue
			}
			planned = append(planned, st.Name)
			if it.Status != migrate.Pending || !it.Safe || !slices.Equal(it.Refill, []string{"outbound"}) {
				t.Errorf("%s in %s is %s (%s), safe %v %v, refill %v", starsID, st.Name, it.Status, it.Evidence,
					it.Safe, it.Unsafe, it.Refill)
			}
		}
	}
	if slices.Sort(planned); !slices.Equal(planned, []string{"elasticsearch", "influxdb", "postgres"}) {
		t.Errorf("the plan names %s in %v, want the three stores", starsID, planned)
	}
	var out bytes.Buffer
	plan.Print(&out)
	if got := strings.Count(out.String(), "carried over: every row of the copy, before the history is read again, "+
		"with language as repo_language"); got != 3 {
		t.Errorf("the plan says the whole copy is carried in %d stores, want 3:\n%s", got, out.String())
	}
}

func TestTheStarMigrationCarriesEveryStarInEveryStore(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	pg := seedStars(ctx, t, s, starsNamespace)
	seedStars(ctx, t, s, starsOther)
	cfg := starsConfig(t, s, starsNamespace)
	other := starsHeld(ctx, t, s, starsOther)
	before := starsHeld(ctx, t, s, starsNamespace)
	if !strings.Contains(before, "influxdb "+starsGiven+"=5 ") || !strings.Contains(before, "elasticsearch "+starsGiven+"=5 ") {
		t.Fatalf("the seed holds %s, want five rows for four stars", before)
	}

	starsPlanned(ctx, t, cfg)
	if after := starsHeld(ctx, t, s, starsNamespace); after != before {
		t.Errorf("the dry run changed the stores:\nbefore %s\nafter  %s", before, after)
	}

	at := time.Now().UTC()
	asides := map[string]teardown.Aside{}
	for _, store := range teardown.Clearers(cfg) {
		aside, held, err := store.Clear(ctx, starsGiven, at)
		if err != nil || !held || aside.Name == "" {
			t.Fatalf("%s: %+v, held %v, %v", store.Name(), aside, held, err)
		}
		asides[store.Name()] = aside
	}
	t.Logf("set aside as %v", asides)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+starsNamespace+"-*/_refresh", "", "")
	for store, table := range map[string]int{
		"influxdb":      asideInfluxCount(ctx, t, s, starsNamespace, asides["influxdb"].Name),
		"postgres":      atoi(t, asidePsql(ctx, t, s, `SELECT count(*) FROM `+starsNamespace+`."`+asides["postgres"].Name+`"`)),
		"elasticsearch": asideESCount(ctx, t, s, asides["elasticsearch"].Name, ""),
	} {
		if table != 5 {
			t.Errorf("%s's copy holds %d rows, want the five it held", store, table)
		}
	}
	held := starsHeld(ctx, t, s, starsNamespace)
	for _, want := range []string{
		"influxdb gh_star=1 ", "postgres gh_star=[1] ", "elasticsearch gh_star=1 ",
		"influxdb gh_star_day=1 ", "postgres gh_star_day=[1] ", "elasticsearch gh_star_day=1 ",
		"influxdb " + starsGiven + "=-1 ", "postgres " + starsGiven + "=[none] ", "elasticsearch " + starsGiven + "=-1 ",
	} {
		if !strings.Contains(held, want) {
			t.Errorf("after the clear the namespace holds %s, want %q", held, want)
		}
	}
	if got := starsHeld(ctx, t, s, starsOther); got != other {
		t.Errorf("the other namespace changed:\nbefore %s\nafter  %s", other, got)
	}

	t.Run("carried whole and walked", func(t *testing.T) { starsWrittenAgain(ctx, t, s, cfg, pg, at, asides) })
	t.Run("purged after a day", func(t *testing.T) { starsPurged(ctx, t, s, cfg, at, asides, other) })
}

// starsWrittenAgain: the whole copy is written back before the walk, the
// walk a stand-in for outbound through the sink that had declared the old
// table, and every store then holds one row a star, every seeded star
// among them, each with its language as the field, and the walk's count on
// what it serves.
func starsWrittenAgain(ctx context.Context, t *testing.T, s *Stack, cfg *config.Config, pg *sink.Postgres,
	at time.Time, asides map[string]teardown.Aside,
) {
	t.Helper()
	influx := sink.NewInflux(s.InfluxURL, s.InfluxToken, "", starsNamespace, 10, 10*time.Second)
	es := sink.NewElasticsearch(s.ElasticsearchURL, starsNamespace, "", "", "", 10, 10*time.Second)
	defer influx.Close()
	defer es.Close()
	starsRefilled(ctx, t, cfg, map[string]sink.Sink{"influxdb": influx, "postgres": pg, "elasticsearch": es}, at, asides)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+starsNamespace+"-"+starsGiven+"/_refresh", "", "")

	want := []string{
		"gitbutlerapp/gitbutler|Rust|13", "gone-owner/taken-back|Go|300", "octo/again|Python|40", "octo/again|Python|56",
	}
	var influxRows []struct {
		FullName string  `json:"full_name"`
		Language string  `json:"repo_language"`
		Stars    float64 `json:"repo_stars"`
	}
	asideInfluxSQL(ctx, t, s, starsNamespace, `SELECT full_name, repo_language, repo_stars FROM "`+starsGiven+`"`, &influxRows)
	var got []string
	for _, r := range influxRows {
		got = append(got, fmt.Sprintf("%s|%s|%.0f", r.FullName, r.Language, r.Stars))
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("InfluxDB holds %v, want %v", got, want)
	}
	pgRows := asidePsql(ctx, t, s, `SELECT full_name || '|' || repo_language || '|' || repo_stars FROM `+
		starsNamespace+`.`+starsGiven+` ORDER BY 1`)
	if !slices.Equal(pgRows, want) {
		t.Errorf("PostgreSQL holds %v, want %v", pgRows, want)
	}
	index := starsNamespace + "-" + starsGiven
	if n, with := asideESCount(ctx, t, s, index, ""), asideESCount(ctx, t, s, index, "_exists_:repo_language"); n != 4 || with != 4 {
		t.Errorf("Elasticsearch holds %d documents, %d with repo_language, want 4 and 4", n, with)
	}
	if n := asideESCount(ctx, t, s, index, `full_name.keyword:"gitbutlerapp/gitbutler" AND repo_language:Rust AND repo_stars:13`); n != 1 {
		t.Errorf("Elasticsearch holds %d documents of gitbutler as the walk read it, want 1", n)
	}
	key := asidePsql(ctx, t, s, `SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid `+
		`AND a.attnum = ANY(i.indkey) WHERE i.indisprimary AND i.indrelid = '`+starsNamespace+`.`+starsGiven+`'::regclass`)
	if slices.Contains(key, "language") {
		t.Errorf("the table written again is keyed on language: %v", key)
	}
	var cols []struct {
		Name string `json:"column_name"`
	}
	asideInfluxSQL(ctx, t, s, starsNamespace, "SELECT column_name FROM information_schema.columns "+
		"WHERE table_schema = 'iox' AND table_name = '"+starsGiven+"'", &cols)
	for _, c := range cols {
		if c.Name == "language" {
			t.Error("InfluxDB's table written again has the language column")
		}
	}
}

// starsRefilled applies what a start owes once the three stores were
// cleared: the carry of every row of each store's copy, then the walk, which
// writes the two stars GitHub still serves through each store's sink.
func starsRefilled(ctx context.Context, t *testing.T, cfg *config.Config, sinks map[string]sink.Sink, at time.Time,
	asides map[string]teardown.Aside,
) {
	t.Helper()
	state := run.LoadState("")
	migrate.Stamp(state, cfg, "2.10.0")
	for store, aside := range asides {
		rec := state.Stores[store]
		rec.MarkApplied(starsID, at)
		rec.OweRefill(starsID, starsGiven, []string{"outbound"}, time.Time{})
		rec.KeepAside(run.Aside{
			Name: aside.Name, Measurement: starsGiven, Migration: starsID, At: aside.At, ByServer: store == "influxdb",
		})
	}
	served := servedStars(t)
	readers, rows := map[string]teardown.ItemReader{}, map[string]teardown.RowReader{}
	for _, r := range teardown.ItemReaders(cfg) {
		readers[r.Name()] = r
	}
	for _, r := range teardown.RowReaders(cfg) {
		rows[r.Name()] = r
	}
	carriedBeforeWalk := map[string]bool{}
	var log bytes.Buffer
	done, err := migrate.Applying{
		Config: cfg, State: state, Save: func() error { return nil },
		Refill: func(ctx context.Context, w migrate.RefillWalk) error {
			for store := range w.Keep {
				carriedBeforeWalk[store] = slices.Contains(state.Stores[store].Refill.Carried, asides[store].Name)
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
		Now: func() time.Time { return at.Add(time.Hour) }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}.Apply(ctx, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if len(done.Refill.NotCarried) != 0 || len(done.Refill.Reconciled) != 0 {
		t.Errorf("not carried %+v, reconciled %+v; want every copy carried and nothing compared",
			done.Refill.NotCarried, done.Refill.Reconciled)
	}
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		if !carriedBeforeWalk[store] {
			t.Errorf("%s's copy was not recorded as carried when the walk began", store)
		}
		if want := `msg="carried over whole" sink=` + store + ` measurement=` + starsGiven; !strings.Contains(log.String(), want) {
			t.Errorf("the log does not say %s's copy was carried:\n%s", store, log.String())
		}
		if state.Stores[store].Refill != nil {
			t.Errorf("%s still owes the refill", store)
		}
	}
}

// starsPurged: once the day is over, PostgreSQL's copy and Elasticsearch's
// clone go, and nothing else does: not the stars received, not the star
// history, not the stars written again, not the other namespace.
func starsPurged(ctx context.Context, t *testing.T, s *Stack, cfg *config.Config, at time.Time,
	asides map[string]teardown.Aside, other string,
) {
	t.Helper()
	state := run.LoadState("")
	migrate.Stamp(state, cfg, "2.10.0")
	purge := migrate.Purging{
		Config: cfg, State: state, Ask: true, Now: at.Add(teardown.Grace + time.Minute),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	purge.Run(ctx)
	tables := asidePsql(ctx, t, s, `SELECT tablename FROM pg_tables WHERE schemaname = '`+starsNamespace+`' ORDER BY 1`)
	if !slices.Equal(tables, []string{"gh_star", "gh_star_day", starsGiven}) {
		t.Errorf("postgres holds %v after the purge", tables)
	}
	if n := asideESCount(ctx, t, s, asides["elasticsearch"].Name, ""); n != -1 {
		t.Errorf("the clone still answers with %d documents", n)
	}
	for index, want := range map[string]int{
		starsNamespace + "-" + starsGiven: 4, starsNamespace + "-gh_star": 1, starsNamespace + "-gh_star_day": 1,
	} {
		if n := asideESCount(ctx, t, s, index, ""); n != want {
			t.Errorf("%s holds %d documents after the purge, want %d", index, n, want)
		}
	}
	if n := asideInfluxCount(ctx, t, s, starsNamespace, starsGiven); n != 4 {
		t.Errorf("InfluxDB holds %d stars after the purge, want 4", n)
	}
	if got := starsHeld(ctx, t, s, starsOther); got != other {
		t.Errorf("the purge changed the other namespace:\nbefore %s\nafter  %s", other, got)
	}
}
