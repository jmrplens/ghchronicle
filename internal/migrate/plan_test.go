package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// fakeStore answers the planner's questions from a table of shapes and of
// rows, and keeps the questions, so a test can say what was asked as well as
// what was decided.
type fakeStore struct {
	name, server string
	err          error
	shapes       map[string]teardown.Shape
	// rows is each measurement's rows, tag by tag, for the distinct values
	// the planner asks about; a tag a row lacks is the empty value.
	rows map[string][]map[string]string
	// unread is a tag whose values the store will not read, and why.
	unread    map[string]string
	asked     []string
	described int
	// wholes is what the store says of the rows a move would move, none
	// when a measurement is not named, and wholeErr its answer instead.
	wholes   map[string]teardown.Whole
	wholeErr error
	// superseded is each measurement's candidate rows, as a Finder answers
	// them, and supersededErr its answer instead.
	superseded    map[string][]teardown.Row
	supersededErr error
	// candidates is how many times the store was asked for every candidate
	// row of a prune.
	candidates int
	// ids is what the store says of the repository ids it holds under two
	// names, and renamedSince the bound of each time it was asked.
	ids          []teardown.RenamedID
	renamedSince []time.Time
	// doubled is each measurement's rows under each name, by name, which
	// Doubled compares as a store does; doubledAsked is every measurement
	// asked about, and doubledErr its answer instead.
	doubled      map[string]map[string][]teardown.Row
	doubledAsked []string
	doubledErr   error
}

func (f *fakeStore) Name() string { return f.name }

func (f *fakeStore) Superseded(_ context.Context, m string) ([]teardown.Row, error) {
	f.asked = append(f.asked, m)
	f.candidates++
	return f.superseded[m], f.supersededErr
}

func (f *fakeStore) Doubled(_ context.Context, m string, tags []string, n teardown.Naming) (fromRows,
	toRows []teardown.Row, held int, err error,
) {
	f.doubledAsked = append(f.doubledAsked, m)
	if f.doubledErr != nil {
		return nil, nil, 0, f.doubledErr
	}
	fromRows, toRows, err = doubledOf(f.doubled[m][n.From], f.doubled[m][n.To], tags, n)
	return fromRows, toRows, len(f.doubled[m][n.From]), err
}

func (f *fakeStore) Renamed(_ context.Context, since time.Time) ([]teardown.RenamedID, error) {
	f.renamedSince = append(f.renamedSince, since)
	return f.ids, nil
}

// doubledOf is what a store's Doubled answers: the rows under each name
// whose instant and every other tag the other name also holds.
func doubledOf(fromAll, toAll []teardown.Row, tags []string, n teardown.Naming) (fromRows, toRows []teardown.Row,
	err error,
) {
	fromKeys, toKeys := map[string]bool{}, map[string]bool{}
	for _, r := range fromAll {
		fromKeys[n.Key(r, tags)] = true
	}
	for _, r := range toAll {
		toKeys[n.Key(r, tags)] = true
	}
	for _, r := range fromAll {
		if toKeys[n.Key(r, tags)] {
			fromRows = append(fromRows, r)
		}
	}
	for _, r := range toAll {
		if fromKeys[n.Key(r, tags)] {
			toRows = append(toRows, r)
		}
	}
	return fromRows, toRows, nil
}

func (f *fakeStore) Whole(_ context.Context, spec teardown.MoveSpec) (teardown.Whole, error) {
	f.asked = append(f.asked, spec.Measurement)
	return f.wholes[spec.Measurement], f.wholeErr
}

func (f *fakeStore) Describe(context.Context) (string, error) {
	f.described++
	return f.server, f.err
}

func (f *fakeStore) Shape(_ context.Context, m string, old []string) (teardown.Shape, error) {
	f.asked = append(f.asked, m)
	held, ok := f.shapes[m]
	if !ok {
		return teardown.Shape{}, nil
	}
	out := teardown.Shape{Exists: held.Exists, Rows: held.Rows, Oldest: held.Oldest, Uncounted: held.Uncounted}
	for _, t := range held.Old {
		if slices.Contains(old, t) {
			out.Old = append(out.Old, t)
		}
	}
	return out, nil
}

func (f *fakeStore) Spread(_ context.Context, m string, questions []teardown.Distinct) (teardown.Spread, error) {
	f.asked = append(f.asked, m)
	out := teardown.Spread{Values: map[string][]string{}, Unread: map[string]string{}}
	for _, d := range questions {
		if why, unread := f.unread[d.Tag]; unread {
			out.Unread[d.Tag] = why
			continue
		}
		for _, row := range f.rows[m] {
			if d.Except != "" && strings.EqualFold(row[d.ExceptTag], d.Except) {
				continue
			}
			if !slices.Contains(out.Values[d.Tag], row[d.Tag]) {
				out.Values[d.Tag] = append(out.Values[d.Tag], row[d.Tag])
			}
		}
		slices.Sort(out.Values[d.Tag])
	}
	return out, nil
}

// oldShape is a store written by 2.6.0 and before: gh_discussion_comment
// with is_answer as a tag, written by the users named, each a comment of
// their own on octocat/hello-world, the alert items as 1.0.0 left them, and
// the cache entries of the days before 2.6.0.
func oldShape() map[string]teardown.Shape {
	oldest := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	return map[string]teardown.Shape{
		"gh_discussion_comment":       {Exists: true, Old: []string{"is_answer"}, Rows: 3, Oldest: oldest},
		"gh_dependabot_alert_item":    {Exists: true, Rows: 12, Oldest: oldest},
		"gh_code_scanning_alert_item": {Exists: true, Old: []string{"state", "reason"}, Rows: 40, Oldest: oldest},
		"gh_actions_cache_entry":      {Exists: true, Rows: 90, Oldest: oldest},
	}
}

// oldRows is the rows of oldShape: the comments of the users named, octocat
// alone when none is, and the alerts of octocat/hello-world and of
// octocat/gone, a repository this configuration no longer covers.
func oldRows(users ...string) map[string][]map[string]string {
	if len(users) == 0 {
		users = []string{"octocat"}
	}
	var comments []map[string]string
	for _, u := range users {
		comments = append(comments, map[string]string{"user": u, "author": u, "full_name": "octocat/hello-world"})
	}
	return map[string][]map[string]string{
		"gh_discussion_comment":    comments,
		"gh_dependabot_alert_item": {{"owner": "octocat", "full_name": "octocat/hello-world"}},
		"gh_code_scanning_alert_item": {
			{"owner": "octocat", "full_name": "octocat/hello-world"}, {"owner": "octocat", "full_name": "octocat/gone"},
		},
	}
}

// planConfig is a configuration with every sink that has something to plan,
// the SQL file in dir.
func planConfig(t *testing.T, dir string, tweak func(*config.Config)) *config.Config {
	t.Helper()
	cfg := &config.Config{
		GitHub:  config.GitHub{Token: "t"},
		Targets: config.Targets{User: "octocat"},
		Sinks: config.Sinks{
			Influx:        &config.InfluxSink{URL: "http://influx:8181", Bucket: "github"},
			Loki:          &config.LokiSink{URL: "http://loki:3100/loki/api/v1/push"},
			Telegraf:      &config.TelegrafSink{URL: "http://telegraf:8186/telegraf"},
			Graphite:      &config.GraphiteSink{Addr: "graphite:2003"},
			SQL:           &config.SQLSink{Path: filepath.Join(dir, "points.sql")},
			Postgres:      &config.PostgresSink{DSN: "postgres://gh@db:5432/gh"},
			Elasticsearch: &config.ElasticsearchSink{URL: "http://es:9200"},
		},
	}
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// upgradeInput is the first -migrate after an upgrade from 2.6.1: a state
// file with a history of runs and no record of the stores, a SQL file on
// disk, and three stores that answer with the shapes given, each holding the
// rows of oldRows for the users named, octocat alone when none is.
func upgradeInput(t *testing.T, influx, postgres, elastic map[string]teardown.Shape, users ...string) Input {
	t.Helper()
	dir := t.TempDir()
	cfg := planConfig(t, dir, nil)
	if err := os.WriteFile(cfg.Sinks.SQL.Path, []byte("-- 2.6.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return Input{
		Config: cfg, State: olderState(t, dir), Release: "2.6.2",
		Now: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
		Inspectors: []teardown.Inspector{
			&fakeStore{name: "influxdb", server: "InfluxDB 3 Core 3.11.2", shapes: influx, rows: oldRows()},
			&fakeStore{name: "postgres", server: "PostgreSQL 18.6", shapes: postgres, rows: oldRows(users...)},
			&fakeStore{name: "elasticsearch", server: "Elasticsearch 9.5.3", shapes: elastic, rows: oldRows()},
		},
		Repos: []string{"octocat/hello-world"}, ReposKnown: true,
	}
}

func itemOf(t *testing.T, p Plan, storeName, id string) Item {
	t.Helper()
	for _, st := range p.Stores {
		if st.Name != storeName {
			continue
		}
		for _, it := range st.Items {
			if it.Migration.ID == id {
				return it
			}
		}
	}
	t.Fatalf("the plan has no %s in %s", id, storeName)
	return Item{}
}

const (
	comments     = "2.6.1/gh_discussion_comment/is_answer"
	dependabot   = "1.0.0/gh_dependabot_alert_item/state"
	scanning     = "1.0.0/gh_code_scanning_alert_item/state"
	caches       = "2.6.0/gh_actions_cache_entry/sum"
	alerts       = "2.9.0/gh_dependabot_alert_item/severity_relationship_scope"
	rulesets     = "2.10.0/gh_ruleset_version/ruleset"
	stars        = "2.10.0/gh_star_given/language"
	jobsMoved    = "2.10.0/gh_workflow_job/instant"
	runsMoved    = "2.10.0/gh_workflow_run/instant"
	reviewsMoved = "2.12.0/gh_pull_request_review/instant"
	runsPruned   = "2.11.0/gh_workflow_run/superseded"
	daysShaped   = "2.12.0/gh_contribution_day_repo/private"
	milestones   = "2.12.0/gh_milestone/state"
	versions     = "2.12.0/gh_package_version/tag_visibility"
)

// TestAFreshInstallHasNothingToMigrate is every Action run and every first
// start: stores this release created, or none yet, and a state file with no
// history. Nothing is pending in a store that can be asked. The move of runs
// and jobs, the prune of runs and the reshapes of the commits, the commit
// days and the milestones stay pending in the SQL file and Telegraf, which
// cannot be asked:
// a new state file and a new file say nothing of the store they are replayed
// into or feed, and the Action starts every run on both. Graphite keeps the
// old shape of a reshape for good, which the plan only notes.
func TestAFreshInstallHasNothingToMigrate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := planConfig(t, dir, nil)
	fresh := map[string]teardown.Shape{
		"gh_discussion_comment": {Exists: true, Rows: 5, Oldest: time.Now()},
	}
	in := Input{
		Config: cfg, State: run.LoadState(filepath.Join(dir, "state.json")), Release: "2.6.2",
		Inspectors: []teardown.Inspector{
			&fakeStore{name: "influxdb", server: "InfluxDB 3 Core 3.11.2", shapes: fresh},
			&fakeStore{name: "postgres", server: "PostgreSQL 18.6"},
			&fakeStore{name: "elasticsearch", server: "Elasticsearch 9.5.3"},
		},
	}
	p := Make(t.Context(), in)
	for _, st := range p.Stores {
		for _, it := range st.Items {
			if problem := freshProblem(st.Name, it); problem != "" {
				t.Error(problem)
			}
		}
	}
	if moved := Instants(p, in.State); moved["sql"]["gh_workflow_run"] || moved["telegraf"]["gh_workflow_job"] ||
		!moved["influxdb"]["gh_workflow_run"] {
		t.Errorf("a fresh install moves %v, want every store that answered and neither the SQL file nor Telegraf",
			moved)
	}
	var out bytes.Buffer
	p.Print(&out)
	if !strings.HasSuffix(out.String(), "42 pending, 17 noted. Nothing was changed.\n") {
		t.Errorf("a fresh install's plan ends:\n%s", out.String())
	}
}

// freshProblem is what is wrong with one item of a fresh install's plan in a
// store, or nothing: a move, a prune and a reshape are pending by somebody's
// word in the SQL file and Telegraf, which cannot be asked, a reshape is a
// note in Graphite, which keeps the old shape, and every other item is not
// needed.
func freshProblem(store string, it Item) string {
	kind := it.Migration.Kind
	blind := (kind == Instant || kind == Prune || kind == Reshape) && (store == "sql" || store == "telegraf")
	byYes := map[Kind]string{Instant: movedOnlyByYes, Prune: prunedOnlyByYes, Reshape: reshapedOnlyByYes}[kind]
	switch {
	case kind == Reshape && store == "graphite":
		if it.Status != Noted {
			return fmt.Sprintf("%s in graphite is %s (%s) on a fresh install, want a note: it keeps the old shape",
				it.Migration.ID, it.Status, it.Evidence)
		}
	case blind && (it.Status != Pending || !slices.Contains(it.Unsafe, byYes)):
		return fmt.Sprintf("%s in %s, which cannot be asked, is %s (%s) on a fresh install, want pending by "+
			"somebody's word", it.Migration.ID, store, it.Status, it.Evidence)
	case !blind && it.Status != NotNeeded:
		return fmt.Sprintf("%s in %s is %s (%s) on a fresh install", it.Migration.ID, store, it.Status, it.Evidence)
	}
	return ""
}

// TestTheAlertsOfTwoEightAreBroughtAlong is the store 2.8.1 left: the
// Dependabot alerts tagged with their severity, relationship and scope. Each
// store that can be asked finds the shape, and unattended it is safe, since
// GitHub serves every alert again; the refill reads security alone, and only
// the alerts; Graphite's old files are three nodes deeper than the new ones,
// and removing them leaves the new ones and every other measurement.
func TestTheAlertsOfTwoEightAreBroughtAlong(t *testing.T) {
	t.Parallel()
	oldest := time.Date(2025, 3, 2, 9, 0, 0, 0, time.UTC)
	held := map[string]teardown.Shape{
		"gh_dependabot_alert_item": {Exists: true, Old: []string{"relationship", "scope", "severity"}, Rows: 462, Oldest: oldest},
	}
	in := upgradeInput(t, held, held, nil)
	p := Make(t.Context(), in)
	for _, store := range []string{"influxdb", "postgres"} {
		it := itemOf(t, p, store, alerts)
		if it.Status != Pending || !it.Safe {
			t.Errorf("the 2.8.1 alerts in %s are %s, safe %v: %v", store, it.Status, it.Safe, it.Unsafe)
		}
		if !slices.Equal(it.Refill, []string{"security"}) || !it.Since.Equal(oldest.Truncate(24*time.Hour)) {
			t.Errorf("%s reads %v again since %s, want security since %s", store, it.Refill, it.Since, oldest)
		}
		if got := itemOf(t, p, store, dependabot); got.Status != NotNeeded {
			t.Errorf("the pre-1.0 state tag in %s is %s beside them", store, got.Status)
		}
	}
	// Only a store that keeps a copy can carry over what GitHub no longer
	// serves; the others say it does not come back.
	var out bytes.Buffer
	p.Print(&out)
	if n := strings.Count(out.String(), "carried over: the rows of what GitHub no longer serves, from the copy, with "+
		"relationship as alert_relationship, scope as alert_scope, severity as alert_severity"); n != 2 {
		t.Errorf("the plan says the carry %d times, want for influxdb and postgres:\n%s", n, out.String())
	}
	graphite := itemOf(t, p, "graphite", alerts)
	want := []string{
		"find <storage>/whisper/github/dependabot_alert_item -mindepth 12 -name '*.wsp' -delete",
		"find <storage>/whisper/github/dependabot_alert_item -type d -empty -delete",
	}
	if !slices.Equal(graphite.Commands, want) || !strings.Contains(graphite.Action, "3 nodes deeper") {
		t.Errorf("Graphite would %q: %v, want %v", graphite.Action, graphite.Commands, want)
	}
	// The new shape's files are a node per tag and the field: eight tags
	// today, so nine levels down, which the command leaves.
	if tags, _ := Tags("gh_dependabot_alert_item"); len(tags)+1 >= 12 {
		t.Errorf("the new shape is %d levels deep, which the command would remove", len(tags)+1)
	}
}

// TestAStoreThatCanBeAskedDecidesItself: the old tag column in the store is
// pending, whatever the record says, and its absence is not needed; the
// refill is bounded by the oldest row the store held, not by the backfill's
// own bound.
func TestAStoreThatCanBeAskedDecidesItself(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), nil, nil)
	in.Config.Backfill.Since = "90d"
	p := Make(t.Context(), in)
	it := itemOf(t, p, "influxdb", comments)
	if it.Status != Pending || !it.Safe {
		t.Fatalf("the old comments in InfluxDB 3 are %s, safe %v: %v", it.Status, it.Safe, it.Unsafe)
	}
	if want := time.Date(2023, 11, 14, 0, 0, 0, 0, time.UTC); !it.Since.Equal(want) {
		t.Errorf("the refill is bounded by %s, want the oldest row's day %s", it.Since, want)
	}
	if !slices.Equal(it.Refill, []string{"discussions", "outbound"}) {
		t.Errorf("the refill reads %v, want both families that write the comments", it.Refill)
	}
	if got := itemOf(t, p, "influxdb", dependabot); got.Status != NotNeeded {
		t.Errorf("an alert table with no state tag is %s", got.Status)
	}
	scan := itemOf(t, p, "influxdb", scanning)
	if scan.Status != Pending || !slices.Contains(scan.Lost, "the rows of 1 repository this configuration no longer covers: octocat/gone") {
		t.Errorf("the pre-1.0 code scanning shape is %s, lost %v", scan.Status, scan.Lost)
	}
	if got := itemOf(t, p, "postgres", comments); got.Status != NotNeeded {
		t.Errorf("a PostgreSQL without the table is %s", got.Status)
	}
	if got := itemOf(t, p, "influxdb", caches); got.Status != Noted || got.Action != "nothing is changed" {
		t.Errorf("cache entries dated before 2.6.0 are %s, %q", got.Status, got.Action)
	}
}

// TestAStoreThatCannotBeAskedFollowsTheRecord: after an upgrade from a
// release that kept no record, a SQL file, a Graphite and a Telegraf may hold
// 2.6.0's shape, and never a pre-release one, which no release wrote. What
// applying takes there is every row whatever its date, and the store cannot
// say how far back its rows go, so the refill has no bound whatever
// backfill.since says: bounded by it, a SQL file or a Graphite kept longer
// lost every row dated before it, and the plan said nothing of them.
func TestAStoreThatCannotBeAskedFollowsTheRecord(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	in.Config.Backfill.Since = "2024-01-01"
	p := Make(t.Context(), in)
	for _, name := range []string{"sql", "graphite", "telegraf"} {
		if it := itemOf(t, p, name, comments); it.Status != Pending || it.Safe {
			t.Errorf("%s after an upgrade is %s, safe %v", name, it.Status, it.Safe)
		}
		for _, id := range []string{dependabot, scanning} {
			if it := itemOf(t, p, name, id); it.Status != NotNeeded {
				t.Errorf("%s in %s is %s: no release wrote that shape", id, name, it.Status)
			}
		}
	}
	sql := itemOf(t, p, "sql", comments)
	if !strings.Contains(sql.Action, `DROP TABLE IF EXISTS "gh_discussion_comment";`) || !sql.Since.IsZero() {
		t.Errorf("the SQL file would %q, and read it again since %s, want with no bound", sql.Action, sql.Since)
	}
	if graphite := itemOf(t, p, "graphite", comments); !graphite.Since.IsZero() {
		t.Errorf("Graphite would read it again since %s, want with no bound", graphite.Since)
	}
	graphite := itemOf(t, p, "graphite", comments)
	want := "find <storage>/whisper/github/discussion_comment -mindepth 11 -name '*.wsp' -delete"
	if len(graphite.Commands) == 0 || graphite.Commands[0] != want {
		t.Errorf("Graphite's command is %v, want %q", graphite.Commands, want)
	}
	if telegraf := itemOf(t, p, "telegraf", comments); len(telegraf.Refill) > 0 {
		t.Errorf("Telegraf would be refilled with %v, and its output may be a file a refill doubles", telegraf.Refill)
	}
	// Recorded as first written by this release, the same stores are clean.
	Stamp(in.State, in.Config, "2.6.2")
	for name, rec := range in.State.Stores {
		rec.FirstWrittenBy = "2.6.1"
		in.State.Stores[name] = rec
	}
	again := Make(t.Context(), in)
	for _, name := range []string{"sql", "graphite", "telegraf"} {
		if it := itemOf(t, again, name, comments); it.Status != NotNeeded {
			t.Errorf("%s first written by 2.6.1 is %s", name, it.Status)
		}
	}
}

// TestTheRecordSaysAppliedOnlyWhereTheStoreAgrees: applied and clean is
// applied; applied and holding the old shape again is pending, because the
// store is the authority where it can be asked. A record kept for another
// destination says nothing about this one.
func TestTheRecordSaysAppliedOnlyWhereTheStoreAgrees(t *testing.T) {
	t.Parallel()
	clean := map[string]teardown.Shape{"gh_discussion_comment": {Exists: true, Rows: 2}}
	in := upgradeInput(t, clean, oldShape(), nil)
	Stamp(in.State, in.Config, "2.6.2")
	at := time.Date(2026, 9, 28, 5, 35, 0, 0, time.UTC)
	for _, name := range []string{"influxdb", "postgres", "sql"} {
		in.State.Stores[name].Applied = map[string]time.Time{comments: at}
	}
	in.State.Stores["graphite"].Destination = "addr=elsewhere:2003 prefix=github"
	in.State.Stores["graphite"].Applied = map[string]time.Time{comments: at}
	p := Make(t.Context(), in)
	if it := itemOf(t, p, "influxdb", comments); it.Status != Applied {
		t.Errorf("applied and clean is %s", it.Status)
	}
	if it := itemOf(t, p, "postgres", comments); it.Status != Pending ||
		!strings.Contains(it.Evidence, "the old shape is back") {
		t.Errorf("applied and holding the old shape again is %s: %s", it.Status, it.Evidence)
	}
	if it := itemOf(t, p, "sql", comments); it.Status != Applied {
		t.Errorf("a SQL file recorded as applied is %s", it.Status)
	}
	if it := itemOf(t, p, "graphite", comments); it.Status != Pending {
		t.Errorf("a record for another Graphite made this one %s", it.Status)
	}
}

// TestNothingThatRunsWritesItAnyMore: the old rows of a measurement whose
// families are all off, or that the sink is told not to write, are history.
func TestNothingThatRunsWritesItAnyMore(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), oldShape(), nil)
	in.Config.Every = config.Every{Families: map[string]string{"outbound": "0", "discussions": "0", "security": "0"}}
	in.Config.Sinks.Influx.Exclude = nil
	if err := in.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	p := Make(t.Context(), in)
	if it := itemOf(t, p, "postgres", comments); it.Status != Frozen {
		t.Errorf("comments nobody writes are %s", it.Status)
	}
	half := upgradeInput(t, oldShape(), nil, nil)
	half.Config.Every = config.Every{Families: map[string]string{"discussions": "0"}}
	half.Config.Sinks.Influx.Exclude = []string{"gh_code_scanning_alert_item"}
	if err := half.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	p = Make(t.Context(), half)
	it := itemOf(t, p, "influxdb", comments)
	if it.Status != Pending || !slices.Equal(it.Refill, []string{"outbound"}) ||
		!slices.Contains(it.Lost, "the rows discussions wrote: this configuration does not run it") {
		t.Errorf("with discussions off the comments are %s, refilled by %v, lost %v", it.Status, it.Refill, it.Lost)
	}
	if got := itemOf(t, p, "influxdb", scanning); got.Status != Frozen {
		t.Errorf("a measurement the sink excludes is %s", got.Status)
	}
}

// TestAStoreSharedWithAnotherCollectorIsNotSafe: rows of an account this
// configuration does not collect would come back only when the other
// configuration refills them.
func TestAStoreSharedWithAnotherCollectorIsNotSafe(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), oldShape(), nil, "octocat", "hubot")
	it := itemOf(t, Make(t.Context(), in), "postgres", comments)
	if it.Status != Pending || it.Safe || !slices.Equal(it.Others, []string{"hubot"}) {
		t.Errorf("a store shared with hubot is %s, safe %v, others %v", it.Status, it.Safe, it.Others)
	}
	in.ReposKnown = false
	scan := itemOf(t, Make(t.Context(), in), "influxdb", scanning)
	if scan.Safe || !strings.Contains(strings.Join(scan.Unsafe, " "), "repository list could not be read") {
		t.Errorf("owners compared with no repository list: safe %v, %v", scan.Safe, scan.Unsafe)
	}
}

// TestAnOrganizationsUserValueIsThisConfigurations: the profile family
// writes an organization's packages and versions with `user` naming the
// organization, so rows under a configured organization's login are this
// configuration's own and the store is not shared with anybody; a login
// nobody configured still is somebody else's.
func TestAnOrganizationsUserValueIsThisConfigurations(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), oldShape(), nil, "octocat", "octo-org")
	in.Config.Targets.Orgs = []string{"octo-org"}
	if err := in.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	if mine, known := in.accountsOf(t.Context(), "user"); !known || !slices.Equal(mine, []string{"octocat", "octo-org"}) {
		t.Errorf("the user values of this configuration are %v (known %v), want the account and its organization", mine, known)
	}
	it := itemOf(t, Make(t.Context(), in), "postgres", comments)
	if it.Status != Pending || !it.AccountsChecked || len(it.Others) > 0 {
		t.Errorf("rows under the configured organization: %s, checked %v, others %v", it.Status, it.AccountsChecked, it.Others)
	}
	in.Config.Targets.Orgs = []string{"acme"}
	it = itemOf(t, Make(t.Context(), in), "postgres", comments)
	if it.Safe || !slices.Equal(it.Others, []string{"octo-org"}) {
		t.Errorf("rows under an organization nobody configured: safe %v, others %v", it.Safe, it.Others)
	}
}

// TestCommentsOfARepositoryNoLongerCoveredAreNotComingBack: discussions
// reads every comment on the covered repositories' threads, and outbound the
// account's own comments wherever they are. Comments by anybody else on a
// repository no longer covered are read by neither, so they are named as not
// coming back and the item is not safe; the account's own comments on
// somebody else's repository are not, since outbound reads them again.
//
// Before, the repositories were only asked about when every family of a
// migration read per repository, which outbound does not, and this store was
// set aside as safe.
func TestCommentsOfARepositoryNoLongerCoveredAreNotComingBack(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), nil, nil)
	store := in.Inspectors[0].(*fakeStore)
	store.rows["gh_discussion_comment"] = []map[string]string{
		{"user": "octocat", "author": "hubot", "full_name": "octocat/hello-world"},
		{"user": "octocat", "author": "OctoCat", "full_name": "cli/cli"},
	}
	it := itemOf(t, Make(t.Context(), in), "influxdb", comments)
	if it.Status != Pending || !it.Safe || len(it.Lost) > 0 {
		t.Errorf("the account's own comment elsewhere made the item %s, safe %v, lost %v", it.Status, it.Safe, it.Lost)
	}
	store.rows["gh_discussion_comment"] = append(store.rows["gh_discussion_comment"],
		map[string]string{"user": "octocat", "author": "hubot", "full_name": "octocat/excluded-now"})
	it = itemOf(t, Make(t.Context(), in), "influxdb", comments)
	want := "the rows of 1 repository this configuration no longer covers, other than the ones octocat wrote, " +
		"which outbound reads again wherever they are: octocat/excluded-now"
	if it.Safe || !slices.Equal(it.Lost, []string{want}) {
		t.Errorf("another's comment on a repository no longer covered: safe %v, lost %v", it.Safe, it.Lost)
	}
	// With the repositories unread, nothing says which rows come back.
	store.unread = map[string]string{"full_name": "Query would scan 433 Parquet files, exceeding the file limit"}
	it = itemOf(t, Make(t.Context(), in), "influxdb", comments)
	if it.Safe || it.AccountsChecked || !strings.Contains(it.Unchecked, "which repositories its rows belong to could not be read") {
		t.Errorf("repositories unread: safe %v, checked %v, %q", it.Safe, it.AccountsChecked, it.Unchecked)
	}
}

// TestRowsThatNameNoAccount: a configuration with a user does not own a row
// that names none, which another configuration collecting organizations
// alone writes; one with no user owns exactly those, and is compared with
// the store like any other rather than held back for a repository list it
// had read.
func TestRowsThatNameNoAccount(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), nil, nil)
	store := in.Inspectors[0].(*fakeStore)
	store.rows["gh_discussion_comment"] = []map[string]string{
		{"user": "octocat", "author": "octocat", "full_name": "octocat/hello-world"},
		{"author": "hubot", "full_name": "octocat/hello-world"},
	}
	it := itemOf(t, Make(t.Context(), in), "influxdb", comments)
	if it.Safe || !slices.Equal(it.Others, []string{""}) || !strings.Contains(strings.Join(it.Unsafe, " "), "(no user)") {
		t.Errorf("rows with no user beside octocat's: safe %v, others %q, %v", it.Safe, it.Others, it.Unsafe)
	}

	orgs := upgradeInput(t, oldShape(), nil, nil)
	orgs.Config.Targets = config.Targets{Orgs: []string{"acme"}}
	if err := orgs.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	orgs.Repos = []string{"acme/widgets"}
	store = orgs.Inspectors[0].(*fakeStore)
	store.rows["gh_discussion_comment"] = []map[string]string{{"author": "hubot", "full_name": "acme/widgets"}}
	it = itemOf(t, Make(t.Context(), orgs), "influxdb", comments)
	if it.Status != Pending || !it.Safe || !it.AccountsChecked || len(it.Unsafe) > 0 {
		t.Errorf("an organisation's configuration and its own rows: %s, safe %v, checked %v, %v",
			it.Status, it.Safe, it.AccountsChecked, it.Unsafe)
	}
	store.rows["gh_discussion_comment"] = append(store.rows["gh_discussion_comment"],
		map[string]string{"user": "hubot", "author": "hubot", "full_name": "acme/widgets"})
	it = itemOf(t, Make(t.Context(), orgs), "influxdb", comments)
	if it.Safe || !slices.Equal(it.Others, []string{"hubot"}) {
		t.Errorf("an organisation's configuration beside hubot's rows: safe %v, others %v", it.Safe, it.Others)
	}
	if held := (Chosen{Item: it}).HeldBack(); !strings.Contains(held, "hubot") || strings.Contains(held, "repository list") {
		t.Errorf("held back because %q", held)
	}
}

// TestAStoreThatWouldNotCountItsRowsIsStillAsked: InfluxDB 3 Core refuses to
// count a table stored in more Parquet files than its query file limit, and
// a store that says so is still one that answered: the item is pending, and
// the refill, whose bound was the oldest row, has none.
func TestAStoreThatWouldNotCountItsRowsIsStillAsked(t *testing.T) {
	t.Parallel()
	shapes := oldShape()
	shapes["gh_discussion_comment"] = teardown.Shape{
		Exists: true, Old: []string{"is_answer"}, Rows: -1,
		Uncounted: "500 Internal Server Error: Query would scan 433 Parquet files, exceeding the file limit",
	}
	in := upgradeInput(t, shapes, nil, nil)
	it := itemOf(t, Make(t.Context(), in), "influxdb", comments)
	if it.Status != Pending || !it.Since.IsZero() || !it.Safe || !strings.Contains(it.Evidence, "not counted") {
		t.Errorf("a table the store would not count is %s, since %s, safe %v: %s", it.Status, it.Since, it.Safe, it.Evidence)
	}
}

// TestInfluxDB2IsNeverSafe: it can only delete, and the delete is final.
func TestInfluxDB2IsNeverSafe(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), nil, nil)
	in.Inspectors[0] = &fakeStore{name: "influxdb", server: "InfluxDB 2 OSS 2.7.12", shapes: oldShape()}
	it := itemOf(t, Make(t.Context(), in), "influxdb", comments)
	if it.Status != Pending || it.Safe || !strings.HasPrefix(it.Action, "delete every row") {
		t.Errorf("InfluxDB 2 is %s, safe %v, would %q", it.Status, it.Safe, it.Action)
	}
}

// TestAStoreThatDoesNotAnswerIsSaidAndAskedNothingMore.
func TestAStoreThatDoesNotAnswerIsSaidAndAskedNothingMore(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	down := &fakeStore{name: "postgres", err: errors.New("dial tcp: connection refused")}
	in.Inspectors[1] = down
	p := Make(t.Context(), in)
	for _, st := range p.Stores {
		if st.Name == "postgres" && (st.Err == nil || len(st.Items) > 0) {
			t.Errorf("a store that did not answer planned %v", st.Items)
		}
	}
	if len(down.asked) > 0 {
		t.Errorf("a store that did not answer was asked about %v", down.asked)
	}
	var out bytes.Buffer
	p.Print(&out)
	if !strings.Contains(out.String(), "postgres did not answer") {
		t.Errorf("the summary does not say postgres did not answer:\n%s", out.String())
	}
}

// TestThePlanReadsAsWritten holds the text -migrate prints to a golden file:
// an upgrade from 2.6.0 with every kind of store.
func TestThePlanReadsAsWritten(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, oldShape(), oldShape(), nil, "octocat", "hubot")
	in.Inspectors[2] = &fakeStore{name: "elasticsearch", err: errors.New("401 Unauthorized:\n missing authentication")}
	in.Inspectors[0].(*fakeStore).wholes = map[string]teardown.Whole{
		"gh_workflow_run": {Exists: true, Movable: true},
		"gh_workflow_job": {Exists: true, Unmovable: 3},
	}
	in.Inspectors[0].(*fakeStore).superseded = map[string][]teardown.Row{"gh_workflow_run": supersededShapes()}
	in.Inspectors[0].(*fakeStore).doubled = bothNames()
	in.State.RecordRename(run.Rename{RepoID: renameID, From: oldName, To: newName, Found: renamedAt, By: "listing"})
	in.Resolve = func(context.Context, []string) (map[string]collect.Followed, error) {
		return map[string]collect.Followed{oldName: {Name: newName, ID: renameID}}, nil
	}
	p := Make(t.Context(), in)
	var out bytes.Buffer
	p.Print(&out)
	// The file's directory is the test's own, and the separator after it the
	// system's: the golden file holds one form of both.
	got := strings.ReplaceAll(out.String(), filepath.Dir(in.Config.Sinks.SQL.Path)+string(filepath.Separator), "<dir>/")
	const golden = "testdata/plan.txt"
	if *updateIdentity {
		if err := os.WriteFile(golden, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("the plan reads\n%s\nwant\n%s", got, want)
	}
}
