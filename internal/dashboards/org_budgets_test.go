package dashboards

import (
	"strings"
	"testing"
)

// TestAnOrganizationWithNoBudgetLeftDrawsNone: "Organizations: budgets" reads
// each organization's newest day as its budgets now, so the day its last
// budget is deleted the collector writes one row of none, and the table has to
// take that day as newest and draw nothing of it. Without the row the day
// before stayed newest and its budgets were drawn as current for good; with
// the row and no filter, a line of (none) would be drawn as a budget.
func TestAnOrganizationWithNoBudgetLeftDrawsNone(t *testing.T) {
	t.Parallel()
	const title = "Organizations: budgets"
	for _, store := range []string{"influxdb", "postgres"} {
		p := mustPanel(t, rendered(t, store), title)
		for _, target := range panelTargets(p) {
			sql, _ := target["rawSql"].(string)
			if !strings.Contains(sql, "time = newest AND budget <> '"+noneValue+"'") {
				t.Errorf("%s: the newest day is not kept to its budgets, so a row of none is drawn:\n%s", store, sql)
			}
		}
	}

	page := "https://github.com/organizations/acme/settings/billing/budgets"
	before, after := "2026-12-13T00:00:00Z", "2026-12-14T00:00:00Z"
	docs := []esDoc{
		{
			"@timestamp": before, "org": "acme", "budget": "99b6420f", "product": "actions",
			"scope": "organization", "entity": "acme", "url": page,
			"amount": 10, "prevent_further_usage": 1, "alerting": 1, "alert_recipients": 1,
		},
		{
			"@timestamp": after, "org": "acme", "budget": noneValue, "product": noneValue,
			"scope": noneValue, "entity": noneValue, "url": page, "budgets": 0,
		},
		{
			"@timestamp": after, "org": "zeta", "budget": "589b012a", "product": "packages",
			"scope": "organization", "entity": "zeta", "url": page,
			"amount": 0, "prevent_further_usage": 1, "alerting": 0, "alert_recipients": 0,
		},
	}
	rows := evalESPanel(t, mustPanel(t, rendered(t, "elasticsearch"), title), docs)
	if len(rows) != 1 {
		t.Fatalf("Elasticsearch draws %d rows, want zeta's one budget and nothing of acme, "+
			"whose newest day holds none: %v", len(rows), rows)
	}
	if got := rows[0]["Organization"]; got != "zeta" {
		t.Errorf("Elasticsearch draws %v, want zeta's budget: %v", got, rows[0])
	}
}
