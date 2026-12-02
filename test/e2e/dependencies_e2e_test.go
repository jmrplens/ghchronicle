package e2e

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// TestTheDependencyPhotographIsAReport is the deps family on its own, since
// the shared sweep leaves it out (fakegh.NotCollected): the report is asked
// for, waited for, and read from storage without the token.
//
// Two sweeps of one process, because the second is what a report that was
// read is worth: the head has not moved, so no second report is asked for.
func TestTheDependencyPhotographIsAReport(t *testing.T) {
	t.Parallel()
	gh := fakegh.New(t, "testdata")
	dir := t.TempDir()
	out := filepath.Join(dir, "points.jsonl")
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
    deps: 1s
heartbeat: 2s
state_file: %s
log:
  level: debug
`, gh.URL(), login, out, filepath.Join(dir, "state.json")))

	p := serveInBackground(t, cfg)
	if !waitFor(time.Minute, func() bool {
		return strings.Count(p.Output(), "sweep finished") >= 2 || p.Exited()
	}) || p.Exited() {
		t.Fatalf("two sweeps never finished:\n%s", p.Output())
	}
	p.Stop()
	if strings.Contains(p.Output(), "collector failed") {
		t.Errorf("the family failed:\n%s", p.Output())
	}
	assertThePhotographWasWritten(t, readPoints(t, out))
	assertOneReportWasRead(t, gh.Requests())
}

// assertThePhotographWasWritten: one row per ecosystem and per license, dated
// at the start of the day, and the zero row of a range that never opened.
func assertThePhotographWasWritten(t *testing.T, points []point) {
	t.Helper()
	got := map[string]float64{}
	for _, p := range points {
		key := p.Tags["ecosystem"] + p.Tags["license"]
		switch p.Measurement {
		case "gh_dependency", "gh_dependency_license":
			n, _ := p.Fields["packages"].(float64)
			got[p.Measurement+" "+key] = n
			if !strings.Contains(p.Time, "T00:00:00Z") {
				t.Errorf("%s %s is dated %s, want the start of a day", p.Measurement, key, p.Time)
			}
		case "gh_dependency_change":
			got[p.Measurement+" "+p.Tags["change"]]++
		}
	}
	for row, want := range map[string]float64{
		"gh_dependency npm":                  1,
		"gh_dependency pypi":                 1,
		"gh_dependency github":               1,
		"gh_dependency_license MIT":          1,
		"gh_dependency_license undetermined": 2,
	} {
		if got[row] != want {
			t.Errorf("%s = %v, want %v", row, got[row], want)
		}
	}
	if got["gh_dependency_change (none)"] == 0 {
		t.Error("no gh_dependency_change row, so its table would not exist")
	}
}

// assertOneReportWasRead: one request for a report, a 202 and a redirect for
// the asks after it, one download, and the call GitHub is closing never made.
func assertOneReportWasRead(t *testing.T, requests []recorded) {
	t.Helper()
	var asked []string
	for _, r := range requests {
		_, after, sbom := strings.Cut(r.Path, "/dependency-graph/")
		stored := strings.HasPrefix(r.Path, "/storage/")
		if !sbom && !stored {
			continue
		}
		if stored {
			after = r.Path
		}
		asked = append(asked, fmt.Sprintf("%s %d", after, r.Status))
		if (r.Auth == "") != stored {
			t.Errorf("%s was asked with Authorization %q", r.Path, r.Auth)
		}
	}
	want := []string{
		fmt.Sprintf("sbom/generate-report %d", http.StatusCreated),
		fmt.Sprintf("sbom/fetch-report/report-1 %d", http.StatusAccepted),
		fmt.Sprintf("sbom/fetch-report/report-1 %d", http.StatusFound),
		fmt.Sprintf("/storage/sbom_report.json %d", http.StatusOK),
	}
	if strings.Join(asked, "\n") != strings.Join(want, "\n") {
		t.Errorf("asked for\n%s\nwant\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
}
