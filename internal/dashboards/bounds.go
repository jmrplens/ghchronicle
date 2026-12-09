package dashboards

import "strings"

// Panels whose range is their own, and why.
//
// Grafana's range picker moves the whole page, which is right for a
// measurement that accumulates and wrong for two kinds of panel. One kind
// cannot be answered at all past a point: InfluxDB 3 Core refuses a query
// that would open more than forty thousand Parquet files, and gh_commit,
// which tags every row with its own sha and is partitioned into ten minute
// slots, holds 191,606 files for 445,765 rows. Measured on 2026-09-14 against
// the production database: 270 days of it opens 39,256 files and answers,
// 300 days is refused, and the reader sees "No data" rather than the error.
// The other kind is a measurement GitHub itself keeps for days, drawn on a
// canvas of years as a one pixel stripe at the right edge.
//
// The fix is the panel's own timeFrom, and the description says what the
// badge in the header only hints at.
//
// The second kind turned out not to exist. The review of 2026-09-14 read the
// event feed, the webhook deliveries and the notifications as permanently
// short and proposed pinning them; measured against the store, each one grows
// from the day it was first collected (gh_event holds 1 point on 2026-09-03,
// 162 on 2026-09-11 and 366 on 2026-09-12), so a window pinned today would
// throw away real history in a month. What is short is the backfill: these
// three cannot be walked back past what GitHub still serves, and the panels
// already say so.

const (
	// commitWindow is the range every gh_commit panel is pinned to. Ninety
	// days opens 14,485 files, a third of the limit, so the section still
	// answers after another full backfill roughly doubles the count; a
	// hundred and eighty days would be 28,627 and would not. Loaded into
	// 3.12.3 Core on 2026-12-09 in time order, production's ninety days were
	// 4,258 files, and 4,270 written a repository at a time as a checkpointed
	// backfill writes them: past Core's default limit of 432, so the six
	// gh_commit panels need it raised there.
	commitWindow = "90d"
)

// wholeHistory is the window a panel carries when its subject is the whole of
// a measurement rather than the page's range: every repository ever created,
// the oldest alert still open, a sponsorship made in 2021. Thirty years is
// longer than GitHub has existed, so it means "all of it", and it is written
// once here rather than at each call site because it is the same shape that
// emptied the Code section when gh_commit outgrew the file limit.
//
// It is a bound the planner can use, which is what keeps it honest: measured
// on 2026-09-14 against the production database, a count over gh_commit with
// this window is refused while the same count over ninety days answers, so
// now() minus an interval is folded before the files are counted. What it
// bounds is everything, so the protection is in the size of the tables behind
// it. Each panel is on the list in bounds_test.go with the reason a narrower
// window would change its answer and the size of what it reads.
//
// Production has run InfluxDB 3 Enterprise since, whose storage keeps files
// per day across tables and answers system.parquet_files with no row, so on
// 2026-12-09 production's rows were loaded into an InfluxDB 3.12.3 Core and
// its files counted there. Core files a table by ten minute partition and
// leaves one file in a partition for each snapshot that rewrites it, whatever
// the rows: three writes inside one snapshot left one file, and an identical
// rewrite of every row added a file to every partition, as a changed one did.
// So a table written in time order holds one file per partition with rows,
// its floor, and grows by its rewrites and not by its rows, which is why the
// ledger sends a row again only when a field changed. Each panel's own query
// under EXPLAIN ANALYZE opened what its table holds: 961 files across the
// thirteen tables behind the fourteen panels, 2 to 249 a table, the most
// gh_policy_file's 249 and the two alert tables' 183 and 87, which Oldest open
// alerts reads in two scans, and 36 between the three advisory tables 2.11.0
// added; every one answered in 0.37 s at most, and on Enterprise in 0.40 to
// 0.57 s. Core counts its limit per table scan, not per query: Commits behind
// a red branch read 4,258, 9,356 and 8,096 files under a limit of 10,000.
//
// repoFlagsJoin read gh_repo on this window too until 2.11.0, and it was the
// largest reader, not a panel: gh_repo is stamped at every sweep, so it grows
// with the clock and not with the account, 89,599 rows in 1,954 partitions on
// 2026-12-09, twenty-four a day since 2026-09-17, which would have reached the
// 40,000 in about four years and was past Core's default of 432 at eighteen
// days. It reads the picker's seven days now: see there.
const wholeHistory = "time > now() - INTERVAL '30 years'"

// esWholeHistory is the same window for Elasticsearch, whose every query the
// dashboard range bounds: the datasource filters on the panel's range before
// anything a query says, so a panel there reads everything only by keeping a
// range of its own, the panel option Grafana sends in place of the page's.
// Thirty years, as above, and the header says so. Only a panel whose rows are
// few enough to read whole carries it, the advisory tables.
const esWholeHistory = "30y"

// The sentence each bounded panel carries, so the badge in the header is
// explained rather than merely noticed.
const (
	commitBound = "This panel keeps its own range of ninety days whatever the page is set to. " +
		"Every commit is a row of its own in the store, and at about ten months of them " +
		"the query is refused for opening too many files, which the reader would see as " +
		"an empty panel rather than as an error."
)

// bounded is the option that pins a panel to the commit window. It is the
// only window there is today; the next measurement to outgrow the file limit
// gets its own constant beside commitWindow and its own helper here.
func bounded() Opts { return Opts{"time_from": commitWindow} }

// forksIncluded is what a panel says when its subject reads as the account's
// own work and its numbers are not. The repository variable is built from
// gh_repo, which does not distinguish a fork from a repository the account
// wrote, and after the backfill of 2026-09 the picker holds 57 repositories:
// 18 of the account's own that are live, 17 archived and 22 forks. Measured
// over the ninety days to 2026-09-14, 48,859 commits reached these panels and
// 3,132 of them, 6.4%, were to a repository the account owns; 35,738 were to
// one fork of a Microsoft repository. Only gh_repo carries the fork and
// archived tags, so a panel over any other measurement cannot filter on them
// in Prometheus or Graphite, which have no join. Saying it is what every
// store can do.
//
// Saying it is not all the two SQL stores can do, and where the panel is a
// list of what to do next rather than a count they join gh_repo and leave the
// unactionable rows out instead: see repoFlagsJoin. This sentence stays on the
// panels that count, where leaving rows out would be answering a different
// question from the one the title asks.
//
// What the picker holds is what the sweeps collect, so the sentence names the
// settings and not a number: with include_forks and include_archived off, the
// default, it lists neither kind, and it lists the archived ones for a while
// after a backfill, which walks them whatever the setting says. How long
// depends on the store: seven days of gh_repo in the SQL stores, the range in
// Elasticsearch and Prometheus, and as long as the path exists in Graphite.
const forksIncluded = "The repository picker holds the repositories the sweeps collect: " +
	"forks too when `include_forks` is on, and archived ones when `include_archived` is on " +
	"and for a while after a backfill, which collects them either way. A count here is " +
	"over every repository the picker holds until it is narrowed."

// archivedLeftOut is what a list of what to do next says where it leaves the
// archived repositories out. A pull request in one cannot be merged, an issue
// in one cannot be worked on and a workflow in one cannot run: GitHub refuses
// all three until the repository is unarchived. The rows are not gone from the
// dashboard, they are in the panels that count and in "Repositories archived".
const archivedLeftOut = "Archived repositories are left out, since nothing in one can be " +
	"merged, closed or run until it is unarchived; narrowing the picker to one shows an " +
	"empty table here rather than rows nobody can act on."

// noRepoFlagsHere is what a store says in place of leaving them out. It is on
// the Prometheus, Graphite and Elasticsearch side of every panel whose two SQL
// twins filter on the flags, so the same title does not promise the same list
// in five dashboards.
const noRepoFlagsHere = "Only gh_repo carries the fork and archived flags and this store " +
	"cannot join one measurement to another, so the rows the SQL dashboards leave out " +
	"are listed here."

// bucketFollowsRange is what a dated chart says instead of "per day" in its
// title.
//
// Every one of them groups by $__dateBin, which is the plugin's own macro for
// the interval Grafana computed from the range, the panel's interval floor
// and its maxDataPoints. That is the right behavior: a fixed one-day bin
// drew two years as 730 bars of one pixel. The titles did not follow it.
// Measured on 2026-09-14 over five years, "Runs per day by outcome" peaked at
// 6.3K where the busiest single day in the store holds 1,232 runs and the
// median day holds 44: the bar was a week, aligned to the epoch by
// date_bin(INTERVAL '7 days', time), under a title that said day. Thirteen
// panels said it. The bucket is not the thing to change, so the titles are.
//
// panel() finishes the sentence with the rule the panel's own floor gives,
// bucketRule, since the thirty-three charts that carry it have floors of a
// day, an hour and five minutes. It said "a day over a month, a week over a
// year" on every one of them, and neither held: over a month an hour's floor
// draws six hours, and a year over a hundred is 3.65 days, which Grafana
// rounds to a day; a week takes a range of seven hundred days.
const bucketFollowsRange = "One bar is one bucket, and the bucket widens with the range."

// bucketRule is how wide a bucket is for the floor a chart names, stated as
// Grafana computes it: the range over the panel's maxDataPoints, a hundred
// (see binned), rounded by roundInterval, and never under the floor. The
// examples are what that table rounds to (internal/grafana/intervals.go
// reproduces it).
var bucketRule = map[string]string{
	"1d": "a hundredth of it, rounded as Grafana rounds an interval and never under a day, " +
		"which is a day up to a range of seven hundred days and a week from there",
	"1h": "a hundredth of it, rounded as Grafana rounds an interval and never under an hour, " +
		"which is six hours over a month and a day over a year",
	"5m": "a hundredth of it, rounded as Grafana rounds an interval and never under five " +
		"minutes, which is fifteen minutes over a day and six hours over a month",
}

// bucketSentence is bucketFollowsRange finished for one panel: a point rather
// than a bar on a chart of lines, and the rule of its floor.
func bucketSentence(title string, o Opts) string {
	floor := optString(o, "interval", "")
	rule, ok := bucketRule[floor]
	if !ok {
		panic(title + ": a chart whose bucket follows the range names no floor it has a rule for: " + floor)
	}
	sentence := strings.TrimSuffix(bucketFollowsRange, ".") + ": " + rule + "."
	if !optBool(o, "bars", false) {
		sentence = strings.Replace(sentence, "One bar is", "One point is", 1)
	}
	return sentence
}

// estimatedInInfluxDB is what a chart that draws a percentile other than the
// median says of it. Every median is exact in both SQL stores (see pgMedian).
// No other percentile can be in InfluxDB without leaving InfluxDB 3 Core 3.4
// to 3.8 behind, the releases before 3.9.0 the dashboard answers on (3.4 is
// its oldest: see runsRead and sqlReserved), since those versions refuse
// DataFusion's exact percentile_cont, so the InfluxDB SQL keeps the estimate and the panel says
// that it is one: the same estimate read 52 s for a median whose exact value
// was 47.5 s.
func estimatedInInfluxDB(which string) string {
	return "In InfluxDB the " + which + " is an estimate (approx_percentile_cont, a t-digest), " +
		"since InfluxDB 3 Core has no exact percentile before 3.9.0, so it can read " +
		"differently from the exact one PostgreSQL draws; the median is exact in both."
}
