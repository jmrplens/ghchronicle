package dashboards

import (
	"fmt"
	"maps"
	"slices"
)

// ── Pull requests and issues ────────────────────────────────────────────────

// The measurement this section is mostly about, and the ways its panels
// address it: the path with the state pinned to merged, the path with any
// state, and the Prometheus and Lucene filters for a merged pull request.
// Both halves of the section need all four.
const pr = "gh_pull_request"

// flowMergedFilter is that same "merged" as Elasticsearch takes it, spelled
// beside a different set of filters by each panel that asks for it.
const flowMergedFilter = "state:MERGED"

func mergedPath(field string) string { return rp(pr, field, "state", "MERGED") }

func anyPath(field string) string { return rp(pr, field) }

var (
	promMerged = `state="MERGED",` + PF
	esMerged   = []string{flowMergedFilter, ESF, esIdentified}
)

// stateWord is the legend a per-day panel gives each state of a pull request
// or an issue: a word rather than the tag's MERGED, and "open that day" for
// the daily rows an open one writes, which count a state and not an event.
const stateWord = "CASE WHEN state = 'MERGED' THEN 'Merged' WHEN state = 'CLOSED' THEN 'Closed'" +
	" ELSE 'Open that day' END"

// stateOverrides draws those three the way each is meant: the two events as
// stacked bars in the colors the words carry, the open count as a line on its
// own, outside the stack. They match the words the SQL spells, which the
// other three stores give their series through stateWords, so they hold in
// every store.
var stateOverrides = []any{
	colorOf("Merged", "purple"),
	colorOf("Closed", "red"),
	override("Open that day", []any{
		map[string]any{"id": "custom.drawStyle", "value": "line"},
		map[string]any{"id": "custom.stacking", "value": map[string]any{"mode": "none", "group": "A"}},
		map[string]any{"id": "custom.fillOpacity", "value": 0},
		map[string]any{"id": "color", "value": map[string]any{"mode": "fixed", "fixedColor": "orange"}},
	}),
}

// stateWords names the series of the three stores that split on the `state`
// tag itself, and draw its value, with the words stateWord spells in SQL.
// Graphite's path node, Elasticsearch's terms bucket and Prometheus's label
// all read MERGED, CLOSED and OPEN, so the legends were the tag's and the
// colors and the line of stateOverrides, matched by the words, missed them:
// measured on the 2.6.1 review, the merged bar was yellow in Graphite and
// the open count stacked on it.
var stateWords = seriesWords(map[string]string{
	"MERGED": "Merged", "CLOSED": "Closed", "OPEN": "Open that day",
})

// botWords is stateWords for the `bot` tag of a review thread, which the SQL
// spells Bot and Human and the other three stores drew as true and false.
var botWords = seriesWords(map[string]string{"true": "Bot", "false": "Human"})

// seriesWords draws each series named by a tag's raw value under the word
// the SQL stores give that value. A displayName, so the byName overrides
// that address the word find it: namingFirst puts it ahead of them.
func seriesWords(words map[string]string) []any {
	raw := slices.Sorted(maps.Keys(words))
	out := make([]any, len(raw))
	for i, value := range raw {
		out[i] = override(value, []any{map[string]any{"id": "displayName", "value": words[value]}})
	}
	return out
}

// The pieces every query in this section is assembled from: the head of a
// SELECT, the alias that names the column a timeseries splits its series on,
// the range-bounded pull requests each panel reads, and the grouping those two
// ask for. The CI section builds its queries from the same head.
const (
	flowSelect            = "SELECT "
	flowSeriesAlias       = " AS series,"
	flowFromPulls         = " FROM gh_pull_request WHERE $__timeFilter(time) AND "
	flowByBucketAndSeries = " GROUP BY 1, 2 ORDER BY 1"
)

// issuesRead is gh_issue as a query that names status reads it, with the
// column whether or not the table has one, as runsRead reads jobless: a table
// holds status only once 2.12.0 has written an issue to it, and InfluxDB 3
// and PostgreSQL refuse a whole query that names a column the table lacks.
// Measured on production's InfluxDB 3 (DataFusion 52.5.0) on 2026-12-14, the
// table bare answered "No field named x.status" and this read its rows, as it
// does a column the table has. So "Open issues the longest" is drawn between
// the upgrade and the first issues pass that writes the table, and for good
// in a store 2.12.0 no longer writes to. toPG reads status through to_jsonb
// of the row. The author too, a field since 2.12.0 read in either shape (see
// loginsRead), which toPG reads through to_jsonb as well.
const issuesRead = "(SELECT * FROM gh_issue UNION ALL BY NAME SELECT CAST(NULL AS VARCHAR) AS status," +
	` CAST(NULL AS VARCHAR) AS author_login, CAST(NULL AS VARCHAR) AS "author" WHERE false)`

// What the panels call the same number wherever it appears. A stat, its
// Prometheus query, its Graphite one and its Elasticsearch frame have to agree
// on the name or the value lands in a field nothing describes, and the tables
// below repeat several of them as column titles.
const (
	flowMergedCount = "Pull requests merged"
	flowMergeTime   = "Time to merge"
	// Named for what it measures rather than for the question it looks like
	// it answers. It reads the wait for a review by somebody other than the
	// author, bots excluded, and on an account whose pull requests are
	// reviewed by their author and by review bots there is nothing to draw:
	// called "Time to first review", a stat reading No data said that nothing
	// had ever been reviewed, which is false. Measured on 2026-09-17, 703 of
	// 825 pull requests of the fortnight had a first review and none of them
	// had one from anybody else; the field holds fourteen rows in the whole
	// store, the newest raised in July.
	flowFirstReviewTime = "Time to review by someone else"
	flowIssuesClosed    = "Issues closed"
	flowIssueCloseTime  = "Time to close an issue"
	flowLinesPerPull    = "Lines per pull request"
	flowChurn           = "Lines changed"
	flowPullColumn      = "Pull request"
	flowOpenAge         = "Open for"
	// What a median over the merged pull requests reads in a range that
	// merged none, since the median of nothing is no number at all.
	flowNoneMerged = "none merged"
)

// flowNonNull is how a Graphite panel counts rows: every point that exists
// becomes a 1, and the bucket adds them up.
const flowNonNull = "isNonNull("

// flowNumberTerm is the pull request or issue number as Elasticsearch keeps
// it, which is a term to group by rather than a number to measure.
const flowNumberTerm = "number.keyword"

// flowAuthorTerm is the author as Elasticsearch keeps it: the term the pull
// requests by author are counted under, and the one each open pull request
// and issue is listed with.
const flowAuthorTerm = "author_login.keyword"

// flow is how much moved and how fast, and then which pull requests and
// which people moved it.
func flow(b *builder) []Panel {
	return append(flowRates(b), pullsAndReviewers(b)...)
}

// flowRates is the volume and the pace: how many pull requests and issues
// closed, how long each took, and the same numbers per day.
func flowRates(b *builder) []Panel {
	median := func(table, field, where string) string {
		return fmt.Sprintf("SELECT median(CAST(%s AS DOUBLE)) AS value FROM %s"+
			" WHERE $__timeFilter(time) AND %s AND %s", field, table, RF, where)
	}
	mergeTime50 := median(pr, "seconds_to_merge", "state = 'MERGED'")
	reviewTime50 := median(pr, "seconds_to_first_human_review",
		"seconds_to_first_human_review IS NOT NULL")
	prSize50 := median(pr, "churn", "state = 'MERGED'")
	mergedPRs := "SELECT COUNT(*) AS value FROM gh_pull_request WHERE $__timeFilter(time)" +
		" AND " + RF + " AND " + identified + " AND state = 'MERGED'"
	closedIssues := "SELECT COUNT(*) AS value FROM gh_issue WHERE $__timeFilter(time)" +
		" AND " + RF + " AND " + identified + " AND state = 'CLOSED'"
	issueClose := "SELECT median(CAST(seconds_to_close AS DOUBLE)) AS value FROM gh_issue" +
		ciInRange + RF + " AND state = 'CLOSED'"
	// A closed pull request is one row dated when it closed; an open one is a
	// row per day at midnight while it stays open, and those rows are not
	// retired when it closes. So the open series counts distinct numbers per
	// bucket and reads "open that day", and it is drawn as a line beside the
	// stack of what actually happened rather than stacked on top of it: the
	// stack read 45 open pull requests in a week that had 28.
	perDay := flowSelect + timeBin + ", " + stateWord + flowSeriesAlias +
		" COUNT(DISTINCT number) AS pulls FROM gh_pull_request WHERE $__timeFilter(time) AND " + RF +
		" AND " + identified + flowByBucketAndSeries
	mergeTime := flowSelect + timeBin + "," +
		` median(CAST(seconds_to_merge AS DOUBLE)) AS "Median",` +
		` approx_percentile_cont(seconds_to_merge, 0.9) AS "90th percentile"` +
		flowFromPulls + RF +
		" AND state = 'MERGED' GROUP BY 1 ORDER BY 1"
	sizeTime := flowSelect + timeBin + "," +
		` median(CAST(churn AS DOUBLE)) AS "Median lines changed"` +
		flowFromPulls + RF +
		" AND state = 'MERGED' GROUP BY 1 ORDER BY 1"
	issuesDay := flowSelect + timeBin + ", " + stateWord + flowSeriesAlias +
		" COUNT(DISTINCT number) AS issues FROM gh_issue WHERE $__timeFilter(time) AND " + RF +
		" AND " + identified + flowByBucketAndSeries
	issuePath := func(field string) string { return rp("gh_issue", field) }

	return []Panel{
		// Six values in one panel rather than six tiles: each tile was its
		// own 144 pixel panel on a phone and the six opened the section with
		// nothing else on the screen. Three of them are durations, so those
		// name their unit on their own field.
		statGroup("Merged and closed in range", box{W: 24, H: 5, X: 0, Y: 0}, []Target{
			sqlT(namedValue(mergedPRs, flowMergedCount)),
			{Kind: "sql", Format: "table", Ref: "B", SQL: namedValue(mergeTime50, flowMergeTime)},
			{Kind: "sql", Format: "table", Ref: "C", SQL: namedValue(reviewTime50, flowFirstReviewTime)},
			{Kind: "sql", Format: "table", Ref: "D", SQL: namedValue(closedIssues, flowIssuesClosed)},
			{Kind: "sql", Format: "table", Ref: "E", SQL: namedValue(issueClose, flowIssueCloseTime)},
			{Kind: "sql", Format: "table", Ref: "F", SQL: namedValue(prSize50, flowLinesPerPull)},
		}, &P{
			Prom: []Target{
				promCounted("A", flowMergedCount, fmt.Sprintf(
					"sum(increase(github_pull_requests_total{%s}[$__range]))", promMerged,
				)),
				promAggregated("B", flowMergeTime, fmt.Sprintf(
					"avg(github_pull_requests_seconds_to_merge_mean{%s})", promMerged,
				)),
				promAggregated("C", flowFirstReviewTime, fmt.Sprintf(
					"avg(github_pull_requests_seconds_to_first_human_review_mean{%s})", PF,
				)),
				promCounted("D", flowIssuesClosed, fmt.Sprintf(
					`sum(increase(github_issues_total{state="CLOSED",%s}[$__range]))`, PF,
				)),
				promAggregated("E", flowIssueCloseTime, fmt.Sprintf(
					`avg(github_issues_seconds_to_close_mean{state="CLOSED",%s})`, PF,
				)),
				promAggregated("F", flowLinesPerPull, fmt.Sprintf(
					"avg(github_pull_requests_churn_mean{%s})", promMerged,
				)),
			},
			Desc: "How much closed in the range and how long each took. Every duration is a " +
				"median: half of what merged or closed took less than the number shown. " +
				"Time to review by someone else is the wait before a person other than the " +
				"author looked at a pull request, so review bots, which answer in seconds, " +
				"and the author's own replies are left out; a range in which nobody else " +
				"reviewed anything reads \"no human review\" rather than a number, which is " +
				"the honest answer and not the claim that nothing was reviewed. On the " +
				"account this was measured against, 0 of 925 pull requests in the range had " +
				"one. Lines per " +
				"pull request is the median of added plus removed by a merged one.",
			PromDesc: sinceStart + " " + lastSweep,
			GR: []Target{
				grNamed("A", flowMergedCount, countTotal(mergedPath("churn"))),
				grNamed("B", flowMergeTime, medianTotal(mergedPath("seconds_to_merge"))),
				grNamed("C", flowFirstReviewTime,
					medianTotal(anyPath("seconds_to_first_human_review"))),
				grNamed("D", flowIssuesClosed,
					countTotal(rp("gh_issue", "comments", "state", "CLOSED"))),
				grNamed("E", flowIssueCloseTime,
					medianTotal(rp("gh_issue", "seconds_to_close", "state", "CLOSED"))),
				grNamed("F", flowLinesPerPull, medianTotal(mergedPath("churn"))),
			},
			GRDesc: grSlot,
			ES: []Target{
				esRef("A", b.esOverRange(pr, b.mCount(), esMerged...)),
				esRef("B", b.esOverRange(pr, b.mPct("seconds_to_merge", 50), ESF, flowMergedFilter)),
				esRef("C", b.esOverRange(pr, b.mPct("seconds_to_first_human_review", 50), ESF,
					"_exists_:seconds_to_first_human_review")),
				esRef("D", b.esOverRange("gh_issue", b.mCount(), "state:CLOSED", ESF, esIdentified)),
				esRef("E", b.esOverRange("gh_issue", b.mPct("seconds_to_close", 50), "state:CLOSED", ESF)),
				esRef("F", b.esOverRange(pr, b.mPct("churn", 50), flowMergedFilter, ESF)),
			},
			ESOver: []any{
				frameName("A", flowMergedCount), frameName("B", flowMergeTime),
				frameName("C", flowFirstReviewTime), frameName("D", flowIssuesClosed),
				frameName("E", flowIssueCloseTime), frameName("F", flowLinesPerPull),
			},
			Overrides: []any{
				unitOf(flowMergeTime, "s", 0), unitOf(flowFirstReviewTime, "s", 0),
				unitOf(flowIssueCloseTime, "s", 0),
				noValueOf(flowFirstReviewTime, "no human review"),
				noValueOf(flowMergeTime, flowNoneMerged), noValueOf(flowLinesPerPull, flowNoneMerged),
				noValueOf(flowIssueCloseTime, "no issue closed"),
			},
		}),
		panel("timeseries", "Pull requests over time", box{W: 12, H: 8, X: 0, Y: 5}, []Target{sqlTS(perDay)}, &P{
			Prom: []Target{daily(fmt.Sprintf(
				"sum by (state) (increase(github_pull_requests_total{%s}[1d]))", PF,
			), "{{state}}")},
			Desc: "Merged and closed are dated at the moment it happened and stacked. " +
				"Open that day is the line: how many were open on that day, which is a " +
				"state and not an event, so it is not part of the stack. " + bucketFollowsRange,
			PromDesc:  sinceStart,
			Opts:      mergeOpts(Opts{"bars": true, "stack": true}, dayBins),
			SQLOpts:   seriesOpts,
			Overrides: stateOverrides,
			PromOver:  stateWords,
			GR:        []Target{grq(perBucket(flowNonNull+anyPath("churn")+")", gn(pr, "state")))},
			GROver:    stateWords,
			ES:        []Target{b.esDaily(pr, b.mCount(), "state", "", []string{ESF, esIdentified}, "")},
			ESOver:    stateWords,
		}),
		panel("timeseries", "Time to merge over time", box{W: 12, H: 8, X: 12, Y: 5}, []Target{sqlTS(mergeTime)}, &P{
			Prom: []Target{promq(fmt.Sprintf("avg(github_pull_requests_seconds_to_merge_mean{%s})", promMerged),
				legend("Mean of the sweep"))},
			Opts:     mergeOpts(Opts{"unit": "s"}, dayBins),
			PromDesc: lastSweep,
			GR: []Target{
				grq(fmt.Sprintf(`alias(%s, "Median")`, medianBucket(mergedPath("seconds_to_merge"))), "A"),
				grq(fmt.Sprintf(`alias(%s, "Worst")`, worstBucket(mergedPath("seconds_to_merge"))), "B"),
			},
			GRDesc: grWorst + " " + grSlot,
			ES: []Target{
				esq(pr, []any{b.mPct("seconds_to_merge", 50)}, []any{b.dh()}, "A",
					[]string{flowMergedFilter, ESF}, "Median"),
				esq(pr, []any{b.mPct("seconds_to_merge", 90)}, []any{b.dh()}, "B",
					[]string{flowMergedFilter, ESF}, "90th percentile"),
			},
			Desc: bucketFollowsRange + " " + estimatedInInfluxDB("90th percentile"),
		}),
		panel("timeseries", "Issues over time", box{W: 12, H: 7, X: 0, Y: 13}, []Target{sqlTS(issuesDay)}, &P{
			Prom: []Target{daily(fmt.Sprintf(
				"sum by (state) (increase(github_issues_total{%s}[1d]))", PF,
			), "{{state}}")},
			Desc: "Closed is dated at the moment it happened. Open that day is the line: " +
				"how many were open on that day, a state rather than an event, so it " +
				"is not stacked. " + bucketFollowsRange,
			PromDesc:  sinceStart,
			Opts:      mergeOpts(Opts{"bars": true, "stack": true}, dayBins),
			SQLOpts:   seriesOpts,
			Overrides: stateOverrides,
			PromOver:  stateWords,
			GR: []Target{grq(perBucket(flowNonNull+issuePath("comments")+")",
				gn("gh_issue", "state")))},
			GROver: stateWords,
			ES:     []Target{b.esDaily("gh_issue", b.mCount(), "state", "", []string{ESF, esIdentified}, "")},
			ESOver: stateWords,
		}),
		panel("timeseries", "Pull request size", box{W: 12, H: 7, X: 12, Y: 13}, []Target{sqlTS(sizeTime)}, &P{
			Prom: []Target{promq(fmt.Sprintf("avg(github_pull_requests_churn_mean{%s})", promMerged),
				legend("Mean lines changed"))},
			Desc:     "Lines added plus removed per merged pull request. " + bucketFollowsRange,
			PromDesc: lastSweep,
			Opts:     dayBins,
			GR: []Target{grq(fmt.Sprintf(`alias(%s, "Median lines changed")`,
				medianBucket(mergedPath("churn"))))},
			GRDesc: grSlot,
			ES: []Target{esq(pr, []any{b.mPct("churn", 50)}, []any{b.dh()}, "A",
				[]string{flowMergedFilter, ESF}, "Median lines changed")},
		}),
	}
}

// pullsAndReviewers is the individual rows behind those numbers: the biggest
// pull requests, who opened and who reviewed them, and the ones still open.
func pullsAndReviewers(b *builder) []Panel {
	// The number first and the sorted column beside it: on a phone those two
	// and the repository are what fits, and the number is the cell the link
	// hangs on.
	// The author is a field since 2.12.0, read in either shape (loginsRead).
	pullAuthor := loginOf("gh_pull_request", authorLogin)
	fromPullsByAuthor := ciFrom + loginsRead("gh_pull_request", authorLogin) + ciInRange
	biggest := `SELECT number AS "Number", churn AS "Lines changed", repo AS "Repository",` +
		` title AS "Title", time AS "Closed", ` + pullAuthor + ` AS "Author",` +
		` author_association AS "Association", label_names AS "Labels",` +
		` changed_files AS "Files", reviews AS "Reviews", seconds_to_merge AS "Time to merge",` +
		` url AS "Link"` +
		fromPullsByAuthor + RF + " AND " + identified +
		" AND state = 'MERGED' ORDER BY churn DESC, full_name, number LIMIT 25"
	authors := `SELECT ` + pullAuthor + ` AS "Author", COUNT(*) AS "Pull requests"` +
		fromPullsByAuthor + RF + " AND " + identified +
		" GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 15"
	byRepo := `SELECT repo AS "Repository", COUNT(*) AS "Merged",` +
		` median(CAST(seconds_to_merge AS DOUBLE)) AS "Time to merge",` +
		` median(CAST(churn AS DOUBLE)) AS "Lines changed"` +
		flowFromPulls + RF + " AND " + identified +
		" AND state = 'MERGED' GROUP BY full_name, repo ORDER BY 2 DESC, full_name"
	// Who is a reviewer: a bot is named as one, and an author answering a
	// review on their own pull request is not reviewing it, so those rows
	// read "own" rather than the reviewer's login. Otherwise the busiest
	// reviewer on a solo account is the owner, replying to the bots.
	// The reviewer is a field since 2.12.0, read in either shape.
	reviewer := loginOf("gh_pull_request_review", reviewerName)
	reviews := loginsRead("gh_pull_request_review", reviewerName)
	// A bot's login already ends in [bot] (9,554 of 9,554 bot reviews in
	// production, 2026-12-16), so the mark is added only to one that does
	// not, where "coderabbitai[bot] (bot)" said it twice.
	who := "CASE WHEN self = 'true' THEN 'own pull request' WHEN bot = 'true' AND " + reviewer +
		" NOT LIKE '%[bot]' THEN " + reviewer + " || ' (bot)' ELSE " + reviewer + " END"
	reviewers := `SELECT ` + who + ` AS "Reviewer", COUNT(*) AS "Reviews",` +
		` median(CAST(seconds_to_review AS DOUBLE)) AS "Wait"` +
		ciFrom + reviews + ciInRange + RF +
		" GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 20"
	reviewsDay := flowSelect + timeBin + ", " + who + flowSeriesAlias +
		" COUNT(*) AS reviews FROM " + reviews + " WHERE $__timeFilter(time)" +
		" AND " + RF + flowByBucketAndSeries
	reviewPath := rp("gh_pull_request_review", "seconds_to_review")

	biggestGR, biggestGRtf := gTbl(topRows(mergedPath("churn"), 25,
		gn(pr, "repo"), gn(pr, "number"), gn(pr, "author")),
		flowPullColumn, []col{{"max", flowChurn}})
	biggestES, biggestEStf := b.esRaw(pr, 500, []named{
		{"@timestamp", "Closed"},
		{"repo", "Repository"},
		{"number", "Number"},
		{"title", "Title"},
		{"author_login", "Author"},
		{"author_association", "Association"},
		{"label_names", "Labels"},
		{"churn", flowChurn},
		{"changed_files", "Files"},
		{"reviews", "Reviews"},
		{"seconds_to_merge", flowMergeTime},
		{"url", "Link"},
	}, esMerged)

	authorsGR, authorsGRtf := gTbl(fmt.Sprintf(
		`limit(sortByTotal(groupByNode(%s, %d, "sum")), 15)`,
		counted(anyPath("churn")), gn(pr, "author"),
	), "Author", []col{{"sum", "Pull requests"}})
	authorsES, authorsEStf := esTbl(pr, []any{b.tmLogin("author_login", 15)}, []any{b.mCount()},
		[]named{{flowAuthorTerm, "Author"}, {"n", "Pull requests"}},
		[]string{ESF, esIdentified})

	byRepoGR, byRepoGRtf := gTbl(grGroupBy(mergedPath("seconds_to_merge"), pr, "avg", "repo"), "Repository",
		[]col{{"count", "Merged"}, {"median", flowMergeTime}})
	byRepoES, byRepoEStf := esTbl(pr, b.tmRepo(50),
		[]any{b.mCount(), b.mPct("seconds_to_merge", 50), b.mPct("churn", 50)},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{"n", "Merged"},
			{"t", flowMergeTime},
			{"c", flowChurn},
		}, esMerged, hideColumns(panelFullNameField))

	reviewersGR, reviewersGRtf := gTbl(fmt.Sprintf(
		`limit(sortByTotal(groupByNode(%s, %d, "avg")), 20)`,
		reviewPath, gn("gh_pull_request_review", "reviewer"),
	), "Reviewer",
		[]col{{"count", "Reviews"}, {"median", "Wait"}})
	reviewersES, reviewersEStf := esTbl("gh_pull_request_review", []any{b.tmLogin("reviewer_login", 20)},
		[]any{b.mCount(), b.mPct("seconds_to_review", 50)},
		[]named{{"reviewer_login.keyword", "Reviewer"}, {"n", "Reviews"}, {"w", "Wait"}},
		[]string{ESF})

	return append([]Panel{
		panel("table", "Largest merged pull requests", box{W: 18, H: 9, X: 0, Y: 20}, []Target{sqlT(biggest)}, &P{
			PromNote: cannot("the twenty-five largest merged pull requests, with author, "+
				"files, reviews and time to merge.",
				"The exporter reduces pull requests to a count and means per "+
					"repository and state; no individual pull request survives."),
			Opts: Opts{"sort": flowChurn},
			Overrides: []any{
				when("Closed"), repoColumn(), width("Number", 60),
				width("Author", 85), width("Association", 95),
				barCell(flowChurn, "short", 120),
				width("Files", 55), width("Reviews", 70),
				unitOf(flowMergeTime, "s", 110), linkOn("Number"),
			},
			GR: biggestGR, GRTF: biggestGRtf,
			GRDesc: "Graphite names each row repository, number and author from the path. " + grRows,
			ES:     biggestES, ESTF: biggestEStf, ESDesc: esNewest + " " + esLoginNote,
		}),
		panel("barchart", "Pull requests by author", box{W: 6, H: 9, X: 18, Y: 20}, []Target{sqlT(authors)}, &P{
			PromNote: cannot("pull requests per author over the range.",
				"The exporter keeps only the repository and `state` on pull requests: "+
					"an author label would be a series per contributor per state."),
			GR: authorsGR, GRTF: authorsGRtf,
			ES: authorsES, ESTF: authorsEStf, ESDesc: esLoginNote,
		}),
		panel("table", "Pull requests by repository", box{W: 12, H: 8, X: 0, Y: 29}, []Target{sqlT(byRepo)}, &P{
			Prom: []Target{
				promTbl(fmt.Sprintf("sum by (full_name, repo) (increase(github_pull_requests_total{%s}[$__range]))", promMerged), "A"),
				promTbl(fmt.Sprintf("avg by (full_name, repo) (github_pull_requests_seconds_to_merge_mean{%s})", promMerged), "B"),
				promTbl(fmt.Sprintf("avg by (full_name, repo) (github_pull_requests_churn_mean{%s})", promMerged), "C"),
			},
			PromTF: merged(map[string]string{
				"repo": "Repository", inventoryValueCol + "A": "Merged",
				inventoryValueCol + "B": flowMergeTime, inventoryValueCol + "C": flowChurn,
			}, nil),

			Opts:     Opts{"sort": "Merged"},
			PromDesc: sinceStart + " " + lastSweep,
			Overrides: []any{
				barCell("Merged", "short", 120), unitOf(flowMergeTime, "s", 140),
				width(flowChurn, 120),
			},
			GR: byRepoGR, GRTF: byRepoGRtf,
			GRDesc: "Graphite reduces the merge times of each repository: how many, and their median. " + grRows,
			ES:     byRepoES, ESTF: byRepoEStf,
		}),
		panel("table", "Reviewers", box{W: 12, H: 8, X: 12, Y: 29}, []Target{sqlT(reviewers)}, &P{
			Prom: []Target{
				promTbl(fmt.Sprintf("sum by (reviewer) (increase(github_reviews_total{%s}[$__range]))", PF), "A"),
				promTbl(fmt.Sprintf("avg by (reviewer) (github_reviews_seconds_to_review_mean{%s})", PF), "B"),
			},
			PromTF: merged(map[string]string{
				"reviewer": "Reviewer", inventoryValueCol + "A": "Reviews", inventoryValueCol + "B": "Wait",
			}, nil),

			Opts: Opts{"sort": "Reviews"},
			Desc: "Who actually reviews, and how long a review waited. The count on a pull " +
				"request cannot say whether the work is spread across people or resting on " +
				"one, and an automated reviewer answering in seconds is visible here as a " +
				"median rather than hidden in an average. A bot is marked as one, and the " +
				"author's own replies on their pull request are one row called own pull " +
				"request rather than a reviewer.",
			PromDesc:  sinceStart + " " + lastSweep,
			Overrides: []any{barCell("Reviews", "short", 120), unitOf("Wait", "s", 120)},
			GR:        reviewersGR, GRTF: reviewersGRtf, GRDesc: grSlot,
			ES: reviewersES, ESTF: reviewersEStf, ESDesc: esLoginNote,
		}),
		panel("timeseries", "Reviews over time", box{W: 24, H: 8, X: 0, Y: 37}, []Target{sqlTS(reviewsDay)}, &P{
			Prom: []Target{daily(fmt.Sprintf(
				"sum by (reviewer) (increase(github_reviews_total{%s}[1d]))", PF,
			), "{{reviewer}}")},
			PromDesc: sinceStart,
			Opts:     mergeOpts(Opts{"bars": true, "stack": true}, dayBins),
			SQLOpts:  seriesOpts,
			GR: []Target{grq(perBucket(flowNonNull+reviewPath+")",
				gn("gh_pull_request_review", "reviewer")))},
			ES: []Target{b.esDaily("gh_pull_request_review", b.mCount(), "reviewer_login", "",
				[]string{ESF}, "")},
			ESDesc: esLoginNote,
			Desc:   bucketFollowsRange,
		}),
	}, append(stillOpen(b), reviewDebt(b)...)...)
}

// reviewThread is the objection rather than the review: one row per review
// thread, dated at the comment that opened it.
const reviewThread = "gh_review_thread"

// reviewDebt is which pull requests still carry unanswered objections, and how
// much of that debt is already resolved or has gone outdated.
//
// gh_pull_request_review counts submissions and gh_pull_request carries only a
// total of threads, so neither of them can say which conversation is still
// open. This measurement can, and these two panels are the only place in the
// five dashboards where it is read.
//
// `resolved` and `outdated` are 0/1 integer fields and deliberately not tags.
// A thread's row is dated at its first comment and that timestamp never moves,
// so as tags a resolution would open a second series at the same instant and
// the unresolved row would sit beside it for ever. As fields the row converges
// instead: InfluxDB's tag set, PostgreSQL's primary key and the Elasticsearch
// document id all resolve to the same row, so there is exactly one row per
// thread however many sweeps have seen it. That is what makes SUM(1 -
// resolved) the open debt rather than a snapshot, and what lets the exporter
// publish the mean of the same field as the share already paid off. It is also
// why nothing here takes the newest row per series: there is only ever one.
// The identity that makes the convergence work is the `thread` tag, so no
// query drops it from the row it counts, only from the grouping it reports.
func reviewDebt(b *builder) []Panel {
	openedDay := flowSelect + timeBin + ", CASE WHEN bot = 'true' THEN 'Bot' ELSE 'Human' END AS series," +
		" COUNT(*) AS threads FROM gh_review_thread WHERE $__timeFilter(time)" +
		" AND " + RF + flowByBucketAndSeries
	// Every column after Threads is multiplied by the same `1 - resolved`,
	// which is what makes the row read as one sentence: of this many threads,
	// this many are still owed, this much of that is outdated and this many
	// comments are sitting in it. Summing `outdated` over every thread instead
	// answers a different question, and on a repository reviewed by a bot that
	// resolves what it raises it answers a startling one: the fixture's pull
	// request 42 has two resolved-and-outdated threads and one open, so the
	// column printed 2 next to an Unresolved of 1, under a description calling
	// it the part of the debt nobody has closed. Elasticsearch, which can only
	// aggregate the unresolved documents it filtered, was already answering
	// the honest 0 to the same panel.
	debt := `SELECT number AS "Pull request", SUM(1 - resolved) AS "Unresolved",` +
		` repo AS "Repository", COUNT(*) AS "Threads",` +
		` SUM(outdated * (1 - resolved)) AS "Outdated",` +
		` SUM(comments * (1 - resolved)) AS "Comments"` +
		" FROM gh_review_thread WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1, full_name, 3 ORDER BY 2 DESC, full_name, 1 LIMIT 25"

	// `comments` is on every thread, so counting the points of that leaf is
	// one point per thread; `resolved` is the flag the debt is computed from.
	openedPath := rp(reviewThread, "comments")
	resolvedPath := rp(reviewThread, "resolved")

	// Graphite has no rows and no SUM(1 - resolved): the open debt is the
	// resolved flag inverted per thread series, `1 - resolved`, and then summed
	// by pull request. `path` and `resolved_by` are strings, which Graphite
	// does not keep at all, and the remaining numbers are one series each, so
	// the table keeps the column it sorts by.
	//
	// total() before the grouping is what makes the number right rather than
	// nearly right. Without it each thread keeps its own point and Graphite
	// consolidates the group's points into the render step by average, so a
	// pull request whose resolved threads and whose open one land in the same
	// bucket answered the mean of 0 and 1 and reported half an objection.
	// Summarizing each thread over the whole range first leaves one point per
	// series and nothing to average. It goes inside groupByNodes, not around
	// it, because the node indices are read off the series name and the name
	// groupByNodes writes is the clean one grGroupBy then cuts to the
	// `repo.number` the table shows.
	debtGR, debtGRtf := gTbl(fmt.Sprintf(`limit(sortByTotal(%s), 25)`,
		grGroupBy(total(fmt.Sprintf("offset(scale(%s,-1),1)", resolvedPath)),
			reviewThread, "sum", "repo", "number"),
	),
		"Repository, pull request", []col{{"sum", "Unresolved"}})

	// Elasticsearch has no arithmetic between two metrics of one bucket, so
	// the debt is asked for as the documents that are the debt: the filter is
	// the unresolved threads and the count of them is the column the table
	// sorts by. Filtering first is also why its Outdated and Comments need no
	// multiplication to mean what the SQL ones mean. `path`, `subject_type`
	// and `resolved_by` are string fields and stay out of it entirely: a
	// top_metrics over a string panics the plugin.
	debtES, debtEStf := esTbl(reviewThread, append(b.tmRepo(50), b.tm("number", 25)),
		[]any{b.mCount(), b.mSum("outdated"), b.mSum("comments")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{flowNumberTerm, flowPullColumn},
			{"n", "Unresolved"},
			{"o", "Outdated"},
			{"c", "Comments"},
		},
		[]string{ESF, "resolved:0"}, hideColumns(panelFullNameField))

	return []Panel{
		panel("timeseries", "Review threads over time", box{W: 12, H: 7, X: 0, Y: 53},
			[]Target{sqlTS(openedDay)}, &P{
				Prom: []Target{daily(fmt.Sprintf(
					"sum by (bot) (increase(github_review_threads_total{%s}[1d]))", PF,
				), "{{bot}}")},
				Desc: "Dated at the thread's first comment, which is when the objection was " +
					"raised. Split by whether the reviewer is a bot: on this account the " +
					"reviewers are review bots, and a backlog of bot threads reads differently " +
					"from a backlog of human ones. " + bucketFollowsRange,
				PromDesc: sinceStart,
				Opts:     mergeOpts(Opts{"bars": true, "stack": true}, dayBins),
				SQLOpts:  seriesOpts,
				PromOver: botWords,
				GR: []Target{grq(perBucket(flowNonNull+openedPath+")",
					gn(reviewThread, "bot")))},
				GROver: botWords,
				ES:     []Target{b.esDaily(reviewThread, b.mCount(), "bot", "", []string{ESF}, "")},
				ESOver: botWords,
			}),
		panel("table", "The review debt", box{W: 12, H: 7, X: 12, Y: 53}, []Target{sqlT(debt)}, &P{
			Desc: "A review thread is one objection, which GitHub keeps open until somebody " +
				"resolves it. Threads is the whole conversation on that pull request; " +
				"Unresolved, Outdated and Comments describe only what is still owed on it. " +
				"An outdated unresolved thread is one the code has already moved past: debt " +
				"nobody is going to pay and nobody has closed either.",
			PromNote: cannot("the pull requests carrying unresolved review threads, with how "+
				"many of those threads are outdated and how many comments they hold.",
				"The exporter reduces review threads to a count and means per repository "+
					"and `bot`. `number` is not among the labels it keeps, so no pull "+
					"request survives the reduction to be a row here."),
			Opts: Opts{"sort": "Unresolved"},
			Overrides: []any{
				repoColumn(), width("Threads", 90),
				barCell("Unresolved", "short", 120), width("Outdated", 100),
				width("Comments", 110),
			},
			GR: debtGR, GRTF: debtGRtf,
			GRDesc: "Graphite names each row repository and pull request from the path, and " +
				"inverts the resolved flag of each thread to count the open ones. " + grRows,
			ES: debtES, ESTF: debtEStf,
			ESDesc: "In Elasticsearch the rows are the unresolved threads themselves, which is " +
				"how the store answers a subtraction it has no operator for. That is the " +
				"same set the other three multiply out, so the three debt columns are the " +
				"same numbers; only the pull request's own thread total is absent.",
		}),
	}
}

// stillOpenNote is what the two stores that cannot read an item from its
// newest row say instead of pretending they did: their answer is the open
// rows as written, which the InfluxDB table below reads past.
const stillOpenNote = "This store cannot read each item from its newest row, so one that " +
	"closed inside the range stays listed as open, at the reading of its last open day, " +
	"until the range moves past that day."

// noForkColumn is why the two tables of what is still open have no Fork column
// in a store that can carry every other string of the row: the flag is
// gh_repo's, which noRepoFlagsHere says this store cannot join.
const noForkColumn = "For the same reason there is no Fork column."

// openLongest is how many rows the two tables of what is still open list, in
// every store: the items open longest, the longest first.
const openLongest = 25

// stillOpen is what has not closed yet: the pull requests and the issues
// that have waited longest, each one a row a reader can open.
func stillOpen(b *builder) []Panel {
	// The newest row of each pull request in the range, and only then the
	// ones whose newest row is still open: a merged pull request keeps its
	// daily open rows behind it, and reading those as open listed three
	// merged ones as open for hours.
	openest := `SELECT x.number AS "Number", x.seconds_open AS "Open for", x.repo AS "Repository",` +
		` x.title AS "Title", ` + loginOf("x", authorLogin) + ` AS "Author", x.label_names AS "Labels",` +
		` x.comments AS "Comments", x.reviews AS "Reviews", f.fork AS "Fork",` +
		` x.url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, number ORDER BY time DESC) AS rn" +
		ciFrom + loginsRead("gh_pull_request", authorLogin) + ciInRange + RF + " AND " +
		identified + ") x" + repoFlagsJoin("x") +
		" WHERE x.rn = 1 AND x.state = 'OPEN' AND " + notArchived +
		fmt.Sprintf(" ORDER BY x.seconds_open DESC, x.full_name, x.number LIMIT %d", openLongest)
	// The twin for issues, read the same way: until this table no issue was
	// reachable by unit from any panel, only counted. `label_names` is the
	// field the collector writes for what the issue is about, which is what
	// decides whether an old open issue is a bug or a wish.
	// Status is the issue's place in the repository's issue statuses, the
	// newest row's like everything else here: GitHub keeps no history of it.
	openIssues := `SELECT x.number AS "Number", x.seconds_open AS "Open for", x.repo AS "Repository",` +
		` x.status AS "Status", ` + loginOf("x", authorLogin) + ` AS "Author", x.comments AS "Comments",` +
		` x.label_names AS "Labels", f.fork AS "Fork", x.url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, number ORDER BY time DESC) AS rn" +
		ciFrom + issuesRead + " AS gh_issue WHERE $__timeFilter(time) AND " + RF + " AND " + identified +
		") x" + repoFlagsJoin("x") +
		" WHERE x.rn = 1 AND x.state = 'OPEN' AND " + notArchived +
		fmt.Sprintf(" ORDER BY x.seconds_open DESC, x.full_name, x.number LIMIT %d", openLongest)

	openGR, openGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "max", true), %d)`,
		grGroupBy(rp("gh_pull_request", "seconds_open", "state", "OPEN"), "gh_pull_request", "max", "repo", "number"),
		openLongest),
		"Repository, number", []col{{"max", flowOpenAge}})
	// The url as a bucket, never as a metric: a top_metrics over a string
	// panics the plugin, and a pull request has exactly one url. The
	// repository and the number both keep their values by the open time: the
	// repositories whose oldest item is oldest, and in each its twenty-five
	// longest open, which between them hold the twenty-five longest open of
	// every picked repository, and keepLargest cuts the rows to those. Kept by
	// document count, as they were, a repository with more open items than
	// the bucket kept showed whichever had the most rows in the range.
	prAge := b.mMax("seconds_open")
	openES, openEStf := esTbl("gh_pull_request",
		slices.Concat(b.tmRepoBy(50, prAge), []any{
			b.tmBy("number", openLongest, prAge), b.tm("url", 1),
			b.tmNewest("title", prAge), b.tmLogin("author_login", 1), b.tmNewest("label_names", prAge),
		}),
		[]any{prAge, b.mMax("comments"), b.mMax("reviews")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{flowNumberTerm, "Number"},
			{"url.keyword", "Link"},
			{"title.keyword", "Title"},
			{flowAuthorTerm, "Author"},
			{"label_names.keyword", "Labels"},
			{"s", flowOpenAge},
			{"c", "Comments"},
			{"r", "Reviews"},
		},
		[]string{ESF, "state:OPEN"}, append([]any{hideColumns(panelFullNameField)},
			keepLargest(flowOpenAge, openLongest)...)...)

	openIssuesGR, openIssuesGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "max", true), %d)`,
		grGroupBy(rp("gh_issue", "seconds_open", "state", "OPEN"), "gh_issue", "max", "repo", "number"),
		openLongest),
		"Repository, number", []col{{"max", flowOpenAge}})
	issueAge := b.mMax("seconds_open")
	openIssuesES, openIssuesEStf := esTbl("gh_issue",
		slices.Concat(b.tmRepoBy(50, issueAge), []any{
			b.tmBy("number", openLongest, issueAge), b.tm("url", 1), b.tmLogin("author_login", 1),
			b.tmNewest("status", issueAge), b.tmNewest("label_names", issueAge),
		}),
		[]any{issueAge, b.mMax("comments")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{flowNumberTerm, "Number"},
			{"url.keyword", "Link"},
			{"status.keyword", "Status"},
			{flowAuthorTerm, "Author"},
			{"label_names.keyword", "Labels"},
			{"s", flowOpenAge},
			{"c", "Comments"},
		},
		[]string{ESF, "state:OPEN"}, append([]any{hideColumns(panelFullNameField)},
			keepLargest(flowOpenAge, openLongest)...)...)
	return []Panel{
		panel("table", "Open the longest", box{W: 12, H: 8, X: 0, Y: 45}, []Target{sqlT(openest)}, &P{
			// The comments are kept to the rows the open time ranks: capped
			// on nothing, they listed every repository with an open pull
			// request, and the merge showed each one past the twenty-fifth
			// with an empty Open for. Grouped by the repository alone, since
			// the exporter keeps no number or author on a pull request to
			// group by.
			Prom: func() []Target {
				rank := fmt.Sprintf(`max by (full_name, repo) (github_pull_requests_seconds_open_mean{state="OPEN",%s})`, PF)
				return []Target{
					promTbl(promTop(openLongest, rank), "A"),
					promTbl(promWithin(openLongest, fmt.Sprintf(
						`max by (full_name, repo) (github_pull_requests_comments_mean{state="OPEN",%s})`, PF,
					), rank, "full_name", "repo"), "B"),
					promTbl(promWithin(openLongest, fmt.Sprintf(
						`max by (full_name, repo) (github_pull_requests_reviews_mean{state="OPEN",%s})`, PF,
					), rank, "full_name", "repo"), "C"),
				}
			}(),
			PromTF: merged(map[string]string{
				"repo":                  "Repository",
				inventoryValueCol + "A": flowOpenAge, inventoryValueCol + "B": "Comments",
				inventoryValueCol + "C": "Reviews",
			}, nil),

			Opts: Opts{"sort": flowOpenAge},
			Desc: "Time to merge only counts what merged. This is the other half: what is " +
				"still open and how long it has been, which is the number that decides what " +
				"to do next rather than describing what already happened. The table keeps the " +
				"twenty-five open longest, the longest first. Each pull request " +
				"is read from its newest row, so one that merged inside the range is not " +
				"here any more. " + archivedLeftOut + " A fork's pull request is still one " +
				"that can be merged, so those stay and Fork says which they are.",
			PromDesc: "In Prometheus a row is a repository and not a pull request, since " +
				"the exporter keeps no pull request of its own: Open for is the mean over " +
				"the repository's open pull requests at the collector's last sweep, and the " +
				"twenty-five rows are the repositories where it is longest. Comments and " +
				"Reviews are the means over the same pull requests, and there is no Number, " +
				"Title, Author or Labels column. " + noRepoFlagsHere,
			Overrides: []any{
				// Repository at 100 and not repoWidth is what lets nine
				// columns fit 750 pixels, Title and Labels at their minimum;
				// at 80, Author cut piotr-nowak where Repository at 100 still
				// holds edge-cache (2.12.0 review).
				width("Repository", 100), width("Number", 60), width("Author", 90),
				unitOf(flowOpenAge, "s", 100),
				width("Comments", 80), width("Reviews", 70), width("Fork", 50),
				linkOn("Number"),
			},
			GR: openGR, GRTF: openGRtf, GRDesc: grRows + " " + stillOpenNote + " " + noRepoFlagsHere,
			ES: openES, ESTF: openEStf,
			ESDesc: stillOpenNote + " " + noRepoFlagsHere + " " + noForkColumn + " " + esLoginNote,
		}),
		panel("table", "Open issues the longest", box{W: 12, H: 8, X: 12, Y: 45}, []Target{sqlT(openIssues)}, &P{
			PromNote: cannot("the twenty-five open issues that have waited longest, with "+
				"their labels and comment counts.",
				"The exporter reduces issues to a count and means per repository and "+
					"state; no individual issue survives."),
			Opts: Opts{"sort": flowOpenAge},
			Desc: "The same question for issues: what is still open and for how long, the " +
				"twenty-five open longest, the longest first. Labels " +
				"is what the issue was filed as, so an old one reads as a bug nobody fixed " +
				"or a wish nobody granted. Status is the issue's status in the repository's " +
				"issue statuses as of its newest row, since GitHub keeps no history of it: " +
				"(none) when it has none, (unavailable) on a server without issue statuses, " +
				"and empty on a row a release before 2.12.0 wrote. " +
				"Each issue is read from its newest row, so one " +
				"closed inside the range is not here any more. " + archivedLeftOut +
				" A fork's issues stay, and Fork says which they are.",
			Overrides: []any{
				unitOf(flowOpenAge, "s", 100), width("Number", 60), width("Status", 110),
				width("Comments", 80), width("Labels", 140), width("Fork", 50),
				linkOn("Number"),
			},
			GR: openIssuesGR, GRTF: openIssuesGRtf,
			GRDesc: grRows + " " + stillOpenNote + " " + noRepoFlagsHere,
			ES:     openIssuesES, ESTF: openIssuesEStf,
			ESDesc: stillOpenNote + " " + noRepoFlagsHere + " " + noForkColumn + " " + esLoginNote,
		}),
	}
}
