package dashboards

import (
	"strings"
	"testing"
)

// TestGraphiteCountsEveryRunAndNotEveryDuration: a workflow run GitHub moved
// whose timing it then refused carries no duration_seconds (collect's
// Actions.ended), and Graphite, which stores a path per field, counted runs
// by that path, so such a run went uncounted there alone. Every count of
// gh_workflow_run is of a path every run carries.
func TestGraphiteCountsEveryRunAndNotEveryDuration(t *testing.T) {
	t.Parallel()
	counts := 0
	for title, p := range rendered(t, "graphite") {
		targets, _ := p["targets"].([]any)
		for _, raw := range targets {
			target, _ := raw.(map[string]any)
			text, _ := target["target"].(string)
			if !strings.Contains(text, "github.workflow_run.") || !strings.Contains(text, "isNonNull(") {
				continue
			}
			counts++
			if strings.Contains(text, ".duration_seconds") {
				t.Errorf("%q counts workflow runs by their duration, which a run whose timing was refused lacks:\n%s", title, text)
			}
		}
	}
	if counts == 0 {
		t.Fatal("no Graphite target counts workflow runs: the test reads nothing")
	}
}
