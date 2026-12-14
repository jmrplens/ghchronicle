package dashboards

import (
	"regexp"
	"strings"
	"testing"
)

// TestEveryQueryThatNamesTheVersionTagsReadsThemWhereTheTableMayLackThem: a
// table holds version_tags and tag_count only once 2.12.0 has written a
// version to it, and InfluxDB 3 and PostgreSQL refuse a whole query that names
// a column the table lacks: production's InfluxDB 3, holding the rows 2.11.0
// wrote one per tag, answered "Schema error: No field named tag_count" to
// "Container tags published" on 2026-12-14, and answered it through
// versionsRead with no row. So in InfluxDB every query naming either reads
// the versions through versionsRead and never the table bare, and in
// PostgreSQL either is named only inside to_jsonb of the row.
func TestEveryQueryThatNamesTheVersionTagsReadsThemWhereTheTableMayLackThem(t *testing.T) {
	t.Parallel()
	bare := regexp.MustCompile(`\b` + packageVersions + `\b`)
	added := regexp.MustCompile(`\b(tag_count|version_tags)\b`)
	named := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for title, p := range rendered(t, store) {
			targets, _ := p["targets"].([]any)
			for _, raw := range targets {
				target, _ := raw.(map[string]any)
				sql, _ := target["rawSql"].(string)
				if !added.MatchString(sql) {
					continue
				}
				named++
				var rest string
				switch store {
				case "influxdb":
					rest = strings.ReplaceAll(sql, versionsRead+" AS "+packageVersions, "")
					if bare.MatchString(rest) {
						t.Errorf("%s: %q names the version tags and reads %s itself, which may lack them:\n%s",
							store, title, packageVersions, sql)
					}
					rest = regexp.MustCompile(`\b(tag_count > 0|version_tags AS "Tags")`).ReplaceAllString(rest, "")
				case "postgres":
					rest = regexp.MustCompile(`to_jsonb\(`+packageVersions+`\) ->> '(tag_count|version_tags)'`).
						ReplaceAllString(sql, "")
				}
				if added.MatchString(rest) {
					t.Errorf("%s: %q names a version column where a table without it refuses the query:\n%s",
						store, title, sql)
				}
			}
		}
	}
	// Container tags published, in each SQL store.
	if named < 2 {
		t.Errorf("only %d queries name the version tags: the panel that lists them has moved", named)
	}
}

// TestPostgreSQLReadsTheVersionTagsOfOnlyTheQueryThatReadsThemThroughVersionsRead:
// the rewrite is the versions' own, so a query of another table naming a
// column of the same name is left as it is, and a literal is never rewritten.
func TestPostgreSQLReadsTheVersionTagsOfOnlyTheQueryThatReadsThemThroughVersionsRead(t *testing.T) {
	t.Parallel()
	other := "SELECT tag_count FROM gh_other WHERE x = 'tag_count'"
	if got := pgVersionsRead(other); got != other {
		t.Errorf("a query of another table was rewritten: %s", got)
	}
	q := `SELECT version_tags AS "Tags" FROM ` + versionsRead + " AS " + packageVersions +
		" WHERE tag_count > 0 AND package = 'tag_count'"
	want := `SELECT (to_jsonb(gh_package_version) ->> 'version_tags') AS "Tags" FROM gh_package_version` +
		" WHERE (to_jsonb(gh_package_version) ->> 'tag_count')::numeric > 0 AND package = 'tag_count'"
	if got := pgVersionsRead(q); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
