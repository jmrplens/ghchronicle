package sink

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestASnapshotLabelIsAValueNotASeries: gh_milestone's state is a label of a
// reading kept, a value of its series and not its key. A milestone read open
// and then, in the next batch, closed leaves one series in the OTLP sink's
// republished state and one sample of each metric on the exporter's page,
// labelled closed under the label's old name, state. A count keeps one series
// per label value on purpose: the Dependabot alerts by state stay two.
func TestASnapshotLabelIsAValueNotASeries(t *testing.T) {
	t.Parallel()
	milestone := func(state string, progress float64, day int) Point {
		return Point{
			Measurement: "gh_milestone",
			Tags: map[string]string{
				"owner": "jmrplens", "repo": "gitlab-mcp-server", "full_name": "jmrplens/gitlab-mcp-server",
				"milestone": "3.5.0",
			},
			Fields: map[string]any{"milestone_state": state, "progress": progress, "issues": 49, "pull_requests": 87},
			Time:   time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC),
		}
	}
	alert := func(number, state string) Point {
		return Point{
			Measurement: "gh_dependabot_alert_item",
			Tags:        map[string]string{"owner": "o", "repo": "r", "full_name": "o/r", "number": number},
			Fields:      map[string]any{"alert_state": state, "alert_severity": "high"},
			Time:        time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		}
	}
	batches := [][]Point{
		{milestone("OPEN", 62.26, 14), alert("1", "open")},
		{milestone("CLOSED", 100, 14), alert("2", "fixed")},
	}

	_, url := newOTLPCollector(t, http.StatusOK)
	o := NewOTLP(url, "", nil, false, 0, 0)
	p := NewProm("127.0.0.1:0", "")
	for _, batch := range batches {
		if _, err := o.Write(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Write(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
	}

	o.mu.Lock()
	var milestones, alerts []Point
	for _, s := range o.state {
		switch s.Measurement {
		case "gh_milestone":
			milestones = append(milestones, s)
		case "gh_dependabot_alerts":
			alerts = append(alerts, s)
		}
	}
	o.mu.Unlock()
	if len(milestones) != 1 || milestones[0].Tags["state"] != "CLOSED" || milestones[0].Fields["progress"] != 100.0 {
		t.Errorf("the OTLP sink republishes %v, want one series of the milestone, closed", milestones)
	}
	if _, named := milestones[0].Tags["milestone_state"]; named {
		t.Errorf("the label is published as milestone_state, want state as before: %v", milestones[0].Tags)
	}
	if len(alerts) != 2 {
		t.Errorf("the OTLP sink republishes %d series of the alerts, want one per state", len(alerts))
	}

	page := exposition(t, p)
	for _, metric := range []string{"github_milestone_progress{", "github_milestone_issues{"} {
		if n := strings.Count(page, metric); n != 1 {
			t.Errorf("the page holds %d samples of %s, want one:\n%s", n, metric, page)
		}
	}
	if strings.Contains(page, `state="OPEN"`) || !strings.Contains(page, `state="CLOSED"`) {
		t.Errorf("the page keeps the open milestone or lost the closed one:\n%s", page)
	}
	if !strings.Contains(page, `alert_state="open"`) || !strings.Contains(page, `alert_state="fixed"`) {
		t.Errorf("the page lost a series of a count's label:\n%s", page)
	}
}

// TestALabelPublishedUnderAnotherNameNamesNoTagTheRuleKeeps: a label renamed
// by labelAs, as gh_milestone's milestone_state is published as state, names
// a field the rule reads as a label, and no tag it keeps, which it would
// overwrite.
func TestALabelPublishedUnderAnotherNameNamesNoTagTheRuleKeeps(t *testing.T) {
	t.Parallel()
	for m, r := range promRules {
		for field, label := range r.labelAs {
			if !slices.Contains(r.labels, field) {
				t.Errorf("%s publishes %s as %s, and does not read it as a label", m, field, label)
			}
			if slices.Contains(r.keep, label) || slices.Contains(r.labels, label) || slices.Contains(r.flags, label) {
				t.Errorf("%s publishes %s as %s, which the rule names already", m, field, label)
			}
		}
		if r.as != "" {
			if _, collides := promRules[r.as]; collides {
				t.Errorf("%s is published as %s, the name of another rule's measurement", m, r.as)
			}
		}
	}
}
