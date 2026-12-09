package teardown

import (
	"testing"
	"time"
)

// Two rows of one repository and day that differ only in a tag value whose
// shared prefix ends in a space are two rows. Cut out of the line at its first
// space they looked like one, and a prune of gh_billing_usage in production
// kept one SKU of each repository and day: 2,430 rows lost on 2026-12-09.
func TestASpoolKeepsRowsThatDifferAfterASpaceInATag(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	types := map[string]string{
		"full_name": "Dictionary(Int32, Utf8)", "sku": "Dictionary(Int32, Utf8)",
		"quantity": "Float64",
	}
	row := func(sku string, q float64) Row {
		return Row{Time: day, Columns: map[string]any{"full_name": "o/r", "sku": sku, "quantity": q}}
	}
	rows := []Row{
		row("Actions Linux", 11864), row("Actions Windows", 4453), row("Actions macOS 3-core", 4739),
		row("Actions storage", 188.7), row("Actions Linux", 11864),
	}

	kept, err := keptLines("gh_billing_usage", types, rows, func(Row) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 4 {
		t.Errorf("a prune's spool kept %d lines of 4 SKUs and one row twice: %q", len(kept), kept)
	}

	spec := MoveSpec{Measurement: "gh_billing_usage", Moved: "run_id", Tags: []string{"full_name", "sku"}}
	spooled, err := spoolLines(spec, types, rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(spooled) != 4 {
		t.Errorf("a move's spool kept %d lines of 4 SKUs and one row twice: %q", len(spooled), spooled)
	}
}
