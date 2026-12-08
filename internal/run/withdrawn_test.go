package run

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// alertsFake is one repository's Dependabot alerts: the list serves the open
// ones, and an alert asked for by number that the list no longer has answers
// 410, as GitHub does for one whose advisory was withdrawn.
type alertsFake struct {
	mu   sync.Mutex
	open []int
}

func (f *alertsFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const list = "/repos/o/r/dependabot/alerts"
	switch {
	case r.URL.Path == list:
		rows := make([]map[string]any, 0, len(f.open))
		for _, n := range f.open {
			rows = append(rows, map[string]any{
				"number": n, "state": "open", "created_at": "2026-11-03T19:10:04Z",
				"html_url":          fmt.Sprintf("https://github.com/o/r/security/dependabot/%d", n),
				"security_advisory": map[string]any{"ghsa_id": "GHSA-x", "severity": "high", "summary": "s"},
				"dependency": map[string]any{
					"package": map[string]any{"ecosystem": "npm", "name": "vite"}, "manifest_path": "package-lock.json",
					"scope": "runtime", "relationship": "direct",
				},
			})
		}
		if err := json.NewEncoder(w).Encode(rows); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case strings.HasPrefix(r.URL.Path, list+"/"):
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, list+"/"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusGone)
		_, _ = fmt.Fprintf(w, `{"message":"Alert number %d has been withdrawn"}`, n)
	case r.URL.Path == "/repos/o/r/code-scanning/alerts":
		_, _ = w.Write([]byte("[]"))
	default:
		http.NotFound(w, r)
	}
}

func (f *alertsFake) withdraw(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open = slices.DeleteFunc(f.open, func(o int) bool { return o == n })
}

func alertsRunner(t *testing.T, fake *alertsFake) (*Runner, *kept) {
	t.Helper()
	r := sweepRunner(t, fake.serve)
	r.Cfg.Every = everyOnly("security")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{{Owner: "o", Name: "r", FullName: "o/r"}}
	got := &kept{}
	r.Sinks = []sink.Sink{got}
	return r, got
}

// keptNumbers is the numbers the state file keeps open for o/r.
func keptNumbers(s *State) string {
	var out []string
	for _, a := range s.OpenAlerts["o/r"] {
		out = append(out, strconv.Itoa(a.Number))
	}
	return strings.Join(out, " ")
}

// TestAWithdrawnAlertIsForgottenOnceItsRowArrived: the state file keeps the
// open alerts, and forgets one GitHub withdrew only once every sink took the
// row that says so. A sink that refused it leaves it kept, and the next pass
// asks again and writes it again; a restart reads it from the file.
func TestAWithdrawnAlertIsForgottenOnceItsRowArrived(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &alertsFake{open: []int{5, 6}}
	r, got := alertsRunner(t, fake)
	sweepAt(t, r, now)
	if k := keptNumbers(r.State); k != "5 6" {
		t.Fatalf("the first pass keeps %q, want both open alerts", k)
	}

	fake.withdraw(6)
	r.Sinks = append(r.Sinks, refusing{})
	sweepAt(t, r, now.Add(time.Hour))
	if k := keptNumbers(r.State); k != "5 6" {
		t.Errorf("a pass whose rows a sink refused keeps %q, want 6 still kept", k)
	}

	b, err := json.Marshal(r.State)
	if err != nil {
		t.Fatal(err)
	}
	restarted, again := alertsRunner(t, fake)
	restarted.State = decodeState(b)
	sweepAt(t, restarted, now.Add(2*time.Hour))
	var withdrawn []sink.Point
	for _, p := range again.rows("gh_dependabot_alert_item") {
		if p.Tags["number"] == "6" {
			withdrawn = append(withdrawn, p)
		}
	}
	if len(withdrawn) != 1 || withdrawn[0].Fields["alert_state"] != "withdrawn" ||
		!withdrawn[0].Time.Equal(time.Date(2026, 11, 3, 19, 10, 4, 0, time.UTC)) ||
		withdrawn[0].Fields["alert_severity"] != "high" {
		t.Errorf("the pass after a restart wrote %v for the withdrawn alert", withdrawn)
	}
	if k := keptNumbers(restarted.State); k != "5" {
		t.Errorf("once its row arrived the file keeps %q, want 6 forgotten", k)
	}
	if n := len(got.rows("gh_dependabot_alert_item")); n == 0 {
		t.Error("the first process wrote no alert row at all")
	}
}

// alertsPass is one pass of the security family, as a sweep or as a backfill
// that delivers a repository at a time.
func alertsPass(t *testing.T, r *Runner, checkpoint bool, at time.Time) {
	t.Helper()
	if checkpoint {
		r.Backfill = true
		progress, err := OpenProgress(filepath.Join(t.TempDir(), "progress.json"), "test-build", ScopeOf(r.Cfg, ""), at)
		if err != nil {
			t.Fatal(err)
		}
		r.Progress = progress
	}
	sweepAt(t, r, at)
}

// TestAPassThatDidNotDeliverStillKeepsWhatItFoundOpen: a sink that refused
// the rows stops the pass from forgetting anything, 5 withdrawn in it
// included, but the alerts it found open are kept all the same. The sink that
// took 6's open row keeps it open for ever if GitHub withdraws it before a
// pass delivers everywhere, unless the memory asks for it by number. The same
// in a backfill that delivers a repository at a time, which settles the
// memory per repository: the pass after it, with nothing left to write, would
// say delivered.
func TestAPassThatDidNotDeliverStillKeepsWhatItFoundOpen(t *testing.T) {
	t.Parallel()
	for _, checkpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkpoint %t", checkpoint), func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC().Truncate(time.Second)
			fake := &alertsFake{open: []int{5}}
			r, got := alertsRunner(t, fake)
			pass := func(at time.Time) { alertsPass(t, r, checkpoint, at) }
			pass(now)
			if k := keptNumbers(r.State); k != "5" {
				t.Fatalf("the first pass keeps %q, want 5", k)
			}

			fake.mu.Lock()
			fake.open = []int{6}
			fake.mu.Unlock()
			r.Sinks = []sink.Sink{got, refusing{}}
			pass(now.Add(time.Hour))
			if k := keptNumbers(r.State); k != "5 6" {
				t.Fatalf("a pass one sink refused keeps %q, want 5 not forgotten and 6, which it found open, kept", k)
			}
			if !slices.ContainsFunc(got.rows("gh_dependabot_alert_item"), func(p sink.Point) bool {
				return p.Tags["number"] == "6" && p.Fields["alert_state"] == "open"
			}) {
				t.Fatal("the sink that took the rows has no open row for 6")
			}

			fake.withdraw(6)
			r.Sinks = []sink.Sink{got}
			pass(now.Add(2 * time.Hour))
			if !slices.ContainsFunc(got.rows("gh_dependabot_alert_item"), func(p sink.Point) bool {
				return p.Tags["number"] == "6" && p.Fields["alert_state"] == "withdrawn"
			}) {
				t.Error("the alert withdrawn after a pass that did not deliver was never written as withdrawn")
			}
			if k := keptNumbers(r.State); k != "" {
				t.Errorf("once their rows arrived the file keeps %q, want both forgotten", k)
			}
		})
	}
}
