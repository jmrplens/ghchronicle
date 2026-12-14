package dashboards

import (
	"fmt"
	"strings"
)

// ── SQL helpers ─────────────────────────────────────────────────────────────

// timeBin is the bucket every dated timeseries groups by. $__dateBin is the
// InfluxDB plugin's own macro: it expands to a date_bin over the interval
// Grafana computed for the panel from the range, the panel's `interval` floor
// and its `maxDataPoints` (see binned in panels.go), so two years draw as
// weeks where a fixed one-day bin drew 730 bars of one pixel. A literal
// `${__interval_ms}` in the SQL is not an alternative: the browser would
// substitute it, but /api/ds/query, which is what the checkers and the
// containerised suite post to, leaves it as text and InfluxDB rejects the
// interval (measured). toPG translates the macro for PostgreSQL.
const timeBin = "$__dateBin(time) AS time"

// The panel options that pair with timeBin: the floor the interval cannot go
// under, which is the resolution the rows were written at.
var (
	dayBins  = Opts{"interval": "1d"}
	hourBins = Opts{"interval": "1h"}
)

// topSeries is a stacked sum per bucket kept to the biggest values of one
// tag over the range, the rest folded into one series called `other`. A stack
// with a series per repository put thirty names in the legend and hid the
// busiest one under the panel's edge; eight names and a remainder is what a
// reader can tell apart. The ranking is over the same rows the stack sums,
// so the eight are the eight biggest in the range shown, not in all time.
//
// The rank is a window over the bucketed aggregate rather than a join back to
// the table: the shared repository filter names `repo` unqualified, and a
// self-join makes that reference ambiguous. The tag breaks the tie so that
// two equal totals still make two ranks and the cut stays where it is set.
// HAVING drops the buckets a series had nothing in, so a stacked bar of
// zeros is not a legend entry.
func topSeries(table, tag, field, alias, where string) string {
	return fmt.Sprintf("SELECT time, CASE WHEN rk <= %d THEN %s ELSE 'other' END AS series,"+
		" SUM(v) AS %s FROM (SELECT time, %s, v, DENSE_RANK() OVER (ORDER BY total DESC, %s) AS rk"+
		" FROM (SELECT %s, %s, SUM(%s) AS v, SUM(SUM(%s)) OVER (PARTITION BY %s) AS total"+
		" FROM %s WHERE $__timeFilter(time) AND %s GROUP BY 1, 2) y) x"+
		" GROUP BY 1, 2 HAVING SUM(v) > 0 ORDER BY 1",
		topSeriesKept, tag, alias, tag, tag, timeBin, tag, field, field, tag, table, where)
}

// topRepoSeries is topSeries with a series per repository: each summed,
// ranked and kept by its full name, and named by repoNameSQL. With `repo` as
// the tag, two owners' repositories of one name were one series and one rank,
// their days added together. The name is taken a level below the buckets,
// over the rows themselves, because a window is not something a statement can
// group by. `field` is 1 for a panel that counts rows.
func topRepoSeries(table, field, alias, where string) string {
	cols := "time, full_name, " + repoNameSQL + " AS name"
	if field != "1" {
		cols += ", " + field
	}
	return fmt.Sprintf("SELECT time, CASE WHEN rk <= %d THEN name ELSE 'other' END AS series,"+
		" SUM(v) AS %s FROM (SELECT time, name, v,"+
		" DENSE_RANK() OVER (ORDER BY total DESC, full_name) AS rk"+
		" FROM (SELECT %s, full_name, name, SUM(%s) AS v, SUM(SUM(%s)) OVER (PARTITION BY full_name) AS total"+
		" FROM (SELECT %s FROM %s WHERE $__timeFilter(time) AND %s) n GROUP BY 1, 2, 3) y) x"+
		" GROUP BY 1, 2 HAVING SUM(v) > 0 ORDER BY 1",
		topSeriesKept, alias, timeBin, field, field, cols, table, where)
}

// topSeriesKept is how many series a stacked panel names before folding the
// rest: eight names and a remainder is what a legend a phone wide can show.
const topSeriesKept = 8

// repoNameSQL names a repository where the name is what tells two series or
// two bars apart: by its short name, and by its full name when two owners'
// repositories among the rows share the short one. A series is named by a
// string, so two of one name are one series in the SQL stores, and a bar
// chart that folds its tail into `other` groups by the label it draws. The
// short name is what every other chart and table on the page shows, and an
// account with no such pair never sees a full name here; one with alice/x
// and acme/x sees the two.
const repoNameSQL = "CASE WHEN MIN(full_name) OVER (PARTITION BY repo) =" +
	" MAX(full_name) OVER (PARTITION BY repo) THEN repo ELSE full_name END"

// agoSQL is a timestamp column less a column of seconds, which is how a row
// dated when it was last seen gives the day it was opened. DataFusion refuses
// an integer times an interval, so the seconds are cast to a duration; toPG
// writes the PostgreSQL form.
func agoSQL(ts, seconds string) string {
	return fmt.Sprintf("%s - arrow_cast(%s * 1000000000, 'Duration(Nanosecond)')", ts, seconds)
}

// laterSQL is a timestamp column plus a column of seconds, the other way
// round: an alert dated when it was raised gives the instant it was resolved.
// The 2.11.0 design compared the epoch instead,
// CAST(date_part('epoch', time) AS BIGINT) + seconds against the range's
// epoch bounds, since DataFusion refuses Int64 * INTERVAL. This is agoSQL's
// cast, which DataFusion takes: one form for both directions, which toPG
// already rewrites as seconds * INTERVAL '1 second', and which keeps the
// comparison with $__timeFrom() and $__timeTo() a comparison of timestamps,
// as every other range in these dashboards is. Measured on production's
// InfluxDB 3 on 2026-12-08: 33 resolutions in thirty days from 406 resolved
// Dependabot alerts, seconds_to_resolve an Int64, in 0.03 to 0.06 s.
func laterSQL(ts, seconds string) string {
	return fmt.Sprintf("%s + arrow_cast(%s * 1000000000, 'Duration(Nanosecond)')", ts, seconds)
}

// otherRows folds a ranked list into its first n rows and one row named
// `other` holding the sum of the rest, which is what keeps a bar chart of
// twenty two repositories readable. `ranked` is a statement whose columns are
// the label, the value and `rn`, the row's rank by that value; the two column
// names are what the panel calls them. `other` sorts last because it takes
// the smallest rank of what it folded, which is n+1; the rank is carried out
// of the grouping as its own column and dropped by the outer select, since
// DataFusion will not order by an aggregate the projection has not kept.
func otherRows(ranked, label, value string, n int) string {
	return fmt.Sprintf(`SELECT "%s", "%s" FROM (SELECT CASE WHEN rn <= %d THEN "%s" ELSE 'other' END AS "%s",`+
		` SUM("%s") AS "%s", MIN(rn) AS o FROM (%s) z GROUP BY 1) w ORDER BY o`,
		label, value, n, label, label, value, value, ranked)
}

// latestPerRepo is the most recent row of each repository inside the selected
// range.
//
// gh_repo is a snapshot rewritten every sweep, so summing it directly would
// count each repository once per sweep. This keeps one row each.
func latestPerRepo(fields []string) string {
	return latestPerRepoWithin(fields, "$__timeFilter(time)")
}

// latestPerRepoWithin is the same with the window named, for the one caller
// that must not take the page's: see repoFlagsJoin.
func latestPerRepoWithin(fields []string, window string) string {
	return latestRowOf("gh_repo", fields, window, RF)
}

// latestRowOf is the most recent row of each repository in a snapshot table,
// for a table other than gh_repo or a filter other than RF. Partitioned by
// the repository alone, so a repository whose tags changed, archived or made
// public, is still one row: the newest. The repository is its full name, so
// two owners' repositories of one name are two rows, and each row carries
// both names, the short one for a table to show.
func latestRowOf(table string, fields []string, window, filter string) string {
	return fmt.Sprintf("SELECT repo, full_name, %s FROM ("+
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn"+
		" FROM %s WHERE %s AND %s) x WHERE rn = 1",
		strings.Join(fields, ", "), table, window, filter)
}

// liveOrArchived is the newest row of each repository, a live one's out of
// gh_repo and an archived one's out of gh_repo_total, for the Overview's stars
// and forks: see there for why the two tables and why full_name. A repository
// in both, one archived inside the range, is still one row, whichever of the
// two is newer.
func liveOrArchived(fields []string) string {
	cols := strings.Join(fields, ", ")
	from := func(table, archived, filter string) string {
		return fmt.Sprintf("SELECT time, full_name, %s FROM %s"+
			" WHERE $__timeFilter(time) AND archived = '%s' AND %s", cols, table, archived, filter)
	}
	return fmt.Sprintf("SELECT full_name, %s FROM ("+
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn"+
		" FROM (%s UNION ALL %s) u) x WHERE rn = 1",
		cols, from("gh_repo", "false", RF), from("gh_repo_total", "true", RFA))
}

// latestSumSQL is the sum of a snapshot field over the newest row of each
// series: each repository by its full name, and within it each value of the
// tags `by` names, the twin of esLatestSum. Partitioned by the short name, two
// owners' repositories of one name were one series, and the newer reading of
// either hid the other's from the sum.
func latestSumSQL(table, field string, by ...string) string {
	return fmt.Sprintf("SELECT SUM(%s) AS value FROM (SELECT %s,"+
		" ROW_NUMBER() OVER (PARTITION BY %s ORDER BY time DESC) AS rn"+
		" FROM %s WHERE $__timeFilter(time) AND %s) x WHERE rn = 1",
		field, field, strings.Join(append([]string{"full_name"}, by...), ", "), table, RF)
}

// latestSumWhereSQL is latestSumSQL over the rows a condition keeps, for a
// snapshot whose series are one tag of a wider table: the newest row of each
// repository among them, added up.
func latestSumWhereSQL(table, field, where string) string {
	return fmt.Sprintf("SELECT SUM(%s) AS value FROM (SELECT %s,"+
		" ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn"+
		" FROM %s WHERE $__timeFilter(time) AND %s AND %s) x WHERE rn = 1",
		field, field, table, RF, where)
}

// jobLogSelector is the stream the Loki sink writes the job logs to: its
// default `job` label and the kind lokiEvents gives gh_job_log.
const jobLogSelector = `{job="ghchronicle", kind="job_log"}`

// The one thing an exported dashboard cannot show. Job logs are text, so the
// InfluxDB sink excludes them by default and they go to a log store instead;
// a dashboard bound to one datasource cannot query two, and an importer may
// have no Loki. A dashboard built with one (Render's `logs`, the -loki flag
// of cmd/publish_dashboard) draws the lines in this panel's place.
const logNote = `### Failed job output

The last lines of every job that failed are collected too, but they are text
rather than measurements, so they go to a log store rather than here. With the
Loki sink enabled, this is the query:

` + "```" + `
` + jobLogSelector + ` |= "error"
` + "```" + `

Set ` + "`every.families.joblogs`" + ` to switch the collection on. GitHub deletes job
logs after the repository's retention period, ninety days by default, and
answers 410 afterwards, so an older log cannot be backfilled: what exists is
what was captured while it was there.

Published to a Grafana that has a Loki datasource, with
` + "`cmd/publish_dashboard -loki <datasource-uid>`" + `, this panel shows those lines
instead of this note.
`

// ── The repository's own flags ──────────────────────────────────────────────

// repoFlagsJoin hangs `fork` and `archived` on a table of something else,
// under the alias `f`, matched on the repository's full name. `on` is the
// alias of the outer query's table, whose full_name is matched: by the short
// name, alice/x's flags were hung on acme/x's rows as well, and an archived
// one of the two hid the other's.
//
// Only gh_repo carries either: both are tags there and no other measurement
// has them at all. Reading them costs a join, which is why the panels that
// need them are the two SQL dashboards and why the other three say instead
// that they cannot.
//
// What they are for: with 59 repositories in the picker, 17 of them archived
// and 22 of them forks of other people's projects, every "oldest", "stalest"
// and "never" sort on the page was won by something nothing can be done to. A
// workflow declared in an archived repository cannot run, by definition; a
// pull request in one cannot be merged; a branch of a fork is upstream's
// history and not the account's. Measured on 2026-09-17: the eight oldest open
// pull requests were dependabot's in two archived repositories, every workflow
// in "Workflows idle in the range" was in an archived one, and 1,083 of
// the 1,208 branches in "Stale branches" were a fork's.
// The lookup takes the picker's own window and never the page's range, which
// is the whole difference between a fix and a fix that switches itself off.
// gh_repo is a snapshot, so a repository's flags are only knowable where a
// sweep landed: on a range holding none the join matches nothing, COALESCE
// reads every missing flag as "not flagged", and all four panels quietly
// revert to listing what nobody can act on. That is not a corner: measured on
// the production store on 2026-09-17, gh_repo held 59 rows at exactly one
// timestamp, so every range that did not contain the last sweep had no flags
// at all, and which ranges those are moves with the clock.
//
// It read wholeHistory until 2.11.0, as the scan was free then: one parquet
// file and 59 rows. It is not: gh_repo is written at every sweep, 1,954 ten
// minute partitions by 2026-12-09 and twenty-four more a day, past Core's
// default file limit of 432 at eighteen days and at the forty thousand in
// about four years, when all four lists would have failed whole. The picker's
// seven days lose nothing those lists can show: each filters on RF, which
// lets through only the repositories the picker lists, each of them one with
// a gh_repo row inside that window, and the newest flags of a repository are
// in its newest row. The one repository RF lets through without such a row is
// another owner's of the same short name that nothing collects any more, let
// through by that short name alone, and its rows are listed unflagged.
func repoFlagsJoin(on string) string {
	return " LEFT JOIN (" +
		latestPerRepoWithin([]string{"fork", "archived"}, pickerWindow) +
		") f ON f.full_name = " + on + ".full_name"
}

// The predicates that go with it.
//
// A LEFT JOIN answers NULL where the repository has no gh_repo row inside the
// range, and a PostgreSQL tag column is the empty string where nothing was
// written. Both read as "not flagged" here rather than as a row to drop: a
// row whose repository is unknown is not one the reader can be told to ignore.
const (
	notArchived = "COALESCE(f.archived, 'false') <> 'true'"
	notAFork    = "COALESCE(f.fork, 'false') <> 'true'"
)
