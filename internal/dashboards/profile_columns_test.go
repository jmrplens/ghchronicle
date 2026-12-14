package dashboards

import (
	"regexp"
	"testing"
)

// TestTheProfilePanelsLoseNoNumberToAColumnNeverWritten: in InfluxDB and
// PostgreSQL a field nobody has written is no column, and a statement naming
// one is refused whole. Sponsorship activity names nothing a new sponsorship
// leaves out, which is every activity the account it was measured against
// had (2026-12-14); and Private side asks each number in a statement of its
// own, so a number the token's scopes do not serve takes no other with it.
func TestTheProfilePanelsLoseNoNumberToAColumnNeverWritten(t *testing.T) {
	t.Parallel()
	onlyOnATierChange := regexp.MustCompile(`\bprevious_(tier|amount_cents)\b`)
	private := regexp.MustCompile(`\b(private_repos|private_gists|disk_usage_kb|two_factor)\b`)
	for _, store := range []string{"influxdb", "postgres"} {
		panels := rendered(t, store)
		for _, sql := range rawSQLOf(t, panels["Sponsorship activity"]) {
			if onlyOnATierChange.MatchString(sql) {
				t.Errorf("%s: Sponsorship activity names a column only a tier change writes: %s", store, sql)
			}
		}
		statements := rawSQLOf(t, panels["Private side"])
		if len(statements) != 4 {
			t.Errorf("%s: Private side asks %d statements, want one for each of its 4 numbers", store, len(statements))
		}
		for _, sql := range statements {
			if named := private.FindAllString(sql, -1); len(uniq(named)) != 1 {
				t.Errorf("%s: a Private side statement names %v, want exactly one number: %s", store, uniq(named), sql)
			}
		}
	}
}

// rawSQLOf is every SQL statement of one rendered panel.
func rawSQLOf(t *testing.T, panel map[string]any) []string {
	t.Helper()
	if panel == nil {
		t.Fatal("no such panel")
	}
	var out []string
	targets, _ := panel["targets"].([]any)
	for _, raw := range targets {
		target, _ := raw.(map[string]any)
		if sql, _ := target["rawSql"].(string); sql != "" {
			out = append(out, sql)
		}
	}
	return out
}

func uniq(words []string) map[string]bool {
	seen := map[string]bool{}
	for _, w := range words {
		seen[w] = true
	}
	return seen
}
