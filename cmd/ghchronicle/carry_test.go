package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// written is a sink that keeps what it is handed.
type written struct {
	name   string
	points []sink.Point
}

func (w *written) Name() string { return w.name }
func (w *written) Write(_ context.Context, points []sink.Point) (int, error) {
	w.points = append(w.points, points...)
	return len(points), nil
}
func (w *written) Close() error { return nil }

// TestTheCarryWritesIntoItsOwnStoreOnGitHubsWord: what a migration carries
// over from one store's copy is written into that store's sink and no other,
// and an alert the copy says is open goes in withdrawn once GitHub answers 410
// for it; a store no sink writes to is an error.
func TestTheCarryWritesIntoItsOwnStoreOnGitHubsWord(t *testing.T) {
	t.Parallel()
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/dependabot/alerts/7" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"message":"Alert number 7 has been withdrawn"}`))
	}))
	t.Cleanup(gh.Close)
	api := ghapi.New("test-token", 10*time.Second)
	api.SetBaseURL(gh.URL)
	influx, pg := &written{name: "influxdb"}, &written{name: "postgres"}
	m := migration{cfg: &config.Config{}, api: api, sinks: []sink.Sink{influx, pg}, log: slog.New(slog.DiscardHandler)}
	carry := carrier(m)
	open := sink.Point{
		Measurement: "gh_dependabot_alert_item", Tags: map[string]string{"full_name": "o/r", "number": "7"},
		Fields: map[string]any{"alert_state": "open", "alert_severity": "high"},
	}
	if err := carry(t.Context(), "postgres", []sink.Point{open}); err != nil {
		t.Fatal(err)
	}
	if len(influx.points) != 0 || len(pg.points) != 1 || pg.points[0].Fields["alert_state"] != "withdrawn" {
		t.Errorf("influxdb took %v, postgres %v", influx.points, pg.points)
	}
	if err := carry(t.Context(), "elasticsearch", []sink.Point{open}); err == nil {
		t.Error("a store no sink writes to was carried into")
	}
}

// TestARefillAndItsCarryAreWrittenInTheShapeTheStoreHoldsNow: the sinks of a
// run that applies migrations are built in the old shape of every reshape;
// once a store's reshape is recorded applied, settleStores, which Apply calls
// before the refill, hands that store the new shape, and a row carried back
// from a copy, which holds the old shape, goes in with each old tag in its
// field. A store the reshape is not applied in keeps the old shape, and the
// carried row its tag. Not parallel: it puts a reshape in the registry.
func TestARefillAndItsCarryAreWrittenInTheShapeTheStoreHoldsNow(t *testing.T) {
	saved := migrate.Registry
	migrate.Registry = append(slices.Clone(saved), migrate.Migration{
		ID: "2.12.0/gh_commit/test_author", Release: "2.12.0", Measurement: "gh_commit", Kind: migrate.Reshape,
		OldTags: []string{"author"}, Families: []string{"commits"}, Account: "owner", Reach: migrate.Current,
		Item: []string{"full_name", "sha"}, Carry: map[string]string{"author": "commit_author"},
	})
	t.Cleanup(func() { migrate.Registry = saved })
	influx, pg := &written{name: "influxdb"}, &written{name: "postgres"}
	sinks := []sink.Sink{oldShaped(sink.Settle(influx, nil)), oldShaped(sink.Settle(pg, nil))}
	state := &run.State{Stores: map[string]*run.StoreRecord{"influxdb": {}, "postgres": {}}}
	state.Stores["influxdb"].MarkApplied("2.12.0/gh_commit/test_author", time.Now())
	plan := migrate.Plan{Stores: []migrate.StorePlan{{Name: "influxdb"}, {Name: "postgres"}}}
	settleStores(sinks, plan, state, slog.New(slog.DiscardHandler))()
	// Only gh_commit: the registry's own reshapes are applied nowhere here.
	if old := sinks[0].(*sink.Settled).OldShape(); old["gh_commit"] != nil {
		t.Errorf("the store reshaped is handed %v", old)
	}
	if old := sinks[1].(*sink.Settled).OldShape(); old["gh_commit"]["author"] != "commit_author" {
		t.Errorf("the store not reshaped is handed %v", old)
	}
	m := migration{cfg: &config.Config{}, api: ghapi.New("", time.Second), sinks: sinks, log: slog.New(slog.DiscardHandler)}
	carried := sink.Point{
		Measurement: "gh_commit", Time: time.Date(2026, 11, 9, 0, 6, 59, 0, time.UTC),
		Tags: map[string]string{"full_name": "o/r", "sha": "3fa2", "author": "zgy"}, Fields: map[string]any{"n": int64(1)},
	}
	for _, store := range []string{"influxdb", "postgres"} {
		if err := carrier(m)(t.Context(), store, []sink.Point{carried}); err != nil {
			t.Fatal(err)
		}
	}
	if got := influx.points; len(got) != 1 || got[0].Tags["author"] != "" || got[0].Fields["commit_author"] != "zgy" {
		t.Errorf("the store reshaped took %v", got)
	}
	if got := pg.points; len(got) != 1 || got[0].Tags["author"] != "zgy" {
		t.Errorf("the store in the old shape took %v", got)
	}
}
