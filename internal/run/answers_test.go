package run

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// rememberedAnswers is a state file's mark of accepted answers that names,
// beside the two the fake's list holds, one taken back since and one GitHub
// no longer serves.
var rememberedAnswers = []string{fakegh.AnswerTakenBack, fakegh.AnswerDeleted, "DC_kwDO7654321", "DC_kwDO18283966"}

// TestAnAnswerTakenBackMovesTheMarkOnlyOnceDelivered: the accepted answers
// the list dropped are asked by id, the one taken back is written with
// answers 0 and the deleted one is left, and the mark becomes the two the list
// names, but only once every sink took the pass's rows: kept before, a sink
// that refused the row of the answer taken back would have left it answers=1
// for good, since the next pass no longer asks after it.
func TestAnAnswerTakenBackMovesTheMarkOnlyOnceDelivered(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	refused := &captured{name: "influxdb", fail: func() error { return errors.New("503") }}
	r, _, log := fakeRunner(t, &kept{}, refused)
	r.Cfg.Every = everyOnly("outbound")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.State.AcceptedAnswers = slices.Clone(rememberedAnswers)
	r.accountFamilies(t.Context(), now)
	if refused.measured("gh_discussion_comment") == 0 {
		t.Fatalf("the pass wrote no discussion comment:\n%s", log)
	}
	if !slices.Equal(r.State.AcceptedAnswers, rememberedAnswers) {
		t.Errorf("a pass one sink refused moved the mark to %v", r.State.AcceptedAnswers)
	}

	store := &kept{}
	r, _, log = fakeRunner(t, store)
	r.Cfg.Every = everyOnly("outbound")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.State.AcceptedAnswers = slices.Clone(rememberedAnswers)
	r.accountFamilies(t.Context(), now)
	var takenBack, deleted int
	for _, p := range store.rows("gh_discussion_comment") {
		switch p.Tags["comment"] {
		case "7600001":
			takenBack++
			if n, _ := p.Fields["answers"].(int); n != 0 {
				t.Errorf("the answer taken back was written with answers %v", p.Fields["answers"])
			}
		case "7600002":
			deleted++
		}
	}
	if takenBack != 1 || deleted != 0 {
		t.Errorf("wrote the answer taken back %d times and the deleted one %d, want once and never:\n%s", takenBack, deleted, log)
	}
	if want := []string{"DC_kwDO18283966", "DC_kwDO7654321"}; !slices.Equal(r.State.AcceptedAnswers, want) {
		t.Errorf("the mark became %v, want the two the list names, %v", r.State.AcceptedAnswers, want)
	}
}

// TestAnAnswerMarkMovesAfterADayOfRefusals: the accepted answers are a mark
// like the others Runner.later holds, and a sink that has refused the family
// for a day no longer holds it back, so that one store gone for good does not
// stop the others finding the answers taken back from then on. The pages say
// so; what the refusing store misses is a backfill's.
func TestAnAnswerMarkMovesAfterADayOfRefusals(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	refused := &captured{name: "influxdb", fail: func() error { return errors.New("503") }}
	r, _, log := fakeRunner(t, &kept{}, refused)
	r.Cfg.Every = everyOnly("outbound")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.State.AcceptedAnswers = slices.Clone(rememberedAnswers)
	r.State.LastRun["outbound"+refusedSince] = now.Add(-refusedFor)
	r.accountFamilies(t.Context(), now)
	if refused.measured("gh_discussion_comment") == 0 {
		t.Fatalf("the pass wrote no discussion comment:\n%s", log)
	}
	if want := []string{"DC_kwDO18283966", "DC_kwDO7654321"}; !slices.Equal(r.State.AcceptedAnswers, want) {
		t.Errorf("after a day of refusals the mark is %v, want it moved to %v", r.State.AcceptedAnswers, want)
	}
}
