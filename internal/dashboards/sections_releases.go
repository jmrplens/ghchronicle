package dashboards

import (
	"fmt"
	"slices"
)

// ── Releases ────────────────────────────────────────────────────────────────

func releases(b *builder) []Panel {
	totalSQL := latestSumSQL("gh_release", "downloads", "tag")
	// The release page rides beside the bars as a hidden column, which is
	// what a click on a bar opens. A release is a tag of a repository by its
	// full name, and its bar is named by repoNameSQL.
	byTag := `SELECT (` + repoNameSQL + `) || ' ' || tag AS "Release", downloads AS "Downloads",` +
		` url AS "Page" FROM (` +
		"SELECT repo, full_name, tag, downloads, url, ROW_NUMBER() OVER (PARTITION BY full_name, tag" +
		" ORDER BY time DESC) AS rn FROM gh_release WHERE $__timeFilter(time) AND " + RF +
		") x WHERE rn = 1 AND downloads > 0 ORDER BY 2 DESC, full_name, tag LIMIT 12"
	// How many releases have been downloaded at all: the number beside the
	// total, so the tile above it is not the only thing in its column. A
	// release is a tag of a repository by its full name, as in the total.
	countSQL := "SELECT COUNT(*) AS value FROM (SELECT repo, tag, downloads," +
		" ROW_NUMBER() OVER (PARTITION BY full_name, tag ORDER BY time DESC) AS rn" +
		" FROM gh_release WHERE $__timeFilter(time) AND " + RF +
		") x WHERE rn = 1 AND downloads > 0"
	// An asset's url is the file itself, so the column says Download; the
	// release page comes from gh_release, joined on the tag, and is the
	// row's Link, so a reader can open the notes without fetching the binary.
	// Joined in the repository of the same full name, since two owners'
	// repositories of one name can both have a v1.0.0.
	release := "SELECT full_name, tag, url, ROW_NUMBER() OVER (PARTITION BY full_name, tag" +
		" ORDER BY time DESC) AS rn FROM gh_release WHERE $__timeFilter(time) AND " + RF
	assets := `SELECT a.asset AS "Asset", a.downloads AS "Downloads", a.tag AS "Tag",` +
		` a.repo AS "Repository", a.size_bytes AS "Size",` +
		` a.url AS "Download", r.url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, tag, asset ORDER BY time DESC) AS rn" +
		" FROM gh_release_asset WHERE $__timeFilter(time) AND " + RF + ") a" +
		" LEFT JOIN (" + release + ") r ON r.full_name = a.full_name AND r.tag = a.tag AND r.rn = 1" +
		" WHERE a.rn = 1 ORDER BY a.downloads DESC, a.full_name, a.tag, a.asset LIMIT 40"
	rl, ra := "gh_release", "gh_release_asset"

	// Each tag's newest row in the range, which is where it was last set but
	// for a lightweight tag moved back to an older commit, and whether a
	// release of that tag was published. A deleted tag's rows stay, so it is
	// still listed. The release side is
	// bounded by the range widened by a week, not unbounded, which would open
	// every file of gh_release_published: a release is published at or after
	// the moment its tag was set, so a release of every tag listed in the
	// range is published after the range opens, and the week is room for a
	// lightweight tag, dated at its commit, set on a commit made before the
	// range. The one release it can miss is of a tag deleted and set again
	// more than a week after its release was published, whose newest row is
	// then dated after that release.
	tags := `SELECT t.tag AS "Tag", t.time AS "Tagged", t.repo AS "Repository",` +
		` t.annotated AS "Annotated", r.tag IS NOT NULL AS "Released", t.url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, tag ORDER BY time DESC) AS rn" +
		" FROM gh_tag WHERE $__timeFilter(time) AND " + RF + ") t" +
		" LEFT JOIN (SELECT DISTINCT full_name, tag FROM gh_release_published" +
		" WHERE time >= " + rangeOpenedWeekBefore + " AND " + RF + ") r" +
		" ON r.full_name = t.full_name AND r.tag = t.tag" +
		" WHERE t.rn = 1 ORDER BY t.time DESC, t.full_name, t.tag LIMIT 25"
	tg := "gh_tag"
	// Graphite holds a tag's 1 at the date it was set and keeps no name it
	// can sort by date, so its twin counts the tags set in the range per
	// repository.
	tagsGR, tagsGRtf := gTbl(grGroupBy(rp(tg, "tags"), tg, "sum", "repo"),
		"Repository", []col{{"sum", "Tags"}})
	// Every document of the range, newest first: a raw query joins nothing,
	// so there is no Released column, and a tag moved inside the range is
	// listed at each place it was set.
	tagsES, tagsEStf := b.esRaw(tg, 25, []named{
		{"tag", "Tag"},
		{"@timestamp", "Tagged"},
		{"repo", "Repository"},
		{"annotated", "Annotated"},
		{"url", "Link"},
	}, []string{ESF})

	// A release nobody has downloaded is left out, as the SQL stores' WHERE
	// leaves it out: a series of zeros is not an empty one, so Graphite drew
	// it as a bar of nothing and Elasticsearch as a row of 0, and the chart
	// the other stores draw had a release more in these two.
	byTagGR, byTagGRtf := gTbl(topRows(fmt.Sprintf("removeBelowValue(%s, 1)", rp(rl, "downloads")),
		12, gn(rl, "repo"), gn(rl, "tag")),
		"Release", []col{{"lastNotNull", "Downloads"}})
	byTagES, byTagEStf := esTbl(rl, slices.Concat([]any{b.tm("tag", 500)}, b.tmRepo(50), []any{b.tmURL()}),
		[]any{b.mNewest("downloads")},
		[]named{
			{"tag.keyword", "Release"},
			{"repo.keyword", "Repository"},
			{"url.keyword", "Page"},
			{"d", "Downloads"},
		},
		[]string{ESF}, hideColumns(panelFullNameField))

	assetsGR, assetsGRtf := gTbl(topRows(rp(ra, "downloads"), 40,
		gn(ra, "repo"), gn(ra, "tag"), gn(ra, "asset")),
		"Asset", []col{{"lastNotNull", "Downloads"}})
	// The same shape for the panel below, and it is the shape that was
	// missing. A Graphite target handed to a table panel with no reduction is
	// rendered as the frame it is, one row per storage slot: this drew seven
	// hundred and twenty hourly rows under a single column headed with the
	// whole expression, while its own description promised the one row per
	// series every other Graphite table here gives. The sum of a
	// nonNegativeDerivative over the range is what the SQL twin computes as
	// the last value less the first.
	gainedGR, gainedGRtf := gTbl(rowsOf(fmt.Sprintf(
		`limit(sortBy(nonNegativeDerivative(%s), "sum", true), 25)`,
		rp(ra, "downloads"),
	), gn(ra, "repo"), gn(ra, "tag"), gn(ra, "asset")),
		"Asset", []col{{"sum", "Gained"}})
	assetsES, assetsEStf := esTbl(ra, append(b.tmRepo(50), b.tm("tag", 500), b.tm("asset", 40), b.tmURL()),
		[]any{b.mNewest("downloads", "size_bytes")},
		[]named{
			{"repo.keyword", "Repository"},
			{"tag.keyword", "Tag"},
			{"asset.keyword", "Asset"},
			{"url.keyword", "Download"},
			{"downloads", "Downloads"},
			{"size_bytes", "Size"},
		}, []string{ESF}, hideColumns(panelFullNameField))

	return []Panel{
		// One group in the column beside the chart, not two tiles with the
		// chart between them: on a phone, which stacks by position, the
		// second number arrived after the chart that explains it.
		statGroup("Downloads", box{W: 6, H: 8, X: 0, Y: 0}, []Target{
			sqlT(namedValue(totalSQL, "Total")),
			{Kind: "sql", Format: "table", Ref: "B", SQL: namedValue(countSQL, "Releases")},
		}, &P{
			Prom: []Target{
				promAggregated("A", "Total", fmt.Sprintf("sum(github_release_downloads{%s})", PF)),
				promCounted("B", "Releases", fmt.Sprintf(
					"count(sum by (full_name, tag) (github_release_downloads{%s}) > 0)", PF,
				)),
			},
			Desc: "Release asset downloads, counted by GitHub since each release was " +
				"published, and how many releases have been downloaded at all, as of the " +
				"newest reading of each. A repository is counted by its full name, so two " +
				"owners' repositories of one name are two.",
			GR: []Target{
				grNamed("A", "Total", latestSum(rp(rl, "downloads"))),
				// Graphite counts the series with a download in them; a series
				// is a release, so this is the same number. With none left
				// countSeries answers nothing rather than 0, and the tile was
				// missing where COUNT(*) reads 0, so it falls back as
				// countTotal does.
				grNamed("B", "Releases", fmt.Sprintf(
					"fallbackSeries(countSeries(removeEmptySeries(removeBelowValue(keepLastValue(%s), 1))), constantLine(0))",
					rp(rl, "downloads"),
				)),
			},
			// The total is the newest document of each release added up by
			// the panel, and the release count one value beside it.
			ES: func() []Target {
				total := b.esLatestSum("A", "Total", rl, "downloads", "tag")
				return []Target{
					total, b.esNameOnly(total, "C", "Total"),
					b.esNamedTotal("B", "Releases", rl, b.mUniq("tag"), ESF),
				}
			}(),
			ESTF: esSumPerName(),
			// Every release is a row each time the releases are read, 0
			// downloads and all, so no row is no release.
			Overrides: []any{noValueOf("Total", "no releases")},
			ESDesc: "In Elasticsearch the second counts distinct tags, downloaded or not: a " +
				"cardinality cannot be filtered on the newest value.",
		}),
		panel("barchart", "Downloads by release", box{W: 18, H: 8, X: 6, Y: 0}, []Target{sqlT(byTag)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				`label_join(topk(12, sum by (full_name, repo, tag) (github_release_downloads{%s}) > 0),`+
					` "release", " ", "repo", "tag")`, PF,
			))},
			PromTF: []any{organize(map[string]string{"release": "Release", "Value": "Downloads"},
				[]string{"repo", "tag"})},
			Desc:      "The twelve most downloaded releases. A click on a bar opens the release page.",
			Overrides: barLink("Downloads", "Page", "Open the release"),
			GR:        byTagGR, GRTF: byTagGRtf,
			GRDesc: "Graphite names each bar repository and tag from the path.",
			// A bar chart names its bars by its first string field, and the
			// repository's bucket stands ahead of the tag's in the frame, so
			// both of the suite's releases were bars called hello-world.
			ES: byTagES, ESTF: append(byTagEStf, aboveZero("Downloads"), columnOrder("Release")),
			ESDesc: "In Elasticsearch the bars are named by tag; the repository is the next column.",
		}),
		panel("table", "Release assets", box{W: 24, H: 9, X: 0, Y: 8}, []Target{sqlT(assets)}, &P{
			PromNote: cannot("every release asset with its download count and size, forty "+
				"at a time by downloads.",
				"The exporter skips `gh_release_asset`: one series per file ever "+
					"published (1,216 on the account this was measured on) for "+
					"counts the per-release gauge already carries, in the chart above."),
			Opts: Opts{"sort": "Downloads"},
			Desc: "Download fetches the file itself, which is what an asset's url is; the " +
				"asset's name opens the release page it was published on.",
			Overrides: []any{
				width("Asset", 200), unitOf("Size", "bytes", 120),
				barCell("Downloads", "short", 120), downloadColumn(), linkOn("Asset"),
			},
			GR: assetsGR, GRTF: assetsGRtf,
			GRDesc: "Graphite names each row repository, tag and asset from the path. " + grRows,
			ES:     assetsES, ESTF: assetsEStf,
		}),
		panel("table", "Downloads gained", box{W: 24, H: 8, X: 0, Y: 17}, []Target{sqlT(
			`SELECT asset AS "Asset", MAX(downloads) - MIN(downloads) AS "Gained",` +
				` MAX(downloads) AS "Total", tag AS "Tag", repo AS "Repository",` +
				` MAX(url) AS "Download"` +
				" FROM gh_release_asset WHERE $__timeFilter(time) AND " + RF +
				" GROUP BY 1, 4, full_name, 5 HAVING MAX(downloads) > MIN(downloads)" +
				" ORDER BY 2 DESC, full_name, 4, 1 LIMIT 25",
		)}, &P{
			PromNote: cannot("what each release asset gained across the range, as the "+
				"difference of a cumulative counter.",
				"The exporter skips gh_release_asset: it is one series per file "+
					"ever published, 1,216 of them on the measured account, which "+
					"would be four fifths of everything it serves. The per-release "+
					"totals it does keep are in the panel above."),
			Opts: Opts{"sort": "Gained"},
			Desc: "The counter is cumulative, so what matters is the difference across the " +
				"range. A day of it here: ninety seven per cent of the downloads are one " +
				"Linux binary and its checksum file, which is an installer rather than a " +
				"person.",
			Overrides: []any{
				barCell("Gained", "short", 120), width("Asset", 200),
				width("Tag", 110), downloadColumn(),
			},
			GR: gainedGR, GRTF: gainedGRtf,
			GRDesc: "Graphite names each row repository, tag and asset from the path, and " +
				"differentiates the series itself. " + grRows,
			ESNote: cannot("the downloads each asset gained across the range, as the difference "+
				"between the first and last value of a cumulative counter.",
				"The Elasticsearch datasource has no derivative across a terms "+
					"bucket in Grafana's query builder: max minus min per asset needs a "+
					"bucket script it does not expose.", "elasticsearch"),
		}),
		panel("table", "Tags", box{W: 24, H: 8, X: 0, Y: 25}, []Target{sqlT(tags)}, &P{
			Prom:   []Target{promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_total_tags{%s})", PF))},
			PromTF: []any{organize(map[string]string{"repo": "Repository", "Value": "Tags"}, nil)},
			PromDesc: "The exporter skips `gh_tag`, whose rows are dated history with no current " +
				"value, so the twin is how many tags each repository holds now, from " +
				"`gh_repo_total`, forks included: no tag is named, and no Tagged, Annotated " +
				"or Released column is drawn.",
			Desc: "Every git tag, dated when it was tagged: an annotated tag at its tagger's " +
				"date, a lightweight one at its commit's, which is the nearest date GitHub " +
				"keeps for it. Released says whether a release of that tag was published, so " +
				"a tag without one, the Action's moving major tag or a version cut without " +
				"notes, reads as such. A tag moved to another commit is listed where it " +
				"was last set, except a lightweight tag moved back to an older commit, which " +
				"is listed where it was before; a deleted tag is still listed, since GitHub " +
				"says nothing of it. Forks are left out: their tags are the upstream project's.",
			Overrides: []any{
				width("Tag", 160), when("Tagged"), repoColumn(), profileBool("Annotated", 110),
				profileBool("Released", 100), linkOn("Tag"),
			},
			GR: tagsGR, GRTF: tagsGRtf,
			GRDesc: "Graphite keeps no tag name it can order by date, so its twin is how many " +
				"tags were set in the range in each repository. " + grRows,
			ES: tagsES, ESTF: tagsEStf,
			ESDesc: "Elasticsearch joins nothing, so there is no Released column, and every row " +
				"of the range is listed, newest first: a tag moved inside the range is listed " +
				"at each place it was set.",
		}),
	}
}

// rangeOpenedWeekBefore is the moment a week before the range opens. toPG
// casts the macro, which PostgreSQL's datasource writes as a bare string
// literal that PostgreSQL would read as an interval and refuse.
const rangeOpenedWeekBefore = "$__timeFrom() - INTERVAL '7 days'"
