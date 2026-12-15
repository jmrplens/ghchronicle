//go:build dockere2e

package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// What -migrate -yes does to the milestones 2.11.0 stored, in every store
// that can be asked, and what the Milestones panel then reads there. 2.11.0
// kept a milestone's state as a tag on a row rewritten all day, so the day a
// milestone closed after the day's first pass held it twice at one 00:00,
// open and closed: production's 3.5.0 on 2026-11-14, open at 62.26 with 125
// issues and closed at 100 with 49. The seed is that day and the next,
// closed, written by the sinks in 2.11.0's shape; after the reshape each
// store holds one row a day, both closed, with milestone_state and no state,
// a copy of what it held, and the panel draws one row for the milestone,
// closed.

const milestonesNS = "migrate17milestones"

// milestonesWrittenBy2110 is the doubled day and the day after, at the
// wall clock's days, since the dashboards' range ends at the wall clock.
func milestonesWrittenBy2110(now time.Time) []sink.Point {
	day := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	row := func(at time.Time, state string, progress float64, issues int64, closed bool) sink.Point {
		fields := map[string]any{
			"progress": progress, "issues": issues, "pull_requests": int64(87),
			"url": "https://github.com/o/r/milestone/7",
		}
		if closed {
			fields["seconds_to_close"] = int64(1373999)
		}
		return sink.Point{
			Measurement: "gh_milestone", Time: at,
			Tags: map[string]string{
				"owner": "o", "repo": "r", "full_name": "o/r", "milestone": "3.5.0", "state": state,
			},
			Fields: fields,
		}
	}
	return []sink.Point{
		row(day, "OPEN", 62.264150943396224, 125, false),
		row(day, "CLOSED", 100, 49, true),
		row(day.AddDate(0, 0, 1), "CLOSED", 100, 49, true),
	}
}

func TestTheMilestonesAreReshapedByMigrateYesAndReadClosed(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	dir, err := sqlStoresWorkDir("migrate-milestones")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	ns := seedPanels(ctx, t, s, milestonesNS, milestonesWrittenBy2110(time.Now()), dir)
	// Before the reshape too: no row of 2.11.0's holds milestone_state, and
	// InfluxDB 3 and PostgreSQL refused the whole query naming it until the
	// panel read the state in either shape. Elasticsearch reads the field
	// alone, so its State is empty until then.
	for _, store := range []string{"influxdb", "postgres"} {
		ns.wantMilestone(ctx, t, store, "before -migrate -yes")
	}
	gh := newSuiteGitHub(t)
	cfg := ns.milestonesConfig(t, dir, gh.URL())

	plan, stderr, err := panelsExec(ctx, t, binary, cfg, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, plan, stderr)
	}
	if got := strings.Count(plan, "  pending     2.12.0/gh_milestone/state\n"); got != 3 ||
		!strings.Contains(plan, "Nothing was changed.") {
		t.Errorf("the plan finds the milestones pending in %d of the three stores:\n%s", got, plan)
	}

	stdout, stderr, err := panelsExec(ctx, t, binary, cfg, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		if !strings.Contains(stdout, "  applied     2.12.0/gh_milestone/state in "+store+": ") {
			t.Errorf("-migrate -yes does not say it reshaped the milestones in %s:\n%s", store, stdout)
		}
	}
	if _, err = os.Stat(filepath.Join(dir, milestonesNS+"-state-reshape-gh_milestone.lp.gz")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("InfluxDB 3's spool is left behind: %v", err)
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+milestonesNS+"-*/_refresh", "", "")

	var influx []struct {
		State    string  `json:"milestone_state"`
		Progress float64 `json:"progress"`
		Issues   int     `json:"issues"`
	}
	asideInfluxSQL(ctx, t, s, milestonesNS, `SELECT milestone_state, progress, issues FROM "gh_milestone" ORDER BY time`,
		&influx)
	if fmt.Sprint(influx) != "[{CLOSED 100 49} {CLOSED 100 49}]" {
		t.Errorf("InfluxDB 3 holds %v, want one closed row a day", influx)
	}
	var columns []struct {
		Name string `json:"column_name"`
	}
	asideInfluxSQL(ctx, t, s, milestonesNS, "SELECT column_name FROM information_schema.columns "+
		"WHERE table_schema = 'iox' AND table_name = 'gh_milestone' AND column_name = 'state'", &columns)
	if len(columns) > 0 {
		t.Error("InfluxDB 3's table still has a state column")
	}
	if got := strings.TrimSpace(ns.psql(ctx, t, `SELECT string_agg(milestone_state || ' ' || progress || ' ' || issues, ',' `+
		`ORDER BY "time") FROM gh_milestone`)); got != "CLOSED 100 49,CLOSED 100 49" {
		t.Errorf("PostgreSQL holds %s, want one closed row a day", got)
	}
	if got := strings.TrimSpace(ns.psql(ctx, t, "SELECT count(*) FROM information_schema.columns "+
		"WHERE table_name = 'gh_milestone' AND column_name = 'state'")); got != "0" {
		t.Errorf("PostgreSQL's table still has %s state column", got)
	}
	if n := asideESCount(ctx, t, s, milestonesNS+"-gh_milestone", ""); n != 2 {
		t.Errorf("Elasticsearch holds %d milestone documents, want 2", n)
	}
	if n := asideESCount(ctx, t, s, milestonesNS+"-gh_milestone", "_exists_:state OR milestone_state:OPEN"); n != 0 {
		t.Errorf("Elasticsearch holds %d documents with the state tag or open", n)
	}
	ns.onlyTheMilestonesAside(ctx, t)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		ns.wantMilestone(ctx, t, store, "after -migrate -yes")
	}
}

// milestonesConfig names the three stores that can be asked, so the plan has
// the milestones alone to bring along: Graphite keeps the old shape for good,
// and the SQL file is held to its record, which a first run has not written.
func (n *panelsNS) milestonesConfig(t *testing.T, dir, github string) string {
	t.Helper()
	state := filepath.Join(dir, n.name+"-state.json")
	if err := os.WriteFile(state, []byte(`{"last_run":{"repo":"2026-09-27T10:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`github:
  token: e2e-token
  base_url: %s
  timeout: 30s
targets:
  user: %s
sinks:
  influxdb:
    url: %s
    token: %s
    bucket: %s
  postgres:
    dsn: %s
  elasticsearch:
    url: %s
    prefix: %s
every:
  default: 0
  families:
    planning: 1m
state_file: %s
log:
  level: debug
`, github, sqlStoresLogin, n.s.InfluxURL, n.s.InfluxToken, n.name, n.dsn(), n.s.ElasticsearchURL, n.name, state)
	path := filepath.Join(dir, n.name+".yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// onlyTheMilestonesAside: each store that sets rows aside kept one copy, of
// gh_milestone, and set nothing else aside.
func (n *panelsNS) onlyTheMilestonesAside(ctx context.Context, t *testing.T) {
	t.Helper()
	isAside := func(name string) bool { return strings.Contains(name, "-20") }
	pgTables := strings.Fields(n.psql(ctx, t, "SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY 1"))
	for store, names := range map[string][]string{
		"influxdb":      asideInfluxTables(ctx, t, n.s, n.name),
		"postgres":      pgTables,
		"elasticsearch": refillIndices(ctx, t, n.s, n.name),
	} {
		got := slices.DeleteFunc(slices.Clone(names), func(s string) bool { return !isAside(s) })
		if len(got) != 1 || !strings.Contains(got[0], "gh_milestone-") {
			t.Errorf("%s set aside %v, want the milestones alone", store, got)
		}
	}
}

// wantMilestone holds one store's Milestones panel, through Grafana, to one
// row for 3.5.0, closed.
func (n *panelsNS) wantMilestone(ctx context.Context, t *testing.T, store, when string) {
	t.Helper()
	err := WaitUntil(ctx, store+" drawing the milestone", 2*time.Minute, func(ctx context.Context) error {
		pic := n.drawnPanels(ctx, t, store, []string{"Milestones"}, "milestone", []string{"r"})["Milestones"]
		if rows, states := milestoneRows(pic); rows != 1 || !slices.Equal(states, []string{"CLOSED"}) {
			return fmt.Errorf("%d rows, states %v", rows, states)
		}
		return nil
	})
	if err != nil {
		t.Errorf("%s's Milestones %s: %v, want one row, closed", store, when, err)
	}
}

// milestoneRows is how many rows of a table name 3.5.0, and the State each
// reads.
func milestoneRows(pic grafana.Picture) (rows int, states []string) {
	if len(pic.Columns) == 0 {
		return 0, nil
	}
	for i := range pic.Columns[0].Values {
		named, state := false, ""
		for _, col := range pic.Columns {
			s, ok := col.Values[i].(string)
			switch {
			case !ok:
			case s == "3.5.0":
				named = true
			case firstNonEmpty(col.Display, col.Name) == "State":
				state = s
			}
		}
		if named {
			rows++
			states = append(states, state)
		}
	}
	return rows, states
}
