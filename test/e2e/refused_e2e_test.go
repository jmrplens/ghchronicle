package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestAStoreThatRefusedTheFirstSweepGetsItsRowsFromTheNext is item 15 of the
// 2.9.0 plan run against the real binary: two -once sweeps, the store answering
// 503 to every write of the first and taking the second. Up to 2.8.1 the first
// marked every family as run and recorded the one-off walks as done, so the
// second, the store healthy, read the narrow windows past what the first had
// read, and the store ended with no gh_commit and no gh_pull_request where the
// same two sweeps against a store that was up all along left two of each.
//
// The heartbeat is a second so that the back-off after a refusal, a tick, is
// over between the two runs; it sets no cadence.
func TestAStoreThatRefusedTheFirstSweepGetsItsRowsFromTheNext(t *testing.T) {
	t.Parallel()
	control := twoSweeps(t, false)
	refused := twoSweeps(t, true)
	for _, m := range []string{"gh_commit", "gh_pull_request", "gh_star", "gh_star_day", "gh_workflow_run", "gh_event"} {
		if control[m] == 0 {
			t.Errorf("the control stored no %s, so this proves nothing about it", m)
			continue
		}
		if refused[m] != control[m] {
			t.Errorf("%s: %d rows after a first sweep the store refused, %d with the store up all along",
				m, refused[m], control[m])
		}
	}
}

// twoSweeps runs two -once sweeps a little over a heartbeat apart against a
// fresh fake GitHub and a fresh store, the first refused with a 503 when down
// is set, and counts the distinct rows the store took by measurement.
func twoSweeps(t *testing.T, down bool) map[string]int {
	t.Helper()
	gh := newFakeGitHub(t)
	var refusing atomic.Bool
	refusing.Store(down)
	rec := newCapture(t, func(body []byte) (int, string) {
		if refusing.Load() && len(body) > 0 {
			return 503, `{"error":"the store is starting"}`
		}
		return 0, ""
	})
	dir := t.TempDir()
	cfg := writeSinkConfigWith(t, dir, gh.URL(), influxConfig(rec, ""), nil, "heartbeat: 1s\n")

	first, err := run(t, 2*time.Minute, "-config", cfg, "-once")
	if err != nil {
		t.Fatalf("the first sweep failed: %v\n%s", err, first)
	}
	if down {
		assertNothingRecordedAsDelivered(t, dir, string(first))
	}
	refusing.Store(false)
	time.Sleep(1100 * time.Millisecond)
	sweepOnce(t, cfg)

	seen := map[string]bool{}
	byName := map[string]int{}
	for _, p := range parseLineProtocol(t, rec.Body()) {
		keys := make([]string, 0, len(p.Tags))
		for k, v := range p.Tags {
			keys = append(keys, k+"="+v)
		}
		sort.Strings(keys)
		id := p.Measurement + "," + strings.Join(keys, ",") + " " + time.Unix(0, p.Time).UTC().Format(time.RFC3339Nano)
		if !seen[id] {
			seen[id] = true
			byName[p.Measurement]++
		}
	}
	return byName
}

// assertNothingRecordedAsDelivered reads the state file a refused sweep left:
// the families whose rows were refused are not marked as run, and none of the
// marks that narrow a later read moved.
func assertNothingRecordedAsDelivered(t *testing.T, dir, out string) {
	t.Helper()
	if !strings.Contains(out, "sink write failed") || !strings.Contains(out, "not marking it as run") {
		t.Fatalf("the first sweep does not say the store refused it:\n%s", out)
	}
	b, readErr := os.ReadFile(filepath.Join(dir, "state.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	var state struct {
		LastRun      map[string]time.Time `json:"last_run"`
		FirstSaw     map[string]time.Time `json:"first_saw"`
		HistoryRead  map[string]time.Time `json:"history_read"`
		CommitHead   map[string]any       `json:"commit_head"`
		LastFull     map[string]time.Time `json:"last_full"`
		LastNotified time.Time            `json:"last_notified"`
		LastEvent    string               `json:"last_event"`
	}
	if err := json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	for _, family := range []string{"commits", "issues", "stars", "actions", "events", "notifs"} {
		if _, marked := state.LastRun[family]; marked {
			t.Errorf("%s was marked as run by a sweep the store refused", family)
		}
		if _, refused := state.LastRun[family+"/refused"]; !refused {
			t.Errorf("%s carries no record of the refusal", family)
		}
	}
	if len(state.FirstSaw)+len(state.HistoryRead)+len(state.CommitHead)+len(state.LastFull) > 0 ||
		!state.LastNotified.IsZero() || state.LastEvent != "" {
		t.Errorf("a sweep the store refused recorded its reads as delivered:\n%s", b)
	}
}
