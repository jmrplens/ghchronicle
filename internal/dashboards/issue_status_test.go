package dashboards

import (
	"regexp"
	"strings"
	"testing"
)

// TestEveryQueryThatNamesAnIssuesStatusReadsItWhereTheTableMayLackIt: a
// gh_issue table holds status only once 2.12.0 has written an issue to it,
// and InfluxDB 3 and PostgreSQL refuse a whole query that names a column the
// table lacks. Production's InfluxDB answered "Open issues the longest", read
// from the table bare, with "No field named x.status" on 2026-12-14. So in
// InfluxDB every query of gh_issue naming status reads the table through
// issuesRead and never bare, and in PostgreSQL it names status only inside
// to_jsonb of a row.
func TestEveryQueryThatNamesAnIssuesStatusReadsItWhereTheTableMayLackIt(t *testing.T) {
	t.Parallel()
	named := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for title, p := range rendered(t, store) {
			targets, _ := p["targets"].([]any)
			for _, raw := range targets {
				target, _ := raw.(map[string]any)
				sql, _ := target["rawSql"].(string)
				if !issueTable.MatchString(sql) || !statusWord.MatchString(sql) {
					continue
				}
				named++
				if namesStatusBare(store, sql) {
					t.Errorf("%s: %q names status where a gh_issue table without it refuses the query:\n%s", store, title, sql)
				}
			}
		}
	}
	// "Open issues the longest" in each SQL store.
	if named < 2 {
		t.Errorf("only %d queries of gh_issue name status: the issue panels that show it have moved", named)
	}
}

var (
	issueTable    = regexp.MustCompile(`\bgh_issue\b`)
	issueReadBare = regexp.MustCompile(`\b(?:FROM|JOIN) gh_issue\b`)
	statusWord    = regexp.MustCompile(`\bstatus\b`)
	pgStatusRead  = regexp.MustCompile(`to_jsonb\(\w+\) ->> 'status'`)
)

// namesStatusBare says whether a query reads gh_issue itself in InfluxDB, the
// alias a query gives issuesRead being the table's name, or names status
// outside to_jsonb of a row in PostgreSQL.
func namesStatusBare(store, sql string) bool {
	if store == "influxdb" {
		return issueReadBare.MatchString(strings.ReplaceAll(sql, issuesRead+" AS gh_issue", ""))
	}
	return statusWord.MatchString(pgStatusRead.ReplaceAllString(sql, ""))
}

// TestPgIssuesReadLeavesOtherQueriesAlone: only a query that reads issuesRead
// is rewritten, so the status of a deployment or a security setting, which
// their tables always hold, is read as it is.
func TestPgIssuesReadLeavesOtherQueriesAlone(t *testing.T) {
	t.Parallel()
	q := "SELECT x.status, x.status_category FROM gh_deployment x"
	if got := pgIssuesRead(q); got != q {
		t.Errorf("pgIssuesRead rewrote a query that does not read issuesRead: %s", got)
	}
	got := pgIssuesRead("SELECT x.status, x.status_category FROM (SELECT * FROM " + issuesRead + " AS gh_issue) x")
	if want := "SELECT (to_jsonb(x) ->> 'status'), x.status_category FROM (SELECT * FROM gh_issue) x"; got != want {
		t.Errorf("pgIssuesRead =\n%s\nwant\n%s", got, want)
	}
}
