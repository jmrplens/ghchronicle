package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// TestAnAnswerTakenBackIsWrittenAsNoAnswer runs the binary on a state file
// that remembers four accepted answers, of which the fake's list names two:
// one answer taken back after it left the newest comments, which no walk
// reads again, and one GitHub no longer serves. The first is written with
// answers 0 at its own instant, the second is left unwritten, and the state
// file keeps the two the list names, so a second run asks nothing by id.
func TestAnAnswerTakenBackIsWrittenAsNoAnswer(t *testing.T) {
	t.Parallel()
	gh := fakegh.New(t, "testdata")
	dir := t.TempDir()
	points, state := filepath.Join(dir, "points.jsonl"), filepath.Join(dir, "state.json")
	seed, err := json.Marshal(map[string]any{"accepted_answers": []string{
		fakegh.AnswerTakenBack, fakegh.AnswerDeleted, "DC_kwDO7654321", "DC_kwDO18283966",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(state, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := writeConfigFile(t, dir, fmt.Sprintf(`github:
  token: e2e-token
  base_url: %s
  timeout: 20s
targets:
  user: %s
sinks:
  file:
    path: %s
    format: json
every:
  default: 0s
  families:
    outbound: 1m
state_file: %s
`, gh.URL(), login, points, state))

	if out, runErr := run(t, 2*time.Minute, "-config", cfg, "-once"); runErr != nil {
		t.Fatalf("ghchronicle -once failed: %v\n%s", runErr, out)
	}
	var takenBack []point
	for _, p := range readPoints(t, points) {
		if p.Measurement != "gh_discussion_comment" {
			continue
		}
		switch p.Tags["comment"] {
		case "7600001":
			takenBack = append(takenBack, p)
		case "7600002":
			t.Errorf("the comment GitHub no longer serves was written: %v", p.Fields)
		}
	}
	if len(takenBack) != 1 {
		t.Fatalf("the answer taken back was written %d times, want once", len(takenBack))
	}
	want := fakegh.DaysAgo(80).Add(11 * time.Hour)
	got := takenBack[0]
	at, err := time.Parse(time.RFC3339Nano, got.Time)
	if err != nil || got.Fields["answers"] != float64(0) || got.Tags["full_name"] != "someone/else" || !at.Equal(want) {
		t.Errorf("the answer taken back = %s %v %v, want answers 0 at %s", got.Time, got.Tags, got.Fields, want)
	}

	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var kept struct {
		Answers []string `json:"accepted_answers"`
	}
	if err = json.Unmarshal(raw, &kept); err != nil {
		t.Fatal(err)
	}
	if want := []string{"DC_kwDO18283966", "DC_kwDO7654321"}; !slices.Equal(kept.Answers, want) {
		t.Errorf("the state file keeps %v, want the two the list names, %v", kept.Answers, want)
	}
	asked := 0
	for _, req := range gh.Requests() {
		if strings.Contains(req.GraphQL, "nodes(ids:") {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked comments by id %d times, want once", asked)
	}
}
