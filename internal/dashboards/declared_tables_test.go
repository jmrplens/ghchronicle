package dashboards

import (
	"maps"
	"regexp"
	"slices"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// tableNamed is a table a SQL statement reads, after FROM or JOIN.
var tableNamed = regexp.MustCompile(`\b(?:FROM|JOIN)\s+(gh_[a-z0-9_]+)\b`)

// TestEveryTableAPanelReadsIsDeclared: InfluxDB 3 and PostgreSQL refuse a
// whole statement that names a table they do not have, and a store has one
// only once a row is written, so after an upgrade every panel of a
// measurement new in the release read an error until its family first ran
// (2.12.0 in production: Tags, Outside contributors, Pages sites and the rest,
// up to three hours). The InfluxDB 3 and PostgreSQL sinks create every table
// of sink.Tables at start, and this holds every table a panel of those two
// dashboards reads to being one of them, so that the panel answers nothing
// until rows come.
func TestEveryTableAPanelReadsIsDeclared(t *testing.T) {
	t.Parallel()
	declared := sink.Tables()
	read := map[string]bool{}
	for _, store := range []string{"influxdb", "postgres"} {
		for _, p := range renderedPanels(t, store) {
			for _, target := range panelTargets(p) {
				sql, _ := target["rawSql"].(string)
				for _, m := range tableNamed.FindAllStringSubmatch(sql, -1) {
					read[m[1]] = true
					if _, ok := declared[m[1]]; !ok {
						t.Errorf("%s's %q reads %s, which no store is told of before its first row: "+
							"a measurement no collector writes, or tables.json behind the sweep", store, p["title"], m[1])
					}
				}
			}
		}
	}
	if len(read) < 80 {
		t.Fatalf("the panels read %d tables, too few for this to have read the statements: %v",
			len(read), slices.Sorted(maps.Keys(read)))
	}
}

// TestEveryConditionalColumnIsDeclared: a column written only under a
// condition is in no row of an account it has not happened to, and a table
// declared without it would refuse the panel naming it as the missing table
// did. tables.json declares every one of them, the ones the fake GitHub's
// sweep never writes from internal/migrate's unswept.
func TestEveryConditionalColumnIsDeclared(t *testing.T) {
	t.Parallel()
	for _, c := range conditionalColumns {
		if _, ok := sink.Tables()[c.measurement].Fields[c.column]; !ok {
			t.Errorf("%s of %s is written only when %s, and tables.json does not declare it: "+
				"add it to unswept in internal/migrate/tables_test.go", c.column, c.measurement, c.when)
		}
	}
}
