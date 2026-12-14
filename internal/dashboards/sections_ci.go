package dashboards

import (
	"fmt"
	"strconv"
	"strings"
)

// ── Continuous integration ──────────────────────────────────────────────────

// The three measurements this section reads, the paths its Graphite panels
// take from them, and the Prometheus counter behind the same numbers. Every
// part of the section below needs some of these.
const (
	ciRun  = "gh_workflow_run"
	ciJob  = "gh_workflow_job"
	ciStep = "gh_workflow_step"
)

// The coverage every job and step number is computed over. A sweep expands
// the jobs of the newest runs only, so these describe the runs that were
// expanded, never every run the run count includes; said on each panel, since
// a median over a tenth of the runs read as a median over all of them.
//
// A backfill expands every run GitHub still lists, and GitHub serves a run's
// jobs for as long as it holds the run: measured on 2026-09-24, a run 278
// days old listed every job with its times and runner, while job logs were a
// 410 from ninety days. The runs themselves were all held until October 2026:
// GitHub announced the retention period for them from 1 October, and on
// 2026-12-14 it listed every run created since 2026-10-11 and, of the runs
// before, only the newest of each workflow, why is not known. Steps go sooner: the same day, every run created
// before 12 April, about five and a half months back, listed its jobs with no
// steps, and every later one with them. So the step panels say that they
// reach less far back than the job panels.
const expanded = "Over the runs whose jobs were expanded, which is the newest runs of each " +
	"sweep and, after a backfill, every run GitHub still holds, which since October 2026 " +
	"is the runs created since 2026-10-11 and, of the runs before, the newest of each " +
	"workflow; not every run the run count includes."

// expandedSteps is expanded for the panels drawn from steps.
const expandedSteps = expanded + " Steps reach less far back than jobs: GitHub stops " +
	"serving a job's steps before the job itself, and measured in September 2026 it " +
	"served none for runs older than about five and a half months."

// declaredWorkflows is the declarations a run table joins to for the
// workflow's own page: a run carries the file path under `workflow`, and the
// declaration carries that path under `path` beside its url. Collapsed to one
// row per file before the join, because a join that matches a run twice
// doubles its run count: the url carries the default branch, so a renamed
// branch is a second distinct row under the same path in the range. A row per
// repository by its full name, which is what ciOnWorkflowPath matches.
const declaredWorkflows = "SELECT full_name, path, MAX(url) AS url FROM gh_workflow" +
	ciInRange + RF + " GROUP BY 1, 2"

// ciInRange bounds a query by the dashboard's range and leaves the AND open for
// the repository filter that follows it everywhere. The inventory and security
// sections bound their own queries with the same clause, and ciFromRuns is the
// whole tail for the measurement most of this section reads.
const (
	ciInRange  = " WHERE $__timeFilter(time) AND "
	ciFromRuns = ciFrom + ciRun + ciInRange
	// ciFromRunsRead is ciFromRuns for a query that names jobless.
	ciFromRunsRead = ciFrom + runsRead + " AS " + ciRun + ciInRange
)

// runsRead is gh_workflow_run as a query that names jobless reads it: with
// the column whether or not the table has one. InfluxDB 3 and PostgreSQL
// refuse a whole query that names a column the table lacks, and a table
// holds jobless only once 2.11.0 has written a run to it, so a store that
// held only rows from before was refused the success rate, Runs by outcome,
// the Workflows tables and Commits behind a red branch: between -migrate -yes
// and the first actions pass after the upgrade, and for good in a store
// 2.11.0 no longer writes to. A union by name gives the column a typed NULL
// where the table has none and takes the table's where it has one (measured
// against InfluxDB 3.12.3 Core, DataFusion 52.5.0, whose plan keeps the
// time filter on the scan and drops the empty side). A union by name is what
// sets the oldest InfluxDB 3 these panels answer on at 3.4.0: 3.0.3 to 3.3.0
// refuse one at planning, "UNION ALL BY NAME not implemented", whatever the
// table holds (measured 2026-12-09), so the documentation names 3.4 as the
// dashboard's one floor and the containerised suite holds every panel to it
// (influxdb_floor_test.go).
// PostgreSQL has no union by name: toPG reads the table itself and the column through to_jsonb of the
// row, which is NULL for a key the row lacks.
const runsRead = "(SELECT * FROM " + ciRun + " UNION ALL BY NAME SELECT CAST(NULL AS BOOLEAN) AS jobless WHERE false)"

// ciOnWorkflowPath is how a run meets its declaration: the run carries the file
// under `workflow` and declaredWorkflows carries it under `path`, in the
// repository of the same full name. Matched on the short name, a run of
// alice/x met acme/x's declaration of the same file as well, and counted
// once for each.
const ciOnWorkflowPath = " ON w.full_name = r.full_name AND w.path = r.workflow"

// What this section calls each of its numbers. The stat, the Prometheus query,
// the Graphite one and the Elasticsearch frame behind one value all have to
// spell the name alike, and the thresholds and units below match a field by it.
const (
	ciRunCount        = "Workflow runs"
	ciSuccessRate     = "Success rate"
	ciFailureRate     = "Failure rate"
	ciUndecidedRuns   = "Undecided runs"
	ciRunTime         = "Run duration"
	ciQueueWait       = "Queue wait"
	ciArtifactStorage = "Artifact storage walked"
	ciCacheSize       = "Actions cache"
	ciTimesRun        = "Times run"
	ciLiveSize        = "Live size"
	ciLiveCount       = "Live"
)

// GitHub spells this conclusion the British way and the linter's dictionary
// is American, so the value is assembled rather than written: a query that
// compared against the American spelling would match no run.
var cancelledRun = "cancel" + "led"

var (
	runSeconds = rp(ciRun, "duration_seconds")
	// runCounted is the path Graphite counts runs by: attempt, which every
	// run carries. duration_seconds is absent from a run GitHub moved whose
	// timing it refused (see collect's Actions.ended), and a count by it left
	// that run out of Graphite alone, where every other store counts rows.
	runCounted    = rp(ciRun, "attempt")
	jobQueued     = rp(ciJob, "queued_seconds")
	jobSeconds    = rp(ciJob, "duration_seconds")
	stepSeconds   = rp(ciStep, "duration_seconds")
	artifactBytes = rp("gh_artifact_total", "live_bytes")
	promRuns      = fmt.Sprintf("github_workflow_runs_total{%s}", PF)
)

// ci is Actions, in four questions: whether the runs passed, where their time
// went, what keeps failing, and what the runs left behind.
func ci(b *builder) []Panel {
	out := runOutcomes(b)
	out = append(out, whereTheTimeGoes(b)...)
	out = append(out, whatKeepsFailing(b)...)
	return append(out, artifactStorage(b)...)
}

// runOutcomes is the shape of the whole account's continuous integration:
// how many runs, how many passed, how long they took to start and to finish,
// what they are storing, and each of those again per day.
func runOutcomes(b *builder) []Panel {
	runs := "SELECT COUNT(*) AS value FROM gh_workflow_run WHERE $__timeFilter(time) AND " + RF
	// Success over success plus failure. A run canceled by concurrency or
	// skipped by its own condition did not fail, and on this account those
	// were sixteen per cent of a week: counted as failures the rate read 76.7
	// in red where the runs that ran passed 91 times in a hundred. The
	// failures are every conclusion of failedRun.
	decided := "conclusion IN ('success', '" + strings.Join(failedRun, "', '") + "') AND NOT " + ranNothing("")
	success := "SELECT 100.0 * SUM(CASE WHEN conclusion = 'success' THEN 1 ELSE 0 END)" +
		" / NULLIF(SUM(CASE WHEN " + decided + " THEN 1 ELSE 0 END), 0) AS value" +
		ciFromRunsRead + RF
	// The runs of decidedNothing and the failures that ran nothing, which
	// every panel that leaves runs out of the failures reads, so a run stored
	// while it waited for approval, or one nobody approved, is undecided here
	// rather than in no count but Runs.
	undecided := "SELECT COUNT(*) AS value" + ciFromRunsRead + RF +
		" AND (conclusion IN ('" + strings.Join(decidedNothing, "', '") + "') OR " + ranNothing("") + ")"
	// A failure that ran nothing has no duration since 2.11.0, and one an
	// earlier release wrote keeps the one of its whole wait in the stores that
	// merge a later write's fields into a row: rewritten saying it ran
	// nothing, it is left out here.
	ranSome := " AND NOT " + ranNothing("")
	dur := "SELECT median(CAST(duration_seconds AS DOUBLE)) AS value" +
		ciFromRunsRead + RF + ranSome
	queue := "SELECT median(CAST(queued_seconds AS DOUBLE)) AS value FROM gh_workflow_job" +
		ciInRange + RF
	durTS := flowSelect + timeBin + "," +
		` median(CAST(duration_seconds AS DOUBLE)) AS "Median",` +
		` approx_percentile_cont(duration_seconds, 0.95) AS "95th percentile"` +
		ciFromRunsRead + RF + ranSome + " GROUP BY 1 ORDER BY 1"
	queueTS := flowSelect + timeBin + "," +
		` median(CAST(queued_seconds AS DOUBLE)) AS "Median queue",` +
		` MAX(queued_seconds) AS "Worst queue" FROM gh_workflow_job` +
		ciInRange + RF + " GROUP BY 1 ORDER BY 1"
	// A snapshot per repository: the value of a bucket is its newest row, never
	// a sum of the sweeps in it. The eight repositories holding the most at
	// their newest reading are named, the rest are one `other` series, and a
	// repository holding nothing is not a legend entry. A repository is its
	// full name, named by repoNameSQL, as in topRepoSeries.
	storage := "SELECT time, CASE WHEN rk <= 8 THEN name ELSE 'other' END AS series," +
		" SUM(live_bytes) AS bytes FROM (SELECT time, name, live_bytes," +
		" DENSE_RANK() OVER (ORDER BY newest DESC, full_name) AS rk FROM (" +
		flowSelect + timeBin + ", full_name, " + repoNameSQL + " AS name, live_bytes," +
		" ROW_NUMBER() OVER (PARTITION BY $__dateBin(time), full_name ORDER BY time DESC) AS rn," +
		" FIRST_VALUE(live_bytes) OVER (PARTITION BY full_name ORDER BY time DESC) AS newest" +
		" FROM gh_artifact_total WHERE $__timeFilter(time) AND " + RF + ") y WHERE rn = 1) x" +
		" GROUP BY 1, 2 HAVING SUM(live_bytes) > 0 ORDER BY 1"

	return []Panel{
		// Seven values in one panel rather than seven tiles: each tile was
		// its own 144 pixel panel on a phone and the seven opened the section
		// with nothing else on the screen. The success rate keeps its colors
		// by naming its own thresholds on its own field, since a stat's
		// colors are otherwise the whole panel's and 88.5% in orange painted
		// the run count and the queue wait beside it.
		statGroup("Runs in range", box{W: 24, H: 5, X: 0, Y: 0}, []Target{
			sqlT(namedValue(runs, ciRunCount)),
			{Kind: "sql", Format: "table", Ref: "B", SQL: namedValue(success, ciSuccessRate)},
			{Kind: "sql", Format: "table", Ref: "C", SQL: namedValue(undecided, ciUndecidedRuns)},
			{Kind: "sql", Format: "table", Ref: "D", SQL: namedValue(dur, ciRunTime)},
			{Kind: "sql", Format: "table", Ref: "E", SQL: namedValue(queue, ciQueueWait)},
			{Kind: "sql", Format: "table", Ref: "F", SQL: namedValue(
				latestSumSQL("gh_artifact_total", "live_bytes"), ciArtifactStorage,
			)},
			{Kind: "sql", Format: "table", Ref: "G", SQL: namedValue(
				latestSumSQL("gh_actions_cache", "size_bytes"), ciCacheSize,
			)},
		}, &P{
			Prom: []Target{
				promCounted("A", ciRunCount, fmt.Sprintf("sum(increase(%s[$__range]))", promRuns)),
				promAggregated("B", ciSuccessRate, promShare(
					fmt.Sprintf(`sum(increase(github_workflow_runs_total{conclusion="success",%s}[$__range]))`, PF),
					fmt.Sprintf(`sum(increase(github_workflow_runs_total{conclusion=~"success|%s",%s}[$__range])`+
						` or increase(github_workflow_runs_total{%s,%s}[$__range]))`,
						strings.Join(failedRun[1:], "|"), PF, promRanSome, PF),
				)),
				promCounted("C", ciUndecidedRuns, fmt.Sprintf(
					`sum(increase(github_workflow_runs_total{conclusion=~%q,%s}[$__range])`+
						` or increase(github_workflow_runs_total{%s,%s}[$__range]))`,
					strings.Join(decidedNothing, "|"), PF, promRanNothing, PF,
				)),
				promAggregated("D", ciRunTime, fmt.Sprintf(
					"avg(github_workflow_runs_duration_seconds_mean{%s})", PF,
				)),
				promAggregated("E", ciQueueWait, fmt.Sprintf(
					"avg(github_workflow_jobs_queued_seconds_mean{%s})", PF,
				)),
				promAggregated("F", ciArtifactStorage, fmt.Sprintf(
					"sum(github_artifact_total_live_bytes{%s})", PF,
				)),
				promAggregated("G", ciCacheSize, fmt.Sprintf(
					"sum(github_actions_cache_size_bytes{%s})", PF,
				)),
			},
			Desc: "How many runs the range holds and how they ended. The success rate is " +
				"the runs that succeeded as a share of the runs that succeeded or failed, " +
				"a run that timed out or that GitHub could not start, a startup_failure, " +
				"being a failure as GitHub shows it: " +
				"a run canceled by a newer push under a concurrency group, or skipped by " +
				"its own condition, decided nothing and is counted beside it as undecided " +
				"rather than as a failure, and so is a run GitHub concluded neutral or " +
				"stale, which it does not fail either, a run stored while it waited for " +
				"approval, which ran nothing, and a failure that ran no job, which is what " +
				"GitHub makes of a run nobody approved, after 30 days or when its pull request " +
				"is closed. The run duration is the median over the range " +
				"and the queue wait is the time a job spent waiting for a runner, which " +
				"only exists at job level, the run-level number folding the wait into the " +
				"duration. " + expanded + " Last come the bytes the runs left behind, which " +
				"are the artifacts the walk reached: GitHub lists thousands of them per " +
				"repository and the walk stops at five hundred, or sooner when a page of the " +
				"listing fails and the pass keeps what it had read, so this is a floor " +
				"wherever it stopped short. \"Artifact storage counted\" below puts the two " +
				"counts beside it.",
			PromDesc: sinceStart + " " + lastSweep,
			GR: []Target{
				grNamed("A", ciRunCount, countTotal(runCounted)),
				grNamed("B", ciSuccessRate, fmt.Sprintf("asPercent(%s, %s)",
					countTotal(rp(ciRun, "attempt", "conclusion", "success")),
					grLess(rp(ciRun, "attempt", "conclusion", "{success,"+strings.Join(failedRun, ",")+"}"), grRanNothing))),
				grNamed("C", ciUndecidedRuns, countTotal(fmt.Sprintf("group(%s, %s)",
					rp(ciRun, "attempt", "conclusion", "{"+strings.Join(decidedNothing, ",")+"}"), grRanNothing,
				))),
				grNamed("D", ciRunTime, medianTotal(runSeconds)),
				grNamed("E", ciQueueWait, medianTotal(jobQueued)),
				grNamed("F", ciArtifactStorage, latestSum(artifactBytes)),
				grNamed("G", ciCacheSize, latestSum(rp("gh_actions_cache", "size_bytes"))),
			},
			GRDesc: grSlot + " " + grKeptWait,
			// Each value a series named by its tile, and the panel adds up the
			// rows of each name, since a stat has one calculation for every
			// value: the byte totals are the newest document of each
			// repository added up, and the five before them are one value
			// each, which is none over a range with none to read rather than
			// the 0 a sum of every value would have drawn.
			ES: func() []Target {
				out := []Target{
					b.esNamedTotal("A", ciRunCount, ciRun, b.mCount(), ESF),
					b.esNamedTotal("B", ciSuccessRate, ciRun, b.mAvg("success"), ESF, "conclusion:(success OR "+strings.Join(failedRun, " OR ")+")",
						"NOT "+esRanNothing),
					b.esNamedTotal("C", ciUndecidedRuns, ciRun, b.mCount(), ESF,
						"(conclusion:("+strings.Join(decidedNothing, " OR ")+") OR "+esRanNothing+")"),
					b.esNamedTotal("D", ciRunTime, ciRun, b.mPct("duration_seconds", 50), ESF),
					b.esNamedTotal("E", ciQueueWait, ciJob, b.mPct("queued_seconds", 50), ESF),
				}
				artifacts := b.esLatestSum("F", ciArtifactStorage, "gh_artifact_total", "live_bytes")
				out = append(out, artifacts, b.esNameOnly(artifacts, "H", ciArtifactStorage))
				cache := b.esLatestSum("G", ciCacheSize, "gh_actions_cache", "size_bytes")
				return append(out, cache, b.esNameOnly(cache, "I", ciCacheSize))
			}(),
			ESTF:   esSumPerName(),
			ESOver: []any{fieldThresholds(ciSuccessRate, "percentunit", fractionOf(rateThresholds))},
			ESDesc: "In Elasticsearch the success rate is the mean of the boolean `success` " +
				"field over those runs, as a fraction.",
			Opts: Opts{"thresholds": plainSteps},
			Overrides: []any{
				fieldThresholds(ciSuccessRate, "percent", rateThresholds),
				unitOf(ciRunTime, "s", 0), unitOf(ciQueueWait, "s", 0),
				unitOf(ciArtifactStorage, "bytes", 0), unitOf(ciCacheSize, "bytes", 0),
				// A share of no run and a median of none are no number, and
				// the tile says which of the two the range lacked.
				noValueOf(ciSuccessRate, "none decided"), noValueOf(ciRunTime, "no runs"),
				noValueOf(ciQueueWait, "no jobs"),
				noValueOf(ciArtifactStorage, notRead), noValueOf(ciCacheSize, notRead),
			},
		}),
		runsByOutcome(b),
		panel("timeseries", "Run duration over time", box{W: 12, H: 8, X: 12, Y: 5}, []Target{sqlTS(durTS)}, &P{
			Prom: []Target{promq(fmt.Sprintf("avg(github_workflow_runs_duration_seconds_mean{%s})", PF),
				legend("Mean of the sweep"))},
			Opts:     mergeOpts(Opts{"unit": "s"}, dayBins),
			PromDesc: lastSweep,
			GR: []Target{
				grq(fmt.Sprintf(`alias(%s, "Median")`, medianBucket(runSeconds)), "A"),
				grq(fmt.Sprintf(`alias(%s, "Worst")`, worstBucket(runSeconds)), "B"),
			},
			GRDesc: grWorst + " " + grSlot + " " + grKeptWait,
			ES: []Target{
				esq(ciRun, []any{b.mPct("duration_seconds", 50)}, []any{b.dh()}, "A", []string{ESF}, "Median"),
				esq(ciRun, []any{b.mPct("duration_seconds", 95)}, []any{b.dh()}, "B", []string{ESF}, "95th percentile"),
			},
			Desc: "A run's duration runs from its start to its end, so it includes the time " +
				"its jobs waited for a runner, which Queue wait over time shows. " +
				bucketFollowsRange + " " + estimatedInInfluxDB("95th percentile"),
		}),
		panel("timeseries", "Queue wait over time", box{W: 12, H: 8, X: 0, Y: 13}, []Target{sqlTS(queueTS)}, &P{
			Prom: []Target{
				promq(fmt.Sprintf("avg(github_workflow_jobs_queued_seconds_mean{%s})", PF),
					withRef("A"), legend("Mean queue")),
				promq(fmt.Sprintf("max(github_workflow_jobs_queued_seconds_mean{%s})", PF),
					withRef("B"), legend("Worst job")),
			},
			Opts:     mergeOpts(Opts{"unit": "s"}, hourBins),
			Desc:     expanded + " " + bucketFollowsRange,
			PromDesc: lastSweep,
			GR: []Target{
				grq(fmt.Sprintf(`alias(%s, "Median queue")`, medianBucket(jobQueued, "1h")), "A"),
				grq(fmt.Sprintf(`alias(%s, "Worst queue")`, worstBucket(jobQueued, "1h")), "B"),
			},
			GRDesc: grSlot,
			ES: []Target{
				esq(ciJob, []any{b.mPct("queued_seconds", 50)}, []any{b.dh("1h")}, "A", []string{ESF}, "Median queue"),
				esq(ciJob, []any{b.mMax("queued_seconds")}, []any{b.dh("1h")}, "B", []string{ESF}, "Worst queue"),
			},
		}),
		panel("timeseries", "Artifact storage over time", box{W: 12, H: 8, X: 12, Y: 13}, []Target{sqlTS(storage)}, &P{
			Prom: []Target{promq(fmt.Sprintf("sum by (full_name, repo) (github_artifact_total_live_bytes{%s}) > 0", PF),
				legend("{{repo}}"))},
			Opts:    mergeOpts(Opts{"unit": "bytes"}, hourBins),
			SQLOpts: seriesOpts,
			Desc: "Artifacts that have not expired, over the ones the walk reached, which " +
				"is a floor on any repository with more than five hundred, and on one whose " +
				"walk a failed page of the listing cut short: " +
				"\"Artifact storage counted\" further down has the counts that say which " +
				"those are. GitHub deletes artifacts on their own " +
				"schedule, which is why this falls without anyone doing anything. A " +
				"reading taken at each sweep, so the curve starts the day the collector " +
				"did: there is no history of it to rebuild. The eight repositories holding " +
				"the most are named; the rest are `other`. " + bucketFollowsRange,
			// Below one byte is dropped before the series are grouped rather
			// than after: removeBelowValue renames what it is applied to, and
			// outside perBucket it named every curve over the name perBucket
			// had just given back.
			GR: []Target{grq(grOtherBy(topSeriesKept, "sortByMaxima", removeEmptySeries(perRepoBucket(
				"removeBelowValue("+artifactBytes+", 1)", "gh_artifact_total", "1h", "max",
			))))},
			ES:       []Target{b.esDaily("gh_artifact_total", b.mMax("live_bytes"), "repo", "1h", []string{ESF}, "")},
			ESDesc:   esUnfolded(esDailyTerms, "repositories", "series"),
			PromDesc: noFold("Prometheus", "repositories"),
		}),
	}
}

// runsByOutcome is the runs of each day by how they ended, in GitHub's words,
// and a failure that ran no job as a series of its own, ranNothingSeries, and
// not part of failure, in every store.
func runsByOutcome(b *builder) Panel {
	perDay := flowSelect + timeBin + ", CASE WHEN " + ranNothing("") + " THEN '" + ranNothingSeries +
		"' ELSE conclusion END AS series," +
		" COUNT(*) AS runs" + ciFromRunsRead + RF +
		" GROUP BY 1, 2 ORDER BY 1"
	return panel("timeseries", "Runs by outcome over time", box{W: 12, H: 8, X: 0, Y: 5}, []Target{sqlTS(perDay)}, &P{
		Prom: []Target{daily(fmt.Sprintf(
			`sum by (conclusion) (increase(github_workflow_runs_total{conclusion!="failure",%s}[1d])`+
				` or increase(github_workflow_runs_total{%s,%s}[1d]))`+
				` or label_replace(sum(increase(github_workflow_runs_total{%s,%s}[1d])), "conclusion", %q, "", "")`,
			PF, promRanSome, PF, promRanNothing, PF, ranNothingSeries,
		), "{{conclusion}}")},
		PromDesc: sinceStart,
		Opts:     mergeOpts(Opts{"bars": true, "stack": true}, dayBins),
		SQLOpts:  seriesOpts,
		// The words are the tag's own, so the colors hold in every store.
		Overrides: []any{
			colorOf("success", "green"), colorOf("failure", "red"),
			colorOf(cancelledRun, "orange"), colorOf("skipped", "blue"),
			colorOf("action_required", "purple"), colorOf("timed_out", "dark-red"),
			colorOf("startup_failure", "semi-dark-red"),
			colorOf(ranNothingSeries, "light-purple"),
		},
		GR: []Target{
			grq(perBucket(fmt.Sprintf("group(%s, scale(%s, -1))", nonNull(runCounted), nonNull(grRanNothing)),
				gn(ciRun, "conclusion")), "A"),
			grq(fmt.Sprintf("alias(%s, %q)", perBucket(nonNull(grRanNothing), gn(ciRun, "conclusion")), ranNothingSeries), "B"),
		},
		ES: []Target{
			b.esDaily(ciRun, b.mCount(), "conclusion", "", []string{ESF, "NOT " + esRanNothing}, ""),
			esq(ciRun, []any{b.mCount()}, []any{b.dh("1d")}, "B", []string{ESF, esRanNothing}, ranNothingSeries),
		},
		Desc: bucketFollowsRange + " Each conclusion is GitHub's own word, and the three that are " +
			"failures, failure, timed_out and startup_failure, a workflow file GitHub could not " +
			"start, are shades of red. A failure that ran no job, which is what GitHub makes of a " +
			"run nobody approved, is drawn apart as " + ranNothingSeries + ".",
	})
}

// whereTheTimeGoes ranks the work itself: which workflows run most and take
// longest, and which jobs and steps inside them are the slow ones.
func whereTheTimeGoes(b *builder) []Panel {
	// The file name without its directory: every workflow lives under
	// .github/workflows/, and the column showed that prefix and nothing else.
	// The workflow's own page comes from gh_workflow, joined on the file
	// path the way "Workflows idle in the range" joins it; a run carries the
	// file and never the declaration's url.
	// In each of the three the column the table is sorted by comes second,
	// beside the name: on a phone the two are what fits on the screen.
	byWF := `SELECT REPLACE(workflow, '.github/workflows/', '') AS "Workflow", COUNT(*) AS "Runs",` +
		` r.repo AS "Repository",` +
		` SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END) AS "Not successful",` +
		// The duration of a failure that ran nothing left out, as in Run
		// duration, and the run still counted.
		` median(CAST(CASE WHEN NOT ` + ranNothing("r.") + ` THEN duration_seconds END AS DOUBLE)) AS "Duration",` +
		` MAX(w.url) AS "Link"` +
		ciFrom + runsRead + " r LEFT JOIN (" + declaredWorkflows + ") w" +
		ciOnWorkflowPath +
		" WHERE $__timeFilter(time) AND r." + RF +
		" GROUP BY 1, r.full_name, 3 ORDER BY 2 DESC, 1, r.full_name LIMIT 30"
	jobs := `SELECT job_name AS "Job", median(CAST(duration_seconds AS DOUBLE)) AS "Duration",` +
		` repo AS "Repository", COUNT(*) AS "Times run",` +
		` MAX(duration_seconds) AS "Worst" FROM gh_workflow_job` +
		ciInRange + RF + " GROUP BY 1, full_name, 3 ORDER BY 2 DESC, 1, full_name LIMIT 30"
	steps := `SELECT step AS "Step", median(CAST(duration_seconds AS DOUBLE)) AS "Duration",` +
		` job_name AS "Job", repo AS "Repository", COUNT(*) AS "Times run",` +
		` MAX(duration_seconds) AS "Worst" FROM gh_workflow_step` +
		ciInRange + RF + " GROUP BY 1, 3, full_name, 4" +
		" ORDER BY 2 DESC, 1, 3, full_name LIMIT 30"
	// HAVING drops repositories with no live artifacts: a series pinned at
	// zero is a legend entry and nothing else.

	wfGR, wfGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "count", true), 30)`,
		grGroupBy(runSeconds, ciRun, "avg", "workflow", "repo")), "Workflow",
		[]col{{"count", "Runs"}, {"median", "Duration"}})
	wfES, wfEStf := esTbl(ciRun, append([]any{b.tm("workflow", 30)}, b.tmRepo(50)...),
		[]any{b.mCount(), b.mAvg("success"), b.mPct("duration_seconds", 50)},
		[]named{
			{"workflow.keyword", "Workflow"},
			{inventoryRepoTerm, "Repository"},
			{"n", "Runs"},
			{"s", ciSuccessRate},
			{"d", "Duration"},
		}, []string{ESF}, hideColumns(panelFullNameField))

	jobsGR, jobsGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "median", true), 30)`,
		grGroupBy(jobSeconds, ciJob, "avg", "job_name", "repo")), "Job",
		[]col{{"count", ciTimesRun}, {"median", "Duration"}, {"max", "Worst"}})
	jobsES, jobsEStf := esTbl(ciJob, append([]any{b.tm("job_name", 30)}, b.tmRepo(50)...),
		[]any{b.mCount(), b.mPct("duration_seconds", 50), b.mMax("duration_seconds")},
		[]named{
			{"job_name.keyword", "Job"},
			{inventoryRepoTerm, "Repository"},
			{"n", ciTimesRun},
			{"d", "Duration"},
			{"w", "Worst"},
		}, []string{ESF}, hideColumns(panelFullNameField))

	stepsGR, stepsGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "median", true), 30)`,
		grGroupBy(stepSeconds, ciStep, "avg", "step", "job_name", "repo"),
	), "Step",
		[]col{{"count", ciTimesRun}, {"median", "Duration"}, {"max", "Worst"}})
	stepsES, stepsEStf := esTbl(ciStep, append([]any{b.tm("step", 30), b.tm("job_name", 50)}, b.tmRepo(50)...),
		[]any{b.mCount(), b.mPct("duration_seconds", 50), b.mMax("duration_seconds")},
		[]named{
			{"step.keyword", "Step"},
			{"job_name.keyword", "Job"},
			{inventoryRepoTerm, "Repository"},
			{"n", ciTimesRun},
			{"d", "Duration"},
			{"w", "Worst"},
		}, []string{ESF}, hideColumns(panelFullNameField))
	return []Panel{
		panel("table", "Workflows", box{W: 12, H: 9, X: 0, Y: 21}, []Target{sqlT(byWF)}, &P{
			Prom: func() []Target {
				rank := fmt.Sprintf("sum by (full_name, repo, workflow) (increase(%s[$__range]))", promRuns)
				return []Target{
					promTbl(promTop(30, rank), "A"),
					promTbl(promWithin(30, fmt.Sprintf(
						`sum by (full_name, repo, workflow) (increase(github_workflow_runs_total{conclusion!="success",%s}[$__range]))`,
						PF,
					), rank, "full_name", "repo", "workflow"), "B"),
					promTbl(promWithin(30, fmt.Sprintf(
						"avg by (full_name, repo, workflow) (github_workflow_runs_duration_seconds_mean{%s})",
						PF,
					), rank, "full_name", "repo", "workflow"), "C"),
				}
			}(),
			PromTF: merged(map[string]string{
				"workflow": "Workflow", "repo": "Repository", inventoryValueCol + "A": "Runs",
				inventoryValueCol + "B": "Not successful", inventoryValueCol + "C": "Duration",
			}, nil),

			Opts: Opts{"sort": "Runs"},
			// Each store says how it picks its rows and what its columns
			// count: Elasticsearch ranks file names across repositories and
			// Graphite counts only the runs that carry a duration, so a Desc
			// all five share stated in those two what their tables do not do.
			Desc:     "One row per workflow file of each repository.",
			SQLDesc:  wfTop + " " + wfRuns + " " + wfNotSuccessful + " " + wfDuration,
			PromDesc: wfTop + " " + wfRuns + " " + sinceStart + " " + wfNotSuccessful + " " + wfDurationMean + " " + lastSweep,
			Overrides: []any{
				repoColumn(),
				barCell("Runs", "short", 110), width("Not successful", 130),
				unitOf("Duration", "s", 130), linkOn("Workflow"),
			},
			GR: wfGR, GRTF: wfGRtf,
			// One series a row cannot be counted by attempt and take its median
			// by duration_seconds, so Runs counts the slots that hold a duration.
			GRDesc: "It lists the thirty with the highest Runs in the range. Graphite names each row " +
				"workflow and repository from the path; the failures are in the chart above. " +
				grWorkflowRuns + " " + grRows,
			ES: wfES, ESTF: wfEStf,
			ESDesc: "In Elasticsearch the rows are the thirty workflow file names with the most runs " +
				"in the range across every repository, each split by the repositories that have it, " +
				"so a name many repositories share is as many rows. " + wfRuns + " A success rate " +
				"takes the place of Not successful: the share of every run of the row that concluded " +
				"success, the mean of the boolean `success` field, and not the rate of the tile above, " +
				"which leaves out of both its halves the runs that decided nothing. " + wfDuration,
			ESOver: []any{unitOf(ciSuccessRate, "percentunit", 110)},
		}),
		panel("table", "Slowest jobs", box{W: 12, H: 9, X: 12, Y: 21}, []Target{sqlT(jobs)}, &P{
			Prom: func() []Target {
				rank := fmt.Sprintf("avg by (full_name, repo, job_name) (github_workflow_jobs_duration_seconds_mean{%s})", PF)
				return []Target{
					promTbl(promTop(30, rank), "A"),
					promTbl(promWithin(30, fmt.Sprintf(
						"sum by (full_name, repo, job_name) (github_workflow_jobs_count{%s})", PF,
					),
						rank, "full_name", "repo", "job_name"), "B"),
				}
			}(),
			PromTF: merged(map[string]string{
				"job_name": "Job", "repo": "Repository", inventoryValueCol + "A": "Duration",
				inventoryValueCol + "B": ciTimesRun,
			}, nil),

			Opts: Opts{"sort": "Duration"},
			Desc: expanded,
			PromDesc: lastSweep + " " + sweepCount + " The exporter keeps the mean duration of a " +
				"job, where the other stores take the median, and not its longest, so there " +
				"is no Worst column.",
			Overrides: []any{
				repoColumn(), width(ciTimesRun, 90),
				unitOf("Duration", "s", 100), unitOf("Worst", "s", 90),
			},
			GR: jobsGR, GRTF: jobsGRtf,
			GRDesc: "Graphite names each row job and repository from the path. " + grSlot,
			ES:     jobsES, ESTF: jobsEStf,
		}),
		panel("table", "Slowest steps", box{W: 24, H: 8, X: 0, Y: 30}, []Target{sqlT(steps)}, &P{
			PromNote: cannot("the thirty slowest steps by median duration, with the job and "+
				"repository each belongs to and its worst time.",
				"The exporter skips `gh_workflow_step`: per-step timings are a "+
					"series per step of every job, and their mean would say nothing "+
					"about which step to look at. The jobs are in the table above."),
			Opts: Opts{"sort": "Duration"},
			Desc: expandedSteps,
			// The first column has no width: with all six fixed the table used
			// seven hundred pixels of a full-width panel and left the rest blank.
			Overrides: []any{
				width("Job", 220), repoColumn(),
				width(ciTimesRun, 90), unitOf("Duration", "s", 90), unitOf("Worst", "s", 90),
			},
			GR: stepsGR, GRTF: stepsGRtf,
			GRDesc: "Graphite names each row step, job and repository from the path. " + grSlot,
			ES:     stepsES, ESTF: stepsEStf,
		}),
	}
}

// keepsFailing is how many failures in the range put a workflow in "Workflows
// that keep failing", in every store: more than this many. Until the 2.6.1
// review only the SQL stores and Prometheus asked it, and the same runs read
// no rows there, a workflow with one failure in Graphite and every workflow
// that ran in Elasticsearch.
const keepsFailing = 3

// The Workflows table's sentences, each said only by the stores whose query
// does what it says.
const (
	wfTop  = "It lists the thirty with the most runs in the range."
	wfRuns = "Runs is every run of it in the range, whatever its conclusion."
	// wfNotSuccessful is the column the SQL stores and Prometheus count as
	// conclusion <> 'success', which is not the failures of the success rate.
	wfNotSuccessful = "Not successful is the runs among those that did not conclude success: " +
		"the failures, the runs that timed out and those GitHub could not start, a " +
		"startup_failure, and beside them the runs that decided nothing, canceled by a " +
		"newer push, skipped by their own condition, concluded neutral or stale, stored " +
		"while they waited for approval or failed without running a job, which the success " +
		"rate above leaves out of both its halves. So Not successful over Runs is not what " +
		"that rate leaves: it is every run that did not pass."
	wfDuration = "Duration is the median time from a run's start to its end, without the " +
		"failures that ran no job, whose time was a wait."
	// wfDurationMean is Duration where the exporter keeps a mean per series
	// and not the durations themselves: the panel averages the means of the
	// row's conclusions, so it is no median and a conclusion of few runs
	// weighs as much as one of many.
	wfDurationMean = "Duration is the mean time from a run's start to its end, averaged over the " +
		"row's conclusions, each weighing the same whatever its count, without the failures " +
		"that ran no job, which carry no duration: a mean, not a median, since the exporter " +
		"keeps no single run's time."
)

// failedRun is the conclusions the success rate counts as a failure, in every
// store, as GitHub shows them: as failed runs. The other panels that tell the
// failures apart take any conclusion but success and decidedNothing, these
// three among them. The success rate took the first alone until 2.11.0,
// so production's 350 startup_failure runs of the 30 days to 2026-12-09, each
// a workflow file GitHub could not start, were in neither half of it, and it
// read 94.3 % where with them it reads 92.1. A startup_failure lists no job
// and is never jobless, which is a failure's alone (see ranNothing): none of
// those 350 rows was. failure comes first, since the Prometheus denominator
// matches it apart by its jobless label.
var failedRun = []string{"failure", "timed_out", "startup_failure"}

// decidedNothing is the conclusions of a run that neither passed nor failed,
// which "Workflows that keep failing" reads in no store: canceled by
// concurrency, skipped by its own condition, or waiting for approval. The
// success rate has always left them out, and this table counted the first two
// as failures until 2.8.1: a workflow whose condition skipped 349 of its 350
// runs and that never failed headed it at 99.7%, above the ones that do fail.
// A run waiting for approval ran nothing, no job and no second, and before
// 2.11.0 it was stored in that state: production held 88 such rows on
// 2026-12-08, 46 of them the only row of their run, each counted as a failure
// here and on its commit.
//
// neutral and stale are the two conclusions GitHub documents for a run that
// are neither success nor failedRun, and GitHub fails neither: a neutral
// check passes a required status check as a success does, and stale is what
// GitHub concludes of a check left incomplete for 14 days. Until 2.11.0 they
// were in neither half of the success rate and not undecided, while every
// panel that tells the failures apart counted them as failures; production
// held no run of either on 2026-12-09, so no number it draws moves. Every
// conclusion GitHub documents is success, one of failedRun or one of these,
// which TestEveryConclusionIsCountedOnce holds.
var decidedNothing = []string{cancelledRun, "skipped", "action_required", "neutral", "stale"}

// A run GitHub concluded failure without running a job decided nothing either,
// and is counted beside decidedNothing in every panel that reads it. It is
// what a run nobody approved becomes: GitHub expires one after 30 days of
// waiting, or the pull request is closed, and either way concludes it
// failure. Before 2.11.0 it was a failure lasting 30 days, in "Workflows that
// keep failing" and below every success rate. Only the conclusion and
// `jobless` tell it (see collect's runJobless), so each store asks the pair: a
// startup_failure that listed no job is its workflow file's failure, and a row
// written before 2.11.0 has no `jobless` and is the failure GitHub reports
// until a backfill reads it again.

// grWorkflowRuns is what the Workflows table counts in Graphite.
const grWorkflowRuns = "Runs counts the runs that carry a duration: a run 2.11.0 wrote that ran no job, " +
	"and one GitHub moved whose timing it no longer serves, carry none. " + grKeptWait

// grKeptWait is what Graphite keeps of a run that ran no job an earlier
// release wrote: that release wrote its whole wait as duration_seconds, and
// a backfill that rewrites it in 2.11.0 adds jobless beside that path, since
// Graphite drops no path it was sent. The SQL stores leave such a duration
// out by jobless and Elasticsearch replaces the document whole, so only here
// does the wait stay in a duration.
const grKeptWait = "A run that ran no job written by a release before 2.11.0 keeps the wait it was " +
	"written with as its duration here, a backfill notwithstanding, and is counted with it."

// ranNothing is it in SQL, for the table prefix given. IS TRUE and not a bare
// column, because under NOT a missing value would drop the row rather than
// keep it.
func ranNothing(prefix string) string {
	return "(" + prefix + "conclusion = 'failure' AND " + prefix + "jobless IS TRUE)"
}

const (
	// ranNothingSeries names such runs where a chart draws runs by outcome.
	ranNothingSeries = "ran no job"
	// promRanNothing is it as Prometheus matchers. The exporter adds the
	// jobless label only when it is true (sink's flags), so jobless!="true"
	// is every other run, those an earlier release wrote included.
	promRanNothing = `conclusion="failure",jobless="true"`
	promRanSome    = `conclusion="failure",jobless!="true"`
	// esRanNothing is it as an Elasticsearch query.
	esRanNothing = "(conclusion:failure AND jobless:true)"
)

// grRanNothing is it in Graphite: the jobless path of a failed run, a 1 or a
// 0, with the 0s dropped. Each such run has a point here in the slot its
// attempt path has one, so a count of these taken from a count by
// runCounted leaves out the runs that ran nothing.
var grRanNothing = "removeBelowValue(" + rp(ciRun, "jobless", "conclusion", "failure") + ", 1)"

// grLess is a Graphite count of what path holds less what less holds, slot by
// slot, as countTotal counts one path.
func grLess(path, less string) string {
	return fmt.Sprintf("fallbackSeries(%s, constantLine(0))",
		total(fmt.Sprintf("sumSeries(group(%s, scale(%s, -1)))", nonNull(path), nonNull(less))))
}

// didNotFail is the regular expression Graphite's exclude() drops the runs of
// gh_workflow_run by that did not fail: a path whose conclusion node, counted
// the way gn counts it, reads success or one of decidedNothing.
func didNotFail() string {
	before := gn(ciRun, "conclusion") - 2 // the prefix and the measurement
	return `^github\.` + strings.TrimPrefix(ciRun, "gh_") + `\.` +
		strings.Repeat(`[^.]+\.`, before) + `(success|` + strings.Join(decidedNothing, "|") + `)\.`
}

// keepsFailingProm is "Workflows that keep failing" in Prometheus. The
// failures that ran a job are read apart from the other conclusions, since
// one selector cannot leave out a pair of values.
func keepsFailingProm() []Target {
	rank := fmt.Sprintf(
		`sum by (full_name, repo, workflow) (increase(github_workflow_runs_total{conclusion!~"success|failure|%s",%s}[$__range])`+
			` or increase(github_workflow_runs_total{%s,%s}[$__range])) > %d`,
		strings.Join(decidedNothing, "|"), PF, promRanSome, PF, keepsFailing,
	)
	failures, runs := promTop(20, rank), promWithin(20, fmt.Sprintf(
		`sum by (full_name, repo, workflow) (increase(github_workflow_runs_total{conclusion!~"failure|%s",%s}[$__range])`+
			` or increase(github_workflow_runs_total{%s,%s}[$__range]))`,
		strings.Join(decidedNothing, "|"), PF, promRanSome, PF,
	), rank, "full_name", "repo", "workflow")
	return []Target{
		promTbl(failures, "A"),
		promTbl(runs, "B"),
		// The rate as the SQL takes it, which the exporter holds both halves
		// of.
		promTbl(fmt.Sprintf("sum by (full_name, repo, workflow) (100 * (%s) / (%s))", failures, runs), "C"),
	}
}

// ciSucceeded is the column the Elasticsearch twin adds up the `success` flag
// under, to take it from the runs; it is dropped before the table is drawn.
const ciSucceeded = "Succeeded"

// failingESRows turns the runs and successes of each workflow, the two numbers
// an Elasticsearch bucket can count, into the columns the SQL stores select:
// the failures, what is left of the decided runs, and their share of them. It
// keeps the workflows past keepsFailing and, as the SQL ORDER BY and LIMIT
// do, the twenty with the highest share.
func failingESRows() []any {
	return append([]any{
		binaryField("Failures", "Runs", "-", ciSucceeded),
		binaryField(ciFailureRate, "Failures", "/", "Runs"),
		map[string]any{"id": "filterByValue", "options": map[string]any{
			"type": "include", "match": "any",
			"filters": []any{map[string]any{
				"fieldName": "Failures",
				"config":    map[string]any{"id": "greater", "options": map[string]any{"value": keepsFailing}},
			}},
		}},
	}, append(keepLargest(ciFailureRate, 20), hideColumns(panelFullNameField, ciSucceeded))...)
}

// wastedESTable is ciWastedTitle in Elasticsearch: the elapsed time each
// repository's runs took, the time the ones that did not succeed took, and the
// share of the one in the other, the three columns the SQL stores select over
// the runner time of the jobs, which an aggregation over the runs cannot reach.
//
// A bucket cannot add up a field over some of its documents, so the failed
// runs are a query of their own, merged onto the repository's row. Their time
// is their mean times their count rather than their sum: the two sums would
// both be the column the response parser calls Sum, and a merge joins rows on
// every column the frames share by name, so it would have kept apart every
// repository whose two sums differ. The 2.6.1 review found the table drawing
// the success rate of the runs under a sentence calling it the complement of
// the wasted share, which it is not: it counts runs and the share weighs them
// by their minutes.
//
// A repository none of whose runs failed has no row in the second query, and
// the merge leaves its mean and its count undefined, which Grafana's
// arithmetic reads as NaN: its Wasted and its Share read "NaN" where the SQL
// stores, whose CASE adds up nothing, read 0 s and 0% (Grafana 13.2.1, from
// its own merge and calculateField). A sum over a row of the one value reads
// a value that is not there as nothing, 0, and the product is taken of those.
func wastedESTable(b *builder) (targets []Target, tf []any) {
	total := b.mSum("duration_seconds")
	failedMean, failedRuns := b.mAvg("duration_seconds"), b.mCount()
	targets = []Target{
		esq(ciRun, []any{total}, b.tmRepo(50), "A", []string{ESF}, ""),
		// A failure that ran no job has no duration for the mean, and spent
		// nothing for the count to multiply.
		esq(ciRun, []any{failedMean, failedRuns}, b.tmRepo(50), "B", []string{ESF, "success:false", "NOT " + esRanNothing}, ""),
	}
	const mean, runs = "Failed mean", "Failed runs"
	return targets, []any{
		map[string]any{"id": "merge", "options": map[string]any{}},
		orZero(mean, esNames["avg"]), orZero(runs, esNames["count"]),
		binaryField("Wasted", mean, "*", runs),
		organize(map[string]string{inventoryRepoTerm: "Repository", esNames["sum"]: "Total"},
			[]string{panelFullNameField, esNames["avg"], esNames["count"], mean, runs}),

		binaryField("Share", "Wasted", "/", "Total"),
		// A repository among the fifty with the most failed runs and not among
		// the fifty with the most runs has no total to take a share of.
		keepsValue("Total"),
	}
}

// ciWastedTitle is the table of the time spent on runs that did not succeed.
// It was "Minutes spent on failed runs" until 2.9.0, under which it counted
// canceled runs too and drew seconds.
const ciWastedTitle = "Time on unsuccessful runs"

// ciElapsedHere is what the three stores that cannot add up job time say
// about the time ciWastedTitle draws in them.
const ciElapsedHere = "Here the time is the elapsed time from the start of each run to its end, " +
	"not the runner time the InfluxDB and PostgreSQL dashboards add up: a run with twenty " +
	"parallel jobs counts once."

// runnerTime is the runner time of each run, the twin of what GitHub bills,
// for ciWastedTitle in the two SQL stores. A run's own duration_seconds is the
// time from its start to its end, and a run of twenty parallel jobs counted it
// once: measured over thirty days on 2026-12-08, the elapsed time read 34,568
// minutes for jmrplens/kleidos, its jobs 213,223 and GitHub's bill 230,613, and
// phonometry, not kleidos, headed the table.
//
// Three kinds of job row are not time a runner spent. A job no runner took
// carries the time it waited for one: every skipped job, whose durations are
// negative as well (11,831 rows and -4,264 minutes over those thirty days),
// and a canceled one that never started, 6,277 rows and 33,733 minutes, which
// put arcane-mcp's job time above its bill. The runner is what tells those
// apart and not the steps: GitHub serves no steps for a job of a run older
// than about five and a half months, so a canceled job that ran reads the same
// empty list as one that never started, while its runner name is kept for as
// long as the job (867 such old canceled jobs carry a runner and no steps).
// Then a re-run of the failed jobs lists the jobs that had passed again under
// the new attempt, with the same finish time and duration: counted once,
// those copies were 18,835 of the 620,549 minutes. A negative duration left
// after that, a few seconds of clock skew, counts as none.
const runnerTime = "SELECT full_name, run_id, SUM(seconds) AS seconds FROM (" +
	"SELECT DISTINCT full_name, run_id, workflow, job_name, time," +
	" CASE WHEN duration_seconds > 0 THEN duration_seconds ELSE 0 END AS seconds" +
	ciFrom + ciJob + ciInRange + RF + " AND COALESCE(runner, '') <> '') d GROUP BY 1, 2"

// ciFrom opens the FROM clause of the run and job queries.
const ciFrom = " FROM "

// ciRerunWhat is what the re-run table shows, for the stores that cannot.
const ciRerunWhat = "the jobs that failed and then passed when their run was re-run, " +
	"how often and in what share of their runs."

// ciRerunTitle is the table of the jobs that failed and then passed when
// their run was re-run, and ciRerunPassed the column that counts those runs.
// Not "Flaky jobs": a job also passes on a re-run when a service it needed
// came back, and the table cannot tell that from a test that fails at random.
const (
	ciRerunTitle  = "Jobs that passed on a re-run"
	ciRerunPassed = "Failed then passed"
)

// passedOnARerun is ciRerunTitle in the two SQL stores: one row per job and
// run saying whether the first attempt the job failed in came before the last
// it passed in, then one per job. Elasticsearch keeps the run and the attempt
// on every job document too, but a terms bucket per run cannot hand that
// comparison up to the job, Graphite has the attempt in the path but the run
// only as a value, which no function groups by, and the exporter keeps neither.
//
// The success has to come in a later attempt than the failure: a run that
// merely holds both let in one of 125 over thirty days where the job had
// passed first. Only failure and success decide, as in the other failure
// tables, and the attempts are compared as numbers since the tag is text.
// "Runs" is every run of the job that failed or passed, which is what Share is
// taken over. The link is the attempt that failed, in the newest run by id
// that passed on a re-run: the smallest url among that run's failed attempts
// of the job, since GitHub numbers a job of a later attempt after the earlier
// ones and the url ends in that number under one prefix per run.
//
// That run is found by MAX and its url read by a join, never by a window: a
// ROW_NUMBER over every job and run sorted all of them, and InfluxDB 3 Core
// refused it at 180 and 365 days with the repository list Grafana sends at
// All (429, memory exhausted while sorting). This answered on 2026-12-08 in
// 0.26, 0.46, 0.64, 0.68 and 0.72 s over 30, 90, 180, 365 and 730 days, with
// the window version's rows at 30 and 90.
const passedOnARerun = `SELECT a.job_name AS "Job", a.passed AS "` + ciRerunPassed + `",` +
	` a.repo AS "Repository", REPLACE(a.workflow, '.github/workflows/', '') AS "Workflow",` +
	` a.runs AS "Runs", 100.0 * a.passed / a.runs AS "Share", f.url AS "Link" FROM (` +
	"SELECT full_name, repo, workflow, job_name, SUM(passed) AS passed, COUNT(*) AS runs," +
	" MAX(CASE WHEN passed = 1 THEN run_id END) AS newest FROM (" +
	"SELECT full_name, repo, workflow, job_name, run_id," +
	" CASE WHEN MIN(CASE WHEN conclusion = 'failure' THEN CAST(attempt AS BIGINT) END)" +
	" < MAX(CASE WHEN conclusion = 'success' THEN CAST(attempt AS BIGINT) END) THEN 1 ELSE 0 END AS passed" +
	ciFrom + ciJob + ciInRange + RF + " AND conclusion IN ('failure', 'success')" +
	" GROUP BY full_name, repo, workflow, job_name, run_id) r" +
	" GROUP BY full_name, repo, workflow, job_name HAVING SUM(passed) > 0) a JOIN (" +
	"SELECT full_name, workflow, job_name, run_id, MIN(url) AS url" +
	ciFrom + ciJob + ciInRange + RF + " AND conclusion = 'failure'" +
	" GROUP BY full_name, workflow, job_name, run_id) f" +
	" ON f.full_name = a.full_name AND f.workflow = a.workflow" +
	" AND f.job_name = a.job_name AND f.run_id = a.newest" +
	" ORDER BY 2 DESC, 1, a.full_name, a.workflow LIMIT 20"

// whatKeepsFailing is the cost of the failures: the time spent on runs that
// did not succeed, the workflows, jobs and steps that keep failing, and the
// workflows with no run in the range.
func whatKeepsFailing(b *builder) []Panel {
	wastedGR, wastedGRtf := gTbl(grGroupBy(rp(ciRun, "duration_seconds"), ciRun, "sum", "repo"),
		"Repository", []col{{"sum", "Total"}})
	wastedES, wastedEStf := wastedESTable(b)

	// A failed run is a 1 in each slot it has a point in, added up per
	// group. Not countOf, which adds every run into one series first: a
	// grouping after it had one series to group and drew one row, named
	// after whichever run came first, with every failure in it. A failure is
	// any conclusion but success and decidedNothing, as in the other stores,
	// which a glob cannot say and exclude() can, on the conclusion's own node.
	failingGR, failingGRtf := gTbl(fmt.Sprintf(`limit(sortBy(filterSeries(%s, "sum", ">", %d), "sum", true), 20)`,
		// Concatenated rather than quoted with %q, which would double every
		// backslash of the expression and leave it matching nothing.
		// The failures that ran nothing are taken back off, slot by slot,
		// on the same nodes.
		grGroupBy(`group(`+counted(`exclude(`+runCounted+`, "`+didNotFail()+`")`)+
			`, scale(`+counted(grRanNothing)+`, -1))`,
			ciRun, "sum", "repo", "workflow"),
		keepsFailing,
	), "Repository, workflow", []col{{"sum", "Failures"}})
	failingES, failingEStf := esTbl(ciRun, append(b.tmRepo(50), b.tm("workflow", 30)),
		[]any{b.mCount(), b.mSum("success")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{"workflow.keyword", "Workflow"},
			{"n", "Runs"},
			{"s", ciSucceeded},
		}, []string{ESF, "NOT conclusion:" + strings.Join(decidedNothing, " AND NOT conclusion:"), "NOT " + esRanNothing},
		failingESRows()...)

	// Minutes as a count of runs times their mean duration, which is what the
	// exporter keeps of them. A failure that ran no job has no duration to
	// take a mean of and spent none, so it is not counted either.
	totalProm := fmt.Sprintf(`sum by (full_name, repo) (increase(github_workflow_runs_total{conclusion!="failure",%s}[$__range])`+
		` or increase(github_workflow_runs_total{%s,%s}[$__range]))`+
		` * on (full_name, repo) group_left avg by (full_name, repo) (github_workflow_runs_duration_seconds_mean{%s})`,
		PF, promRanSome, PF, PF)
	// A repository none of whose runs has failed since the exporter started
	// has no series of a conclusion other than success, and the product of
	// nothing is no row: its Wasted and its Share were empty where the SQL
	// stores read 0 s and 0%. It wasted nothing of the total it spent, which
	// is the total times 0.
	wastedProm := fmt.Sprintf(`sum by (full_name, repo) (sum by (full_name, repo) (increase(github_workflow_runs_total{conclusion!~"success|failure",%s}[$__range])`+
		` or increase(github_workflow_runs_total{%s,%s}[$__range]))`+
		` * on (full_name, repo) group_left avg by (full_name, repo) (github_workflow_runs_duration_seconds_mean{%s}))`+
		` or sum by (full_name, repo) (0 * %s)`, PF, promRanSome, PF, PF, totalProm)

	failStepsGR, failStepsGRtf := gTbl(fmt.Sprintf(`limit(sortBy(%s, "sum", true), 20)`,
		grGroupBy(counted(rp(ciStep, "duration_seconds", "conclusion", "failure")),
			ciStep, "sum", "step", "repo"),
	), "Step, repository", []col{{"sum", "Failures"}})
	failStepsES, failStepsEStf := esTbl(ciStep, append([]any{b.tm("step", 20)}, b.tmRepo(50)...),
		[]any{b.mCount()},
		[]named{{"step.keyword", "Step"}, {inventoryRepoTerm, "Repository"}, {"n", "Failures"}},
		[]string{ESF, "conclusion:failure"}, hideColumns(panelFullNameField))

	return []Panel{
		panel("table", ciWastedTitle, box{W: 12, H: 8, X: 0, Y: 38}, []Target{sqlT(
			`SELECT r.repo AS "Repository",` +
				` SUM(CASE WHEN r.conclusion <> 'success' THEN j.seconds ELSE 0 END) AS "Wasted",` +
				` SUM(j.seconds) AS "Total",` +
				` 100.0 * SUM(CASE WHEN r.conclusion <> 'success' THEN j.seconds ELSE 0 END)` +
				` / NULLIF(SUM(j.seconds), 0) AS "Share"` +
				" FROM (SELECT full_name, repo, run_id, conclusion," +
				" ROW_NUMBER() OVER (PARTITION BY full_name, run_id ORDER BY time DESC) AS rn" +
				ciFromRuns + RF + ") r JOIN (" + runnerTime + ") j" +
				" ON j.full_name = r.full_name AND j.run_id = r.run_id" +
				" WHERE r.rn = 1 GROUP BY r.full_name, r.repo ORDER BY 2 DESC, r.full_name",
		)}, &P{
			Prom: []Target{
				promTbl(wastedProm, "A"),
				promTbl(totalProm, "B"),
				// The share as the SQL takes it, and none for a repository
				// with no minutes rather than a division by nothing.
				promTbl(fmt.Sprintf("sum by (full_name, repo) (100 * (%s) / ((%s) > 0))", wastedProm, totalProm), "C"),
			},
			PromTF: merged(map[string]string{
				"repo": "Repository", inventoryValueCol + "A": "Wasted", inventoryValueCol + "B": "Total",
				inventoryValueCol + "C": "Share",
			}, nil),

			Opts: Opts{"sort": "Wasted"},
			Desc: "Time that produced nothing: Wasted is the time of the runs that did not " +
				"succeed, and Share is its part of Total, the time of every run. A canceled run " +
				"is wasted time too, since it was spent and nothing came of it.",
			SQLDesc: "Here the time is runner time, the jobs of each run added up, so twenty " +
				"parallel jobs of ten minutes are two hundred minutes. That is close to what " +
				"GitHub bills, which rounds each job up to a minute. A job no runner took is " +
				"left out, which is every skipped job and a canceled one that never got a " +
				"runner, and a re-run counts the jobs it ran again and not the copies GitHub " +
				"lists of the ones that had already passed. A run counts once, by how its " +
				"newest attempt ended, so the failed attempt of a run that passed on a re-run " +
				"is not wasted here. Over thirty days on the account " +
				"this was written against, one repository's runs took 34,568 minutes from " +
				"start to end and 213,223 of runner time, and GitHub billed 230,613. " + expanded,
			PromDesc: ciElapsedHere + " " + sinceStart + " " + lastSweep + " The product of a " +
				"count and a mean, so it is an estimate rather than a sum; the exporter keeps " +
				"no run for a job, so job time cannot be added up per run.",
			Overrides: []any{
				unitOf("Wasted", "s", 130), unitOf("Total", "s", 120),
				unitOf("Share", "percent", 100),
			},
			GR: wastedGR, GRTF: wastedGRtf,
			GRDesc: ciElapsedHere + " Graphite has no conclusion to filter a sum by here, so " +
				"this is the whole time rather than the wasted part. " + grKeptWait + " " + grRows,
			ES: wastedES, ESTF: wastedEStf,
			ESDesc: ciElapsedHere + " Elasticsearch aggregates one index at a time, and the " +
				"jobs are another.",
			ESOver: []any{unitOf("Share", "percentunit", 100)},
		}),
		panel("table", "Workflows that keep failing", box{W: 12, H: 8, X: 12, Y: 38}, []Target{sqlT(
			`SELECT r.repo AS "Repository",` +
				` SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END) AS "Failures",` +
				` REPLACE(workflow, '.github/workflows/', '') AS "Workflow", COUNT(*) AS "Runs",` +
				` 100.0 * SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END)` +
				` / COUNT(*) AS "` + ciFailureRate + `", MAX(w.url) AS "Link"` +
				ciFrom + runsRead + " r LEFT JOIN (" + declaredWorkflows + ") w" +
				ciOnWorkflowPath +
				" WHERE $__timeFilter(time) AND r." + RF +
				" AND conclusion NOT IN ('" + strings.Join(decidedNothing, "', '") + "') AND NOT " + ranNothing("r.") +
				" GROUP BY 1, r.full_name, 3 HAVING SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END) > " +
				strconv.Itoa(keepsFailing) + " ORDER BY 5 DESC, 2 DESC, r.full_name, 3 LIMIT 20",
		)}, &P{
			Prom: keepsFailingProm(),
			PromTF: merged(map[string]string{
				"repo": "Repository", "workflow": "Workflow",
				inventoryValueCol + "A": "Failures", inventoryValueCol + "B": "Runs",
				inventoryValueCol + "C": ciFailureRate,
			}, nil),

			Opts: Opts{"sort": "Failures"},
			Desc: "Not the ones that fail sometimes: the ones nobody has switched off, which " +
				"read as many failures as runs. A run " +
				"canceled by concurrency or skipped by its own condition did not fail, and " +
				"is in neither column, nor is one an earlier release stored while it waited " +
				"for approval, which ran nothing, nor a failure that ran no job, which is what " +
				"GitHub makes of a run nobody approved.",
			PromDesc: sinceStart,
			Overrides: []any{
				unitOf(ciFailureRate, "percent", 120), barCell("Failures", "short", 110),
				linkOn("Repository"),
			},
			GR: failingGR, GRTF: failingGRtf, GRDesc: grRows + " " + grSlotCounts,
			ES: failingES, ESTF: failingEStf,
			// The share is worked out by the panel here, as a fraction.
			ESOver: []any{unitOf(ciFailureRate, "percentunit", 120)},
		}),
		panel("table", ciRerunTitle, box{W: 24, H: 8, X: 0, Y: 46}, []Target{sqlT(passedOnARerun)}, &P{
			PromNote: cannot(ciRerunWhat,
				"The exporter keeps a count of jobs per conclusion and drops `run_id` and "+
					"`attempt`, so it cannot tell a job's two attempts of one run apart."),
			GRNote: cannot(ciRerunWhat,
				"A run's id is a value and not part of the path, so Graphite cannot pair the "+
					"failed attempt of a job with the attempt that passed.", "graphite"),
			ESNote: cannot(ciRerunWhat,
				"It takes comparing the attempt of a job's failure with the attempt of its "+
					"success inside each run, and a terms bucket per run cannot hand that "+
					"comparison up to the job.", "elasticsearch"),
			Opts: Opts{"sort": ciRerunPassed},
			Desc: "Jobs that failed and then passed in a later attempt of the same run, which " +
				"is a re-run of the same commit. " + ciRerunPassed + " counts those runs, and " +
				"Share is their part of every run of the job that failed or passed. It shows " +
				"the jobs that did not fail twice, not proof of a faulty test: a job also " +
				"passes on a re-run when a service it needed came back. A summary job that " +
				"only repeats the others' result is here as well. The link opens the attempt " +
				"that failed, of the newest run that passed on a re-run. Canceled and " +
				"skipped jobs decide nothing and are left out. " + expanded,
			Overrides: []any{
				barCell(ciRerunPassed, "short", 150), repoColumn(),
				width("Workflow", 150), width("Runs", 80), unitOf("Share", "percent", 90),
				linkOn("Job"),
			},
		}),
		panel("table", "Steps that fail", box{W: 12, H: 8, X: 0, Y: 54}, []Target{sqlT(
			`SELECT step AS "Step", COUNT(*) AS "Failures", repo AS "Repository"` +
				" FROM gh_workflow_step WHERE $__timeFilter(time) AND " + RF +
				" AND conclusion = 'failure' GROUP BY 1, full_name, 3 ORDER BY 2 DESC, 1, full_name LIMIT 20",
		)}, &P{
			PromNote: cannot("which step failed and how often, rather than which job.",
				"The exporter skips gh_workflow_step: a gauge per step of every "+
					"job of every workflow is a series count in the thousands, and "+
					"the InfluxDB dashboard draws the same thing from rows."),
			Opts: Opts{"sort": "Failures"},
			Desc: "Which step, not which job. This is the question that otherwise gets answered " +
				"by reading job logs, and it comes from a table already collected. " + expandedSteps,
			PromDesc:  sinceStart,
			Overrides: []any{width("Step", 200), barCell("Failures", "short", 120)},
			GR:        failStepsGR, GRTF: failStepsGRtf, GRDesc: grRows + " " + grSlotCounts,
			ES: failStepsES, ESTF: failStepsEStf,
		}),
		// Joined on the file path, not on the name. gh_workflow tags both: its
		// `workflow` is the human name the listing gives and its `path` is the
		// file. gh_workflow_run tags only the file, under the name `workflow`,
		// because a run's own name is the pull request title on a dynamic run.
		// Joining name to path matched nothing, and a LEFT JOIN that matches
		// nothing reports every workflow in the account as having no run, which
		// looks like data rather than like a broken query.
		panel("table", "Workflows idle in the range", box{W: 12, H: 8, X: 12, Y: 54}, []Target{sqlT(
			`SELECT w.repo AS "Repository", w.workflow AS "Workflow",` +
				` w.state AS "State", f.fork AS "Fork", w.url AS "Link" FROM (` +
				"SELECT DISTINCT full_name, repo, workflow, path, state, url FROM gh_workflow" +
				ciInRange + RF + ") w" +
				" LEFT JOIN (SELECT DISTINCT full_name, workflow FROM gh_workflow_run" +
				ciInRange + RF + ") r" +
				ciOnWorkflowPath +
				repoFlagsJoin("w") +
				" WHERE r.workflow IS NULL AND " + notArchived + " ORDER BY 1, 2, w.full_name, w.path, 3",
		)}, &P{
			PromNote: cannot("the workflows that are declared in a repository and did not run "+
				"in the range, which is a join between two measurements.",
				"The exporter keeps one series per label set and no way to subtract "+
					"one set from another: `unless` compares label sets that would have "+
					"to be identical. Both sides still carry a `workflow` label and it no "+
					"longer holds the same string on each, the run's being the workflow "+
					"file and the declaration's the human name, and the file path that "+
					"would match is not exported at all: the declaration keeps the "+
					"repository, `workflow` and `state` and nothing else."),
			GRNote: cannot("the workflows declared in a repository with no run in the range, a join "+
				"between two measurements.",
				"Graphite has paths, not rows, and no operation that removes the "+
					"series present in one tree from another.", "graphite"),
			ESNote: cannot("the workflows declared in a repository with no run in the range, a join "+
				"between two measurements.",
				"Elasticsearch aggregations run inside one index, and these are two.",
				"elasticsearch"),
			Desc: "Workflows declared at some point in the range that have no run in it. The " +
				"list follows the dashboard's range, so a workflow that runs on a release or " +
				"once a month is here whenever the range holds no run of it: widen the range " +
				"to tell an idle workflow from one that does not run. It goes back only as " +
				"far as the runs collected, and a reusable workflow has no run of its own " +
				"when another workflow calls it. " +
				archivedLeftOut + " A workflow in an archived repository cannot run at all, " +
				"which is why every row of this table was one of those until they came out. " +
				"A fork's workflows stay, since a fork can be given one that runs, and Fork " +
				"says which they are.",
			Overrides: []any{
				repoColumn(), width("Workflow", 200), width("Fork", 70),
				linkOn("Workflow"),
			},
		}),
	}
}

// artifactStorage is what the runs left behind: how much is uploaded per day,
// and how much of what is stored GitHub will still account for.
func artifactStorage(b *builder) []Panel {
	walkedGR, walkedGRtf := gTbl(rowsOf(fmt.Sprintf("keepLastValue(%s)",
		rp("gh_artifact_total", "live_bytes")), gn("gh_artifact_total", "repo")),
		"Repository", []col{{"lastNotNull", ciLiveSize}})
	walkedES, walkedEStf := esTbl("gh_artifact_total", b.tmRepo(50),
		[]any{b.mNewest("count", "walked", "live_count", "live_bytes")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{"count", "Declared"},
			{"walked", "Walked"},
			{"live_count", ciLiveCount},
			{"live_bytes", ciLiveSize},
		}, []string{ESF}, hideColumns(panelFullNameField))

	return []Panel{
		panel("timeseries", "Artifacts created over time", box{W: 12, H: 8, X: 0, Y: 62}, []Target{sqlTS(
			topRepoSeries("gh_artifact", "size_bytes", "bytes", RF),
		)}, &P{
			Opts:    mergeOpts(Opts{"bars": true, "stack": true, "unit": "bytes"}, dayBins),
			SQLOpts: seriesOpts,
			Desc: "What the workflows produced, at the resolution of one artifact. Seven hundred " +
				"and ninety three artifacts and thirteen gigabytes in a single day here, which " +
				"is where the storage bill comes from. The eight repositories producing the " +
				"most in the range are named; the rest are `other`. " + bucketFollowsRange,
			PromDesc: sinceStart,
			PromNote: cannot("artifact bytes created per day, one bar per repository.",
				"The exporter reduces the per-artifact rows to a count and a mean "+
					"size, so the bytes created in a day cannot be recovered from it."),
			GR:     []Target{grq(grOther(topSeriesKept, perRepoBucket(rp("gh_artifact", "size_bytes"), "gh_artifact")))},
			ES:     []Target{b.esDaily("gh_artifact", b.mSum("size_bytes"), "repo", "", []string{ESF}, "")},
			ESDesc: esUnfolded(esDailyTerms, "repositories", "series"),
		}),
		// The four counts of one row, each repository's newest. A MAX() of each
		// over the range put the largest live size the range had held beside a
		// Walked from whichever sweep read furthest, so a walk cut short, whose
		// row says so by a Walked short of Declared, was hidden by any fuller
		// one before it, and the live size stood above the tile's.
		panel("table", "Artifact storage counted", box{W: 12, H: 8, X: 12, Y: 62},
			[]Target{sqlT(`SELECT repo AS "Repository", count AS "Declared",` +
				` walked AS "Walked", live_count AS "` + ciLiveCount + `",` +
				` live_bytes AS "Live size" FROM (` +
				"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn" +
				" FROM gh_artifact_total" + ciInRange + RF + deliveryNewestRow +
				" ORDER BY 2 DESC, full_name")}, &P{
				Prom: []Target{
					promTbl(fmt.Sprintf("max by (full_name, repo) (github_artifact_total_count{%s})", PF), "A"),
					promTbl(fmt.Sprintf("max by (full_name, repo) (github_artifact_total_walked{%s})", PF), "B"),
					promTbl(fmt.Sprintf("max by (full_name, repo) (github_artifact_total_live_bytes{%s})", PF), "C"),
					promTbl(fmt.Sprintf("max by (full_name, repo) (github_artifact_total_live_count{%s})", PF), "D"),
				},
				PromTF: merged(map[string]string{
					"repo": "Repository", inventoryValueCol + "A": "Declared", inventoryValueCol + "B": "Walked",
					inventoryValueCol + "C": ciLiveSize, inventoryValueCol + "D": ciLiveCount,
				}, nil),

				Opts: Opts{"sort": "Declared"},
				Desc: "Artifact storage, and how much of it was counted. Three counts, because " +
					"the live size is on neither of the other two: Declared is GitHub's own " +
					"total, which since late September 2026 counts only the artifacts it still " +
					"holds (before, it counted the expired ones too: 30,297 against 168 the day " +
					"after on one repository here, so the series breaks there), Walked is how " +
					"far the walk went, and Live is the artifacts still held among those, which " +
					"is what the live size is the size of and on github.com is now all of them, " +
					"save one read between its expiry and its deletion. A sweep's walk stops at " +
					"five pages, five hundred artifacts, and any walk stops sooner when a page " +
					"of the listing fails, the pass writing what it had read: either way Walked " +
					"is lower than " +
					"Declared and the live size is a floor rather than a total. Here it was " +
					"short by a factor of fifty six before late September, and on 2026-12-14 " +
					"one repository's walk still stopped at 500 of 12,483: without these " +
					"columns the tile above would say so nowhere. All four are the newest row of each repository, " +
					"which is the one the tile reads.",
				Overrides: []any{
					unitOf(ciLiveSize, "bytes", 120), width("Declared", 110),
					width("Walked", 100), width(ciLiveCount, 90),
				},
				GR: walkedGR, GRTF: walkedGRtf,
				GRDesc: grRows + " Without the three counts it cannot say whether that size is a floor.",
				ES:     walkedES, ESTF: walkedEStf,
			}),
	}
}
