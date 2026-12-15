package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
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
	built, _, err := buildSinks(everySinkConfig(t, t.TempDir(), "json"), logger, false, true)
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
			// Every store that keeps rows is built in the old shape of
			// every reshape, and the dumps in the new one.
			old := settled.OldShape()
			if keeps := s.Name() != "file" && s.Name() != "stdout"; keeps && !reflect.DeepEqual(old, migrate.OldShapes()) ||
				!keeps && len(old) > 0 {
				t.Errorf("%s is built holding the old shape %v", s.Name(), old)
			}
		}
		if got != want[s.Name()] {
			t.Errorf("%s is built %s, want %s", s.Name(), got, want[s.Name()])
		}
	}
}

// TestEachStoreIsHandedTheShapeThePlanSays: shapeStores gives each settled
// store the old tags the plan says it holds, and leaves a store the plan does
// not name as it was built.
func TestEachStoreIsHandedTheShapeThePlanSays(t *testing.T) {
	logger, _ := newLogger(config.Log{Level: "error"}, io.Discard)
	built, _, err := buildSinks(everySinkConfig(t, t.TempDir(), "json"), logger, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll(t, built)
	old := map[string]map[string]string{"gh_commit": {"author": "commit_author"}}
	shapeStores(built, map[string]map[string]map[string]string{"influxdb": old, "postgres": {}}, logger)
	for _, s := range built {
		settled, ok := s.(*sink.Settled)
		if !ok {
			continue
		}
		got := settled.OldShape()
		switch s.Name() {
		case "influxdb":
			if !reflect.DeepEqual(got, old) {
				t.Errorf("influxdb holds %v, want %v", got, old)
			}
		case "postgres":
			if len(got) > 0 {
				t.Errorf("postgres, reshaped, holds %v", got)
			}
		}
	}
}

// TestAStoreThatDidNotAnswerIsHeldBack: the start holds runs and jobs back from
// each settled store the plan names as undecided, says so once with why, and
// leaves every other store as moveStores left it.
func TestAStoreThatDidNotAnswerIsHeldBack(t *testing.T) {
	logger, _ := newLogger(config.Log{Level: "error"}, io.Discard)
	built, _, err := buildSinks(everySinkConfig(t, t.TempDir(), "json"), logger, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll(t, built)
	var log bytes.Buffer
	asked := map[string]int{}
	ask := func(store string) func(context.Context) (sink.Decision, error) {
		return func(context.Context) (sink.Decision, error) {
			asked[store]++
			return sink.Decision{}, errors.New("still no answer")
		}
	}
	holdStores(built, map[string][]string{"elasticsearch": {"gh_workflow_job", "gh_workflow_run"}, "loki": {"x"}}, ask,
		map[string]error{"elasticsearch": errors.New("context deadline exceeded")},
		slog.New(slog.NewTextHandler(&log, nil)))
	for _, s := range built {
		settled, ok := s.(*sink.Settled)
		if !ok {
			continue
		}
		held := settled.Holds()
		if (s.Name() == "elasticsearch") != (len(held) == 2) {
			t.Errorf("%s holds back %v", s.Name(), held)
		}
	}
	if n := strings.Count(log.String(), "held back from it until it answers"); n != 1 ||
		!strings.Contains(log.String(), "context deadline exceeded") {
		t.Errorf("the hold is said %d times, want once with why:\n%s", n, log.String())
	}
	if len(asked) > 0 {
		t.Errorf("the start asked again before anything was written: %v", asked)
	}
}
