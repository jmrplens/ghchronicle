package migrate

import (
	"fmt"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestEveryFoldedItemCountsItselfOnce: a measurement Settle folds by the
// second carries its count on every item the collector writes, as 1. Settle
// sums it into the row, but Loki, the OTLP sink and the exporters are handed
// each item unfolded, and an item without it gave them nothing to count: the
// forks GitHub counts reached the containerised suite's OTLP collector with
// no forked at all.
func TestEveryFoldedItemCountsItselfOnce(t *testing.T) {
	t.Parallel()
	seen := map[string]int{}
	for _, p := range sweptPoints(t) {
		count := sink.FoldCount(p.Measurement)
		if count == "" {
			continue
		}
		seen[p.Measurement]++
		if got := fmt.Sprint(p.Fields[count]); got != "1" {
			t.Errorf("an item of %s carries %s = %v, want 1", p.Measurement, count, p.Fields[count])
		}
	}
	if seen["gh_fork"] == 0 || seen["gh_star"] == 0 {
		t.Errorf("the sweep wrote no fork or no star to hold: %v", seen)
	}
}
