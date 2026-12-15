package dashboards

import (
	"slices"
	"strings"
	"sync"
)

// A login of another account is a field since 2.12.0 (stargazer, forked_by,
// author_login, reviewer_login, actor_login, party), since GitHub frees a
// renamed login and gives it to whoever asks next, and as a tag a rename made
// every row read again a second row. A store -migrate -yes has not reshaped
// yet holds every row written before the upgrade with the login in the tag
// alone, and InfluxDB 3 and PostgreSQL refuse a whole query that names a
// column the table lacks: the field until 2.12.0 has written a row, the tag
// once the store is reshaped. So a panel that names a login reads the table
// with both, a typed NULL where the table has none (the union by name
// runsRead and commitsRead use), and the login as the field where the row has
// it and the tag otherwise. PostgreSQL has no union by name: toPG reads the
// table itself and both columns through to_jsonb of the row (pgLogins).

// loginCol is one login as a panel reads it: the field 2.12.0 writes and the
// tag it replaced.
type loginCol struct{ field, tag string }

var (
	stargazer    = loginCol{"stargazer", "user"}
	forkedBy     = loginCol{"forked_by", "by"}
	authorLogin  = loginCol{"author_login", "author"}
	reviewerName = loginCol{"reviewer_login", "reviewer"}
	actorLogin   = loginCol{"actor_login", "actor"}
	partyLogin   = loginCol{"party", "sponsorable"}
	// Not a login, but the same read: a tag a reshape made a field, which a
	// store not yet reshaped holds under the tag's name alone.
	milestoneState = loginCol{"milestone_state", "state"}
)

// pgLogins is, for each read and each login loginsRead and loginOf wrote,
// what PostgreSQL reads in its place. Filled as the panels are built, which
// is before toPG is asked to translate them.
var pgLogins sync.Map

// loginsRead is a measurement as a query that names its logins reads it: each
// login's field and tag whatever the table holds.
func loginsRead(measurement string, cols ...loginCol) string {
	return loginsReadWith(measurement, nil, cols...)
}

// loginsReadWith is loginsRead with more typed NULLs in the union, each
// "CAST(NULL AS <type>) AS <column>", for a column besides the logins that a
// table may lack: gh_fork's listed (see forksRead).
func loginsReadWith(measurement string, more []string, cols ...loginCol) string {
	nulls := slices.Clone(more)
	for _, c := range cols {
		nulls = append(nulls, "CAST(NULL AS VARCHAR) AS "+c.field, `CAST(NULL AS VARCHAR) AS "`+c.tag+`"`)
	}
	read := "(SELECT * FROM " + measurement + " UNION ALL BY NAME SELECT " + strings.Join(nulls, ", ") +
		" WHERE false) AS " + measurement
	pgLogins.Store(read, measurement)
	return read
}

// loginOf is one login of a row of a loginsRead: the field where the row has
// it, and the tag of a row written before 2.12.0 in a store not reshaped yet.
func loginOf(row string, c loginCol) string {
	expr := "COALESCE(" + row + "." + c.field + ", " + row + `."` + c.tag + `")`
	pgLogins.Store(expr, "COALESCE(to_jsonb("+row+") ->> '"+c.field+"', to_jsonb("+row+") ->> '"+c.tag+"')")
	return expr
}

// pgLoginsRead reads every loginsRead and loginOf of a statement as
// PostgreSQL can: the table itself, and each login through to_jsonb of the
// row, NULL where the table has no such column.
func pgLoginsRead(s string) string {
	pgLogins.Range(func(k, v any) bool {
		key, _ := k.(string)
		value, _ := v.(string)
		s = strings.ReplaceAll(s, key, value)
		return true
	})
	return s
}

// esLoginMissing is the bucket a terms aggregation over a login puts a
// document without the field in: one written before 2.12.0 in a store not
// reshaped yet, which holds the login only under the tag's name. Without it
// such a document would leave the aggregation, and a table of open items
// bucketed by its author lost the item itself.
const esLoginMissing = "(before 2.12.0)"

// tmLogin is a terms aggregation over a login field, a document without it
// counted under esLoginMissing.
func (b *builder) tmLogin(field string, size int) any {
	t := b.tm(field, size)
	if settings, ok := agg(t)["settings"].(map[string]any); ok {
		settings["missing"] = esLoginMissing
	}
	return t
}

// esLoginNote is what a panel that groups or lists by a login shows in
// Elasticsearch until the store is reshaped: a terms aggregation and a raw
// document column each read one field, and the documents written before
// 2.12.0 hold the login only under the tag's name.
const esLoginNote = "Elasticsearch reads the login from its 2.12.0 field, which a store -migrate -yes " +
	"has not yet reshaped holds only on the documents written since the upgrade: until then the " +
	"older ones are grouped under " + esLoginMissing + " and show it empty in a list."
