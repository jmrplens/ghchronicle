package main

import (
	"io"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestBuildSinksSettlesEveryStoreThatKeepsRows holds buildSinks to the table
// sink.Settle is placed by: every store that keeps rows, and the dumps, behind
// it; Loki, OTLP and the exporter not, since each keeps or counts every item
// itself; and of the settled ones, the dumps and Graphite moved from the
// start, while a store that may hold rows dated on the whole second waits for
// the migration plan to say it holds none.
func TestBuildSinksSettlesEveryStoreThatKeepsRows(t *testing.T) {
	logger, _ := newLogger(config.Log{Level: "error"}, io.Discard)
	built, _, err := buildSinks(everySinkConfig(t, t.TempDir(), "json"), logger, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll(t, built)
	want := map[string]string{
		"influxdb": "unmoved", "telegraf": "unmoved", "sql": "unmoved", "elasticsearch": "unmoved",
		"graphite": "moved", "file": "moved", "stdout": "moved",
		"loki": "bare", "otlp": "bare", "prometheus": "bare",
	}
	for _, s := range built {
		got := "bare"
		if settled, ok := s.(*sink.Settled); ok {
			got = map[bool]string{false: "unmoved", true: "moved"}[settled.Moves("gh_workflow_run")]
		}
		if got != want[s.Name()] {
			t.Errorf("%s is built %s, want %s", s.Name(), got, want[s.Name()])
		}
	}
}
