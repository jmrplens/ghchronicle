package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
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
