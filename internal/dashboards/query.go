package dashboards

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Every per-repository panel is filtered by one of these. Grafana expands a
// multi-value variable with the `singlequote` formatter into 'a','b', which is
// exactly what SQL's IN wants; the default formatter would produce {a,b} and
// fail. The Prometheus variable has `.*` as its "All" value, so a regex match
// is the one form that works for both a single selection and all of them.
// PostgreSQL's datasource has its own `sqlstring` formatter for the same job.
// Graphite wants a glob, which is the default formatter, so the variable is a
// bare path node. Elasticsearch wants Lucene: `("a" OR "b")` for several, and
// the `.keyword` field because a dynamically mapped string is analyzed text.
const (
	RF  = "repo IN (${repo:singlequote})"
	PF  = `repo=~"$repo"`
	PGF = "repo IN (${repo:sqlstring})"
	GRF = "$repo"
	ESF = "repo.keyword:${repo:lucene}"
)

// pickerWindow is how far back the repository picker of the two SQL stores
// looks: it lists the repositories with a gh_repo row inside it, which the
// `repo` family writes every hour for each repository the sweeps collect.
const pickerWindow = "time > now() - INTERVAL '7 days'"

// RFA is RF for gh_repo_total, the row a sweep writes dated now for a
// repository set aside for being archived; its other row, gh_repo_archived, is
// dated at the archive and read with no repository filter. The picker of the
// SQL stores lists the repositories with a gh_repo row inside pickerWindow,
// and no sweep writes one for a repository set aside: only a backfill does,
// so a week after the last one RF would leave every one of them out of the
// account's totals. Under All an archived row passes as well; with
// repositories picked, only those do, as everywhere else.
//
// Not every archived row, though: only one of a repository the collector
// still writes, which is setAsideCollected. The row of an archived repository
// the configuration no longer collects stays in the store, and under All it
// passed for as long as the range held it. Measured on 2026-09-27 against the
// production store over thirty days: jmrplens/portainer-mcp-enhanced, an
// archived fork that `include_forks` off leaves out, had one gh_repo_total
// row, from a backfill on 2026-09-18 under an earlier configuration, and it
// added 8 stars and 3 forks to the Overview's 385 and 103 and a row to "Every
// repository, ever".
//
// "All" is the variable's text rather than its value, because the SQL
// variables have no allValue and All expands to the list itself: the text
// formatter answers "All" whenever All is selected (MultiValueVariable's
// getValueText in @grafana/scenes, and templateSrv before it), and a list of
// names joined by " + " otherwise. A GitHub repository name cannot hold a
// quote, so the text cannot break out of the literal. The other three stores
// need nothing of the kind: their All is a wildcard, and a wildcard matches
// the archived repositories already.
const RFA = "(" + RF + " OR (archived = 'true' AND '${repo:text}' = 'All' AND " + setAsideCollected + "))"

// setAsideCollected is the picker's own test put to an archived repository set
// aside by the filter: a gh_repo_total row inside pickerWindow, which every
// `totals` sweep writes for it, an hour apart by default, so a week is a
// margin and not a cadence. It asks for the repository and not for the row,
// the way the picker does, so a range that ended a month ago still counts a
// repository set aside that the collector reads today.
//
// A statement that numbers its rows with a window has to take this filter in
// a subquery of its own: InfluxDB 3.11.5 refused the window and the IN in
// one SELECT over gh_repo_total ("Window schema has wrong number of fields.
// Expected 31 got 30", measured on 2026-09-27), and answered with the filter
// one level down.
const setAsideCollected = "full_name IN (SELECT full_name FROM gh_repo_total WHERE " +
	pickerWindow + " AND archived = 'true')"

// Stores names each store as the prose refers to it.
var Stores = map[string]string{
	"influxdb":      "InfluxDB",
	"prometheus":    "Prometheus",
	"postgres":      "PostgreSQL",
	"graphite":      "Graphite",
	"elasticsearch": "Elasticsearch",
}

// Target is one query, in whichever dialect its store speaks. Only the fields
// its kind uses are set; the renderer turns it into the datasource's own
// target shape.
type Target struct {
	Kind string // "sql", "prom", "gr", "es", "expr"
	Ref  string

	// SQL and PostgreSQL.
	Format string
	SQL    string

	// Prometheus.
	Expr    string
	Instant bool
	Legend  string
	HasLeg  bool
	Step    string
	Fmt     string

	// Graphite.
	GTarget string

	// Elasticsearch.
	Query   string
	Metrics []any
	Buckets []any
	Alias   string
	Hide    bool

	// Server-side expression.
	ExprType   string
	Expression string
	Settings   map[string]any
}

func sqlT(q string) Target {
	return Target{Kind: "sql", Format: "table", SQL: q, Ref: "A"}
}

func sqlTS(q string) Target {
	return Target{Kind: "sql", Format: "time_series", SQL: q, Ref: "A"}
}

func refOr(ref []string) string {
	if len(ref) > 0 {
		return ref[0]
	}
	return "A"
}

type promOpt func(*Target)

func withRef(ref string) promOpt { return func(t *Target) { t.Ref = ref } }
func instant() promOpt           { return func(t *Target) { t.Instant = true } }
func legend(s string) promOpt    { return func(t *Target) { t.Legend, t.HasLeg = s, true } }
func step(s string) promOpt      { return func(t *Target) { t.Step = s } }
func asTable() promOpt           { return func(t *Target) { t.Fmt = "table" } }
func promq(e string, o ...promOpt) Target {
	t := Target{Kind: "prom", Expr: e, Ref: "A"}
	for _, f := range o {
		f(&t)
	}
	return t
}

// promNow is an instant query: the value now rather than a series.
func promNow(e string) Target {
	return promq(e, instant())
}

// promTbl is an instant query rendered as a table, which is how a label set
// becomes a row rather than a line.
func promTbl(e string, ref ...string) Target {
	return promq(e, instant(), asTable(), withRef(refOr(ref)))
}

// daily is an increase over the panel's own step, floored at one day: one bar
// per bucket, the twin of $__dateBin on the SQL side. The window has to be
// the step and not a fixed day, because the step widens with the range (see
// binned in panels.go) and an increase over one day sampled every seven
// would count one day in seven.
//
// Callers write the window as the floor, `[1d]` or `[1h]`, which reads as
// what the panel shows at its narrowest; the step is what is sent.
func daily(e, leg string) Target {
	return promq(strings.ReplaceAll(e, "[1d]", binStep), legend(leg), step("1d"))
}

func hourly(e, leg string, ref ...string) Target {
	return promq(strings.ReplaceAll(e, "[1h]", binStep), legend(leg), step("1h"), withRef(refOr(ref)))
}

// binStep is the range selector a daily or hourly panel's increase takes.
const binStep = "[$__interval]"

// organize drops the columns Prometheus adds to every table frame and names
// the rest. The owner and the full name are dropped too, unless the panel
// names one of them: a row per repository is kept apart by its full name and
// shows the short one, and a table of other people's repositories shows the
// full name. Grafana drops an excluded column before it renames any, so a
// full name excluded and renamed at once was no column at all. It orders
// nothing: panel() gives a Prometheus table the order of its SQL twin, after
// the names given here.
func organize(rename map[string]string, exclude []string) any {
	excludeBy := map[string]any{}
	for _, k := range append([]string{
		"Time", "__name__", "job", "instance", "owner", "full_name",
	}, exclude...) {
		if _, named := rename[k]; !named {
			excludeBy[k] = true
		}
	}
	if rename == nil {
		rename = map[string]string{}
	}
	return map[string]any{"id": "organize", "options": map[string]any{
		"excludeByName": excludeBy,
		"renameByName":  toAnyMap(rename),
		"indexByName":   map[string]any{},
	}}
}

// merged joins several instant queries into one table. `merge` unifies the
// columns the frames share (Time and the `by` labels, which must be identical
// across the queries) and keeps each Value #X as its own column.
func merged(rename map[string]string, exclude []string) []any {
	return []any{
		map[string]any{"id": "merge", "options": map[string]any{}},
		organize(rename, exclude),
	}
}

func toAnyMap(m map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cannot(what, why string, store ...string) string {
	s := "prometheus"
	if len(store) > 0 {
		s = store[0]
	}
	return fmt.Sprintf("**Not available from %s.** In the InfluxDB dashboard this panel "+
		"shows %s\n\n%s", Stores[s], what, why)
}

// ── PostgreSQL ──────────────────────────────────────────────────────────────

var pgBins = [][2]string{
	{"1 day", "1d"}, {"7 days", "7d"}, {"1 hour", "1h"}, {"5 minutes", "5m"},
}

var (
	pgPercentile = regexp.MustCompile(`approx_percentile_cont\(([a-z_]+), ([0-9.]+)\)`)
	// Every median the InfluxDB SQL asks for is DataFusion's own median over
	// the column made a double, and becomes PostgreSQL's exact percentile_cont.
	// The estimate approx_percentile_cont gives read 52 s of queue wait where
	// PostgreSQL read 47.5 s from the same four jobs; DataFusion's exact
	// percentile_cont is refused by InfluxDB 3 Core before 3.9.0; and a median
	// over an integer column is an integer, 47. Measured against 3.0.3, 3.9.0
	// and 3.11.2: the median over the double reads 47.5 in all three. The
	// dashboard needs 3.4 since 2.11.0 (see runsRead and sqlReserved), and the
	// median is still what keeps 3.4 to 3.8 answering.
	pgMedian = regexp.MustCompile(`median\(CAST\(([a-z_.]+) AS DOUBLE\)\)`)
	// The same over a CASE, a median of the rows its condition keeps, the
	// others being NULL, which both medians skip.
	pgMedianCase = regexp.MustCompile(`median\(CAST\((CASE WHEN .+? END) AS DOUBLE\)\)`)
	pgReserved   = []string{"user", "by", "key", "limit", "check"}
	// The InfluxDB plugin's bucket macro and the PostgreSQL plugin's, which
	// takes the interval as an argument and reads $__interval for it.
	pgDateBinAlias = regexp.MustCompile(`\$__dateBin\(([a-z.]+)\) AS time`)
	pgDateBin      = regexp.MustCompile(`\$__dateBin\(([a-z.]+)\)`)
	// The PostgreSQL plugin reads a bare $__timeGroup followed by a comma as
	// the pre-5.3 spelling of the aliased one and appends AS "time" to it,
	// which inside a window's PARTITION BY list is a syntax error. Wrapping
	// the macro puts a parenthesis after it instead, which the plugin leaves
	// alone.
	pgBareBucket = regexp.MustCompile(`(\$__timeGroup\([^)]*\)),`)
	pgAgo        = regexp.MustCompile(`arrow_cast\(([a-z_.]+) \* 1000000000, 'Duration\(Nanosecond\)'\)`)
	// The series column, under every name it is referenced by rather than
	// only where it is aliased: a query that wraps a subquery selects it by
	// name, and renaming the alias alone left that outer reference dangling.
	pgSeries     = regexp.MustCompile(`\bseries\b`)
	pgReservedRe = func() map[string]*regexp.Regexp {
		out := make(map[string]*regexp.Regexp, len(pgReserved))
		for _, word := range pgReserved {
			out[word] = regexp.MustCompile(`\b` + word + `\b`)
		}
		return out
	}()
)

// outsideQuotes applies f to every span of a statement that is not inside a
// string literal or a quoted identifier, and leaves the quoted spans exactly
// as they were.
//
// Every rewrite below it works on bare identifiers, and a bare-identifier
// rewrite applied to the whole statement also edits the text a user reads:
// the reserved-word pass turned `AS "Covered by the plan"` into
// `AS "Covered "by" the plan"`, which PostgreSQL refuses.
func outsideQuotes(s string, f func(string) string) string {
	var out strings.Builder
	plain := 0
	for i := 0; i < len(s); {
		q := s[i]
		if q != '\'' && q != '"' {
			i++
			continue
		}
		out.WriteString(f(s[plain:i]))
		// Scan to the closing quote, where a doubled quote is an escape and
		// not the end.
		j := i + 1
		for j < len(s) {
			if s[j] != q {
				j++
				continue
			}
			if j+1 < len(s) && s[j+1] == q {
				j += 2
				continue
			}
			j++
			break
		}
		out.WriteString(s[i:j])
		i, plain = j, j
	}
	out.WriteString(f(s[plain:]))
	return out.String()
}

// sqlReserved is every column name a panel's SQL has to quote for DataFusion,
// found by asking InfluxDB 3 Core 3.4.0, the oldest release the dashboard
// answers on, every InfluxDB target of the generated dashboard over a
// database holding every table and column those targets read (2026-12-09).
// Only `user` was refused: 3.4.0 parses it bare as SQL's USER, the session
// user, and plans no such function ("Invalid function 'user'"), where 3.5.0
// and later fall back to the column. `key`, `check`, `limit` and every other
// bare name the targets read planned. PostgreSQL reserves `user` too, as the
// same function, so the statement toPG translates arrives with it quoted and
// the word stays on pgReserved only as the list of what PostgreSQL reserves.
var sqlReserved = []string{"user"}

// sqlReservedRe finds a name of sqlReserved standing as an identifier of its
// own: not inside a longer one (user_url), and not a Grafana variable that
// happens to share the name, which a `$` or `{` before it would make.
var sqlReservedRe = func() map[string]*regexp.Regexp {
	out := make(map[string]*regexp.Regexp, len(sqlReserved))
	for _, word := range sqlReserved {
		out[word] = regexp.MustCompile(`(^|[^\w${])` + word + `\b`)
	}
	return out
}()

// quoteReserved quotes every name of sqlReserved a statement names bare. It
// works outside the quoted spans, so an alias such as "User" and a literal
// are left as they are, and an identifier already quoted is not quoted twice.
func quoteReserved(s string) string {
	return outsideQuotes(s, func(run string) string {
		for _, word := range sqlReserved {
			run = sqlReservedRe[word].ReplaceAllString(run, `${1}"`+word+`"`)
		}
		return run
	})
}

// sqlQuoted is the SQL targets of a panel with quoteReserved applied, which
// panel() hands to InfluxDB and, through toPG, to PostgreSQL: the source
// spells a column bare, and the one place that quotes it is here.
func sqlQuoted(qs []Target) []Target {
	if qs == nil {
		return nil
	}
	out := make([]Target, len(qs))
	copy(out, qs)
	for i := range out {
		out[i].SQL = quoteReserved(out[i].SQL)
	}
	return out
}

// pgJobless is how ranNothing reads jobless, with the row it is read from
// when the query names one.
var pgJobless = regexp.MustCompile(`\b(?:(\w+)\.)?jobless IS TRUE`)

// pgToJSONB opens the read of one column of a row through to_jsonb, which
// answers NULL where the table has no such column.
const pgToJSONB = "(to_jsonb("

// pgRunsRead reads the run table as runsRead does, for PostgreSQL: the table
// itself, and jobless through to_jsonb of the row, NULL where the table has no
// such column. IS TRUE stays, so that under NOT a run without the column is
// kept rather than dropped.
func pgRunsRead(s string) string {
	s = strings.ReplaceAll(s, runsRead, ciRun)
	return pgJobless.ReplaceAllStringFunc(s, func(m string) string {
		row := pgJobless.FindStringSubmatch(m)[1]
		if row == "" {
			row = ciRun
		}
		return pgToJSONB + row + ") ->> 'jobless')::boolean IS TRUE"
	})
}

// pgCommitAuthor is commitAuthor for PostgreSQL, read as commitsRead reads it
// in InfluxDB: each column through to_jsonb of the row, NULL where the table
// has no such column, so a table 2.12.0 has not written to and a table a
// reshape has taken author from both answer. The queries that name it read
// gh_commit under its own name.
const pgCommitAuthor = "COALESCE(to_jsonb(gh_commit) ->> 'commit_author', to_jsonb(gh_commit) ->> 'author')"

// pgDayRepoRead reads gh_contribution_day_repo as dayRepoRead does, for
// PostgreSQL: the table itself, and repo_private and private through to_jsonb
// of the row, NULL where the table has no such column.
func pgDayRepoRead(s string) string {
	s = strings.ReplaceAll(s, dayRepoRead, "gh_contribution_day_repo")
	row := "to_jsonb(gh_contribution_day_repo)"
	return strings.ReplaceAll(s, dayRepoPrivate,
		"COALESCE(("+row+" ->> 'repo_private')::boolean, "+row+" ->> 'private' = 'true')")
}

// pgVersionColumns is how pgVersionsRead reads each column 2.12.0 added to
// the container versions.
var pgVersionColumns = []struct {
	re   *regexp.Regexp
	cast string
}{
	{regexp.MustCompile(`\btag_count\b`), pgToJSONB + packageVersions + ") ->> 'tag_count')::numeric"},
	{regexp.MustCompile(`\bversion_tags\b`), pgToJSONB + packageVersions + ") ->> 'version_tags')"},
}

// pgVersionsRead reads the container versions as versionsRead does, for
// PostgreSQL: the table itself, and version_tags and tag_count through
// to_jsonb of the row, NULL where the table has no such column. Only a query
// that reads versionsRead is touched, and that query reads the table alone.
func pgVersionsRead(s string) string {
	read := versionsRead + " AS " + packageVersions
	if !strings.Contains(s, read) {
		return s
	}
	s = strings.ReplaceAll(s, read, packageVersions)
	return outsideQuotes(s, func(run string) string {
		for _, c := range pgVersionColumns {
			run = c.re.ReplaceAllString(run, c.cast)
		}
		return run
	})
}

// pgForks reads gh_fork as forksRead does, for PostgreSQL: the table itself,
// and listed through to_jsonb of the row, NULL where the table has no such
// column. Every query that reads forksRead names listed only through
// forkCounted and forkListed.
var pgForks = strings.NewReplacer(
	forksReadAs, "gh_fork",
	forkListed, "(to_jsonb(gh_fork) ->> 'listed')::boolean AND forks > 0",
	forkCounted, "to_jsonb(gh_fork) ->> 'listed' IS NOT NULL",
)

// pgForksRead is pgForks on a query that reads gh_fork through forksRead or
// through loginsReadWith, which pgLoginsRead has made the table already.
func pgForksRead(s string) string {
	if !strings.Contains(s, "gh_fork") || !strings.Contains(s, forkCounted) && !strings.Contains(s, forkListed) {
		return s
	}
	return pgForks.Replace(s)
}

// pgDeployments reads gh_deployment as deploymentsRead does, for PostgreSQL:
// the table itself, and each median of the two columns 2.12.0 added through
// to_jsonb of the row, NULL where the table has no such column. Written
// whole, since the median's own translation reads a bare column alone.
var pgDeployments = strings.NewReplacer(
	deploymentsRead+" AS gh_deployment", "gh_deployment",
	"median(CAST(seconds_waiting AS DOUBLE))",
	"percentile_cont(0.5) WITHIN GROUP (ORDER BY (to_jsonb(gh_deployment) ->> 'seconds_waiting')::double precision)",
	"median(CAST(seconds_queued AS DOUBLE))",
	"percentile_cont(0.5) WITHIN GROUP (ORDER BY (to_jsonb(gh_deployment) ->> 'seconds_queued')::double precision)",
)

// pgDeploymentsRead is pgDeployments on the one query that reads
// deploymentsRead.
func pgDeploymentsRead(s string) string {
	if !strings.Contains(s, deploymentsRead) {
		return s
	}
	return pgDeployments.Replace(s)
}

// pgPagesServed is each served_ column as pgPagesRead reads it, through
// to_jsonb of the row, NULL where the table has no such column, under its own
// name so the outer query reads it as it does in InfluxDB.
var pgPagesServed = strings.Join([]string{
	"CAST(to_jsonb(gh_pages) ->> 'served_valid' AS BOOLEAN) AS served_valid",
	"(to_jsonb(gh_pages) ->> 'served_error') AS served_error",
	"(to_jsonb(gh_pages) ->> 'served_issuer') AS served_issuer",
	"CAST(to_jsonb(gh_pages) ->> 'served_days_left' AS BIGINT) AS served_days_left",
	"CAST(to_jsonb(gh_pages) ->> 'served_by_github' AS BOOLEAN) AS served_by_github",
}, ", ")

// pgPagesRead reads gh_pages as pagesRead does, for PostgreSQL: the table
// itself, and the served_ columns where the inner query lists them
// (pagesServed). Only the query that reads pagesRead is touched.
func pgPagesRead(s string) string {
	read := pagesRead + " AS gh_pages"
	if !strings.Contains(s, read) {
		return s
	}
	return strings.NewReplacer(read, "gh_pages", pagesServed, pgPagesServed).Replace(s)
}

// pgStatus is a row's status as issuesRead names it.
var pgStatus = regexp.MustCompile(`\b(\w+)\.status\b`)

// pgIssuesRead reads the issue table as issuesRead does, for PostgreSQL: the
// table itself, and status through to_jsonb of the row, NULL where the table
// has no such column. Only a query that reads issuesRead is touched.
func pgIssuesRead(s string) string {
	if !strings.Contains(s, issuesRead) {
		return s
	}
	s = strings.ReplaceAll(s, issuesRead+" AS gh_issue", "gh_issue")
	return pgStatus.ReplaceAllString(s, "(to_jsonb($1) ->> 'status')")
}

// toPG translates a panel's InfluxDB SQL into PostgreSQL.
//
// The SQL sink writes the same facts as one table per measurement with the
// same names, so the translation is dialect only: Grafana's time macro, the
// percentile aggregate, the series column the PostgreSQL datasource names
// `metric`, the tag names that are reserved words there, and the order of
// text, which byteOrder makes InfluxDB's whatever the database's collation.
// The `number` tag is never NULL in PostgreSQL (a tag column is TEXT NOT NULL
// DEFAULT ”), so the identity test compares against the empty string.
func toPG(q string) string {
	s := pgPagesRead(pgDeploymentsRead(pgForksRead(pgIssuesRead(pgVersionsRead(pgDayRepoRead(pgRunsRead(pgLoginsRead(q))))))))
	s = strings.ReplaceAll(strings.ReplaceAll(s, commitsRead, "gh_commit"), commitAuthor, pgCommitAuthor)
	// A dollar in a replacement is a group reference, so the macros' own
	// dollars are doubled or the output reads "(time, )".
	s = pgDateBinAlias.ReplaceAllString(s, "$$__timeGroupAlias(${1}, $$__interval)")
	s = pgDateBin.ReplaceAllString(s, "$$__timeGroup(${1}, $$__interval)")
	s = pgBareBucket.ReplaceAllString(s, "(${1}),")
	s = pgAgo.ReplaceAllString(s, "${1} * INTERVAL '1 second'")
	// The PostgreSQL datasource writes $__timeFrom() as a quoted string, and
	// a string less an interval is read as an interval less an interval,
	// whose first operand then fails to parse (measured on PostgreSQL 18:
	// invalid input syntax for type interval). InfluxDB's writes
	// cast('...' as timestamp), which DataFusion takes as it is (measured
	// through Grafana 13.3.2 on 2026-12-14, where a bare string less an
	// interval is refused by DataFusion too).
	s = strings.ReplaceAll(s, rangeOpenedWeekBefore, "$__timeFrom()::timestamptz - INTERVAL '7 days'")
	// The anchors of the cumulative curves. Their bucket column is whatever
	// the bucket macro returns, and the two datasources disagree about that:
	// $__dateBin gives InfluxDB a timestamp, while $__timeGroupAlias gives
	// PostgreSQL the epoch seconds it turns back into a time field, so a
	// timestamp literal in the same UNION was cast to numeric and refused
	// ("invalid input syntax for type numeric", measured in the containerised
	// suite). The epoch spelling of the same two bounds is what matches it.
	// Only the anchors: $__timeFrom() is also compared against the time
	// column itself, where a timestamp is what it has to be.
	s = strings.ReplaceAll(s, "UNION ALL SELECT $__timeFrom(), 0", "UNION ALL SELECT $__unixEpochFrom(), 0")
	s = strings.ReplaceAll(s, "UNION ALL SELECT $__timeTo(), 0", "UNION ALL SELECT $__unixEpochTo(), 0")
	// The Sunday-aligned week of the contribution calendar: PostgreSQL's
	// date_bin takes the stride as an interval literal and the origin as a
	// plain timestamp.
	s = strings.ReplaceAll(s, sundayWeek, "date_bin('7 days', time, TIMESTAMP '1970-01-04')")
	for _, b := range pgBins {
		s = strings.ReplaceAll(s,
			fmt.Sprintf("date_bin(INTERVAL '%s', time) AS time", b[0]),
			fmt.Sprintf("$__timeGroupAlias(time, %s)", b[1]))
	}
	s = pgPercentile.ReplaceAllString(s, "percentile_cont($2) WITHIN GROUP (ORDER BY $1)")
	s = pgMedian.ReplaceAllString(s, "percentile_cont(0.5) WITHIN GROUP (ORDER BY $1)")
	s = pgMedianCase.ReplaceAllString(s, "percentile_cont(0.5) WITHIN GROUP (ORDER BY $1)")
	s = strings.ReplaceAll(s, "${repo:singlequote}", "${repo:sqlstring}")
	s = strings.ReplaceAll(s, identified, `number <> ''`)
	// Both of these rewrite bare identifiers, so both run outside the quoted
	// spans only: a value of a stat group is named in a quoted identifier
	// ("Covered by the plan"), and a string literal can hold anything.
	s = outsideQuotes(s, func(run string) string {
		run = pgSeries.ReplaceAllString(run, "metric")
		for _, word := range pgReserved {
			run = pgReservedRe[word].ReplaceAllString(run, `"`+word+`"`)
		}
		return run
	})
	s = byteOrder(s)
	// PostgreSQL has a date_bin of its own, which the Sunday week above is
	// written with; the DataFusion spelling is the one with INTERVAL.
	if strings.Contains(s, "date_bin(INTERVAL") || strings.Contains(s, "approx_percentile") ||
		strings.Contains(s, "median(") || strings.Contains(s, "$__dateBin") || strings.Contains(s, "arrow_cast") ||
		strings.Contains(s, "BY NAME") {
		panic("untranslated SQL for PostgreSQL: " + s)
	}
	return s
}

func pgOf(qs []Target) []Target {
	out := make([]Target, len(qs))
	copy(out, qs)
	for i := range out {
		out[i].SQL = toPG(out[i].SQL)
	}
	return out
}

// ── Graphite ────────────────────────────────────────────────────────────────

// gp is the path of one field: a wildcard for every tag not pinned by name.
func gp(m, field string, fixed ...string) string {
	return gpIn(tagsOf(m), m, field, fixed...)
}

// gpIn is gp over one of the tag sets the measurement's paths have had, which
// shapesOf lists, rather than over the one it is written with now.
func gpIn(shape []string, m, field string, fixed ...string) string {
	pinned := map[string]string{}
	for i := 0; i+1 < len(fixed); i += 2 {
		pinned[fixed[i]] = fixed[i+1]
	}
	parts := []string{"github", strings.TrimPrefix(m, "gh_")}
	for _, tag := range shape {
		if v, ok := pinned[tag]; ok {
			parts = append(parts, v)
		} else {
			parts = append(parts, "*")
		}
	}
	return strings.Join(append(parts, field), ".")
}

// rp is the same, with `repo` as the dashboard variable.
func rp(m, field string, fixed ...string) string {
	return gp(m, field, append([]string{"repo", GRF}, fixed...)...)
}

// gn is the node index of a tag, for groupByNode and aliasByNode.
func gn(m, tag string) int { return gnIn(tagsOf(m), m, tag) }

// gnIn is gn in one of the shapes shapesOf lists.
func gnIn(shape []string, m, tag string) int {
	for i, t := range shape {
		if t == tag {
			return 2 + i
		}
	}
	panic("no tag " + tag + " on " + m)
}

func tagsOf(m string) []string {
	t, ok := tags[m]
	if !ok {
		panic("no tag list for " + m)
	}
	return t
}

// shapesOf is every tag set a measurement's paths have had, the one it is
// written with now first: see formerTags.
func shapesOf(m string) [][]string {
	out := [][]string{tagsOf(m)}
	if former, ok := formerTags[m]; ok {
		out = append(out, former)
	}
	return out
}

// everyShape is one field of a measurement in every shape its paths have had,
// each series named by the tags asked for, so that series of two depths carry
// names of one and a grouping by those nodes joins them: the same item written
// before and after a tag became a field is then one series. The pinned tags
// are pinned in each shape.
func everyShape(m, field string, names []string, fixed ...string) string {
	var parts []string
	for _, shape := range shapesOf(m) {
		nodes := make([]int, len(names))
		for i, name := range names {
			nodes[i] = gnIn(shape, m, name)
		}
		parts = append(parts, rowsOf(gpIn(shape, m, field, fixed...), nodes...))
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "group(" + strings.Join(parts, ", ") + ")"
}

// events is the path of one gh_event field. The collector writes `action` and
// `ref_type` on every row now, with the fallback where the payload has none,
// so the depth is fixed and the tag table applies; the callers still count
// their nodes from the end, where `repo` and `type` are the last two tags.
func events(field string) string { return gp("gh_event", field) }

func grq(expr string, ref ...string) Target {
	return Target{Kind: "gr", GTarget: expr, Ref: refOr(ref)}
}

// countOf is one point per fact, whatever the field's value: the twin of
// COUNT(*).
func countOf(path string) string { return "sumSeries(" + nonNull(path) + ")" }

// nonNull is a 1 at every point a series holds anything and a 0 elsewhere, so
// that a grouping over it adds up how many series had a point: a count per
// group, where countOf is a count of them all.
func nonNull(expr string) string { return "isNonNull(" + expr + ")" }

// counted is nonNull for a panel that reduces a series list to rows, a table or
// a bar chart that counts per group. A series with nothing inside the range is
// dropped first: turned into zeros it is no longer empty, the removeEmptySeries
// gTbl puts around the table passes it, and the group it belongs to becomes a
// row that reads 0 where the SQL stores have no row at all. "Discussion
// answers" drew one for a repository whose only comment was seventy five days
// old, against a thirty-day range. A stat keeps nonNull: there a range with
// nothing in it is a count of 0, which is what COUNT(*) answers too.
func counted(expr string) string { return nonNull(removeEmptySeries(expr)) }

// total makes the whole range one bucket, so a stat can show a sum over it.
// The bucket is aligned to the range start and outlives any range a dashboard
// will be given.
func total(expr string) string {
	return fmt.Sprintf(`summarize(%s, "100y", "sum", true)`, expr)
}

// countTotal is how many facts of a path the range holds, as a stat reads
// it: the twin of COUNT(*), which answers 0 over no rows. countOf answers
// nothing at all for a path the store has never held, there being no series
// to count, and the tile was then not drawn: comparing what the five stores
// draw, "Undecided runs" read 0 in three dashboards and was missing from
// Graphite, for an account that has never had a run canceled or skipped.
// fallbackSeries draws the constant 0 only when nothing matches, and asPercent
// over two of them reads 0 of 2 as 0 and 0 of 0 as nothing, which is the
// no-value text the other stores draw (measured against graphite-web 1.1.10).
func countTotal(path string) string {
	return fmt.Sprintf("fallbackSeries(%s, constantLine(0))", total(countOf(path)))
}

func medianTotal(path string) string {
	return fmt.Sprintf(`summarize(percentileOfSeries(%s, 50), "100y", "median", true)`, path)
}

// grOther is otherRows in Graphite: the n series with the biggest total over
// the range, a tie going to the name that sorts first as the SQL's ORDER BY
// breaks it, and one series called other for the rest, which is the sum of
// every series less the sum of those n, point by point. A point where nothing
// is left over is dropped, so with n series or fewer the rest holds nothing
// and is taken out, and there is no other row, as the SQL has none, nor an
// other in the legend of a chart with nothing drawn under it. Measured against graphite-web 1.1.10: ten
// types of 20 events down to 2 drew the eight busiest and other at 6, five
// types drew the five, and four types of 5 events each kept the three that
// sort first.
func grOther(n int, expr string) string { return grOtherBy(n, "sortByTotal", expr) }

// grOtherBy is grOther ranking the series by a sort of Graphite's own: by
// their total for a count over the range, as the SQL stores add one up, and
// by their largest value for the last reading of a snapshot that only climbs,
// where the SQL stores rank by the newest.
func grOtherBy(n int, by, expr string) string {
	top := fmt.Sprintf("limit(%s(sortByName(%s)), %d)", by, expr, n)
	return fmt.Sprintf(`group(%s, removeEmptySeries(alias(removeBelowValue(diffSeries(sumSeries(%s), sumSeries(%s)), 1), "other")))`,
		top, expr, top)
}

// esUnfolded is what an Elasticsearch panel says in place of folding its tail
// into other, as grOther and promOther do: a terms aggregation answers a
// bucket per value it keeps and nothing about the ones it does not, and a
// panel's transformations cannot keep the first rows and add the rest up
// under a name of their own, so there is no remainder to fold. `kept` is how
// many the terms bucket keeps, `items` what they are and `shape` what each is
// drawn as.
func esUnfolded(kept int, items, shape string) string {
	words, ok := keptWords[kept]
	if !ok {
		panic(fmt.Sprintf("no words for keeping %d", kept))
	}
	return fmt.Sprintf("In Elasticsearch each of the first %s %s is a %s of its own and there is no "+
		"other: a terms aggregation answers the %s it keeps and nothing about the rest, so there is "+
		"no remainder to fold.", words, items, shape, items)
}

// keptWords spells how many values a terms bucket keeps, for esUnfolded.
var keptWords = map[int]string{
	8: "eight", 10: "ten", 12: "twelve", 30: "thirty", 50: "fifty", 500: "five hundred",
}

// noFold is what a store says of a panel it draws every series or bar of,
// where the SQL stores fold the tail into other.
func noFold(store, items string) string {
	return store + " draws every one of the " + items + " and folds none of them into other."
}

// Binning a Graphite chart over time.
//
// A chart over time asks Graphite for at most maxDataPoints points, and
// graphite-web fits a series with more than that into bands, moving each point
// one step of the series later as it does: it moves the first band's start to
// the next band boundary and drops one value fewer than the steps it moved
// (graphite-web 1.1.10, render/views.py). So in the last step before each band
// boundary the newest point of a chart was drawn past its right edge, and a
// chart whose one point was that one read "Data outside time range". Measured
// against graphiteapp/graphite-statsd:1.1.10-5 with the suite's one hour step:
// a point written at 15:30 UTC and read at 15:59 over thirty days came back
// stamped 16:00 at a hundred points and 15:00 at a thousand.
//
// How many points a chart has once graphite-web has read it depends on the
// retention the reader's Graphite keeps, which no dashboard can know, so
// raising maxDataPoints alone does not stop the banding. Summarizing every
// dated chart into a bucket of the dashboard's choosing does: the chart then
// has a point per bucket whatever the storage step, and a maxDataPoints above
// that count leaves graphite-web nothing to fit. The bucket is the one the SQL
// stores bin into, $__dateBin's: the range over a hundred, rounded by
// Grafana's table and never under the panel's floor. $__interval is that
// number too, but Grafana computes it from the panel's own maxDataPoints, the
// number that has to be large for graphite-web to leave the points alone, so
// the Graphite dashboard carries a hidden interval variable per floor instead,
// computed from the range and a hundred steps the way $__interval is.

// grBucketFloors is every floor a Graphite chart over time is binned at, each
// the name of a bucket variable of the Graphite dashboard.
var grBucketFloors = []string{"1d", "1h", "5m"}

// grBucketSteps is how many buckets the range is cut into before Grafana's
// rounding, the maxDataPoints the SQL twins bin by (see binned in panels.go).
const grBucketSteps = 100

// grMaxDataPoints is what every Graphite panel asks for, so that graphite-web
// never fits it into bands. Grafana rounds a raw interval anywhere between a
// day and a week down to a day, so a bucket can be as short as the range over
// seven hundred, and a binned chart has at most some seven hundred points; a
// chart of one point a day, the contribution calendar, has one per day the
// daily archive keeps, twelve years of them in the schema the containerised
// suite keeps.
//
// A panel that is not a chart over time reduces the series graphite-web
// returns over the whole range, and fitting drops the first values of the
// range, one fewer than the steps it moves the first band's start by.
// Measured against graphiteapp/graphite-statsd:1.1.10-5 with one hour a step,
// a point at 20:00 UTC read from 19:05 over thirty days summed to nothing at
// 500 points and to 1 at 5,000. Such a panel is not summarized, so it holds a
// point per storage step: 2,880 over the hundred and twenty days the suite's
// hourly archive keeps, and 4,380 over the twelve years of its daily one.
const grMaxDataPoints = 5000

// grBucketVar is the name of the bucket variable of a floor.
func grBucketVar(floor string) string { return "bucket_" + floor }

// grBin is the bucket a Graphite chart over time sums into for its floor, as
// the variable the dashboard computes it in. In single quotes, which is what
// Grafana's Graphite datasource rewrites a bucket in minutes in, from its own
// "5m" to Graphite's "5min", in the browser and in /api/ds/query alike.
func grBin(floor string) string {
	if !slices.Contains(grBucketFloors, floor) {
		panic("no bucket variable for a floor of " + floor)
	}
	return "'$" + grBucketVar(floor) + "'"
}

// grBucketVariables is the Graphite dashboard's bucket variables: hidden,
// computed from the range, a hundred steps and the floor, which is how
// Grafana computes a panel's $__interval.
func grBucketVariables() []any {
	out := make([]any, len(grBucketFloors))
	for i, floor := range grBucketFloors {
		name := grBucketVar(floor)
		auto := "$__auto_interval_" + name
		options := []any{map[string]any{"selected": true, "text": "auto", "value": auto}}
		for _, v := range []string{floor, "7d", "30d"} {
			options = append(options, map[string]any{"selected": false, "text": v, "value": v})
		}
		out[i] = map[string]any{
			"name": name, "label": "Bucket " + floor, "type": "interval", "hide": 2,
			"auto": true, "auto_count": grBucketSteps, "auto_min": floor,
			"query":   floor + ",7d,30d",
			"current": map[string]any{"selected": false, "text": "auto", "value": auto},
			"options": options, "refresh": 2, "skipUrlSync": false,
		}
	}
	return out
}

// perBucket is one series per value of a tag node, one point per bucket.
// Counts are consolidated by sum so a long range does not average them away,
// under the tag's value as the series name, which is the legend entry.
func perBucket(expr string, node int, spanHow ...string) string {
	span, how := "1d", "sum"
	if len(spanHow) > 0 {
		span = spanHow[0]
	}
	if len(spanHow) > 1 {
		how = spanHow[1]
	}
	return consolidated(fmt.Sprintf(`groupByNode(summarize(%s, %s, %q), %d, %q)`,
		expr, grBin(span), how, node, how), how)
}

// perRepoBucket is perBucket with a series per repository of measurement m,
// grouped by grGroupBy and so named by the short name.
func perRepoBucket(expr, m string, spanHow ...string) string {
	span, how := "1d", "sum"
	if len(spanHow) > 0 {
		span = spanHow[0]
	}
	if len(spanHow) > 1 {
		how = spanHow[1]
	}
	return consolidated(grGroupBy(fmt.Sprintf(`summarize(%s, %s, %q)`, expr, grBin(span), how), m, how, "repo"), how)
}

// grGroupBy groups the series of measurement m by the tags named, in that
// order, and names each group by them: groupByNodes, and aliasByNode over the
// nodes the name keeps. A repository is grouped by its full name and named by
// its short one, which is the only name its row or its series has in the
// other stores. Grouped by the short name, two owners' repositories of one
// name, alice/x and acme/x, were one series holding both. The name reads the
// nodes of the group's own name, which groupByNodes joins with dots, and no
// node holds a dot: the sink writes one as an underscore.
func grGroupBy(expr, m, how string, by ...string) string {
	var nodes, kept []string
	for _, tag := range by {
		if tag == "repo" {
			nodes = append(nodes, strconv.Itoa(gn(m, "full_name")))
		}
		kept = append(kept, strconv.Itoa(len(nodes)))
		nodes = append(nodes, strconv.Itoa(gn(m, tag)))
	}
	return fmt.Sprintf(`aliasByNode(groupByNodes(%s, %q, %s), %s)`,
		expr, how, strings.Join(nodes, ", "), strings.Join(kept, ", "))
}

func medianBucket(path string, span ...string) string {
	s := "1d"
	if len(span) > 0 {
		s = span[0]
	}
	return fmt.Sprintf(`summarize(percentileOfSeries(%s, 50), %s, "median")`, path, grBin(s))
}

func worstBucket(path string, span ...string) string {
	s := "1d"
	if len(span) > 0 {
		s = span[0]
	}
	return fmt.Sprintf(`summarize(maxSeries(%s), %s, "max")`, path, grBin(s))
}

func latestSum(path string) string { return "sumSeries(keepLastValue(" + path + "))" }

func rowsOf(path string, nodes ...int) string {
	parts := make([]string, len(nodes))
	for i, n := range nodes {
		parts[i] = strconv.Itoa(n)
	}
	return fmt.Sprintf("aliasByNode(%s, %s)", path, strings.Join(parts, ", "))
}

func topRows(path string, n int, nodes ...int) string {
	return topRowsBy(path, n, "sortByMaxima", nodes...)
}

func topRowsBy(path string, n int, by string, nodes ...int) string {
	return rowsOf(fmt.Sprintf("limit(%s(%s), %d)", by, path, n), nodes...)
}

var reducers = map[string]string{
	"lastNotNull": "Last *", "sum": "Total", "mean": "Mean", "median": "Median",
	"max": "Max", "min": "Min", "count": "Count",
}

// gTbl renders a Graphite series list as a table: one row per series, one
// column per reducer, named as the panel wants them. `cols` is ordered because
// Grafana's reduce transformation emits the columns in the order given.
type col struct{ Reducer, Name string }

// removeEmptySeries drops the series that hold nothing inside the range.
//
// Graphite answers for every path that exists, whatever the range: a series
// whose only point is older than the window comes back as a full row of nulls
// rather than not at all. Reduced to a table that is a row per such path, and
// what it says depends on the reducer, none of it true: `NaN` from a mean or a
// last value, `0` from a count. Nine tables drew one, and each of them was a
// fork made in 2024, an alert closed in July, a sponsorship from 2021 or a
// contribution year before this one, listed beside the rows that do have a
// point with a number that reads like a measurement of them.
//
// The SQL stores have nothing to do here: no row in the range is no row in the
// result. This is the same sentence in Graphite, and it goes around every
// table rather than around the nine, because the next table would have the
// same hole and nothing would say so.
func removeEmptySeries(expr string) string {
	return "removeEmptySeries(" + expr + ")"
}

// sumConsolidated is the series of a table that adds its points up,
// consolidated by sum, which is perBucket's reason in a table.
//
// A table panel sends no maxDataPoints of its own, so Grafana sends the
// panel's width in pixels, and graphite-web fits a series with more points
// than that by averaging neighbors, its default. Averaged, a count halves:
// against graphiteapp/graphite-statsd:1.1.10-5 with this repository's storage
// schema, three discussion comments 5, 12 and 20 days back read 3 over
// now-30d with no maxDataPoints and 1.5 with 500 or 600, the width of a
// third of the page, because the 720 hourly slots became 360 and each
// comment's 1 was averaged with the 0 isNonNull had put beside it. Summed,
// they read 3 at 500. The consolidation belongs on the outermost series:
// graphite-web gives every series a function makes the default again, and
// the ones that only rename, sort, pick or drop series keep theirs.
func sumConsolidated(expr string) string { return consolidated(expr, "sum") }

// consolidated is a series list consolidated by `how` under the names it came
// with. consolidateBy also renames each series, to consolidateBy(name,"how"),
// and Grafana draws that name as it is: in a table it is the text of the
// row's first column, and in a chart the legend entry, which read
// consolidateBy(r1,"sum") against graphiteapp/graphite-statsd:1.1.10-5 and
// Grafana 13.2.1. aliasSub gives the name back, and leaves the consolidation
// in place, since it renames the series rather than making new ones.
func consolidated(expr, how string) string {
	return `aliasSub(consolidateBy(` + expr + `, "` + how + `"), "^consolidateBy\((.*),.` + how + `.\)$", "\1")`
}

func gTbl(expr, name string, cols []col) (targets []Target, tf []any) {
	names := map[string]any{"Field": name}
	list := make([]any, len(cols))
	adds := false
	for i, c := range cols {
		list[i] = c.Reducer
		names[reducers[c.Reducer]] = c.Name
		adds = adds || c.Reducer == "sum"
	}
	if adds {
		expr = sumConsolidated(expr)
	}
	return []Target{grq(removeEmptySeries(expr))}, []any{
		map[string]any{"id": "reduce", "options": map[string]any{
			"mode": "seriesToRows", "reducers": list, "includeTimeField": false,
		}},
		map[string]any{"id": "organize", "options": map[string]any{
			"excludeByName": map[string]any{}, "indexByName": map[string]any{},
			"renameByName": names,
		}},
	}
}

// ── Elasticsearch ───────────────────────────────────────────────────────────

// ElasticsearchPrefix is the sink prefix the panels read. They name their
// index whole, so what another prefix wrote is on no panel.
const ElasticsearchPrefix = "ghchronicle"

func idx(m string) string { return ElasticsearchPrefix + "-" + m }

// lq is the Lucene query of a target: the index that holds the measurement, so
// one datasource over ghchronicle-* serves every panel, then the filters.
func lq(m string, clauses ...string) string {
	return strings.Join(append([]string{"_index:" + idx(m)}, clauses...), " AND ")
}

// liveOrArchivedES is liveOrArchived's documents: a live repository's out of
// gh_repo and an archived one's out of gh_repo_total, in one query so that a
// terms bucket per full_name takes the newest of either. An archived one's
// only from inside esCollectedWindow, for the reason RFA gives.
func liveOrArchivedES() string {
	return fmt.Sprintf("((_index:%s AND archived.keyword:false) OR (_index:%s AND archived.keyword:true AND %s)) AND %s",
		idx("gh_repo"), idx("gh_repo_total"), esCollectedWindow, ESF)
}

// esCollectedWindow and grCollected are setAsideCollected in the two stores
// that cannot ask it, as close as each can come. Both ask whether a repository
// has a row inside pickerWindow of one table while reading another window, a
// join neither store has, so each keeps the archived rows of the last seven
// days instead, and the newest of those is the one the SQL stores read for a
// range that reaches the present. A range that ended more than a week ago holds
// none, and the repositories set aside drop out of it, which the panels say.
const esCollectedWindow = "@timestamp:[now-7d TO *]"

// grCollected keeps the points of a Graphite path from the last seven days:
// timeSlice sets every point before its start to null, so a series whose last
// point is older has nothing left for keepLastValue to carry.
func grCollected(path string) string {
	return fmt.Sprintf(`timeSlice(%s, "-7d")`, path)
}

func esq(m string, metrics, buckets []any, ref string, where []string, alias string) Target {
	return Target{
		Kind: "es", Query: lq(m, where...), Metrics: metrics, Buckets: buckets,
		Ref: ref, Alias: alias,
	}
}

// exprT is a server-side expression over other targets of the panel.
func exprT(ref, kind, expression string, settings map[string]any) Target {
	return Target{Kind: "expr", Ref: ref, ExprType: kind, Expression: expression, Settings: settings}
}

// metric is one metric aggregation. Its id comes from the builder, in the
// order the specification asks for them; see builder for why that order is
// the one the exported file keeps.
func (b *builder) metric(kind, field string, settings map[string]any) any {
	m := map[string]any{"type": kind, "id": b.nextESID()}
	if field != "" {
		m["field"] = field
	}
	if len(settings) > 0 {
		m["settings"] = settings
	}
	return m
}

func (b *builder) mCount() any        { return b.metric("count", "", nil) }
func (b *builder) mSum(f string) any  { return b.metric("sum", f, nil) }
func (b *builder) mAvg(f string) any  { return b.metric("avg", f, nil) }
func (b *builder) mMax(f string) any  { return b.metric("max", f, nil) }
func (b *builder) mMin(f string) any  { return b.metric("min", f, nil) }
func (b *builder) mUniq(f string) any { return b.metric("cardinality", f+".keyword", nil) }

func (b *builder) mPct(f string, percents ...int) any {
	list := make([]any, len(percents))
	for i, p := range percents {
		list[i] = strconv.Itoa(p)
	}
	return b.metric("percentiles", f, map[string]any{"percents": list})
}

// mNewest is the newest document's own values, which is how a snapshot is read
// back: the top metric by time.
func (b *builder) mNewest(fields ...string) any {
	list := make([]any, len(fields))
	for i, f := range fields {
		list[i] = f
	}
	return b.metric("top_metrics", "", map[string]any{
		"metrics": list, "order": "desc", "orderBy": "@timestamp",
	})
}

func (b *builder) mRaw(size int) any {
	return b.metric("raw_data", "", map[string]any{
		"size": strconv.Itoa(size), "order": "desc", "useTimeRange": true,
	})
}

func (b *builder) dh(span ...string) any {
	s := "1d"
	if len(span) > 0 {
		s = span[0]
	}
	return map[string]any{
		"type": "date_histogram", "id": b.nextESID(), "field": "@timestamp",
		"settings": map[string]any{"interval": s, "min_doc_count": "0", "trimEdges": "0"},
	}
}

// sundayWeeks is a date histogram of weeks that start on a Sunday, the day
// GitHub starts one on and the collector stamps a week's row at. A bucket of
// seven days is counted from the epoch, which was a Thursday, so the offset
// of three days is what moves each bucket onto the Sunday its row is stamped
// at; without it every weekly bar stood three days early and the first week
// of a range fell before it (measured on the 2.6.2 review: 2, 0, 3, 6 and 2
// commits at the Thursdays 08-27 to 09-24, and at the Sundays 08-30 to 09-27
// with the offset).
func (b *builder) sundayWeeks() any {
	weeks := b.dh("7d")
	settings, _ := agg(weeks)["settings"].(map[string]any)
	settings["offset"] = "+3d"
	return weeks
}

// esDailyTerms is how many values of a tag a dated breakdown keeps. Every
// panel that asks for one takes this number, so a series that falls outside it
// falls outside it everywhere.
const esDailyTerms = 50

// tm is a terms bucket on a tag. Tags are dynamically mapped as text with a
// keyword sub-field, and only the keyword can be aggregated.
func (b *builder) tm(tag string, size int, order ...string) any {
	return b.terms(tag+".keyword", size, order...)
}

// esFilterColumn is the column the datasource answers a filters bucket in,
// whatever its queries read: measured on Grafana 13.3.2 against
// Elasticsearch 9.5.7, a string field called filter holding each label.
const esFilterColumn = "filter"

// filters is a filters bucket, one bucket per query in the order given, each
// keyed by its label, so a bar is named by a word of the panel's own rather
// than by a key the store chose: a terms bucket on a boolean answers its keys
// as the numbers 1 and 0, which a bar chart cannot take for its axis. Each
// pair is the query and then its label.
func (b *builder) filters(queries ...[2]string) any {
	list := make([]any, 0, len(queries))
	for _, q := range queries {
		list = append(list, map[string]any{"query": q[0], "label": q[1]})
	}
	return map[string]any{
		"type": "filters", "id": b.nextESID(),
		"settings": map[string]any{"filters": list},
	}
}

// terms is a terms bucket on a field as it is mapped, keeping `size` values.
// It orders by document count, largest first, unless `order` names what to
// order by and, after that, the direction.
func (b *builder) terms(field string, size int, order ...string) any {
	by, direction := "_count", "desc"
	if len(order) > 0 {
		by = order[0]
	}
	if len(order) > 1 {
		direction = order[1]
	}
	return map[string]any{
		"type": "terms", "id": b.nextESID(), "field": field,
		"settings": map[string]any{
			"size": strconv.Itoa(size), "order": direction, "orderBy": by, "min_doc_count": "1",
		},
	}
}

// newestDoc is the bucket that keeps, of the documents the buckets above it
// hold, only those of the newest timestamp: a snapshot's newest reading, which
// the metrics below it then read as it stands. Buckets above it say whose
// reading it is and buckets below it are what that reading says, so a tag that
// can change, a status or a url, goes below and takes the newest value too.
//
// A max over every document of the range read the largest the range had held
// instead: a protection switched off, a key used again or a count that fell
// inside the range read as it had been. top_metrics would read the newest
// document too, but it hands a boolean back as the text "true", which the
// plugin panics on, and appends nothing for a field the document lacks, which
// fails the frame; a max inside this bucket answers 1 or 0 for the first and
// null for the second. The key reaches the table as a column, which
// hideColumns(panelESTime) drops.
func (b *builder) newestDoc() any { return b.terms(panelESTime, 1, "_key", "desc") }

// tmRepo is a repository as buckets: one per full name, keeping `size` of
// them, ordered as tm orders, and inside each its short name, which is one
// value there and is what the row or the series is named by. Bucketed by the
// short name alone, two owners' repositories of one name, alice/x and
// acme/x, were one bucket: counts added together, and a newest reading that
// stood for both. A table drops the full name's column with
// hideColumns(panelFullNameField).
func (b *builder) tmRepo(size int, order ...string) []any {
	return []any{b.tm("full_name", size, order...), b.tm("repo", 1)}
}

// tmBy is a terms bucket on a tag that keeps the `size` values with the most
// of `metric`, largest first. The metric has to be one of the same query's,
// since the bucket names it by its id; renumberES carries that reference to
// the id the metric ends up with.
func (b *builder) tmBy(tag string, size int, metric any) any {
	id, _ := agg(metric)["id"].(string)
	return b.tm(tag, size, id)
}

// tmRepoBy is tmRepo keeping the `size` repositories with the most of
// `metric`, as tmBy keeps a tag's values.
func (b *builder) tmRepoBy(size int, metric any) []any {
	id, _ := agg(metric)["id"].(string)
	return b.tmRepo(size, id)
}

// tmURL is the url of an item as a bucket, which is the one way a string
// reaches an Elasticsearch table: a top_metrics over a string panics the
// plugin (see the note on Social accounts). One value per parent bucket,
// since an item has one url, and a document written without one lands in a
// bucket keyed by the empty string rather than out of the table, which is
// the empty cell the SQL stores draw for the same row.
func (b *builder) tmURL(field ...string) any {
	name := "url"
	if len(field) > 0 {
		name = field[0]
	}
	t := b.tm(name, 1)
	settings, _ := agg(t)["settings"].(map[string]any)
	settings["missing"] = ""
	return t
}

// tmNewest is a string of an item as a bucket of one value under it, which is
// how an Elasticsearch table carries a title or a list of labels: the value
// of the documents with the most of `metric`, one of the same query's. For an
// age that only grows that is the item's newest reading, so a title edited or
// a label added inside the range reads as it stands, as the SQL stores read it
// from the newest row; kept by document count, the older value won whenever
// more of the range's rows held it. A document without the field stays in the
// table under the empty string, the empty cell the SQL stores draw for a null,
// where without `missing` the item left the table.
func (b *builder) tmNewest(tag string, metric any) any {
	t := b.tmBy(tag, 1, metric)
	settings, _ := agg(t)["settings"].(map[string]any)
	settings["missing"] = ""
	return t
}

// one is a single bucket for the whole range: every document of an index
// carries the same `measurement`. A metric without a bucket is not a valid
// query, and a `filters` bucket is not rendered as a table.
func (b *builder) one() any { return b.tm("measurement", 1) }

// noneValue is the sentinel a collector writes for a tag GitHub gives nothing
// for, spelled here exactly as internal/collect writes it, and the three
// shapes a query needs to exclude it in.
//
// All three were wrong at once, each in its own way, and none of them excluded
// anything: SQL compared against the empty string, which the collector never
// writes; Graphite excluded a node named `none`, where the parentheses are not
// path characters and the node is `_none_`; and Elasticsearch asked whether
// the field exists, which it does on every document. So a charge that belongs
// to no repository was listed as a repository called (none) in all five
// stores. TestEveryStoreExcludesTheSentinelTheSameWay holds the three
// together.
const (
	noneValue         = "(none)"
	noneSQL           = "'" + noneValue + "'"
	noneGraphiteNode  = "_none_"
	noneElasticsearch = `"` + noneValue + `"`
)

// The two values of gh_collector_family's `scope` tag, which tell the row
// about a family from the rows about the repositories it failed on, spelled
// here exactly as internal/collect writes them. Both halves of the collector's
// own row of the dashboard select on one of them, so a spelling that drifted
// would leave both tables empty on a store that is full;
// TestTheCollectorScopesAreSpelledAsTheCollectorWritesThem holds them
// together, the way the sentinel above is held.
const (
	scopeFamilyTag = "family"
	scopeRepoTag   = "repo"
)

// collectorFailures is the one heading the two collector tables count under,
// and the column the left one is sorted by.
const collectorFailures = "Failures"

var esNames = map[string]string{
	"count": "Count", "avg": "Average", "sum": "Sum", "max": "Max", "min": "Min",
	"percentiles": "Percentiles", "top_metrics": "Top Metrics", "cardinality": "Unique Count",
}

// esCols computes the column names Grafana's Elasticsearch datasource gives
// the metrics of a table, the way its response parser does: a type alone when
// it appears once, type and field when it appears twice, `pNN.0 field` for
// each percentile, and `Top Metrics field` when several fields are asked.
func esCols(metrics []any) [][]string {
	var out [][]string
	for _, raw := range metrics {
		m := agg(raw)
		t, _ := m["type"].(string)
		f, _ := m["field"].(string)
		switch t {
		case "count":
			out = append(out, []string{"Count"})
		case "percentiles":
			var group []string
			for _, p := range settingStrings(m, "percents") {
				group = append(group, fmt.Sprintf("p%s.0 %s", p, f))
			}
			out = append(out, group)
		case "top_metrics":
			fields := settingStrings(m, "metrics")
			var group []string
			for _, x := range fields {
				name := "Top Metrics"
				if len(fields) > 1 {
					name += " " + x
				}
				group = append(group, name)
			}
			out = append(out, group)
		default:
			same := 0
			for _, other := range metrics {
				o := agg(other)
				if o["type"] == t && o["id"] != m["id"] {
					same++
				}
			}
			name := esNames[t]
			if same > 0 {
				name += " " + f
			}
			out = append(out, []string{name})
		}
	}
	return out
}

// agg is one metric or bucket aggregation as metric(), terms() and dh() build
// it. Anything else in those lists is a mistake in the specification, which
// stops the generator the way a tag the measurement does not have does.
func agg(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		panic(fmt.Sprintf("an Elasticsearch aggregation is a map, not %T", raw))
	}
	return m
}

// settingStrings is a list of strings an aggregation's settings carry, the
// percents of mPct or the fields of mNewest. A column heading is made from each
// one, so a list that is missing or holds anything else is a mistake in the
// specification and stops the generator the way agg does.
func settingStrings(m map[string]any, key string) []string {
	settings, _ := m["settings"].(map[string]any)
	list, ok := settings[key].([]any)
	if !ok {
		panic(fmt.Sprintf("a %v aggregation has no %s list in its settings", m["type"], key))
	}
	out := make([]string, len(list))
	for i, v := range list {
		s, isString := v.(string)
		if !isString {
			panic(fmt.Sprintf("a %v aggregation's %s holds a %T, not a string", m["type"], key, v))
		}
		out[i] = s
	}
	return out
}

// bucketField is the field a bucket aggregation groups by. terms() and dh()
// always name one, and the table renames its column by that name.
func bucketField(raw any) string {
	b := agg(raw)
	if b["type"] == "filters" {
		return esFilterColumn
	}
	field, ok := b["field"].(string)
	if !ok {
		panic(fmt.Sprintf("a %v bucket names no field to group by", b["type"]))
	}
	return field
}

// named is one column heading in the order the panel wants it.
type named struct{ From, To string }

// esTbl is an aggregation table: `names` maps each bucket field and, in order,
// each metric column to the column the panel wants.
func esTbl(m string, buckets, metrics []any, names []named, where []string, extra ...any) (targets []Target, tf []any) {
	var cols []string
	for _, group := range esCols(metrics) {
		cols = append(cols, group...)
	}
	bucketFields := map[string]bool{}
	for _, b := range buckets {
		bucketFields[bucketField(b)] = true
	}
	rename := map[string]any{}
	var rest []named
	for _, n := range names {
		if bucketFields[n.From] {
			rename[n.From] = n.To
		} else {
			rest = append(rest, n)
		}
	}
	for i, c := range cols {
		if i < len(rest) {
			rename[c] = rest[i].To
		}
	}
	tf = []any{map[string]any{"id": "organize", "options": map[string]any{
		"excludeByName": map[string]any{}, "indexByName": map[string]any{},
		"renameByName": rename,
	}}}
	tf = append(tf, extra...)
	return []Target{esq(m, metrics, buckets, "A", where, "")}, tf
}

// esNewest is the newest document of one of the account's snapshots over the
// dashboard range, the row the SQL stores read of it, as a series per field
// of one point, or of none where the range holds no document of it, which a
// stat draws as the words its panel gives a value that is not there. `fields`
// maps each field to the value the panel draws it as, and `extra` is
// transformations to run after that renaming.
//
// The newest document is a top_metrics, and its bucket is one date histogram
// bucket a century wide, esWholeRange, that has to hold a document. A terms
// bucket that has to hold one answers a range with no document in it with no
// field at all, so a stat had no tile to draw and the group read "No data"
// where the SQL stores read a null in each (the 2.6.3 review). Asked for
// its empty buckets instead, a terms bucket or a histogram bucket takes the
// whole panel with it: the datasource reads the first of the newest documents
// without looking, and an empty bucket has none ("index out of range [0] with
// length 0", measured against Grafana 13.2.1). A histogram bucket that has to
// hold a document is the one shape between the two: over a range with nothing
// in it the datasource still answers each field, with no value.
//
// A series is named after its field even where the metric reads one field,
// unlike the column of a table, which esCols names.
func (b *builder) esNewest(m string, fields []named, extra ...any) (targets []Target, tf []any) {
	bucket := b.dh(esWholeRange)
	settings, _ := agg(bucket)["settings"].(map[string]any)
	settings["min_doc_count"] = "1"
	rename := map[string]any{}
	for _, f := range fields {
		rename["Top Metrics "+f.From] = f.To
	}
	tf = append([]any{map[string]any{"id": "organize", "options": map[string]any{
		"excludeByName": map[string]any{}, "indexByName": map[string]any{},
		"renameByName": rename,
	}}}, extra...)
	return []Target{esq(m, []any{b.mNewest(fieldsOf(fields)...)}, []any{bucket}, "A", nil, "")}, tf
}

// esNameOnly is a query that answers a series named `name` with no value in
// it over any range: the tile's name for a value whose own query answers a
// range with no document in it with no field at all, which esSumPerName then
// draws as the words its panel gives a value that is not there.
//
// It asks `like`'s documents for esNewest's one bucket a century wide, and in
// it for a bucket script that answers null, since a count is never below 0.
// Over a range with a document in it the datasource returns no row for a
// bucket whose script answers null, and over one with none there is no bucket
// to return, and either way it answers the series, named by the alias
// (measured against Grafana 13.2.1). The script reads the count because one
// that reads nothing does not compile: Painless cannot make a number of a
// bare null.
func (b *builder) esNameOnly(like Target, ref, name string) Target {
	bucket := b.dh(esWholeRange)
	settings, _ := agg(bucket)["settings"].(map[string]any)
	settings["min_doc_count"] = "1"
	count := agg(b.mCount())
	count["hide"] = true
	never := b.metric("bucket_script", "", map[string]any{"script": "params.n < 0 ? params.n : null"})
	agg(never)["pipelineVariables"] = []any{map[string]any{"name": "n", "pipelineAgg": count["id"]}}
	return Target{Kind: "es", Query: like.Query, Metrics: []any{count, never}, Buckets: []any{bucket}, Ref: ref, Alias: name}
}

// esSumPerName is the transformations that draw one field per name out of
// every frame an Elasticsearch stat's queries answer: the sum of the values
// read under that name, and no value where none was, which the tile draws as
// the words its panel gives a value that is not there.
//
// It is the calculation per value that a stat does not have. A stat reduces
// every value with one calculation, and the sum that adds up the newest
// document of each repository reads a field with no value as 0 (a reducer's
// answer to an empty field is its emptyInputResult, which is 0 for a sum in
// Grafana 13.2.1), so a group that summed some values and read the rest as
// they stood had to add all of them up, and over a range no sweep reached its
// repository count read 0, a median of nothing read 0, and a total with no
// field to draw left the group. Here each field becomes a row of its sum and
// of how many values it holds, and the rows of one name are added up: a
// column of a table, a series per repository, release or alert that
// esLatestSum answers, and the empty series of esNameOnly, which holds none.
// The sum then becomes NaN where the name holds no value, as 0/0 is, and a
// value of null is none, since Grafana 13.2.1 counts a field's values leaving
// nulls out unless the field says otherwise. The rows turn back into one
// field each, in the order their names were first met, each read as its last
// value that is not null, which makes a NaN no value, and the stat reads each
// field as its last value.
//
// A string field would be a row of its own, so a table's bucket columns are
// excluded before this runs.
func esSumPerName() []any {
	const read, value = "Read", "Value"
	// A groupBy names what it aggregates "<field> (<reducer>)".
	const total, count = "Total (sum)", "Count (sum)"
	return []any{
		map[string]any{"id": "reduce", "options": map[string]any{
			"mode": "seriesToRows", "reducers": []any{"sum", "count"},
		}},
		byField(map[string]string{"Total": "sum", "Count": "sum"}),
		binaryField(read, count, "/", count),
		binaryField(value, total, "*", read),
		byField(map[string]string{value: "lastNotNull"}),
		map[string]any{"id": "rowsToFields", "options": map[string]any{}},
	}
}

// byField is a groupBy of the rows the reduce transformation makes, one group
// per name in its Field column, keeping each field `aggregate` names reduced
// by its reducer and dropping the rest.
func byField(aggregate map[string]string) any {
	fields := map[string]any{"Field": map[string]any{"operation": "groupby", "aggregations": []any{}}}
	for field, reducer := range aggregate {
		fields[field] = map[string]any{"operation": "aggregate", "aggregations": []any{reducer}}
	}
	return map[string]any{"id": "groupBy", "options": map[string]any{"fields": fields}}
}

// esRaw is the newest documents as rows. `names` maps document keys, in the
// order the columns should appear, to their headings.
func (b *builder) esRaw(m string, size int, names []named, where []string) (targets []Target, tf []any) {
	include := map[string]any{}
	index := map[string]any{}
	rename := map[string]any{}
	for i, n := range names {
		include[n.From] = true
		index[n.From] = i
		rename[n.From] = n.To
	}
	return []Target{esq(m, []any{b.mRaw(size)}, []any{}, "A", where, "")},
		[]any{map[string]any{"id": "organize", "options": map[string]any{
			"excludeByName": map[string]any{}, "includeByName": include,
			"indexByName": index, "renameByName": rename,
		}}}
}

// groupSum sums a column over the rows that share another, for the snapshots
// that are taken per repository and asked for per something else.
func groupSum(by, value, nameBy, nameValue string) []any {
	return []any{
		map[string]any{"id": "groupBy", "options": map[string]any{"fields": map[string]any{
			by:    map[string]any{"operation": "groupby", "aggregations": []any{}},
			value: map[string]any{"operation": "aggregate", "aggregations": []any{"sum"}},
		}}},
		map[string]any{"id": "organize", "options": map[string]any{
			"excludeByName": map[string]any{}, "indexByName": map[string]any{},
			"renameByName": map[string]any{by: nameBy, value + " (sum)": nameValue},
		}},
	}
}

// sortAsc orders a frame's rows by one column, ascending. A table's own
// `sort` option is descending only, and some panels read in an order of their
// own: a pin by its slot, a flag by its name, and a punch card by its hour,
// whose rows a groupBy hands on in the order it first met each value.
func sortAsc(field string) any { return sortRows(field, false) }

// sortRows is the sortBy transformation over one column.
func sortRows(field string, desc bool) any {
	return map[string]any{"id": "sortBy", "options": map[string]any{
		"fields": map[string]any{},
		"sort":   []any{map[string]any{"field": field, "desc": desc}},
	}}
}

// keepLargest cuts a frame to the n rows with the most of one column, the
// largest first: the ORDER BY ... DESC LIMIT n of a SQL twin, for an
// Elasticsearch table whose terms buckets keep the top values inside each
// bucket above them and never across the whole table.
func keepLargest(field string, n int) []any {
	return []any{
		sortRows(field, true),
		map[string]any{"id": "limit", "options": map[string]any{"limitField": n}},
	}
}

// columnOrder puts a table's columns in the order given, and a column it does
// not name after them, in the order they came. Grafana's organize keys the
// order by the name a column carries when its turn comes, so the names are the
// ones the table draws, after every rename before it. panel() gives every
// Elasticsearch, Prometheus and Graphite table the order of its SQL twin
// through this.
func columnOrder(names ...string) any {
	index := map[string]any{}
	for i, name := range names {
		index[name] = i
	}
	return map[string]any{"id": "organize", "options": map[string]any{
		"excludeByName": map[string]any{}, "indexByName": index,
		"renameByName": map[string]any{},
	}}
}

// selectedColumns is the columns a SQL table selects, in the order it selects
// them: every quoted alias outside a parenthesis, so a subquery's own aliases
// are not taken for the table's, and each name once, since the two halves of
// a UNION select the same columns.
func selectedColumns(sql []Target) []string {
	var out []string
	seen := map[string]bool{}
	for i := range sql {
		q := sql[i].SQL
		depth := 0
		for at := range len(q) {
			switch q[at] {
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth != 0 || !strings.HasPrefix(q[at:], ` AS "`) {
				continue
			}
			name, _, closed := strings.Cut(q[at+len(` AS "`):], `"`)
			if closed && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}

// orderLike is the columns a table draws, `drawn`, in the order the SQL twin
// selects its own, `selected`. A column drawn under a name of its own that is
// the SQL column's name with a word more or a letter less takes that column's
// place: Elasticsearch shows "Amount (cents)" where the SQL divides and says
// Amount, "CVSS v4" beside CVSS, and GitHub's "Issue template" flag where the
// SQL stores count "Issue templates". `at` places a column the SQL does not
// select where the SQL selects the one it names, ahead of that one when the
// table draws it too: the hook a Prometheus row is named by stands where the
// SQL stores draw the endpoint. Any other column the SQL does not select is
// left out, and columnOrder puts it after the others.
func orderLike(selected []string, drawn map[string]bool, at map[string]string) []string {
	variants := slices.Sorted(maps.Keys(drawn))
	var out []string
	for _, column := range selected {
		for _, name := range variants {
			if drawn[name] && at[name] == column {
				out = append(out, name)
				drawn[name] = false
			}
		}
		if drawn[column] {
			out = append(out, column)
		}
		for _, name := range variants {
			if !drawn[name] || slices.Contains(selected, name) || at[name] != "" {
				continue
			}
			if strings.HasPrefix(name, column+" ") || strings.HasPrefix(column, name) {
				out = append(out, name)
				drawn[name] = false
			}
		}
	}
	return out
}

// graphiteRowName is the column a Graphite table names its rows in: what
// gTbl renames the field of the series-to-rows reduction to, one or several
// path nodes. Empty for a table that does not reduce its series to rows.
func graphiteRowName(tf []any) string {
	for _, raw := range tf {
		t, _ := raw.(map[string]any)
		options, _ := t["options"].(map[string]any)
		rename, _ := options["renameByName"].(map[string]any)
		if name, ok := rename["Field"].(string); ok && t["id"] == "organize" {
			return name
		}
	}
	return ""
}

// rowNameAt is the SQL column a Graphite row name stands where, when the SQL
// selects no column of that name: the first the SQL selects of the columns
// its nodes name, so "Repository, number" stands where the SQL stores draw
// Number, ahead of Repository, or the first column when it names none of
// them, as "Pull request" does beside Number.
func rowNameAt(selected []string, name string) string {
	nodes := strings.Split(name, ", ")
	for _, column := range selected {
		for _, node := range nodes {
			if strings.EqualFold(node, column) {
				return column
			}
		}
	}
	if len(selected) == 0 {
		return ""
	}
	return selected[0]
}

// namesGiven is every column name a table's transformations give: what an
// organize renames a column to and what a calculation names its result. An
// Elasticsearch table draws its columns under those, since the response
// parser's own names are renamed or hidden (see
// TestNoElasticsearchNameReachesTheScreenAsTheParserSpellsIt), so these are
// the names its column order can be given in.
func namesGiven(tf []any) map[string]bool {
	out := map[string]bool{}
	for _, raw := range tf {
		t, _ := raw.(map[string]any)
		options, _ := t["options"].(map[string]any)
		rename, _ := options["renameByName"].(map[string]any)
		for _, to := range rename {
			if name, ok := to.(string); ok {
				out[name] = true
			}
		}
		if alias, ok := options["alias"].(string); ok && t["id"] == "calculateField" {
			out[alias] = true
		}
	}
	return out
}

// hideColumns drops columns a table's query returns only to be grouped by: the
// full name an Elasticsearch table buckets on so that two owners' repositories
// of one name are two rows, while the row is named by the short name the other
// stores show. It runs after esTbl's own organize, which leaves a column it
// was not asked to rename under the name the response parser gave it.
func hideColumns(names ...string) any {
	exclude := map[string]any{}
	for _, name := range names {
		exclude[name] = true
	}
	return map[string]any{"id": "organize", "options": map[string]any{
		"excludeByName": exclude, "indexByName": map[string]any{},
		"renameByName": map[string]any{},
	}}
}

// esSnapshotStack is a per-repository snapshot drawn as history: the largest
// reading of each repository in each day, one series per repository, for a
// panel that stacks them (esStacked) so the top of the stack is the account's
// total. gh_repo is written every hour, so a sum over the day counted each
// repository twenty four times and the star curve read 6,900 for an account
// with 288, and a date histogram cannot take the newest reading of each
// repository before adding them; a max per repository per day can, and for a
// count that only climbs it is the newest. Every repository is a bucket, not
// the fifty of esDailyTerms: a repository left out is stars missing from the
// total.
//
// A series per full name, named by the short one, as tmRepo explains.
func (b *builder) esSnapshotStack(m, field string) Target {
	return esq(m, []any{b.mMax(field)}, append(b.tmRepo(500), b.dh()), "A",
		[]string{ESF}, "{{term repo.keyword}}")
}

// esStacked is the panel side of esSnapshotStack: the series stacked, and no
// legend, since fifty repository names under the plot are not what the curve
// is about.
var esStacked = Opts{"stack": true, "legend": "hidden"}

// esLatestSum is the newest value of each repository, and of each value of
// the further tags, as a series named `name`, which esSumPerName adds up: the
// twin of latestSumSQL, the repository filter included. Without the filter
// every tile built on this read the whole store, whatever the picker held. A
// repository is a bucket by its full name, since two owners' repositories of
// one name bucketed by the short one were one, read at whichever of the two
// had the newer document.
//
// The newest document is esNewest's top_metrics in one date histogram bucket
// a century wide, under the terms buckets, which makes a series of each item
// that the alias names. A top_metrics right under the terms answered a table,
// whose column is "Top Metrics" whatever the query and whatever its alias, so
// a panel that asks two of them, the artifact storage and the cache or the
// two kinds of alert, had no way to tell them apart before adding each up
// (measured against Grafana 13.2.1). The bucket has to hold a document, since
// the datasource fails outright on a newest-document aggregation over a
// bucket with nothing in it (a 500, "An error occurred within the plugin",
// for the whole panel), so over a range with no document in it this answers
// nothing at all, and the panel asks esNameOnly for the name beside it.
func (b *builder) esLatestSum(ref, name, m, field string, by ...string) Target {
	// The metric before the buckets, because the ids are handed out in the
	// order they are asked for and a panel's targets are compared as text.
	metrics := []any{b.mNewest(field)}
	buckets := []any{b.tm("full_name", 500)}
	for _, tag := range by {
		buckets = append(buckets, b.tm(tag, 500))
	}
	newest := b.dh(esWholeRange)
	settings, _ := agg(newest)["settings"].(map[string]any)
	settings["min_doc_count"] = "1"
	return esq(m, metrics, append(buckets, newest), ref, []string{ESF}, name)
}

// esLatestSumWhere is esLatestSum over the documents a query string keeps,
// for a snapshot whose series are one tag of a wider index.
func (b *builder) esLatestSumWhere(ref, name, m, field, where string) Target {
	t := b.esLatestSum(ref, name, m, field)
	t.Query = lq(m, ESF, where)
	return t
}

// esNamedTotal is one value of a stat that esSumPerName draws, over the
// dashboard range, as a series named `name`. A count is taken in
// esOverRange's one date histogram bucket a century wide rather than in the
// terms bucket esOverRange takes it in, which answers a table whose column
// is named after the metric and not the alias: the century bucket is there
// whether or not a document falls in it, and its count is 0 over nothing, as
// COUNT(*) is (measured against Grafana 13.2.1, a count and a cardinality
// both). Anything else is esOverRange's own, null over nothing, which
// esSumPerName reads as no value.
func (b *builder) esNamedTotal(ref, name, m string, met any, where ...string) Target {
	if answersNothingAsSQL[fmt.Sprint(agg(met)["type"])] {
		return esq(m, []any{met}, []any{b.dh(esWholeRange)}, ref, where, name)
	}
	t := b.esOverRange(m, met, where...)[0]
	t.Ref, t.Alias = ref, name
	return t
}

// esOverRange is one value of an Elasticsearch stat over the dashboard range,
// answering a range with nothing in it the way the SQL stores do: 0 for a
// count, and no value for anything else, which the tile draws as the words
// its panel gives a value that is not there. It is for a stat that reads the
// last value of each field; one that adds its values up reads no value as 0,
// and esSumPerName is how a group adds some of its values up.
//
// A count asks its terms bucket for the empty buckets as well, which
// answersNothingAsSQL explains. Anything else is taken over one date
// histogram bucket a century wide, which the datasource returns whether or
// not a document falls in it: measured against the Elasticsearch datasource
// of Grafana 13.2.1, a median or an average of that bucket with no document in
// it reads null, where a terms bucket reads the median of nothing as 0 and is
// not returned at all when it has to hold a document. A sum of nothing is 0 in
// Elasticsearch whichever bucket it is taken in, so a sum is asked beside a
// count, both hidden, and a bucket script keeps it only where the count is not
// 0: a script that answers null leaves the bucket without a value, the
// datasource returns no row for it, and a stat reads no row as no value.
func (b *builder) esOverRange(m string, met any, where ...string) []Target {
	switch agg(met)["type"] {
	case "count", "cardinality":
		return b.esTotal(m, met, where...)
	case "sum":
		sum, count := agg(met), agg(b.mCount())
		sum["hide"], count["hide"] = true, true
		guarded := b.metric("bucket_script", "", map[string]any{
			"script": "params.n > 0 ? params.s : null",
		})
		agg(guarded)["pipelineVariables"] = []any{
			map[string]any{"name": "s", "pipelineAgg": sum["id"]},
			map[string]any{"name": "n", "pipelineAgg": count["id"]},
		}
		return []Target{esq(m, []any{sum, count, guarded}, []any{b.dh(esWholeRange)}, "A", where, "")}
	}
	return []Target{esq(m, []any{met}, []any{b.dh(esWholeRange)}, "A", where, "")}
}

// esWholeRange is a date histogram interval no dashboard range reaches across
// the edge of: buckets are counted from 1970, so the first one ends in 2069.
const esWholeRange = "36500d"

func (b *builder) esTotal(m string, met any, where ...string) []Target {
	bucket := b.one()
	if answersNothingAsSQL[fmt.Sprint(agg(met)["type"])] {
		settings, _ := agg(bucket)["settings"].(map[string]any)
		settings["min_doc_count"] = "0"
	}
	return []Target{esq(m, []any{met}, []any{bucket}, "A", where, "")}
}

// answersNothingAsSQL is every metric an empty bucket answers the way the SQL
// stores answer no rows, 0, as COUNT(*) does, under whichever reduction the
// stat applies.
//
// A terms bucket keeps no term without a document in it, so a total over
// nothing returned no frame and its tile was not drawn at all: comparing what
// the five stores draw, "Issues closed" and "Undecided runs" read 0 in the
// others and were missing from Elasticsearch. Asked for its empty buckets as
// well, it returns some term of the index with no document under it, and a
// count reads 0. The rest cannot be asked the same way, measured against
// grafana-elasticsearch-datasource in Grafana 13.2.1: the plugin reads the
// percentile of an empty bucket as 0 and a sum of nothing is 0 where SQL's
// SUM is null. esOverRange asks those over a bucket that answers null.
var answersNothingAsSQL = map[string]bool{"count": true, "cardinality": true}

// binaryField is a column computed from two others of the same row, which is
// how an Elasticsearch table derives what a SQL statement selects as an
// expression over its aggregates.
func binaryField(alias, left, operator, right string) any {
	return map[string]any{"id": "calculateField", "options": map[string]any{
		"mode": "binary", "alias": alias,
		"binary": map[string]any{"left": left, "operator": operator, "right": right},
	}}
}

// orZero is a column holding another's value, and 0 where that one has none:
// a sum over the row of that one column, which Grafana's standard calculations
// take skipping every value that == null, undefined as well as null. It is
// how a value a merge left out of a row, which the arithmetic of a calculation
// reads as NaN, enters it as the 0 the SQL stores add up for nothing.
func orZero(alias, field string) any {
	return map[string]any{"id": "calculateField", "options": map[string]any{
		"mode": "reduceRow", "alias": alias,
		"reduce": map[string]any{"include": []any{field}, "reducer": "sum"},
	}}
}

// keepsValue keeps the rows whose `field` holds a value, for a table that
// merges two queries and draws only the rows the first one answered.
func keepsValue(field string) any {
	return map[string]any{"id": "filterByValue", "options": map[string]any{
		"type": "include", "match": "any",
		"filters": []any{map[string]any{
			"fieldName": field,
			"config":    map[string]any{"id": "isNotNull", "options": map[string]any{}},
		}},
	}}
}

// keepsAnyValue keeps the rows in which any of the fields named holds a
// value, frame by frame: a field a frame does not have matches nothing in it,
// so each frame of a chart is kept to the rows its own series holds a value
// in.
func keepsAnyValue(fields ...string) any {
	filters := make([]any, len(fields))
	for i, field := range fields {
		filters[i] = map[string]any{
			"fieldName": field,
			"config":    map[string]any{"id": "isNotNull", "options": map[string]any{}},
		}
	}
	return map[string]any{"id": "filterByValue", "options": map[string]any{
		"type": "include", "match": "any", "filters": filters,
	}}
}

// aboveZero keeps the rows whose `field` is more than 0, which is what the
// SQL stores' WHERE says of a table they only list what has any of.
func aboveZero(field string) any {
	return map[string]any{"id": "filterByValue", "options": map[string]any{
		"type": "include", "match": "any",
		"filters": []any{map[string]any{
			"fieldName": field,
			"config":    map[string]any{"id": "greater", "options": map[string]any{"value": 0}},
		}},
	}}
}

func (b *builder) esDaily(m string, met any, by, span string, where []string, ref string) Target {
	var buckets []any
	switch by {
	case "":
	case "repo":
		buckets = b.tmRepo(esDailyTerms)
	case reviewerName.field:
		buckets = append(buckets, b.tmLogin(by, esDailyTerms))
	default:
		buckets = append(buckets, b.tm(by, esDailyTerms))
	}
	if span == "" {
		span = "1d"
	}
	buckets = append(buckets, b.dh(span))
	alias := ""
	if by != "" {
		alias = fmt.Sprintf("{{term %s.keyword}}", by)
	}
	if ref == "" {
		ref = "A"
	}
	return esq(m, []any{met}, buckets, ref, where, alias)
}
