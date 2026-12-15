//go:build dockere2e

package docker

import (
	"context"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// declaredNS is the namespace of the store that holds one row and every other
// table declared.
const declaredNS = "declared"

// TestEveryPanelAnswersOverTablesDeclaredAheadOfTheirRows: after an upgrade
// to 2.12.0, every panel of a measurement it added read an error in InfluxDB 3
// and PostgreSQL ("table not found", "relation does not exist") until its
// family first ran, up to three hours later, since a table exists there only
// once a row of it is written. A start now creates every table the store
// lacks (sink.Declare), so this seeds one row of one measurement through the
// sinks, as a store an earlier release wrote little to, declares the rest
// through the same sinks the binary builds, and asks every panel of the two
// dashboards: none may be refused.
func TestEveryPanelAnswersOverTablesDeclaredAheadOfTheirRows(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	dir, err := sqlStoresWorkDir("declared")
	if err != nil {
		t.Fatal(err)
	}
	ns := seedPanels(ctx, t, s, declaredNS, []sink.Point{seededWhole("gh_repo_total")}, dir)
	// What a store an earlier release wrote answered before: the panels of
	// every other measurement refused whole, which is what this holds the
	// declaration to undoing.
	for _, store := range []string{"influxdb", "postgres"} {
		if refused, _ := ns.everyPanel(ctx, t, store); len(refused) < 100 {
			t.Fatalf("before the declaration %s refused %d panels, too few for this to prove anything", store, len(refused))
		}
	}
	for _, w := range []sink.Sink{
		sink.NewInflux(s.InfluxURL, s.InfluxToken, "", declaredNS, 1000, 30*time.Second),
		sink.NewPostgres(ns.dsn(), 100),
	} {
		declared, ok, declareErr := sink.Declare(ctx, w)
		if !ok || declareErr != nil {
			t.Fatalf("declaring the tables through the %s sink: %v, %v", w.Name(), ok, declareErr)
		}
		if want := len(sink.Tables()) - 1; len(declared) != want {
			t.Errorf("the %s sink declared %d tables, want %d: every one but the one written", w.Name(), len(declared), want)
		}
		again, _, againErr := sink.Declare(ctx, w)
		if againErr != nil || len(again) > 0 {
			t.Errorf("a second start through the %s sink declared %v, %v: want nothing", w.Name(), again, againErr)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, store := range []string{"influxdb", "postgres"} {
		refused, asked := ns.everyPanel(ctx, t, store)
		for _, r := range refused {
			t.Errorf("%s refused %s", store, r)
		}
		if asked < 150 {
			t.Errorf("only %d panels of %s were asked, too few for this to have asked the dashboard", asked, store)
		}
	}
}

// everyPanel asks every panel of one store's dashboard about the namespace,
// and hands back each refusal and how many panels were asked.
func (n *panelsNS) everyPanel(ctx context.Context, t *testing.T, store string) (refused []string, asked int) {
	t.Helper()
	doc, err := dashboardDocument(store)
	if err != nil {
		t.Fatal(err)
	}
	plugin := map[string]string{"influxdb": "influxdb", "postgres": "grafana-postgresql-datasource"}[store]
	var panels []grafana.PanelQuery
	for _, p := range grafana.Panels(doc["panels"]) {
		if len(p.Targets) == 0 {
			continue
		}
		targets := make([]map[string]any, 0, len(p.Targets))
		for _, target := range p.Targets {
			targets = append(targets, n.turned(target, ""))
		}
		p.Targets = targets
		panels = append(panels, p)
	}
	client := grafana.Client{URL: n.s.GrafanaURL, Token: n.s.GrafanaToken}
	vars := dashboardVars(doc, dashboardStore{name: store, uid: n.uids[store], plugin: plugin}, []string{"r"})
	results := client.CheckPanels(ctx, dashboardRange, "now", panels, vars, grafana.Options{
		Timeout: time.Minute, Workers: 4, IntervalMs: dashboardInterval, MaxDataPoints: dashboardMaxDataPoints,
	})
	for _, r := range results {
		asked++
		// A refusal by the store. An answer of no rows is Grafana's "No
		// data", which every panel over an empty table draws.
		if r.Err != "" {
			refused = append(refused, r.Panel.Title+": "+r.Err)
		}
	}
	return refused, asked
}

// seededWhole is a row of measurement two days back carrying every tag and
// field tables.json declares for it, so that its table, which the declaration
// leaves alone, holds every column a panel names.
func seededWhole(measurement string) sink.Point {
	table := sink.Tables()[measurement]
	p := sink.Point{
		Measurement: measurement, Time: time.Now().UTC().Truncate(time.Hour).AddDate(0, 0, -2),
		Tags: map[string]string{}, Fields: map[string]any{},
	}
	for _, tag := range table.Tags {
		p.Tags[tag] = "x"
	}
	p.Tags["owner"], p.Tags["repo"], p.Tags["full_name"] = "o", "r", "o/r"
	for field, kind := range table.Fields {
		p.Fields[field] = map[string]any{
			"int": int64(1), "float": 1.5, "bool": true, "string": "x", "time": time.Unix(1, 0),
		}[kind]
	}
	p.Fields["url"] = "https://github.com/o/r"
	return p
}
