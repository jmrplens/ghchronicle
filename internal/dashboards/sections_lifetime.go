package dashboards

import "fmt"

// Column titles the archive and rate limit tables share with their
// Elasticsearch, Graphite and Prometheus twins: the twin renames its value
// column to one of these, and a column named anything else arrives empty.
const (
	lifetimeArchived        = "Repositories archived"
	lifetimeAgeAtArchive    = "Age at archive"
	lifetimeLowestRemaining = "Lowest remaining"
	lifetimeMostUsed        = "Most used"
)

// lifetimeRunsHeld was "Workflow runs, ever" until 2.12.0: since October 2026
// GitHub no longer holds every workflow run, so the listing's total is what it
// still holds and no longer every run.
const lifetimeRunsHeld = "Workflow runs GitHub holds"

// repositoriesCreatedDesc leads with the window the panel has rather than
// explaining it in the middle, and is out here for the reason
// everyRepositoryDesc is.
const repositoriesCreatedDesc = "Every year back to the account's creation with the " +
	"`history` family on; without it, a trailing year at a time, whatever the row above " +
	"is called: the account's contributions collection offers twelve months of them per " +
	"sweep, so a fresh install sees one year here and the table reaches further back with " +
	"every year the rows are kept. Each repository the account created, dated when it was " +
	"created rather than when a sweep noticed it. Forks and private repositories are " +
	"included, which is the point: those are exactly the ones a sweep with " +
	"`include_forks` off never discovers. It names its own window rather than taking the " +
	"dashboard's, so narrowing the range at the top of the page does not narrow this table."

// everyRepositoryDesc is what the widest table on the dashboard says about
// itself, out here rather than at its call site so that the function building
// the section stays inside the maintainability the linter holds it to.
//
// Its SQL filters by RFA and not RF for the reason the last sentence gives:
// the repositories set aside for being archived have a row in gh_repo_total
// from every totals sweep and none in gh_repo from a sweep, and gh_repo is
// what the picker lists, so a week after the last backfill RF would leave the
// Archived column false on every row of the account it was added for.
const everyRepositoryDesc = "The whole life of each repository in one row: not what " +
	"happened in the dashboard range, but everything there has ever been. " + forksIncluded +
	" Sorted by commits, a fork of a busy project outranks anything the account wrote, " +
	"370,296 commits against 3,385 on the account this was measured on, so the table " +
	"opens with the account's own repositories first and the forks under them, both " +
	"ranked by commits. The fork and archived flags are columns here rather than a " +
	"filter, the title being what it is, and a click on either sorts by it. Each row is " +
	"the repository's newest reading in the range, so a count that went down, a star " +
	"taken back or a branch deleted, reads as it stands and not as its highest. With All " +
	"selected the archived repositories the picker does not list are here too, with " +
	"their current counts, as long as the collector still reads them: the default " +
	"filter walks none of their history, but every totals sweep reads this row of each " +
	"of them again, and one the configuration no longer collects is left out."

// everyRepositoryTwins is what "Every repository, ever" asks the three stores
// that do not speak SQL, out here for the reason everyRepositoryDesc is.
//
// One row per repository in every store, a repository archived inside the
// range included. It has rows under both values of the archived tag then, the
// live ones until the archive and the archived ones after it, and since a
// sweep began writing the archived ones for a repository the filter sets
// aside that is every archive under the default filter, not only under
// include_archived. The SQL stores take each repository's newest row, which
// is the archived one for such a repository, and the other three do the same
// in their own terms: the archived row where a repository has one. Graphite
// groups by full_name and then names the row by the short name the other
// stores show, naming the series by those two nodes before it groups them so
// that the grouping reads a name of two nodes and not the path inside
// keepLastValue; Elasticsearch keeps the one archived bucket that sorts last,
// true; Prometheus takes the archived series, and a live one only for a
// repository that has no archived one.
//
// One row per full_name in each, since alice/.github and acme/.github are two
// repositories: Elasticsearch buckets by it and hides the column, Graphite
// groups by it, and Prometheus keeps it as a label its merge joins on. An
// archived repository the collector no longer writes is left out where the
// store can say so: Graphite and Elasticsearch keep the archived rows of the
// last seven days, which esCollectedWindow explains, and Prometheus holds
// only what the running collector pushes.
func everyRepositoryTwins(b *builder) *P {
	rt := "gh_repo_total"
	byName := func(path string) string {
		return rowsOf(fmt.Sprintf("keepLastValue(%s)", path), gn(rt, "full_name"), gn(rt, "repo"))
	}
	gr, grtf := gTbl(rowsOf(fmt.Sprintf(`groupByNodes(group(%s, %s), "max", 0, 1)`,
		byName(rp(rt, "commits", "archived", "false")),
		byName(grCollected(rp(rt, "commits", "archived", "true")))), 1),
		"Repository", []col{{"lastNotNull", "Commits"}})
	es, estf := esTbl(rt, []any{
		b.tm("full_name", 500), b.tm("repo", 1), b.tmURL(), b.tm("fork", 2),
		b.tm("archived", 1, "_key", "desc"),
	},
		[]any{b.mNewest("commits", "pulls_merged", "issues", "releases", "stars", "branches", "tags")},
		[]named{
			{"repo.keyword", "Repository"},
			{"url.keyword", "Link"},
			{"fork.keyword", "Fork"},
			{"archived.keyword", "Archived"},
			{"commits", "Commits"},
			{"pulls_merged", "Merged"},
			{"issues", "Issues"},
			{"releases", "Releases"},
			{"stars", "Stars"},
			{"branches", "Branches"},
			{"tags", "Tags"},
		},
		[]string{ESF, "(archived.keyword:false OR " + esCollectedWindow + ")"},
		hideColumns("full_name.keyword"))
	// Each query is wrapped in an aggregation over the labels the table
	// draws, because `or` and `unless` hand back the series as they are,
	// metric name included, and the merge that joins the seven columns
	// joins on every label the frames share: seven metric names were seven
	// rows per repository, one number each (the 2.6.1 review, on hello-world).
	// max rather than sum, so that two series of one repository, should the
	// selection ever leave two, read as one reading and not as their total.
	var prom []Target
	for i, field := range []string{
		"commits", "pulls_merged", "issues", "releases", "stars", "branches", "tags",
	} {
		archived := fmt.Sprintf(`github_repo_total_%s{archived="true",%s}`, field, PF)
		prom = append(prom, promTbl(fmt.Sprintf(
			"max by (full_name, repo, fork, archived) (%s or (github_repo_total_%s{%s} unless on (full_name) %s))",
			archived, field, PF, archived,
		), string(rune('A'+i))))
	}
	return &P{Prom: prom, GR: gr, GRTF: grtf, ES: es, ESTF: estf}
}

// ── Lifetime ────────────────────────────────────────────────────────────────

// lifetime is the numbers that are true since the beginning, as one row each.
//
// Every other section counts rows over the dashboard range. These are asked of
// GitHub, which counts them itself: search reports a total for any query and
// GraphQL reports one for any connection. That is what makes them instant
// here, right on the first sweep of a fresh install, and what stops a store
// being asked to scan its whole history to answer "how many ever".
func lifetime(b *builder) []Panel {
	// Fork and Archived are columns, not a filter. The backfill of 2026-09
	// brought 22 forks and 17 archived repositories into the picker, and this
	// table ranks by commits, so its first eight rows became forks of other
	// people's projects with 0 merged, 0 issues, 0 releases and 0 stars, the
	// account's own first repository ninth. Filtering them out is not right
	// either: the title says every repository, ever. So the two tags GitHub
	// already gives are shown, and one click on either column sorts by them.
	// The columns were not enough on their own: labeled or not, the first
	// screen was still eight rows of somebody else's project. The table now
	// opens sorted by Fork and then by commits, which puts the account's own
	// work first and still lists every repository (see sort_leading).
	// Third and fourth, not last: the sorted column has to stay beside the
	// first for the phone, so Commits keeps second place and the two flags
	// take the next two. At 430 pixels that is Repository, Commits and Fork
	// inside the 380 the table has.
	// The newest row of each repository in the range, not the largest value
	// of each column: stars, branches, tags, releases and open issues all go
	// down, and MAX() read the range's peak as the count. Measured on
	// 2026-09-27 against the production store over thirty days:
	// jmrplens/FFT2octave read 4 stars, from a backfill on 2026-09-18, where
	// GitHub and its newest row said 3. Commits and merges only grow, so the
	// newest row is also their largest. One row per full_name, as the
	// Overview counts them, so two owners' repositories of one name are two
	// rows, and the url is the newest row's rather than a column the rows
	// are split on. The filter sits a level below the window, which
	// setAsideCollected says why.
	repos := `SELECT repo AS "Repository", commits AS "Commits",` +
		` fork AS "Fork", archived AS "Archived",` +
		` pulls_merged AS "Merged", issues AS "Issues",` +
		` releases AS "Releases", stars AS "Stars",` +
		` branches AS "Branches", tags AS "Tags", url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn FROM (" +
		"SELECT time, full_name, repo, commits, fork, archived, pulls_merged, issues," +
		" releases, stars, branches, tags, url" +
		" FROM gh_repo_total WHERE $__timeFilter(time) AND " + RFA +
		") f) x WHERE rn = 1 ORDER BY 2 DESC, full_name"
	twins := everyRepositoryTwins(b)

	// The two dated measurements on the row below sit years outside any range a
	// reader picks for the rest of the page, so both tables name their own
	// window the way "Contributions by year" does rather than take the
	// dashboard's. Not date_bin either: toPG has no translation for a one year
	// bin and panics the generator.
	const everSince = " WHERE " + wholeHistory
	created := `SELECT repo AS "Repository", time AS "Created", fork AS "Fork",` +
		` private AS "Private", url AS "Link" FROM gh_repo_created` + everSince +
		" ORDER BY time DESC, full_name"
	// No repository filter, in any store: the $repo variable lists the
	// repositories a sweep collects, and these rows are the ones the filter
	// set aside, so "All" would name none of them and the table would be
	// empty on the account it was made for. Measured: seventeen rows in the
	// store, none on the panel, until the filter came off.
	archived := `SELECT repo AS "Repository", time AS "Archived",` +
		` age_days_at_archive AS "Age at archive", url AS "Link"` +
		" FROM gh_repo_archived" + everSince + " ORDER BY time DESC, full_name"
	// gh_workflow_run_total is current state rewritten on every sweep, so the
	// newest row per repository is the count; adding the range up would
	// multiply it by however many sweeps landed in the range. It is the runs
	// GitHub still holds, and since October 2026 not every run ever: on
	// 2026-10-11 jmrplens/jmrp.io's fell from 4,527 to 19, and of the runs
	// before that day GitHub lists only the newest of each workflow. Nor is it replaced by a count of gh_workflow_run
	// with no time filter, which would outlive GitHub's but reaches InfluxDB 3
	// Core's file limit over a year of rows, the reason the total exists.
	// Ten bars and the rest folded: twenty two labels in eight units of height
	// were seven pixels each and overlapped. A repository is a bar by its full
	// name and named by repoNameSQL, since the fold groups by the label.
	runsHeld := otherRows(`SELECT `+repoNameSQL+` AS "Repository", runs AS "Runs",`+
		" ROW_NUMBER() OVER (ORDER BY runs DESC, full_name) AS rn FROM ("+
		"SELECT repo, full_name, runs, ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn"+
		" FROM gh_workflow_run_total WHERE $__timeFilter(time) AND "+RF+
		") x WHERE rn = 1", "Repository", "Runs", 10)
	rcr, rar, wrt := "gh_repo_created", "gh_repo_archived", "gh_workflow_run_total"

	// No repository filter in any store: gp() with a wildcard node here, the
	// way the gh_contribution_repo panel does it, and no ESF on the documents.
	// `repo` is the bare name here like everywhere else now, so the $repo
	// variable would match it, but the variable is built from gh_repo, which
	// is the repositories the sweep collects. This measurement is here for the
	// ones it does not: forks and private repositories that include_forks off
	// never discovers. Filtering by that list would hide exactly the rows the
	// panel exists for.
	createdGR, createdGRtf := gTbl(grGroupBy(counted(gp(rcr, "created")), rcr, "sum", "repo"),
		"Repository", []col{{"sum", "Created"}})
	// esRaw rather than a bucket aggregation, and that is what makes the two
	// string columns possible: `fork` and `private` reach Grafana as the
	// document's own values, where a top_metrics over either would hand the
	// plugin a string and panic it.
	createdES, createdEStf := b.esRaw(rcr, 500, []named{
		{"@timestamp", "Created"},
		{"repo", "Repository"},
		{"fork", "Fork"},
		{"private", "Private"},
		{"url", "Link"},
	}, nil)

	// gh_repo_archived does carry the bare `repo`, so it takes the filter
	// normally.
	archivedGR, archivedGRtf := gTbl(rowsOf(gp(rar, "age_days_at_archive"), gn(rar, "repo")),
		"Repository", []col{{"lastNotNull", lifetimeAgeAtArchive}})
	archivedES, archivedEStf := b.esRaw(rar, 500, []named{
		{"@timestamp", "Archived"},
		{"repo", "Repository"},
		{"age_days_at_archive", lifetimeAgeAtArchive},
		{"url", "Link"},
	}, nil)

	runsGR, runsGRtf := gTbl(grOtherBy(10, "sortByMaxima", rowsOf(fmt.Sprintf("keepLastValue(%s)", rp(wrt, "runs")),
		gn(wrt, "repo"))), "Repository", []col{{"lastNotNull", "Runs"}})
	runsES, runsEStf := esTbl(wrt, b.tmRepo(500), []any{b.mNewest("runs")},
		[]named{{"repo.keyword", "Repository"}, {"runs", "Runs"}}, []string{ESF},
		hideColumns(panelFullNameField))

	return []Panel{
		fieldGroup(b, "gh_account_total", "Since the account began", box{W: 24, H: 5, X: 0, Y: 0}, []named{
			{"pulls_merged", "Pull requests merged"},
			{"pulls_reviewed", "Pull requests reviewed"},
			{"commits", "Commits"},
			{"issues_opened", "Issues opened"},
			{"pulls_merged_elsewhere", "Merged elsewhere"},
			// Threads, not comments: search counts each issue or pull request
			// once however many comments the account left on it.
			{"commented_elsewhere", "Threads commented elsewhere"},
		}, &P{
			Desc: "Every pull request this account has had merged, anywhere, and every one " +
				"it has reviewed, including in repositories it does not own; the public " +
				"commits attributed to it, from the commit search index; the issues it " +
				"opened; and the two numbers a sweep over one's own repositories cannot " +
				"see at all, both about repositories the account does not own: its pull " +
				"requests merged there, and the issues and pull requests it commented on " +
				"there, each counted once however many comments it left. All counted by " +
				"GitHub's own search rather than by adding up rows.",
		}),
		panel("table", "Every repository, ever", box{W: 24, H: 12, X: 0, Y: 5},
			[]Target{sqlT(repos)}, &P{
				Prom: twins.Prom,
				PromTF: merged(map[string]string{
					"repo": "Repository", "fork": "Fork", "archived": "Archived",
					panelValueA: "Commits", panelValueB: "Merged",
					panelValueC: "Issues", panelValueD: "Releases", panelValueE: "Stars",
					panelValueF: "Branches", panelValueG: "Tags",
				}, nil),

				Opts: Opts{"sort": "Commits", "sort_leading": "Fork"},
				Desc: everyRepositoryDesc,
				Overrides: []any{
					linkOn("Repository"), width("Fork", 70), width("Archived", 90),
				},
				GR: twins.GR, GRTF: twins.GRTF, GRDesc: grRows + " " + grArchivedWindow,
				ES: twins.ES, ESTF: twins.ESTF, ESDesc: esArchivedWindow,
			}),
		// The description leads with the window rather than explaining it in
		// the middle. The row above this says Lifetime and the panel beside it
		// genuinely reaches back nine years, so on the account this was read
		// against, where the contributions collection had given 38 of 59
		// repositories and none older than 2025-12-14, a reader concluded
		// nothing had been created before December. The title is not where the
		// window can go, and length is not the reason: twenty-nine characters
		// fit on a phone (TestTitlesFitAPhone) and "Repositories created (1y)"
		// is twenty-five. It is that any title naming a window stops being
		// true, this table gaining a year for every year the rows are kept, and
		// a title that ages is worse than one that says less.
		panel("table", "Repositories created", box{W: 8, H: 8, X: 0, Y: 17}, []Target{sqlT(created)}, &P{
			// The exporter reduces this measurement to a count, so the answer
			// here is a real one and it is a smaller one. Said rather than
			// replaced by a text panel: how many repositories were created, and
			// how many of them were forks, is the part that survives.
			Prom: []Target{promTbl("sum by (fork) (github_repos_created_count)")},
			PromTF: []any{organize(map[string]string{
				"fork": "Fork", "Value": "Repositories",
			}, []string{"user"})},
			PromDesc: "The exporter reduces `gh_repo_created` to a count by user and fork, so " +
				"Prometheus can say how many repositories were created and how many of " +
				"them were forks, and can name none of them: the repository is not a " +
				"label on that gauge, and whether one is private is not either, so the " +
				"Private column is not in this table. It is the rows of the last sweep: a " +
				"trailing year, or every year when `history` ran in it, and never the years " +
				"the other stores have kept.",
			Desc: repositoriesCreatedDesc,
			Overrides: []any{
				when("Created"), width("Fork", 70), width("Private", 80), linkOn("Repository"),
			},
			PromOver: []any{barCell("Repositories", "short", 200)},
			GR:       createdGR, GRTF: createdGRtf,
			GRDesc: grRange + " Graphite has no way to list by date either, so each " +
				"repository created inside the range is one row named from the path, and " +
				"the column counts the creation itself, which is one on every row. A row " +
				"is one number, so the Fork and Private flags are not in this table.",
			ES: createdES, ESTF: createdEStf, ESDesc: esRange,
		}),
		panel("table", lifetimeArchived, box{W: 8, H: 8, X: 8, Y: 17}, []Target{sqlT(archived)}, &P{
			// Counted, so the count is not all that survives: the reduction
			// takes the mean of every number the archived rows carried, and
			// `age_days_at_archive` is one of them. Two of the panel's four
			// columns rather than one, on the `owner` both queries carry, which
			// is what the merge joins them on before it is dropped.
			Prom: []Target{
				promTbl("sum by (owner) (github_repos_archived_count)", "A"),
				promTbl("avg by (owner) (github_repos_archived_age_days_at_archive_mean)", "B"),
			},
			PromTF: merged(map[string]string{
				panelValueA: lifetimeArchived, panelValueB: lifetimeAgeAtArchive,
			}, nil),

			// The count stands for the repositories the SQL stores list.
			PromAt: map[string]string{lifetimeArchived: "Repository"},
			PromDesc: "The exporter reduces `gh_repo_archived` to a count by owner, which names " +
				"the account and not the repository, so Prometheus holds how many have " +
				"been archived and how long they lived on average, and neither which they " +
				"were nor when.",
			Desc: "`gh_repo_total` tags `archived` as a boolean stamped now, so eighteen " +
				"archived repositories read as one undifferentiated fact. Dated at " +
				"`archivedAt` the clear-outs are visible as the batches they were: eight " +
				"of them within eight seconds of each other on one day. The default " +
				"filter leaves archived repositories out of every collector, but not " +
				"out of this table: the listing a sweep already pays for says which " +
				"are archived, and each gets this one row from one query per `totals` " +
				"sweep, so the table exists from the first sweep. An archived fork under the " +
				"default fork rule is the one kind left out. A live repository produces " +
				"no row, so counting the rows is counting the archive. It names its own " +
				"window as well, so the dashboard's range leaves this table alone, and it " +
				"takes no repository filter: the variable lists the repositories a sweep " +
				"collects, and these are the ones it set aside.",
			Overrides: []any{
				when("Archived"), unitOf(lifetimeAgeAtArchive, "d", 130), linkOn("Repository"),
			},
			GR: archivedGR, GRTF: archivedGRtf,
			GRDesc: grRange + " Graphite names each row from the path, so the column is the " +
				"age at archive and the date it was archived on is gone.",
			ES: archivedES, ESTF: archivedEStf, ESDesc: esRange,
		}),
		panel("barchart", lifetimeRunsHeld, box{W: 8, H: 8, X: 16, Y: 17}, []Target{sqlT(runsHeld)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				"topk(10, max by (full_name, repo) (github_workflow_run_total_runs{%s}))", PF,
			))},
			PromDesc: "Prometheus shows the ten and folds nothing.",
			PromTF: []any{organize(map[string]string{
				"repo": "Repository", "Value": "Runs",
			}, nil)},
			Desc: "The run listing's own total_count, which since October 2026 is the " +
				"runs GitHub still holds and not every run ever: on every repository here it " +
				"fell on 2026-10-11, on one from 4,527 to 19, and of the runs before that day " +
				"GitHub lists only the newest of each workflow, why is not known. The runs the stores hold, which outlive GitHub's, are the " +
				"gh_workflow_run rows the Continuous integration section counts over the range. The run walk " +
				"sees the newest few hundred by design, so this is the only count of what " +
				"GitHub holds, and one InfluxDB 3 Core will not let a reader compute from " +
				"the rows. A snapshot rewritten every sweep, so this is the newest value per " +
				"repository rather than the sweeps added up. The ten repositories with the " +
				"most runs are named; the rest are one bar called other.",
			GR: runsGR, GRTF: runsGRtf,
			ES: runsES, ESTF: runsEStf, ESDesc: esUnfolded(500, "repositories", "bar"),
		}),
	}
}

// ── The collector itself ────────────────────────────────────────────────────

// collector is what the collector has left to spend.
//
// GitHub runs fifteen independent budgets and this tool reads them in order to
// brake. A family skipped because a bucket was spent looks exactly like a
// family with nothing to report, and this section is the only place the
// difference shows.
func collectorSection(b *builder) []Panel {
	// The share of each bucket that is spent, as the newest reading in each
	// bin. The remaining count was the wrong axis: scim at 15,000 and the
	// runner registration bucket at 10,000 flattened core and graphql, the
	// two at 5,000 that actually brake a sweep, into the bottom of the chart.
	// Only the buckets that were ever used. Eleven series for eight buckets
	// this account has never touched (actions_runner_registration,
	// audit_log_streaming, integration_manifest, enterprise_token_inventory,
	// dependency_snapshots and the rest) put eleven entries into 125 pixels
	// of legend above an empty 243 pixel plot: over two years the mean share
	// per weekly bucket rounds to zero and the axis topped out at 0.25 per
	// cent. The three that are used are the panel. "Every bucket" beside it
	// still lists every bucket the store holds a reading of, with their Most
	// used at 0, which is where the absence belongs.
	budget := "SELECT time, series, used FROM (" +
		"SELECT time, resource AS series, used_ratio AS used," +
		" MAX(used_ratio) OVER (PARTITION BY resource) AS ever FROM (" +
		"SELECT " + timeBin + ", resource, used_ratio, ROW_NUMBER() OVER (PARTITION BY" +
		" $__dateBin(time), resource ORDER BY time DESC) AS rn FROM gh_rate_limit" +
		" WHERE $__timeFilter(time) AND limit > 30) x WHERE rn = 1) y" +
		" WHERE ever > 0 ORDER BY 1"
	tableQ := `SELECT resource AS "Bucket", MAX(used) AS "Most used", MAX(limit) AS "Limit",` +
		` MIN(remaining) AS "Lowest remaining"` +
		" FROM gh_rate_limit WHERE $__timeFilter(time) GROUP BY 1 ORDER BY 2 DESC, 1"
	rl := "gh_rate_limit"

	// The extremes of the range in every store, as the SQL takes them. The
	// newest reading stood under these names in Graphite and Elasticsearch,
	// so a bucket spent to its last request an hour ago read as untouched
	// there once it had refilled. Consolidated by the least too, since the
	// average of a narrow panel's points would lift the lowest.
	bucketsGR, bucketsGRtf := gTbl(rowsOf(fmt.Sprintf(`consolidateBy(%s, "min")`, gp(rl, "remaining")),
		gn(rl, "resource")), "Bucket", []col{{"min", lifetimeLowestRemaining}})
	bucketsES, bucketsEStf := esTbl(rl, []any{b.tm("resource", 20)},
		[]any{b.mMax("limit"), b.mMin("remaining"), b.mMax("used")},
		[]named{
			{"resource.keyword", "Bucket"},
			{"limit", "Limit"},
			{"remaining", lifetimeLowestRemaining},
			{"used", lifetimeMostUsed},
		}, nil)

	// What the sweep says about itself, which until this row had it it said
	// to nobody but the journal. A family writes one row per sweep whether or
	// not anything failed, and one more per repository it could not collect,
	// so the left table is every family that ran and the right one is what
	// each of them lost. Neither takes the repository variable: the left rows
	// belong to no repository, and a repository a sweep could not collect may
	// be one the variable does not list, since the variable is built from
	// gh_repo and that is a row the same sweep may have failed to write.
	cf := "gh_collector_family"
	// Grouped by the reason as well as by the family, because the two kinds of
	// failure a reader has to tell apart land in the same column otherwise: a
	// spent search budget is not the 502 that cost a repository its whole
	// history, and sorted by the same number they read the same.
	// Sweeps is the denominator that makes Failures a proportion rather than a
	// number that grows with the range: a family that fails on every sweep
	// reads 2880 of 2880 over thirty days, not 2880 out of a repository count
	// it has nothing to do with.
	ranQ := `SELECT family AS "Family", SUM(failed) AS "Failures", reason AS "Why",` +
		` COUNT(*) AS "Sweeps", MAX(repos) AS "Repositories"` +
		" FROM " + cf + " WHERE $__timeFilter(time) AND scope = 'family'" +
		" GROUP BY 1, 3 ORDER BY 2 DESC, 1, 3"
	lostQ := `SELECT time AS "When", family AS "Family", repo AS "Repository",` +
		` reason AS "Why", error AS "What GitHub said" FROM ` + cf +
		" WHERE $__timeFilter(time) AND scope = 'repo' ORDER BY time DESC, family, full_name, reason LIMIT 100"

	ranGR, ranGRtf := gTbl(rowsOf(gp(cf, "failed", "scope", scopeFamilyTag),
		gn(cf, "family"), gn(cf, "reason")),
		"Family, why", []col{{"sum", collectorFailures}})
	ranES, ranEStf := esTbl(cf, []any{b.tm("family", 40), b.tm("reason", 20)},
		[]any{b.mSum("failed"), b.mCount(), b.mMax("repos")},
		[]named{
			{"family.keyword", "Family"},
			{"reason.keyword", "Why"},
			{"f", collectorFailures},
			{"s", "Sweeps"},
			{"r", "Repositories"},
		}, []string{`scope.keyword:"` + scopeFamilyTag + `"`})

	lostGR, lostGRtf := gTbl(rowsOf(gp(cf, "failed", "scope", scopeRepoTag),
		gn(cf, "family"), gn(cf, "repo"), gn(cf, "reason")),
		"Family, repository, why", []col{{"sum", collectorFailures}})
	lostES, lostEStf := b.esRaw(cf, 100, []named{
		{panelESTime, "When"},
		{"family", "Family"},
		{"repo", "Repository"},
		{"reason", "Why"},
		{"error", "What GitHub said"},
	}, []string{`scope.keyword:"` + scopeRepoTag + `"`})

	return []Panel{
		panel("timeseries", "Rate budget used", box{W: 12, H: 11, X: 0, Y: 0},
			[]Target{sqlTS(budget)}, &P{
				Prom: []Target{promq("github_rate_limit_used_ratio and on (resource) (github_rate_limit_limit > 30)",
					legend("{{resource}}"))},
				Opts:    Opts{"unit": "percentunit", "fill": 0, "interval": "5m"},
				SQLOpts: seriesOpts,
				Desc: "The share of each bucket spent, which puts a bucket of five thousand " +
					"and one of fifteen thousand on the same axis. The buckets worth " +
					"watching, which are the ones with more than thirty requests in them: " +
					"search has thirty a minute and would flatten the axis. A bucket this " +
					"account never touched is left out of the chart entirely, since its flat " +
					"zero was still a legend entry; \"Every bucket\" beside this lists every " +
					"one of them, and a Most used of 0 is where that absence belongs. A reading " +
					"taken at each sweep, so the curve starts the day the collector did. " +
					bucketFollowsRange,
				// The newest reading of each bucket, as the SQL's ROW_NUMBER
				// keeps it.
				GR: []Target{grq(fmt.Sprintf(`aliasByNode(summarize(keepLastValue(%s), %s, "last"), %d)`,
					gp(rl, "used_ratio"), grBin("5m"), gn(rl, "resource")))},
				ES:     []Target{b.esDaily(rl, b.mMax("used_ratio"), "resource", "5m", nil, "")},
				ESDesc: "In Elasticsearch each point is the largest reading of its bucket.",
			}),
		panel("table", "Every bucket", box{W: 12, H: 11, X: 12, Y: 0}, []Target{sqlT(tableQ)}, &P{
			Prom: []Target{
				promTbl("max by (resource) (max_over_time(github_rate_limit_limit[$__range]))", "A"),
				promTbl("min by (resource) (min_over_time(github_rate_limit_remaining[$__range]))", "B"),
				promTbl("max by (resource) (max_over_time(github_rate_limit_used[$__range]))", "C"),
			},
			PromTF: merged(map[string]string{
				"resource": "Bucket", panelValueA: "Limit",
				panelValueB: lifetimeLowestRemaining, panelValueC: lifetimeMostUsed,
			}, nil),

			Opts: Opts{"sort": lifetimeMostUsed},
			Desc: "Every budget GitHub reports, and the one that runs out first decides what " +
				"a sweep can collect. Reading them costs nothing: GET /rate_limit is free. " +
				"Most used is the most any reading in the range had spent, and Lowest " +
				"remaining the least any had left, so a bucket spent an hour ago still says " +
				"so after it has refilled.",
			GR: bucketsGR, GRTF: bucketsGRtf,
			GRDesc: grRows,
			ES:     bucketsES, ESTF: bucketsEStf,
		}),
		panel("table", "Every family", box{W: 12, H: 9, X: 0, Y: 11}, []Target{sqlT(ranQ)}, &P{
			Prom: []Target{
				promTbl("sum by (family, reason) (github_collector_family_failed{scope=\""+scopeFamilyTag+"\"})", "A"),
				promTbl("sum by (family, reason) (github_collector_family_repos{scope=\""+scopeFamilyTag+"\"})", "B"),
			},
			PromTF: merged(map[string]string{
				"family": "Family", "reason": "Why",
				panelValueA: collectorFailures, panelValueB: "Repositories",
			}, []string{"scope"}),

			PromDesc: sweepCount + " There is no Sweeps column here for the same reason: " +
				"the exporter holds one sweep, so the count would be one on every row.",
			Opts: Opts{"sort": collectorFailures},
			Overrides: []any{
				barCell(collectorFailures, "short", 100),
				width("Why", 110), width("Sweeps", 80), width("Repositories", 100),
			},
			Desc: "Every collector that ran in the range, with what stopped it where " +
				"something did, how many sweeps it ran in, and the most repositories one " +
				"of those sweeps asked it about. For commits, issueevents and issues that " +
				"count includes the repositories the movement query found nothing new in, " +
				"which the family left unread and wrote no row for. A family with no row " +
				"here did not run at all, which is " +
				"the one thing an empty panel could never say: not due, switched off, or " +
				"skipped because a rate budget was spent. Why is what separates the two " +
				"kinds of failure that would otherwise read alike: a spent search budget " +
				"sorts apart from the 502 that cost a repository its history, " +
				"and a family that had both has a row for each. Failures is the sweep's " +
				"own count, so a family that failed on some of its repositories and was " +
				"still marked as having run says so here; a batched query that failed " +
				"names no repository and counts as one. One row here is not a family: " +
				"`discover` is the repository listing, which every family depends on, and " +
				"it appears only when it failed, because a listing that worked is stated " +
				"by every other row of the same sweep. No repository filter: these rows " +
				"belong to the collector rather than to a repository.",
			GR: ranGR, GRTF: ranGRtf, GRDesc: grRows,
			ES: ranES, ESTF: ranEStf,
		}),
		panel("table", "What failed, and where", box{W: 12, H: 9, X: 12, Y: 11}, []Target{sqlT(lostQ)}, &P{
			Prom: []Target{promTbl(
				"github_collector_family_failed{scope=\"" + scopeRepoTag + "\"}",
			)},
			PromTF: []any{organize(map[string]string{
				"family": "Family", "repo": "Repository", "reason": "Why",
				"Value": collectorFailures,
			}, []string{"scope"})},
			PromDesc: "In Prometheus this is the last sweep's failures rather than the " +
				"range's, a gauge carries no date of its own and the exporter no message, so " +
				"the When and What GitHub said columns of the InfluxDB dashboard are absent here.",
			Overrides: []any{when("When"), repoColumn(), width("Why", 90)},
			Desc: "One row per repository one collector could not collect, newest first: " +
				"which family, which repository, and what GitHub answered. This is where " +
				"an empty row of the dashboard gets its explanation. Measured on this " +
				"account on 2026-09-16, before there was anything to read it from: five " +
				"repositories held no workflow run or job at all, each because one call " +
				"for the jobs of one run had answered 502 once, and the Continuous " +
				"integration row was drawn over an account missing its five busiest " +
				"repositories. An empty table is the good case. No repository filter: a " +
				"repository a sweep could not collect may be one the filter does not " +
				"list, since the filter is built from rows the same sweep writes.",
			GR: lostGR, GRTF: lostGRtf, GRDesc: grRows,
			ES: lostES, ESTF: lostEStf,
			ESDesc: "In Elasticsearch this lists the newest 100 documents and the panel " +
				"sorts them.",
		}),
	}
}
