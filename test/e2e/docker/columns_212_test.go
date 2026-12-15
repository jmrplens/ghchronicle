//go:build dockere2e

package docker

import (
	"maps"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// The panels that name a column 2.12.0 adds, asked of a store that holds only
// 2.11.0's rows: Forks over time, Forks gained over time and the Forks table
// name gh_fork's listed, and Deployments by environment gh_deployment's
// seconds_waiting and seconds_queued. InfluxDB 3 and PostgreSQL refused each
// whole ("No field named listed", "column \"seconds_waiting\" does not
// exist", measured against production's InfluxDB 3 Enterprise and on
// PostgreSQL 18) until the first 2.12.0 pass of the family wrote a row with
// the column, and for good in a store the family no longer writes to. Each
// reads the table through a union by name, or to_jsonb of the row in
// PostgreSQL, that gives the column whether or not the table has it.

const columns212NS = "columns212"

// writtenBy2110Without is a fork and a deployment as 2.11.0 wrote them,
// without the columns 2.12.0 added, two days back of the wall clock, since the
// dashboards' range ends at it.
func writtenBy2110Without(now time.Time) []sink.Point {
	at := now.UTC().Truncate(time.Hour).AddDate(0, 0, -2)
	repo := map[string]string{"owner": "o", "repo": "r", "full_name": "o/r"}
	with := func(more map[string]string) map[string]string {
		tags := maps.Clone(repo)
		maps.Copy(tags, more)
		return tags
	}
	return []sink.Point{
		{
			Measurement: "gh_fork", Time: at, Tags: with(map[string]string{"by": "alice"}),
			Fields: map[string]any{
				"forks": int64(1), "stars": int64(0), "advanced": false, "seconds_to_push": int64(60),
				"url": "https://github.com/alice/r",
			},
		},
		{
			Measurement: "gh_deployment", Time: at.Add(time.Hour),
			Tags: with(map[string]string{"deployment": "7", "environment": "production", "task": "deploy"}),
			Fields: map[string]any{
				"seconds_to_status": int64(30), "seconds_live": int64(3600), "success": true, "outcome": "success",
				"url": "https://github.com/o/r/deployments", "environment_url": "https://example.com",
			},
		},
	}
}

func TestThePanelsNamingWhat2120AddsAnswerOnRowsOf2110(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	dir, err := sqlStoresWorkDir("columns-212")
	if err != nil {
		t.Fatal(err)
	}
	ns := seedPanels(ctx, t, s, columns212NS, writtenBy2110Without(time.Now()), dir)
	for _, store := range []string{"influxdb", "postgres"} {
		// drawnReading fails the test on a panel a store refused.
		forks := ns.drawnReading(ctx, t, store,
			[]string{"Forks over time", "Forks gained over time", "Forks"}, "gh_fork", []string{"r"})
		// A fork 2.11.0 wrote carries no listed, which forkCounted leaves
		// out until a forks pass of 2.12.0 writes it again.
		if table := forks["Forks"]; len(table.Columns) > 0 && len(table.Columns[0].Values) != 0 {
			t.Errorf("%s's Forks lists %d forks written before listed was", store, len(table.Columns[0].Values))
		}
		deployments := ns.drawnReading(ctx, t, store, []string{"Deployments by environment"}, "gh_deployment",
			[]string{"r"})["Deployments by environment"]
		if len(deployments.Columns) == 0 || len(deployments.Columns[0].Values) != 1 {
			t.Errorf("%s's Deployments by environment draws %+v, want the one environment", store, deployments)
		}
	}
}
