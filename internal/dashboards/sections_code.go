package dashboards

import (
	"fmt"
	"strconv"
	"strings"
)

// The SQL every commit query opens with, the column titles each panel
// here shares with its Elasticsearch, Graphite and Prometheus twins (a twin
// that renames a column to anything else arrives beside an empty one), and
// what a commit stat reads over a range with no commit in it.
const (
	codeSelect         = "SELECT "
	codeInRange        = " WHERE $__timeFilter(time) AND "
	codeLinesPerCommit = "Lines per commit"
	codeForcePushes    = "Force pushes"
	codeLinesAdded     = "Lines added"
	codeLinesRemoved   = "Lines removed"
	codeSignedCommits  = "Signed commits"
	codeNoCommits      = "no commits"
)

// commitsRead is gh_commit as a query that names the author reads it: with
// both commit_author and author whatever the table holds. A table gains
// commit_author only once 2.12.0 has written a commit to it, and until
// -migrate -yes reshapes it (migrate.Shapes) every row written before holds
// the author in the tag author alone, which a reshaped table no longer has;
// InfluxDB 3 refuses a whole query that names a column the table lacks, so
// "Commits by author" was refused in a store 2.12.0 had not written to yet,
// and drew the whole history under an empty author once it had. A union by
// name gives each column a typed NULL where the table has none, as runsRead
// does for jobless (measured against InfluxDB 3.12.3 Enterprise on
// 2026-12-14: a tag, a string field and a missing column each take the NULL
// of the empty side, and the time filter stays on the scan). PostgreSQL has
// no union by name: toPG reads the table itself and both columns through
// to_jsonb of the row.
const commitsRead = "(SELECT * FROM gh_commit UNION ALL BY NAME" +
	" SELECT CAST(NULL AS VARCHAR) AS commit_author, CAST(NULL AS VARCHAR) AS author WHERE false)"

// authorESDesc is what Elasticsearch's "Commits by author" leaves out until
// the store is reshaped: a terms aggregation reads one field, and Grafana's
// takes no script that could fall back to the tag.
const authorESDesc = "Elasticsearch counts a commit under its commit_author field, which a store " +
	"-migrate -yes has not yet reshaped holds only on the commits written since the upgrade " +
	"to 2.12.0: until then the commits written before it are left out of this table."

// commitAuthor is a commit's author in either shape: the field where the row
// has it, and otherwise the tag of a row written before 2.12.0 in a store not
// yet reshaped.
const commitAuthor = "COALESCE(commit_author, author)"

// ── Code ────────────────────────────────────────────────────────────────────

// forcePushes is the newest force pushes. ref_name is a field: a name minted
// per pull request was a series per branch as the tag `ref`. One row can name
// several branches, when one push moved them all in the same second, and since
// 2.12.0 every actor of that second: who pushed is the field actor_login, read
// in either shape (loginsRead).
func forcePushes() string {
	return `SELECT repo AS "Repository", time AS "When", ref_name AS "Branch",` +
		` ` + loginOf("gh_repo_activity", actorLogin) + ` AS "By" FROM ` + loginsRead("gh_repo_activity", actorLogin) +
		" WHERE $__timeFilter(time) AND " + RF + ` AND activity = 'force_push' ORDER BY time DESC, full_name, "By" LIMIT 25`
}

// code is the commit record and then the gates the commits went through.
func code(b *builder) []Panel {
	return append(append(commitsAndChurn(b), commitChecks(b)...), contributorsTable(b))
}

// commitsAndChurn is what was written: how many commits, how many lines each
// way, how many were signed, by whom, and the pushes that rewrote a branch.
func commitsAndChurn(b *builder) []Panel {
	churn := codeSelect + timeBin + ", 'added' AS series," +
		" SUM(additions) AS lines FROM gh_commit WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1 UNION ALL" +
		" SELECT " + timeBin + ", 'removed' AS series," +
		" -SUM(deletions) AS lines FROM gh_commit WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1 ORDER BY 1"
	// commit_author is a field: GitHub matches a commit's email to an account
	// after the commit, and as the tag `author` one commit was two rows.
	perAuthor := codeSelect + commitAuthor + ` AS "Author", COUNT(*) AS "Commits",` +
		` SUM(additions) AS "Added", SUM(deletions) AS "Removed",` +
		` median(CAST(churn AS DOUBLE)) AS "Lines per commit"` +
		" FROM " + commitsRead + " AS gh_commit WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 20"
	sigs := `SELECT signature AS "Signature", COUNT(*) AS "Commits" FROM gh_commit` +
		codeInRange + RF + " GROUP BY 1 ORDER BY 2 DESC, 1"
	activity := codeSelect + timeBin + ", activity AS series," +
		" SUM(events) AS n FROM gh_repo_activity WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1, 2 ORDER BY 1"
	force := forcePushes()

	totalM := fmt.Sprintf("github_commits_total{%s}", PF)
	// The exporter serves a mean per commit and a count per sweep. Their
	// product is the lines of the sweep, the nearest thing to a sum it has.
	added := fmt.Sprintf("sum(github_commits_additions_mean{%s} * github_commits_count{%s})", PF, PF)
	removed := fmt.Sprintf("sum(github_commits_deletions_mean{%s} * github_commits_count{%s})", PF, PF)
	c := "gh_commit"
	cpath := func(field string) string { return rp(c, field) }
	ra := "gh_repo_activity"
	act := rp(ra, "events")
	forcePath := rp(ra, "events", "activity", "force_push")
	negative := override("removed", []any{
		map[string]any{"id": "custom.transform", "value": "negative-Y"},
	})

	signedSteps := []any{
		map[string]any{"color": "red", "value": nil},
		map[string]any{"color": "orange", "value": 50},
		map[string]any{"color": "green", "value": 90},
	}

	// Graphite keeps the old shape of every reshape, so the author is still
	// a node of the commit's path there.
	authorGR, authorGRtf := gTbl(fmt.Sprintf(
		`limit(sortBy(groupByNode(%s, %d, "avg"), "count", true), 20)`,
		cpath("churn"), gn(c, "author"),
	), "Author",
		[]col{{"count", "Commits"}, {"median", codeLinesPerCommit}})
	authorES, authorEStf := esTbl(c, []any{b.tm("commit_author", 20)},
		[]any{b.mCount(), b.mSum("additions"), b.mSum("deletions"), b.mPct("churn", 50)},
		[]named{
			{"commit_author.keyword", "Author"},
			{"n", "Commits"},
			{"a", "Added"},
			{"r", "Removed"},
			{"l", codeLinesPerCommit},
		}, []string{ESF})

	sigsGR, sigsGRtf := gTbl(fmt.Sprintf(`sortByTotal(groupByNode(%s, %d, "sum"))`,
		counted(cpath("churn")), gn(c, "signature")), "Signature", []col{{"sum", "Commits"}})
	sigsES, sigsEStf := esTbl(c, []any{b.tm("signature", 10)}, []any{b.mCount()},
		[]named{{"signature.keyword", "Signature"}, {"n", "Commits"}}, []string{ESF})

	// The branch is a field now (a name minted per pull request, never
	// reused, was a series per branch), so Graphite, which keeps no strings,
	// groups the force pushes by repository and actor only.
	forceGR, forceGRtf := gTbl(rowsOf(forcePath, gn(ra, "repo"), gn(ra, "actor")),
		"Repository, by", []col{{"sum", codeForcePushes}})
	forceES, forceEStf := b.esRaw(ra, 25, []named{
		{"@timestamp", "When"}, {"repo", "Repository"}, {"ref_name", "Branch"}, {"actor_login", "By"},
	}, []string{"activity:force_push", ESF})

	// One group of four rather than four tiles: on a phone each tile was its
	// own 144 pixel panel and the four opened the section with nothing else on
	// the screen. The signed share keeps its colors by naming its own
	// thresholds on its own field, since a stat's colors are otherwise the
	// whole panel's and would paint the three counts beside it.
	commitStats := `SELECT COUNT(*) AS "Commits", SUM(additions) AS "Lines added",` +
		` SUM(deletions) AS "Lines removed", 100.0 *` +
		` SUM(CASE WHEN signature = 'VALID' THEN 1 ELSE 0 END) / COUNT(*) AS "Signed commits"` +
		" FROM gh_commit WHERE $__timeFilter(time) AND " + RF

	return []Panel{
		statGroup("Commits", box{W: 24, H: 4, X: 0, Y: 0}, []Target{sqlT(commitStats)}, &P{
			Prom: []Target{
				promCounted("A", "Commits", fmt.Sprintf("sum(increase(%s[$__range]))", totalM)),
				promAggregated("B", codeLinesAdded, added),
				promAggregated("C", codeLinesRemoved, removed),
				promAggregated("D", codeSignedCommits, promShare(
					fmt.Sprintf(`sum(increase(github_commits_total{signature="VALID",%s}[$__range]))`, PF),
					fmt.Sprintf("sum(increase(%s[$__range]))", totalM),
				)),
			},
			Desc: "How many commits landed in the window, how many lines each way, and what " +
				"share carried a signature GitHub could verify. A commit with no signature " +
				"at all is a different fact from one whose signature failed to verify, and " +
				"both are counted separately in the chart below. " + forksIncluded + " " + commitBound,
			PromDesc: sinceStart + " " + sweepCount,
			GR: []Target{
				grNamed("A", "Commits", countTotal(cpath("churn"))),
				grNamed("B", codeLinesAdded, total(fmt.Sprintf("sumSeries(%s)", cpath("additions")))),
				grNamed("C", codeLinesRemoved, total(fmt.Sprintf("sumSeries(%s)", cpath("deletions")))),
				grNamed("D", codeSignedCommits, fmt.Sprintf("asPercent(%s, %s)",
					countTotal(rp(c, "churn", "signature", "VALID")),
					countTotal(cpath("churn")))),
			},
			ES: []Target{
				esRef("A", b.esOverRange(c, b.mCount(), ESF)),
				esRef("B", b.esOverRange(c, b.mSum("additions"), ESF)),
				esRef("C", b.esOverRange(c, b.mSum("deletions"), ESF)),
				esRef("D", b.esOverRange(c, b.mAvg("signed"), ESF)),
			},
			ESOver: []any{
				frameName("A", "Commits"), frameName("B", codeLinesAdded),
				frameName("C", codeLinesRemoved), frameName("D", codeSignedCommits),
				fieldThresholds(codeSignedCommits, "percentunit", fractionOf(signedSteps)),
			},
			ESDesc: "In Elasticsearch the signed share is the mean of the boolean `signed` " +
				"field, as a fraction.",
			Opts: mergeOpts(Opts{"thresholds": plainSteps}, bounded()),
			Overrides: []any{
				fieldThresholds(codeSignedCommits, "percent", signedSteps),
				noValueOf(codeSignedCommits, codeNoCommits),
				noValueOf(codeLinesAdded, codeNoCommits), noValueOf(codeLinesRemoved, codeNoCommits),
			},
		}),
		panel("timeseries", "Lines changed over time", box{W: 12, H: 8, X: 0, Y: 4}, []Target{sqlTS(churn)}, &P{
			Prom: []Target{
				promq(added, withRef("A"), legend("added")),
				promq("-"+removed, withRef("B"), legend("removed")),
			},
			Opts:      mergeOpts(mergeOpts(Opts{"bars": true, "stack": true, "min_zero": false}, dayBins), bounded()),
			SQLOpts:   seriesOpts,
			PromOpts:  Opts{"bars": false},
			Overrides: []any{colorOf("added", "green"), colorOf("removed", "red")},
			Desc: "Additions above the axis, deletions below, per day. This is the answer to " +
				"GitHub's own code frequency endpoint, which returns 202 with an empty " +
				"body forever on a personal account. " + commitBound + " " + bucketFollowsRange,
			PromDesc: sweepCount,
			GR: []Target{
				grq(fmt.Sprintf(`alias(consolidateBy(summarize(sumSeries(%s), "1d", "sum"), "sum"), "added")`,
					cpath("additions")), "A"),
				grq(fmt.Sprintf(`alias(scale(consolidateBy(summarize(sumSeries(%s), "1d", "sum"), "sum"), -1), "removed")`,
					cpath("deletions")), "B"),
			},
			ES: []Target{
				esq(c, []any{b.mSum("additions")}, []any{b.dh()}, "A", []string{ESF}, "added"),
				esq(c, []any{b.mSum("deletions")}, []any{b.dh()}, "B", []string{ESF}, "removed"),
			},
			ESOver: []any{negative},
		}),
		panel("timeseries", "Repository activity", box{W: 12, H: 8, X: 12, Y: 4}, []Target{sqlTS(activity)}, &P{
			Prom: []Target{hourly(fmt.Sprintf(
				"sum by (activity) (increase(github_repo_activities_total{%s}[1h]))", PF,
			), "{{activity}}")},
			Opts:    mergeOpts(Opts{"bars": true, "stack": true}, hourBins),
			SQLOpts: seriesOpts,
			Desc: "Pushes, branch creations and deletions, merges and force pushes, per hour. " +
				"The only place a force push is recorded at all, and as perishable as " +
				"traffic: a hundred entries covered twenty six hours here. " + bucketFollowsRange,
			PromDesc: sinceStart,
			GR:       []Target{grq(perBucket(act, gn(ra, "activity"), "1h"))},
			ES:       []Target{b.esDaily(ra, b.mSum("events"), "activity", "1h", []string{ESF}, "")},
		}),
		panel("table", "Commits by author", box{W: 12, H: 8, X: 0, Y: 12}, []Target{sqlT(perAuthor)}, &P{
			Prom: func() []Target {
				rank := fmt.Sprintf("sum by (author) (increase(%s[$__range]))", totalM)
				return []Target{
					promTbl(promTop(20, rank), "A"),
					promTbl(promWithin(20, fmt.Sprintf(
						"avg by (author) (github_commits_churn_mean{%s})", PF,
					), rank, "author"), "B"),
				}
			}(),
			PromTF: merged(map[string]string{
				"author": "Author", panelValueA: "Commits", panelValueB: codeLinesPerCommit,
			}, nil),

			Opts: mergeOpts(Opts{"sort": "Commits"}, bounded()),
			Desc: "The twenty authors with the most commits in the window. " +
				forksIncluded + " On an account with forks of busy projects the upstream " +
				"authors are the top of this table, which is the honest answer to the " +
				"question as asked: narrow the picker to read it as the account's own work. " +
				"An author is the account GitHub matched the commit's email to when it was last read, " +
				"or the name git recorded when it matched none, so a commit GitHub stops matching moves " +
				"from one row to another instead of counting in both. " + commitBound,
			PromDesc: sinceStart + " " + lastSweep + " The exporter keeps the mean lines a " +
				"commit added and removed and not their sum, so there is no Added or Removed column. " +
				"A commit GitHub stops matching while the exporter runs is counted once under each author.",
			Overrides: []any{
				barCell("Commits", "short", 130), width("Added", 110),
				width("Removed", 110), width(codeLinesPerCommit, 130),
			},
			GR: authorGR, GRTF: authorGRtf,
			GRDesc: "Graphite reduces the churn of each author: how many commits, and the median. " +
				"The author is a node of the path there, as it was before 2.12.0, so a commit GitHub " +
				"stops matching is counted under both authors. " + grRows,
			ES: authorES, ESTF: authorEStf,
			ESDesc: authorESDesc,
		}),
		panel("barchart", "Commits by signature", box{W: 6, H: 8, X: 12, Y: 12}, []Target{sqlT(sigs)}, &P{
			Opts:     bounded(),
			Desc:     commitBound,
			Prom:     []Target{promTbl(fmt.Sprintf("sum by (signature) (increase(%s[$__range]))", totalM))},
			PromTF:   []any{organize(map[string]string{"signature": "Signature", "Value": "Commits"}, nil)},
			PromDesc: sinceStart,
			GR:       sigsGR, GRTF: sigsGRtf,
			ES: sigsES, ESTF: sigsEStf,
		}),
		panel("table", codeForcePushes, box{W: 6, H: 8, X: 18, Y: 12}, []Target{sqlT(force)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				`sum by (full_name, repo) (increase(github_repo_activities_total{activity="force_push",%s}[$__range])) > 0`, PF,
			))},
			PromTF: []any{organize(map[string]string{"repo": "Repository", "Value": codeForcePushes}, nil)},
			Desc:   "Each force push, newest first.",
			PromDesc: "Prometheus keeps no branch or actor, so this counts them per " +
				"repository over the range, with no When, Branch or By column. " + sinceStart,
			Overrides: []any{when("When")},
			PromOver:  []any{barCell(codeForcePushes, "short", 120)},
			GR:        forceGR, GRTF: forceGRtf,
			GRDesc: "Graphite has no way to sort by date, so this counts them per repository, " +
				"branch and actor over the range, with no When column.",
			GROver: []any{barCell(codeForcePushes, "short", 120)},
			ES:     forceES, ESTF: forceEStf, ESDesc: esLoginNote,
		}),
	}
}

// failedRunsPerCommit is the runs that failed on each commit, newest first in
// rn, with how many there were. The url and the run number are taken by rn and
// never by two maximums, which can name two different runs of one commit.
//
// GitHub marks a commit FAILURE when a check was only canceled, so the gate
// does not say that anything failed: on 2026-12-02 no run had failed in 12 of
// the 25 rows the table showed. A run of decidedNothing is not a failure here
// either, with one exception: a canceled run that holds a failed job did fail
// before it was canceled.
//
// A run is counted once however often it was re-run, since each attempt is a
// row of its own. The jobs are matched by run and not by attempt, because the
// row of an earlier attempt may never have been stored while its jobs were.
//
// The exception is a CASE and not `NOT IN (...) OR conclusion = ...`, which is
// what it was up to 2.11.0 and what InfluxDB 3 Enterprise 3.12.3 answers
// wrong: measured on 2026-12-08, `conclusion NOT IN ('success', 'cancelled',
// 'skipped') OR conclusion = 'cancelled'` over three months of runs kept the
// 4,861 canceled ones and none of the 3,335 others, where a list of four
// answered whole, and so did this CASE with a list of three. The table listed
// 66 commits over thirty days where the runs held 342. A failure that ran no
// job (ranNothing) decided nothing either and joins the list inside the WHEN:
// `conclusion IN (three) OR (conclusion = ... AND <boolean> IS NOT TRUE)`
// answered 13,541 over 400 days on 2026-12-09, the 13,185 of the list and the
// 356 of the pair, both in a CASE and as a WHERE.
func failedRunsPerCommit() string {
	return "SELECT full_name, head_sha, url, run_number," +
		" COUNT(*) OVER (PARTITION BY full_name, head_sha) AS failures," +
		" ROW_NUMBER() OVER (PARTITION BY full_name, head_sha ORDER BY time DESC, run_id DESC) AS rn" +
		" FROM (SELECT r.full_name, r.run_id, head_sha, url, run_number, time," +
		" ROW_NUMBER() OVER (PARTITION BY r.full_name, r.run_id ORDER BY time DESC) AS newest" +
		" FROM " + runsRead + " r LEFT JOIN (SELECT DISTINCT full_name, run_id FROM " + ciJob +
		codeInRange + RF + " AND conclusion IN ('failure', 'timed_out')) j" +
		" ON j.full_name = r.full_name AND j.run_id = r.run_id" +
		codeInRange + "r." + RF +
		" AND CASE WHEN r.conclusion IN ('success', '" + strings.Join(decidedNothing, "', '") + "') OR " + ranNothing("r.") +
		" THEN r.conclusion = '" + cancelledRun + "' AND j.run_id IS NOT NULL ELSE true END) f" +
		" WHERE newest = 1"
}

// commitChecks is what the gates said about those commits: whether each came
// out green, what ran besides Actions, and which commits left a branch red.
func commitChecks(b *builder) []Panel {
	cc := "gh_commit_check"
	// gate is a field: the verdict lands after the commit's own date, and as
	// the tag `checks` a commit seen PENDING and then FAILURE was two rows.
	// A commit older than a month that GitHub answered without checks carries
	// no gate (collect.gateOf), since GitHub forgets the checks of older
	// commits; one no store held before is unknown, not ungated.
	gate := codeSelect + timeBin + ", COALESCE(gate, 'unknown') AS series," +
		" COUNT(*) AS commits FROM gh_commit WHERE $__timeFilter(time) AND " + RF +
		" AND COALESCE(gate, 'unknown') <> 'none' GROUP BY 1, 2 ORDER BY 1"
	otherChecks := `SELECT app AS "App", COUNT(*) AS "Runs", check AS "Check",` +
		` SUM(failed) AS "Failed"` +
		" FROM gh_commit_check WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1, 3 ORDER BY 2 DESC, 1, 3 LIMIT 20"

	// Each check run is a 1 added up per app and check. countOf added every
	// run into one series first, and the table drew that as one row named
	// after whichever came first.
	checksGR, checksGRtf := gTbl(fmt.Sprintf(`groupByNodes(%s, "sum", %d, %d)`,
		counted(rp(cc, "checks")), gn(cc, "app"), gn(cc, "check")),
		"App, check", []col{{"sum", "Runs"}})
	checksES, checksEStf := esTbl(cc, []any{b.tm("app", 20), b.tm("check", 40)},
		[]any{b.mCount(), b.mSum("failed")},
		[]named{
			{"app.keyword", "App"},
			{"check.keyword", "Check"},
			{"n", "Runs"},
			{"f", "Failed"},
		}, []string{ESF})

	// A document without a gate is the SQL stores' unknown, where a terms
	// aggregation would leave it out of the chart.
	gateTerms := b.tm("gate", esDailyTerms)
	if settings, ok := agg(gateTerms)["settings"].(map[string]any); ok {
		settings["missing"] = "unknown"
	}

	return []Panel{
		panel("timeseries", "Commits by gate state", box{W: 12, H: 7, X: 0, Y: 20}, []Target{sqlTS(gate)}, &P{
			Prom: []Target{daily(fmt.Sprintf(
				`sum by (gate) (increase(github_commits_total{gate=~".+",gate!="none",%s}[1d]))`, PF,
			), "{{gate}}")},
			Opts:    mergeOpts(mergeOpts(Opts{"bars": true, "stack": true}, dayBins), bounded()),
			SQLOpts: seriesOpts,
			// The words are GitHub's own, so the colors hold in every store;
			// the palette had put FAILURE in green.
			Overrides: []any{
				colorOf("SUCCESS", "green"), colorOf("FAILURE", "red"),
				colorOf("PENDING", "yellow"), colorOf("ERROR", "dark-red"),
				colorOf("EXPECTED", "blue"), colorOf("not failed", "green"),
			},
			Desc: "Whether the commit itself came out green. A workflow run that failed says a " +
				"job failed, which is not the same claim: of fifty commits measured here, " +
				"twenty seven left the default branch red. " + commitBound + " " + bucketFollowsRange,
			PromDesc: sinceStart,
			// Graphite keeps no strings, so the state itself is out of reach
			// there; the two numbers beside it are not. checks_total exists
			// only on a commit a gate ran on, and checks_failed is 1 on the
			// ones that came out red, so the gated commits split into the
			// red and the rest.
			GR: []Target{
				grq(fmt.Sprintf(`alias(consolidateBy(summarize(sumSeries(%s), "1d", "sum"), "sum"), "FAILURE")`,
					rp("gh_commit", "checks_failed")), "A"),
				grq(fmt.Sprintf(`alias(consolidateBy(summarize(diffSeries(%s, sumSeries(%s)), "1d", "sum"), "sum"), "not failed")`,
					countOf(rp("gh_commit", "checks_total")), rp("gh_commit", "checks_failed")), "B"),
			},
			GRDesc: "Graphite keeps no strings, so the split is red against not red: " +
				"the commits whose gate failed, and the other commits a gate ran on.",
			ES: []Target{esq("gh_commit", []any{b.mCount()}, []any{gateTerms, b.dh("1d")}, "A",
				[]string{ESF, "NOT gate:none"}, "{{term gate.keyword}}")},
		}),
		panel("table", "Checks that are not Actions", box{W: 12, H: 7, X: 12, Y: 20}, []Target{sqlT(otherChecks)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				"sum by (app, conclusion) (increase(github_commit_checks_total{%s}[$__range]))", PF,
			))},
			PromTF: []any{organize(map[string]string{
				"app": "App", "conclusion": "Conclusion", "Value": "Runs",
			}, nil)},
			Opts: Opts{"sort": "Runs"},
			Desc: "Everything Actions runs is already in the two sections above, in far more " +
				"detail. These are the other gates: the code quality service, the dependency " +
				"bot, the commit statuses an older integration still writes.",
			PromDesc: "The exporter keeps the app and the conclusion of a check run and not the " +
				"check's name, so a row is an app and a conclusion, with no Check column, and " +
				"the failed runs are the rows that conclude in failure rather than a Failed " +
				"column. " + sinceStart,
			Overrides: []any{barCell("Runs", "short", 120)},
			GR:        checksGR, GRTF: checksGRtf, GRDesc: grRows + " " + grSlotCounts,
			ES: checksES, ESTF: checksEStf,
		}),
		panel("table", "Commits behind a red branch", box{W: 24, H: 8, X: 0, Y: 27}, []Target{sqlT(
			`SELECT c.repo AS "Repository", c.time AS "When",` +
				` c.commit_author AS "Author", c.headline AS "Commit",` +
				// The run's url beside the commit's: the commit is what went in,
				// the run is the page that says why it went red. Its number is
				// the "#1483" a person names a run by.
				` r.failures AS "Failed runs", r.run_number AS "Run number",` +
				` c.url AS "Link", r.url AS "Run" FROM (` +
				// Matched in the repository of the same full name: a fork and
				// the repository it came from hold the same commits, and two
				// owners' repositories of one name met on the short name.
				"SELECT full_name, repo, " + commitAuthor + " AS commit_author, time, oid, headline, url" +
				" FROM " + commitsRead + " AS gh_commit" + codeInRange + RF + " AND gate = 'FAILURE') c" +
				" JOIN (" + failedRunsPerCommit() + ") r" +
				" ON c.full_name = r.full_name AND c.oid = r.head_sha AND r.rn = 1" +
				// Newest first: the cap is 25 rows, and ordered by the first
				// column it kept the alphabetically last repositories instead.
				" ORDER BY 2 DESC, c.full_name, c.oid LIMIT 25",
		)}, &P{
			PromNote: cannot("each commit that left the default branch red, with its message, "+
				"its author and how many runs failed on it.",
				"It is a join between two measurements on a commit hash, and the "+
					"exporter carries neither the hash nor the message: both are "+
					"fields, and the reduction to gauges keeps only numbers."),
			GRNote: cannot("the commits that left the branch red, joined to the runs that "+
				"failed on them.",
				"Graphite has no join and no strings, so neither the hash nor the "+
					"commit message exists there.", "graphite"),
			ESNote: cannot("the commits that left the branch red, joined to the runs that "+
				"failed on them.",
				"The two are separate indices and an aggregation runs inside one.",
				"elasticsearch"),
			Opts: bounded(),
			Desc: "This is the panel that `oid`, `head_sha` and the gate state were stored for. " +
				"Each of the three on its own says nothing; together they answer the question " +
				"a red branch actually raises, which is which commit did it. GitHub marks a " +
				"commit red when a check was only canceled, so a commit is listed only where a " +
				"run failed: it ended in any conclusion but success, canceled, skipped or " +
				"waiting for approval, and not as a failure that ran no job, which is what " +
				"GitHub makes of a run nobody approved, or it was canceled with a failed job in it. Failed " +
				"runs counts a run once however often it was re-run, and Run and Run number " +
				"are the newest of those runs. " +
				commitBound,
			Overrides: []any{
				when("When"), repoColumn(), width("Author", 130),
				width("Failed runs", 110), width("Run number", 110),
				linkOn("Repository"), linkColumnAs("Run", "Open a failed run"),
			},
		}),
	}
}

// contributorsTable is who else wrote the account's repositories, by GitHub's
// own count: each repository's contributors list, which is commits on the
// default branch per account over the repository's whole life, read as a
// daily snapshot. Every store reads each repository's newest list in the
// range, the SQL stores and Elasticsearch by the newest day of each
// repository, so a contributor a later list no longer names is not kept from
// an earlier day.
func contributorsTable(b *builder) Panel {
	// The rows every store keeps, the contributors with the most commits.
	const outsideContributors = 25
	gc := "gh_contributor"
	// Keyed by the contributor's id, with the login a field, so in the stores
	// that keep rows a renamed account is one row under its newest login;
	// Prometheus holds the login as a label, which PromDesc owns up to. The
	// account itself and GitHub's apps are fields too, and left out here.
	people := `SELECT login AS "Contributor", contributions AS "Commits",` +
		` repo AS "Repository", url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, contributor ORDER BY time DESC) AS rn," +
		" MAX(time) OVER (PARTITION BY full_name) AS newest" +
		" FROM gh_contributor WHERE $__timeFilter(time) AND " + RF + ") c" +
		" WHERE rn = 1 AND time = newest AND bot = false AND own = false" +
		" ORDER BY 2 DESC, full_name, 1, contributor LIMIT " + strconv.Itoa(outsideContributors)
	// Graphite keeps no strings, so a contributor is the id in the path and
	// the two markers are leaves of their own that no path can filter on.
	peopleGR, peopleGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "last", true), %d)`,
		rowsOf(listedLately(rp(gc, "contributions")), gn(gc, "repo"), gn(gc, "contributor")), outsideContributors),
		"Repository, contributor id", []col{{"lastNotNull", "Commits"}})
	// Each repository's newest document, then each contributor's login and
	// url as buckets inside it, and the count as a max of that one document.
	peopleES, peopleEStf := esTbl(gc,
		append(b.tmRepo(500), b.newestDoc(), b.tm("login", 100), b.tmURL()),
		[]any{b.mMax("contributions")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{"login.keyword", "Contributor"},
			{inventoryURLTerm, "Link"},
			{"contributions", "Commits"},
		}, []string{ESF, "bot:false", "own:false"}, append([]any{hideColumns(panelFullNameField, panelESTime)},
			keepLargest("Commits", outsideContributors)...)...)
	return panel("table", "Outside contributors", box{W: 24, H: 8, X: 0, Y: 35}, []Target{sqlT(people)}, &P{
		Prom: []Target{promTbl(promTop(outsideContributors, fmt.Sprintf(
			`max by (full_name, repo, login) (github_contributor_contributions{bot!="true", own!="true", %s})`, PF,
		)))},
		PromTF: []any{organize(map[string]string{
			"login": "Contributor", "repo": "Repository", "Value": "Commits",
		}, nil)},
		Opts: Opts{"sort": "Commits"},
		Desc: "Who else has commits on each repository's default branch, by GitHub's " +
			"contributors list in its newest daily read: the commits each account made over " +
			"the repository's whole life, GitHub's apps and the account itself left out, and " +
			"forks too, whose list is their upstream's. A commit GitHub cannot tie to an " +
			"account is in nobody's count. The twenty five with the most commits.",
		PromDesc: "A contributor a later list no longer names is never pushed again: the " +
			"exporter drops it a day after the last sweep that listed it, and the OTLP sink " +
			"sends it again until the process restarts, so until then it is still here. " +
			"The login is a label here, a value of the series and not its key, so a renamed " +
			"account is listed under its newest login from the first sweep that lists it.",
		Overrides: []any{
			width("Contributor", 200), repoColumn(), barCell("Commits", "short", 130),
			linkOn("Contributor"),
		},
		GR: peopleGR, GRTF: peopleGRtf,
		GRDesc: "Graphite keeps no strings, so each row is a repository and the GitHub id of " +
			"a contributor rather than a login, each at its newest count over the two days " +
			"before the end of the range, and it cannot leave out GitHub's apps or the " +
			"account itself, whose markers are values of their own. " + grRows,
		ES: peopleES, ESTF: peopleEStf,
	})
}
