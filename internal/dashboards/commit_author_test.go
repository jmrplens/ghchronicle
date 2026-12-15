package dashboards

import (
	"regexp"
	"strings"
	"testing"
)

// TestEveryQueryOfACommitsAuthorReadsItInEitherShape: 2.12.0 writes a commit's
// author as the field commit_author, which a table gains only once a commit is
// written to it in this release, and a store not yet reshaped by -migrate -yes
// keeps every earlier row's author in the tag author alone, which a reshaped
// table no longer has. InfluxDB 3 and PostgreSQL refuse a whole query that
// names a column the table lacks: measured on 3.12.3 Core, "Commits by author"
// reading commit_author over a table of 2.11.0's rows answered "No field named
// commit_author", and once a sweep had written one commit it drew every
// earlier one under an empty author. So in InfluxDB every query naming either
// reads gh_commit through commitsRead and the author as commitAuthor, and in
// PostgreSQL through to_jsonb of the row.
func TestEveryQueryOfACommitsAuthorReadsItInEitherShape(t *testing.T) {
	t.Parallel()
	table := regexp.MustCompile(`\bgh_commit\b`)
	author := regexp.MustCompile(`\b(commit_)?author\b`)
	// A subquery's own column, named once it is read: `c.commit_author`, and
	// the alias that names it.
	ofSubquery := regexp.MustCompile(`\b[a-z]\.commit_author\b| AS commit_author\b`)
	named := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for title, p := range rendered(t, store) {
			for _, raw := range targetList(p) {
				target, _ := raw.(map[string]any)
				sql, _ := target["rawSql"].(string)
				if !table.MatchString(sql) || !author.MatchString(sql) {
					continue
				}
				named++
				var rest string
				switch store {
				case "influxdb":
					rest = strings.NewReplacer(commitAuthor, "", commitsRead+" AS gh_commit", "").Replace(sql)
					if table.MatchString(rest) {
						t.Errorf("%s: %q names a commit's author and reads gh_commit itself, which may lack "+
							"either column:\n%s", store, title, sql)
					}
				case "postgres":
					rest = strings.ReplaceAll(sql, pgCommitAuthor, "")
				}
				if author.MatchString(ofSubquery.ReplaceAllString(rest, "")) {
					t.Errorf("%s: %q names a commit's author where a table without the column refuses "+
						"the query:\n%s", store, title, sql)
				}
			}
		}
	}
	// Commits by author and Commits behind a red branch, in each SQL store.
	if named < 4 {
		t.Errorf("only %d queries name a commit's author: the panels that read it have moved", named)
	}
}
