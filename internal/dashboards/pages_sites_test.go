package dashboards

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// servedColumn is a column of gh_pages that a table made before the served_
// columns lacks.
var servedColumn = regexp.MustCompile(`\bserved_(valid|error|issuer|days_left|by_github)\b`)

// TestThePagesTableReadsTheServedColumnsWhereTheTableMayLackThem: a gh_pages
// table a build without the served_ columns made holds none of them until the
// next inventory pass, and InfluxDB 3 and PostgreSQL refuse a whole query that
// names a column the table lacks: production's InfluxDB 3 answered "No field
// named served_valid" on 2026-12-15. So in InfluxDB the table is read through
// pagesRead and never bare, and in PostgreSQL each served_ column is read
// through to_jsonb of the row where the inner query lists it, the outer query
// naming only what that list gives it.
func TestThePagesTableReadsTheServedColumnsWhereTheTableMayLackThem(t *testing.T) {
	t.Parallel()
	bare := regexp.MustCompile(`FROM gh_pages\b`)
	named := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for title, p := range rendered(t, store) {
			for _, raw := range panelTargets(p) {
				sql, _ := raw["rawSql"].(string)
				if !strings.Contains(sql, "gh_pages") || !servedColumn.MatchString(sql) {
					continue
				}
				named++
				if !readsServedWhereLacking(store, sql, bare) {
					t.Errorf("%s: %q names a served_ column where a table without it refuses the query:\n%s",
						store, title, sql)
				}
			}
		}
	}
	if named != 2 {
		t.Errorf("%d queries name a served_ column, want Pages sites in each SQL store", named)
	}
}

// readsServedWhereLacking says whether sql, which names a served_ column,
// reads it where the table may lack it: in InfluxDB through pagesRead and
// never the table bare, in PostgreSQL through to_jsonb in the inner query's
// list, the outer query naming only what that list gives it.
func readsServedWhereLacking(store, sql string, bare *regexp.Regexp) bool {
	if store == "influxdb" {
		return strings.Count(sql, pagesRead+" AS gh_pages") == 1 &&
			!bare.MatchString(strings.ReplaceAll(sql, pagesRead, ""))
	}
	inner := sql[strings.Index(sql, "FROM (")+len("FROM ("):]
	inner = inner[:max(strings.LastIndex(inner, ") x WHERE"), 0)]
	rest := strings.ReplaceAll(strings.ReplaceAll(inner, pgPagesServed, ""), "AS served_", "")
	return strings.Contains(inner, pgPagesServed) && !servedColumn.MatchString(rest)
}

// TestPostgreSQLReadsTheServedColumnsOfOnlyThePagesTable: the rewrite is the
// Pages table's own, so a query that does not read pagesRead is left as it
// is.
func TestPostgreSQLReadsTheServedColumnsOfOnlyThePagesTable(t *testing.T) {
	t.Parallel()
	other := "SELECT " + pagesServed + " FROM gh_other"
	if got := pgPagesRead(other); got != other {
		t.Errorf("a query of another table was rewritten: %s", got)
	}
	q := "SELECT " + pagesServed + " FROM " + pagesRead + " AS gh_pages WHERE x = 1"
	want := "SELECT " + pgPagesServed + " FROM gh_pages WHERE x = 1"
	if got := pgPagesRead(q); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// TestPagesStatusTellsAFailingRenewalFromAProxy: GitHub's bad_authz is
// expected where visitors are served a proxy's certificate, and a renewal
// that has stopped where they are served GitHub's own, which keeps serving
// until the day it expires and reads valid until then. Status says renewal
// failing only where served_by_github holds, after a refusal and before the
// days left.
func TestPagesStatusTellsAFailingRenewalFromAProxy(t *testing.T) {
	t.Parallel()
	refused := strings.Index(pagesStatus, "WHEN NOT served_valid")
	failing := strings.Index(pagesStatus, "WHEN served_by_github AND cert_state IN "+renewalStopped+" THEN 'renewal failing'")
	expiring := strings.Index(pagesStatus, "WHEN served_days_left <")
	if refused < 0 || failing < refused || expiring < failing {
		t.Errorf("Status does not say renewal failing between a refusal and the days left: %s", pagesStatus)
	}
	for _, state := range []string{"bad_authz", "errored"} {
		if !strings.Contains(renewalStopped, "'"+state+"'") {
			t.Errorf("%s is not a renewal GitHub stopped: %s", state, renewalStopped)
		}
	}
	for _, state := range []string{"approved", "new", "authorization_pending", "issued"} {
		if strings.Contains(renewalStopped, "'"+state+"'") {
			t.Errorf("%s, a step of an ordinary renewal, is read as one GitHub stopped: %s", state, renewalStopped)
		}
	}
}

// TestEveryPagesFaultSortsBeforeValid: Pages sites opens sorted by Status
// ascending, so every word it can say but valid sorts before valid, and a
// site whose host did not answer, which has no days left to sort by, is on
// top rather than below every valid site. The words are Status's own and
// every reason the collector writes in served_error.
func TestEveryPagesFaultSortsBeforeValid(t *testing.T) {
	t.Parallel()
	words := regexp.MustCompile(`'([a-z ]+)'`).FindAllStringSubmatch(pagesStatus, -1)
	src, err := os.ReadFile(filepath.Join("..", "collect", "served.go"))
	if err != nil {
		t.Fatal(err)
	}
	problem := string(src)[strings.Index(string(src), "func servedProblem("):]
	problem = problem[:strings.Index(problem, "\n}\n")]
	words = append(words, regexp.MustCompile(`return "([a-z ]+)"`).FindAllStringSubmatch(problem, -1)...)
	if len(words) < 15 {
		t.Fatalf("only %d words read, too few for Status and served_error", len(words))
	}
	for _, w := range words {
		if w[1] != "valid" && w[1] >= "valid" {
			t.Errorf("%q sorts after valid, so a site that says it sorts below every valid one", w[1])
		}
	}
	sorted := sortedColumns(rendered(t, "influxdb")["Pages sites"])
	if !sorted[inventoryStatus] || !sorted[inventoryValid] {
		t.Errorf("Pages sites is not sorted by its verdict first: %v", sorted)
	}
}
