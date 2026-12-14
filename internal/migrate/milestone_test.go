package migrate

import (
	"bytes"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// production's gh_milestone on 2026-12-14: 620 rows from 2026-09-17, 7 days
// of them doubled under both states.
var oldMilestones = teardown.Shape{
	Exists: true, Old: []string{"state"}, Rows: 620, Oldest: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC),
}

// TestTheMilestoneStateIsAReshapeKeptClosed holds 2.12.0's entry to what it
// is for: the rows a store asks about, the tags the rewrite keys by, which
// are a milestone and its day, and the order that keeps the closed reading
// of a doubled day, though CLOSED sorts before OPEN.
func TestTheMilestoneStateIsAReshapeKeptClosed(t *testing.T) {
	t.Parallel()
	m := Registry[slices.IndexFunc(Registry, func(m Migration) bool { return m.ID == milestones })]
	spec := m.reshapeSpec(nil)
	if spec.Measurement != "gh_milestone" || !slices.Equal(spec.OldTags, []string{"state"}) ||
		!slices.Equal(spec.Tags, []string{"full_name", "milestone", "owner", "repo"}) ||
		!maps.Equal(spec.Carry, map[string]string{"state": "milestone_state"}) || spec.Fold.Count != "" {
		t.Errorf("the milestones' reshape is %+v", spec)
	}
	if order := spec.Order["state"]; !slices.Equal(order, []string{"OPEN", "CLOSED"}) {
		t.Errorf("the closed reading ranks by %v, want CLOSED over OPEN", order)
	}
	if m.folds() || m.Reach != Current || !slices.Equal(m.Families, []string{"planning"}) {
		t.Errorf("the entry folds %v, reaches %v, is written by %v", m.folds(), m.Reach, m.Families)
	}
}

// TestTheMilestoneStateIsPendingAndNeverAppliedOnItsOwn: InfluxDB 3 holding
// 2.11.0's rows finds the reshape pending, never safe, and a start under
// migrate: auto warns of it and applies nothing, while every point of
// gh_milestone handed that store carries the state back as a tag until
// -migrate -yes rewrites it. PostgreSQL holding no state is handed the new
// shape. Not parallel: reshapeInput stamps the stores with 2.12.0.
func TestTheMilestoneStateIsPendingAndNeverAppliedOnItsOwn(t *testing.T) {
	in, stores := reshapeInput(t, teardown.Shape{}, teardown.Shape{Exists: true, Rows: 3}, nil)
	stores["influxdb"].shapes = map[string]teardown.Shape{"gh_milestone": oldMilestones}
	stores["postgres"].shapes = map[string]teardown.Shape{"gh_milestone": {Exists: true, Rows: 3}}
	p := Make(t.Context(), in)
	it := itemOf(t, p, "influxdb", milestones)
	if it.Status != Pending || it.Safe || !slices.Contains(it.Unsafe, reshapedOnlyByYes) {
		t.Errorf("InfluxDB 3 holding the state as a tag is %s, safe %v: %v", it.Status, it.Safe, it.Unsafe)
	}
	if pg := itemOf(t, p, "postgres", milestones); pg.Status != NotNeeded {
		t.Errorf("PostgreSQL holding no state is %s", pg.Status)
	}
	var out bytes.Buffer
	printItem(&out, it)
	for _, want := range []string{
		"rows of gh_milestone carry state as a tag: 620 rows, the oldest dated 2026-09-17",
		"state-reshape-gh_milestone.lp.gz",
		"the one whose old tags rank last as the entry orders them",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan lacks %q:\n%s", want, out.String())
		}
	}

	in.TrustRecord = true
	var log bytes.Buffer
	s := Start{
		Plan: p, Auto: true, CanApply: func(string) bool { return true },
		DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes", Service: true, State: in.State,
		Now: in.Now, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	if chosen := s.Decide(t.Context()); slices.ContainsFunc(chosen, func(c Chosen) bool {
		return c.Item.Migration.ID == milestones
	}) {
		t.Errorf("a start applies the milestones' reshape: %v", chosenIDs(chosen))
	}
	if lines := linesOf(log.String(), "level=WARN", `msg="migration pending"`, "sink=influxdb",
		"migration="+milestones); len(lines) != 1 {
		t.Errorf("the start warns of the reshape in InfluxDB 3 %d times:\n%s", len(lines), log.String())
	}

	shapes := Shapes(p, in.State)
	if got := shapes["influxdb"]["gh_milestone"]; !maps.Equal(got, map[string]string{"state": "milestone_state"}) {
		t.Errorf("InfluxDB 3 is handed the milestones with %v put back, want the state", got)
	}
	if got := shapes["postgres"]["gh_milestone"]; len(got) > 0 {
		t.Errorf("PostgreSQL, which holds no state, is handed %v put back", got)
	}
}
