package teardown

import (
	"maps"
	"testing"
	"time"
)

// TestAnIdentityKeepsAMissingTagApartFromAnEmptyOne: a PostgreSQL key can hold
// the empty string for a tag a release dropped and NULL for one first seen in a
// single process, and a delete that read either as the other would miss its row.
// The Elasticsearch _id the row was read with goes along, and a column that is
// not one of the key's tags is no part of the identity.
func TestAnIdentityKeepsAMissingTagApartFromAnEmptyOne(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 5, 23, 28, 55, 838385000, time.UTC)
	row := Row{Time: at, ID: "doc-1", Columns: map[string]any{
		"full_name":  "jmrplens/pe-mcp-intraweb",
		"conclusion": "",
		"run_id":     int64(27159651385),
		"url":        "https://github.com/jmrplens/pe-mcp-intraweb/actions/runs/27159651385",
	}}
	got := IdentityOf(row, []string{"full_name", "conclusion", "actor"})
	want := map[string]string{"full_name": "jmrplens/pe-mcp-intraweb", "conclusion": ""}
	if !got.Time.Equal(at) || got.ID != "doc-1" || !maps.Equal(got.Tags, want) {
		t.Errorf("IdentityOf = %+v, want the instant, the _id and the tags %v", got, want)
	}
	if _, has := got.Tags["actor"]; has {
		t.Error("a tag the row lacks reads as the empty string")
	}
}
