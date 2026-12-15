package dashboards

import (
	"fmt"
	"strconv"
	"strings"
)

// ── Inventory ───────────────────────────────────────────────────────────────

// How the stores name what they hand back, which these sections address rather
// than spell out: Elasticsearch keeps a tag as a keyword sub-field, and Grafana
// names the value column of a table query after the query's own ref id, so a
// rename asks for "Value #A" and the panels that build their queries in a loop
// append the ref themselves. The sibling sections address the same three names.
const (
	inventoryRepoTerm = "repo.keyword"
	inventoryURLTerm  = "url.keyword"
	inventoryValueCol = "Value #"
)

// inventoryKeepLast carries a snapshot forward in Graphite. These measurements
// have a point only where a sweep wrote one, and a gap between two sweeps is
// not the repository losing the setting.
const inventoryKeepLast = "keepLastValue("

// What the columns of this section are called wherever they are read: the
// community score and its two template counts, the four repository settings,
// and the age of a key. Each one has to carry the same name in all five
// stores, since the overrides and the sorts below match a column by it.
const (
	inventoryCommunityScore  = "Community profile"
	inventoryIssueTemplates  = "Issue templates"
	inventoryPRTemplate      = "PR template"
	inventorySecurityPolicy  = "Security policy"
	inventoryDeleteOnMerge   = "Delete on merge"
	inventoryAutoMerge       = "Auto merge"
	inventoryProtectionRules = "Protection rules"
	inventoryKeyIdle         = "Days since use"
)

// inventory is the standing list of what the account holds: first the
// repositories and what they publish, then how they are configured, and last
// the files that configuration lives in and the dependency graph they govern.
func inventory(b *builder) []Panel {
	out := repositoryList(b)
	out = append(out, whatTheyPublish(b)...)
	out = append(out, settingsAndKeys(b)...)
	return append(out, policyAndDependencies(b)...)
}

// repositoryList is the repositories themselves: what they are written in,
// how complete their community files are, and one row each with the numbers
// GitHub keeps on them.
func repositoryList(b *builder) []Panel {
	langs := `SELECT language AS "Language", SUM(bytes) AS "Bytes" FROM (` +
		"SELECT language, bytes, ROW_NUMBER() OVER (PARTITION BY full_name, language" +
		" ORDER BY time DESC) AS rn FROM gh_repo_language WHERE $__timeFilter(time) AND " + RF +
		") x WHERE rn = 1 GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 12"
	repoFields := []string{
		"language", "stars", "forks", "network", "open_issues", "watchers",
		"size_kb", "age_days", "days_since_push", "visibility", "license", "url",
	}
	repos := `SELECT repo AS "Repository", stars AS "Stars", language AS "Language",` +
		` forks AS "Forks", network AS "Network", open_issues AS "Open issues",` +
		` watchers AS "Watchers",` +
		` size_kb AS "Size", age_days AS "Age", days_since_push AS "Idle",` +
		` visibility AS "Visibility", license AS "License",` +
		` url AS "Link"` +
		" FROM (" + latestPerRepo(repoFields) + ") ORDER BY stars DESC, full_name"
	// The six boxes the score is made of, which are stored and were shown
	// nowhere: eight of thirty-five repositories have no license, which the
	// percentage alone does not say. Five of them are GitHub's own flags.
	// The sixth is not: GitHub's community profile, like its GraphQL
	// issueTemplates, counts Markdown issue templates only and not YAML
	// issue forms, so it said "no" for every repository of an account whose
	// repositories carry four forms each. The count of templates a
	// repository actually has, forms and Markdown, is what the totals family
	// writes to gh_repo_policy.issue_templates, so the two SQL stores and
	// Prometheus take that column and join it per repository to the profile
	// row. Graphite and Elasticsearch cannot join two measurements in one
	// panel and keep GitHub's flag, under the flag's own name, saying so.
	healthFiles := []string{"readme", "license", "contributing", "code_of_conduct"}
	healthNames := []string{"Readme", "License", "Contributing", "Conduct"}
	healthCols := make([]string, len(healthFiles))
	hasFields := make([]string, len(healthFiles))
	for i, f := range healthFiles {
		healthCols[i] = fmt.Sprintf(`CAST(c.has_%s AS INT) AS %q`, f, healthNames[i])
		hasFields[i] = "has_" + f
	}
	health := `SELECT c.repo AS "Repository", c.health_percentage AS "Community profile", ` +
		strings.Join(healthCols, ", ") + `, p.issue_templates AS "Issue templates",` +
		` CAST(c.has_pull_request_template AS INT) AS "PR template", c.url AS "Link"` +
		" FROM (SELECT full_name, repo, health_percentage, url, " + strings.Join(hasFields, ", ") +
		", has_pull_request_template, ROW_NUMBER() OVER (PARTITION BY full_name" +
		" ORDER BY time DESC) AS rn FROM gh_repo_community WHERE $__timeFilter(time) AND " + RF +
		") c LEFT JOIN (SELECT full_name, issue_templates, ROW_NUMBER() OVER (PARTITION BY full_name" +
		" ORDER BY time DESC) AS rn FROM gh_repo_policy WHERE $__timeFilter(time) AND " + RF +
		") p ON p.full_name = c.full_name AND p.rn = 1 WHERE c.rn = 1 ORDER BY 2 DESC, c.full_name"
	repoBy := "full_name, repo, language, visibility, license"
	repoCols := []named{
		{"stars", "Stars"},
		{"forks", "Forks"},
		{"network", "Network"},
		{"open_issues", "Open issues"},
		{"watchers", "Watchers"},
		{"size_kb", "Size"},
		{"age_days", "Age"},
		{"days_since_push", "Idle"},
	}
	rl, rc := "gh_repo_language", "gh_repo_community"

	langsGR, langsGRtf := gTbl(fmt.Sprintf(
		`limit(sortByMaxima(groupByNode(keepLastValue(%s), %d, "sum")), 12)`,
		rp(rl, "bytes"), gn(rl, "language"),
	), "Language", []col{{"lastNotNull", "Bytes"}})
	langsES, langsEStf := esTbl(rl, []any{b.tm("language", 12), b.tm("full_name", 500)},
		[]any{b.mNewest("bytes")},
		[]named{{"language.keyword", "Language"}, {"b", "Bytes"}},
		[]string{ESF}, groupSum("Language", "Bytes", "Language", "Bytes")...)

	var healthProm []Target
	healthProm = append(healthProm, promTbl(fmt.Sprintf(
		"sum by (full_name, repo) (github_repo_community_health_percentage{%s})", PF,
	), "A"))
	healthRename := map[string]string{"repo": "Repository", inventoryValueCol + "A": inventoryCommunityScore}
	for i, f := range healthFiles {
		ref := string(rune('B' + i))
		healthProm = append(healthProm, promTbl(fmt.Sprintf(
			"max by (full_name, repo) (github_repo_community_has_%s{%s})", f, PF,
		), ref))
		healthRename[inventoryValueCol+ref] = healthNames[i]
	}
	// The join Prometheus makes: the merge transformation lines the two
	// families up on the repo label, so the count sits beside the flags.
	healthProm = append(healthProm,
		promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_issue_templates{%s})", PF), "F"),
		promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_community_has_pull_request_template{%s})", PF), "G"),
	)
	healthRename[inventoryValueCol+"F"] = inventoryIssueTemplates
	healthRename[inventoryValueCol+"G"] = inventoryPRTemplate
	// Eight columns in half the width, so each box is as narrow as its
	// heading: at ninety pixels each the table was 805 wide in 762 and cut
	// the Repository that names the row (2.12.0 review).
	healthOver := []any{barCell(inventoryCommunityScore, "percent", 110)}
	for _, n := range healthNames {
		w := 80
		if n == "Contributing" {
			w = 100
		}
		healthOver = append(healthOver, profileBool(n, w))
	}
	// The count where a store can join it, the flag where it cannot: each
	// override matches its own column by name and is inert on the other.
	healthOver = append(healthOver, width(inventoryIssueTemplates, 125),
		profileBool("Issue template", 110), profileBool(inventoryPRTemplate, 95), linkOn("Repository"))
	healthGR, healthGRtf := gTbl(rowsOf(rp(rc, "health_percentage"), gn(rc, "repo")),
		"Repository", []col{{"lastNotNull", inventoryCommunityScore}})
	// One `max` per column and no top_metrics anywhere, which is what the six
	// boxes cost here. The sink writes them as booleans, Elasticsearch maps
	// them as `boolean`, and a top_metrics hands a boolean back as the string
	// "true": Grafana's Elasticsearch plugin converts a top_metrics value to a
	// float without checking the type, so the panel returned nothing but
	// `interface {} is string, not float64` from the plugin. A `max` over the
	// same field is answered as a number, 1 or 0, which is the value the SQL
	// panel casts to and the value the exporter publishes, so the columns
	// carry the same two numbers everywhere. Taken inside each repository's
	// newest document, it is the newest reading, as the SQL twin's newest row
	// per repository is: see newestDoc.
	healthESMetrics := []any{b.mMax("health_percentage")}
	healthESNames := []named{
		{inventoryRepoTerm, "Repository"},
		{"health_percentage", inventoryCommunityScore},
	}
	for i, f := range hasFields {
		healthESMetrics = append(healthESMetrics, b.mMax(f))
		healthESNames = append(healthESNames, named{f, healthNames[i]})
	}
	healthESMetrics = append(healthESMetrics, b.mMax("has_issue_template"), b.mMax("has_pull_request_template"))
	healthESNames = append(healthESNames, named{"has_issue_template", "Issue template"},
		named{"has_pull_request_template", inventoryPRTemplate}, named{inventoryURLTerm, "Link"})
	healthES, healthEStf := esTbl(rc, append(b.tmRepo(500), b.newestDoc(), b.tmURL()), healthESMetrics,
		healthESNames, []string{ESF}, hideColumns(panelFullNameField, panelESTime))

	var reposProm []Target
	reposRename := map[string]string{
		"repo": "Repository", "language": "Language",
		"visibility": "Visibility", "license": "License",
	}
	for i, c := range repoCols {
		ref := string(rune('A' + i))
		reposProm = append(reposProm, promTbl(fmt.Sprintf(
			"sum by (%s) (github_repo_%s{%s})", repoBy, c.From, PF,
		), ref))
		reposRename[inventoryValueCol+ref] = c.To
	}
	repoFieldNames := make([]string, len(repoCols))
	for i, c := range repoCols {
		repoFieldNames[i] = c.From
	}
	reposGR, reposGRtf := gTbl(rowsOf(rp("gh_repo", "stars"), gn("gh_repo", "repo"),
		gn("gh_repo", "language"), gn("gh_repo", "visibility"), gn("gh_repo", "license")),
		"Repository, language, visibility, license", []col{{"lastNotNull", "Stars"}})
	reposES, reposEStf := esTbl("gh_repo", append(b.tmRepo(500),
		b.tm("language", 1), b.tm("visibility", 1), b.tm("license", 1), b.tmURL(),
	), []any{b.mNewest(repoFieldNames...)},
		append([]named{
			{inventoryRepoTerm, "Repository"},
			{"language.keyword", "Language"},
			{"visibility.keyword", "Visibility"},
			{"license.keyword", "License"},
			{inventoryURLTerm, "Link"},
		}, repoCols...),
		[]string{ESF}, hideColumns(panelFullNameField))

	return []Panel{
		panel("barchart", "Code by language", box{W: 10, H: 8, X: 0, Y: 0}, []Target{sqlT(langs)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				"topk(12, sum by (language) (github_repo_language_bytes{%s}))", PF,
			))},
			PromTF: []any{organize(map[string]string{
				"language": "Language", "Value": "Bytes",
			}, nil)},
			Opts: Opts{"unit": "bytes"},
			GR:   langsGR, GRTF: langsGRtf,
			ES: langsES, ESTF: langsEStf,
		}),
		panel("table", inventoryCommunityScore, box{W: 14, H: 8, X: 10, Y: 0}, []Target{sqlT(health)}, &P{
			Prom:      healthProm,
			PromTF:    merged(healthRename, nil),
			Opts:      Opts{"sort": inventoryCommunityScore},
			Overrides: healthOver,
			// Shared by the five stores, so it names the column only where it
			// exists: Graphite has no such column and Elasticsearch has the flag.
			Desc: "GitHub's own score, and the boxes it is made of. The score alone hides " +
				"which one is missing: here eight of thirty-five repositories have no " +
				"license. GitHub's page and score do count a templates directory, but the " +
				"API's issue_template flag reports only the legacy single file, so it " +
				"reads false on a repository that scores 100 with four issue forms: on " +
				"this account seven repositories carry templates and the flag is false " +
				"on all of them (community/community#207706). In the InfluxDB, " +
				"PostgreSQL and Prometheus dashboards, which can join two measurements, " +
				"Issue templates is how many the repository actually has, forms and " +
				"Markdown, from gh_repo_policy.",
			GR: healthGR, GRTF: healthGRtf,
			GRDesc: "Graphite has the percentage; the boxes, Readme, License, Contributing, " +
				"Conduct, Issue templates and PR template, are not metrics there.",
			ES: healthES, ESTF: healthEStf,
			ESDesc: "Issue template here is " +
				"the API's own flag, which reports only the legacy single file and not a " +
				"templates directory the page and the score count: " +
				"one panel cannot join the count in gh_repo_policy to this row.",
		}),
		panel("table", "Repositories", box{W: 24, H: 11, X: 0, Y: 8}, []Target{sqlT(repos)}, &P{
			Prom:   reposProm,
			PromTF: merged(reposRename, nil),
			Opts:   Opts{"sort": "Stars"},
			Overrides: []any{
				width("Language", 110),
				width("Stars", 90), width("Forks", 80), width("Network", 90),
				width("Open issues", 105), width("Watchers", 95),
				unitOf("Size", "deckbytes", 95), unitOf("Age", "d", 80),
				unitOf("Idle", "d", 80), width("Visibility", 100),
				width("License", 100), linkOn("Repository"),
			},
			Desc: "Age is how long since the repository was created, idle how long since the " +
				"last push. Network is the whole fork tree, which the fork count of a " +
				"repository does not include: a fork of a fork is in one and not the other.",
			GR: reposGR, GRTF: reposGRtf,
			GRDesc: "Graphite names each row from the path. " + grRows,
			ES:     reposES, ESTF: reposEStf,
		}),
	}
}

// packageVersions is the table of container versions.
const packageVersions = "gh_package_version"

// versionsRead is gh_package_version as a query that names version_tags and
// tag_count reads it: with both columns whether or not the table has them, as
// runsRead reads the runs and for the same reason. 2.12.0 adds both, and a
// table holds them only once a profile pass of 2.12.0 has written a version to
// it, so a store holding only the rows 2.11.0 wrote one per tag refused
// "Container tags published" whole: after the upgrade until the first profile
// pass, twelve hours at the built-in cadence, in a store migrate: auto does
// not bring along, and for good in one 2.12.0 no longer writes to. A carried
// row brings version_tags without tag_count, so a refill that fails after
// the carry left the table without the second. PostgreSQL reads both through
// to_jsonb of the row instead: see pgVersionsRead.
const versionsRead = "(SELECT * FROM " + packageVersions + " UNION ALL BY NAME SELECT CAST(NULL AS BIGINT) AS tag_count," +
	" CAST(NULL AS VARCHAR) AS version_tags WHERE false)"

// whatTheyPublish is everything the account puts out under those
// repositories: the topics they are filed under, the packages and gists, and
// the container tags each release pushed.
func whatTheyPublish(b *builder) []Panel {
	topics := `SELECT topic AS "Topic", COUNT(DISTINCT full_name) AS "Repositories",` +
		` url AS "Link"` +
		" FROM gh_repo_topic WHERE $__timeFilter(time) AND " + RF +
		" GROUP BY 1, 3 ORDER BY 2 DESC, 1, 3 LIMIT 30"
	// One row per package of each owner: the account's and each
	// organization's, which `user` names, so two packages of one name and
	// type under two owners are two rows.
	packages := `SELECT package AS "Package", versions AS "Versions", user AS "Owner", type AS "Type",` +
		` tagged_versions AS "Tagged",` +
		` days_since_update AS "Idle", url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY user, package, type ORDER BY time DESC) AS rn" +
		" FROM gh_package WHERE $__timeFilter(time)) x WHERE rn = 1 ORDER BY 2 DESC, 1, 3, 4"
	gists := `SELECT gist AS "Gist", description AS "Description", files AS "Files",` +
		` comments AS "Comments", size_bytes AS "Size",` +
		` days_since_update AS "Idle", url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY gist ORDER BY time DESC) AS rn" +
		" FROM gh_gist WHERE $__timeFilter(time)) x WHERE rn = 1 ORDER BY 6, 1 LIMIT 25"
	// The owner beside each publication, for the reason the packages table
	// names one: an organization's package can share the account's name. A
	// version is one row with every tag it carries now, and tag_count, which
	// every row 2.12.0 writes carries, leaves out a version whose tags all
	// left it, a deleted one, and the rows 2.11.0 wrote one per tag, which a
	// store not yet brought along still holds beside the new ones. Read
	// through versionsRead, since such a store's table may hold neither
	// column.
	tags := `SELECT package AS "Package", time AS "Published", version_tags AS "Tags",` +
		` user AS "Owner", url AS "Link"` +
		ciFrom + versionsRead + " AS " + packageVersions + " WHERE $__timeFilter(time) AND tag_count > 0" +
		" ORDER BY time DESC, package LIMIT 30"
	rt, pk, gs, pv := "gh_repo_topic", "gh_package", "gh_gist", packageVersions

	topicsGR, topicsGRtf := gTbl(fmt.Sprintf(
		`limit(sortByMaxima(groupByNode(keepLastValue(%s), %d, "sum")), 30)`,
		rp(rt, "present"), gn(rt, "topic"),
	), "Topic", []col{{"lastNotNull", "Repositories"}})
	topicRepos := b.mUniq("full_name")
	topicsES, topicsEStf := esTbl(rt, []any{b.tmBy("topic", 30, topicRepos), b.tmURL()}, []any{topicRepos},
		[]named{{"topic.keyword", "Topic"}, {inventoryURLTerm, "Link"}, {"r", "Repositories"}}, []string{ESF})

	pkgGR, pkgGRtf := gTbl(rowsOf(gp(pk, "versions"), gn(pk, "user"), gn(pk, "package"), gn(pk, "type")),
		"Package", []col{{"lastNotNull", "Versions"}})
	pkgES, pkgEStf := esTbl(pk, []any{b.tm("package", 100), b.tm("user", 10), b.tm("type", 10), b.tmURL()},
		[]any{b.mNewest("versions", "tagged_versions", "days_since_update")},
		[]named{
			{"package.keyword", "Package"},
			{"user.keyword", "Owner"},
			{"type.keyword", "Type"},
			{inventoryURLTerm, "Link"},
			{"versions", "Versions"},
			{"tagged_versions", "Tagged"},
			{"days_since_update", "Idle"},
		}, nil)

	gistGR, gistGRtf := gTbl(rowsOf(gp(gs, "files"), gn(gs, "gist")), "Gist",
		[]col{{"lastNotNull", "Files"}})
	gistES, gistEStf := esTbl(gs, []any{b.tm("gist", 25), b.tmURL()},
		[]any{b.mNewest("files", "comments", "size_bytes", "days_since_update")},
		[]named{
			{"gist.keyword", "Gist"},
			{inventoryURLTerm, "Link"},
			{"files", "Files"},
			{"comments", "Comments"},
			{"size_bytes", "Size"},
			{"days_since_update", "Idle"},
		}, nil)

	// A version that carries a tag now: tag_count at 1 or more. The old paths,
	// two nodes deeper, are not read, since gp fixes the depth, and they
	// counted tags, not versions.
	tagsGR, tagsGRtf := gTbl(fmt.Sprintf(`groupByNodes(%s, "sum", %d, %d)`,
		counted(fmt.Sprintf("removeBelowValue(%s, 1)", gp(pv, "tag_count"))), gn(pv, "user"), gn(pv, "package")),
		"Owner, package", []col{{"sum", "Versions published"}})
	tagsES, tagsEStf := b.esRaw(pv, 30, []named{
		{"@timestamp", "Published"},
		{"package", "Package"},
		{"version_tags", "Tags"},
		{"user", "Owner"},
		{"url", "Link"},
	}, []string{"tag_count:>0"})

	return []Panel{
		panel("table", "Topics", box{W: 6, H: 8, X: 0, Y: 19}, []Target{sqlT(topics)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				"count by (topic) (github_repo_topic_present{%s})", PF,
			))},
			PromTF: []any{organize(map[string]string{
				"topic": "Topic", "Value": "Repositories",
			}, nil)},
			Opts:      Opts{"sort": "Repositories"},
			Overrides: []any{width("Repositories", 120), linkOn("Topic")},
			GR:        topicsGR, GRTF: topicsGRtf,
			ES: topicsES, ESTF: topicsEStf,
		}),
		panel("table", "Packages", box{W: 9, H: 8, X: 6, Y: 19}, []Target{sqlT(packages)}, &P{
			Prom: []Target{
				promTbl("sum by (user, package, type) (github_package_versions)", "A"),
				promTbl("sum by (user, package, type) (github_package_tagged_versions)", "B"),
				promTbl("sum by (user, package, type) (github_package_days_since_update)", "C"),
			},
			PromTF: merged(map[string]string{
				"package": "Package", "user": "Owner", "type": "Type", inventoryValueCol + "A": "Versions",
				inventoryValueCol + "B": "Tagged", inventoryValueCol + "C": "Idle",
			}, nil),

			Opts: Opts{"sort": "Versions"},
			Desc: "The account's packages and each organization's, the owner named beside " +
				"each. Version counts come from walking the version list: the documented " +
				"version_count field arrives as zero for a personal account's packages. " +
				"Tagged counts the versions that carry a tag a person can name, past the " +
				"newest 500 a pass reads once a backfill has read the whole list.",
			Overrides: []any{
				width("Owner", 90), width("Type", 90), width("Versions", 90), width("Tagged", 80),
				unitOf("Idle", "d", 70), linkOn("Package"),
			},
			GR: pkgGR, GRTF: pkgGRtf,
			GRDesc: "Graphite names each row owner, package and type from the path. " + grRows,
			ES:     pkgES, ESTF: pkgEStf,
		}),
		panel("table", "Gists", box{W: 9, H: 8, X: 15, Y: 19}, []Target{sqlT(gists)}, &P{
			Prom: []Target{
				promTbl("sum by (gist) (github_gist_files)", "A"),
				promTbl("sum by (gist) (github_gist_comments)", "B"),
				promTbl("sum by (gist) (github_gist_size_bytes)", "C"),
				promTbl("sum by (gist) (github_gist_days_since_update)", "D"),
			},
			PromTF: merged(map[string]string{
				"gist": "Gist", inventoryValueCol + "A": "Files", inventoryValueCol + "B": "Comments",
				inventoryValueCol + "C": "Size", inventoryValueCol + "D": "Idle",
			}, nil),

			PromDesc: "Prometheus carries no description: it is text.",
			Overrides: []any{
				width("Gist", 100), width("Files", 65),
				width("Comments", 85), unitOf("Size", "bytes", 80),
				unitOf("Idle", "d", 65), linkOn("Gist"),
			},
			PromOver: []any{width("Gist", 300)},
			GR:       gistGR, GRTF: gistGRtf,
			GRDesc: "Graphite carries no description: it is text. " + grRows,
			GROver: []any{width("Gist", 300)},
			ES:     gistES, ESTF: gistEStf,
			ESDesc: "Elasticsearch keeps the description as text, which a bucket cannot show.",
			ESOver: []any{width("Gist", 300)},
		}),
		panel("table", "Container tags published", box{W: 24, H: 8, X: 0, Y: 27}, []Target{sqlT(tags)}, &P{
			PromNote: cannot("every package version that carries a tag, dated when it was published.",
				"The exporter skips `gh_package_version`: a publication date is "+
					"history, and the count of versions is already a field on "+
					"`gh_package`, shown in the Packages table."),
			Desc: "Every package version published in the range that carries a tag now, with " +
				"every tag it carries: latest is on the version it names today, not on each " +
				"version it once named. A version whose tags all left it, or that was deleted, " +
				"alone or with its package, leaves the table. Untagged versions are counted in the table above but not " +
				"listed: a build that leaves fifty untagged layers would bury the releases " +
				"nobody can name.",
			Overrides: []any{
				when("Published"), width("Package", 200),
				linkOn("Package"),
			},
			GR: tagsGR, GRTF: tagsGRtf,
			GRDesc: "Graphite has no way to list by date and keeps no string beside a number, so " +
				"it shows no Tags: this counts the versions published per owner and package over " +
				"the range that carry a tag now. Every version of a package is one series here, " +
				"so the versions of one package published within one storage step, an hour or a " +
				"day, are one value, the last written, and count once.",
			GROver: []any{barCell("Versions published", "short", 200)},
			ES:     tagsES, ESTF: tagsEStf,
		}),
	}
}

// settingsAndKeys is how it is all configured: the per-repository policy, the
// keys on the account, the licenses the dependencies carry, the social
// accounts on the profile, and whatever changed inside the range.
func settingsAndKeys(b *builder) []Panel {
	polGR, polGRtf := gTbl(rowsOf(inventoryKeepLast+rp("gh_repo_policy", "branch_protection_rules")+")",
		gn("gh_repo_policy", "repo")), "Repository", []col{{"lastNotNull", inventoryProtectionRules}})
	// A `max` per column inside each repository's newest document, for the
	// reason the community profile above has one: the first three of these
	// are booleans, and a top_metrics reads a boolean back as the string
	// "true", which panics Grafana's Elasticsearch plugin and takes the whole
	// panel with it.
	polES, polEStf := esTbl("gh_repo_policy", append(b.tmRepo(500), b.newestDoc(), b.tmURL()),
		[]any{
			b.mMax("security_policy"), b.mMax("delete_branch_on_merge"), b.mMax("auto_merge"),
			b.mMax("branch_protection_rules"), b.mMax("issue_templates"),
			b.mMax("codeowners_errors"),
		},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{inventoryURLTerm, "Link"},
			{"security_policy", inventorySecurityPolicy},
			{"delete_branch_on_merge", inventoryDeleteOnMerge},
			{"auto_merge", inventoryAutoMerge},
			{"branch_protection_rules", inventoryProtectionRules},
			{"issue_templates", inventoryIssueTemplates},
			{"codeowners_errors", "CODEOWNERS errors"},
		}, []string{ESF}, hideColumns(panelFullNameField, panelESTime))

	keysGR, keysGRtf := gTbl(rowsOf(inventoryKeepLast+gp("gh_key", "days_since_use")+")",
		gn("gh_key", "key"), gn("gh_key", "kind")), "Key, kind",
		[]col{{"lastNotNull", inventoryKeyIdle}})
	// Each key's newest document, then a max of each field inside it, and not
	// a top_metrics: no key carries all three fields, an SSH key has either
	// days_since_use or never_used and a GPG key or an SSH signing key
	// neither, and a top_metrics
	// appends nothing for a field its document lacks. Measured against Grafana
	// 13.2.1 and Elasticsearch 9.5.3 with one key of each kind, the whole
	// panel failed with "frame has different field lengths, field 0 is len 2
	// but field 3 is len 1"; a max answers null there. See newestDoc.
	keysES, keysEStf := esTbl("gh_key", []any{b.tm("key", 50), b.tm("kind", 5), b.newestDoc(), b.tmURL()},
		[]any{b.mMax("days_since_use"), b.mMax("never_used"), b.mMax("days_to_expiry")},
		[]named{
			{"key.keyword", "Key"},
			{"kind.keyword", "Kind"},
			{inventoryURLTerm, "Link"},
			{"days_since_use", inventoryKeyIdle},
			{"never_used", "Never used"},
			{"days_to_expiry", "Days to expiry"},
		}, nil, hideColumns(panelESTime))

	licGR, licGRtf := gTbl(grOtherBy(8, "sortByMaxima", fmt.Sprintf(
		`groupByNode(keepLastValue(%s), %d, "sum")`,
		rp("gh_dependency_license", "packages"), gn("gh_dependency_license", "license"),
	)),
		"License", []col{{"lastNotNull", "Packages"}})
	licES, licEStf := esTbl("gh_dependency_license", []any{b.tm("license", 12), b.tm("full_name", 500)},
		[]any{b.mNewest("packages")},
		[]named{{"license.keyword", "License"}, {"packages", "Packages"}}, []string{ESF},
		groupSum("License", "Packages", "License", "Packages")...)

	socGR, socGRtf := gTbl(rowsOf(inventoryKeepLast+gp("gh_social_account", "present")+")",
		gn("gh_social_account", "provider")), "Provider", []col{{"lastNotNull", "Present"}})
	// The url as a bucket and never as a metric. An end to end run against a
	// real cluster found this panel returning nothing: `url` is a plain
	// string, dynamic mapping makes it `text`, and aggregating text needs
	// fielddata, which is off. Its keyword sub-field does carry fielddata, but
	// asking top_metrics for it only moves the failure, because Grafana's
	// Elasticsearch plugin panics on a top_metrics whose value is not a
	// number: `interface conversion: interface {} is string, not float64`.
	// A terms bucket has neither problem, and a provider has exactly one url,
	// so bucketing by it costs no rows. The metric is the numeric field the
	// measurement carries, which is what Prometheus shows too.
	socES, socEStf := esTbl("gh_social_account",
		[]any{b.tm("provider", 20), b.tm("url", 20)},
		[]any{b.mMax("present")},
		[]named{
			{"provider.keyword", "Provider"},
			{inventoryURLTerm, "URL"},
			{"m", "Present"},
		}, nil)

	pagesGR, pagesGRtf, pagesES, pagesEStf := pagesSiteQueries(b)

	return []Panel{
		panel("table", "Repository settings", box{W: 24, H: 8, X: 0, Y: 35}, []Target{sqlT(
			// Each repository's newest row, not the largest of each column over
			// the range: a setting switched off or a CODEOWNERS file mended
			// inside the range read as it had been.
			`SELECT repo AS "Repository",` +
				` CAST(security_policy AS INT) AS "Security policy",` +
				` CAST(delete_branch_on_merge AS INT) AS "Delete on merge",` +
				` CAST(auto_merge AS INT) AS "Auto merge",` +
				` branch_protection_rules AS "Protection rules",` +
				` issue_templates AS "Issue templates",` +
				` codeowners_errors AS "CODEOWNERS errors",` +
				` url AS "Link" FROM (` +
				"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn" +
				" FROM gh_repo_policy" + ciInRange + RF + deliveryNewestRow +
				" ORDER BY 1, full_name",
		)}, &P{
			Prom: []Target{
				promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_security_policy{%s})", PF), "A"),
				promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_delete_branch_on_merge{%s})", PF), "B"),
				promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_auto_merge{%s})", PF), "C"),
				promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_branch_protection_rules{%s})", PF), "D"),
				promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_issue_templates{%s})", PF), "E"),
				promTbl(fmt.Sprintf("max by (full_name, repo) (github_repo_policy_codeowners_errors{%s})", PF), "F"),
			},
			PromTF: merged(map[string]string{
				"repo": "Repository", inventoryValueCol + "A": inventorySecurityPolicy,
				inventoryValueCol + "B": inventoryDeleteOnMerge, inventoryValueCol + "C": inventoryAutoMerge,
				inventoryValueCol + "D": inventoryProtectionRules, inventoryValueCol + "E": inventoryIssueTemplates,
				inventoryValueCol + "F": "CODEOWNERS errors",
			}, []string{"owner", "full_name", "instance", "job", "__name__"}),

			Desc: "What each repository allows, in the batch that already costs one point of " +
				"GraphQL. CODEOWNERS errors is the one that fails silently: a broken file " +
				"stops requesting reviews and says nothing.",
			Overrides: []any{
				profileBool(inventorySecurityPolicy, 120), profileBool(inventoryDeleteOnMerge, 120),
				profileBool(inventoryAutoMerge, 100), ownerLinkOn("Repository", "the repository settings"),
			},
			GR: polGR, GRTF: polGRtf,
			GRDesc: grRows,
			ES:     polES, ESTF: polEStf,
		}),
		pagesSites(pagesGR, pagesGRtf, pagesES, pagesEStf),
		panel("table", "Account keys", box{W: 12, H: 7, X: 0, Y: 50}, []Target{sqlT(
			// Each key's newest row. The row is a daily snapshot, so the least
			// days since use over the range was the reading of the range's
			// first day, a month short on a key nobody uses, and the most
			// never_used kept saying never used after a key's first use.
			`SELECT key AS "Key", kind AS "Kind",` +
				` days_since_use AS "Days since use",` +
				` never_used AS "Never used",` +
				` days_to_expiry AS "Days to expiry", url AS "Link" FROM (` +
				"SELECT *, ROW_NUMBER() OVER (PARTITION BY key, kind ORDER BY time DESC) AS rn" +
				" FROM gh_key WHERE $__timeFilter(time)" + deliveryNewestRow +
				" ORDER BY 2, 1",
		)}, &P{
			Prom: []Target{
				promTbl("min by (key, kind) (github_key_days_since_use)", "A"),
				promTbl("max by (key, kind) (github_key_never_used)", "B"),
				promTbl("min by (key, kind) (github_key_days_to_expiry)", "C"),
				promTbl("max by (key, kind) (github_key_keys)", "D"),
			},
			// The last query is asked for and then hidden: it is the one gauge
			// every key has, so it is what gives a row to a key the other three
			// say nothing of, an SSH signing key or a GPG key with no expiry,
			// which the merge would otherwise leave out.
			PromTF: merged(map[string]string{
				"key": "Key", "kind": "Kind", inventoryValueCol + "A": inventoryKeyIdle,
				inventoryValueCol + "B": "Never used", inventoryValueCol + "C": "Days to expiry",
			}, []string{inventoryValueCol + "D"}),

			Desc: "The keys that sign and open everything. Two of the SSH keys here have never " +
				"been used at all, and the expiry of the GPG key is the kind of date nobody " +
				"remembers until the signatures stop verifying. An SSH signing key has no " +
				"use to show, since GitHub serves no last use for one. All of them are managed in " +
				"one place, the keys settings, which is where every row links.",
			Overrides: []any{ownerLinkOn("Key", "the keys settings")},
			GR:        keysGR, GRTF: keysGRtf,
			GRDesc: "Graphite draws a row from each key's days since use, which only an SSH key " +
				"that has been used writes, so an SSH key nobody has used, a GPG key and an SSH " +
				"signing key are absent here. " + grRows,
			ES: keysES, ESTF: keysEStf,
		}),
		// Eight bars and the rest folded: a license name can be a whole SPDX
		// expression, and twelve of them in seven units of height were cut off.
		panel("barchart", "Dependencies by license", box{W: 12, H: 7, X: 12, Y: 50}, []Target{sqlT(
			otherRows(`SELECT license AS "License", SUM(packages) AS "Packages",`+
				" ROW_NUMBER() OVER (ORDER BY SUM(packages) DESC, license) AS rn FROM ("+
				"SELECT license, packages, ROW_NUMBER() OVER (PARTITION BY full_name, license"+
				" ORDER BY time DESC) AS rn FROM gh_dependency_license"+
				ciInRange+RF+") x WHERE rn = 1"+
				" GROUP BY 1", "License", "Packages", 8),
		)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				"topk(8, sum by (license) (github_dependency_license_packages{%s}))", PF,
			))},
			PromDesc: "Prometheus shows the eight and folds nothing.",
			PromTF: []any{organize(map[string]string{
				"license": "License", "Value": "Packages",
			}, nil)},
			Desc: "Every package the dependency graph knows about, by license. Undetermined is " +
				"GitHub saying it could not tell, which is a blind spot rather than a license. " +
				"Off by default: the SBOM is a megabyte or two per repository. The eight " +
				"commonest licenses are named; the rest are one bar called other.",
			GR: licGR, GRTF: licGRtf,
			ES: licES, ESTF: licEStf, ESDesc: esUnfolded(12, "licenses", "bar"),
		}),
		panel("table", "Social accounts", box{W: 12, H: 7, X: 0, Y: 57}, []Target{sqlT(
			`SELECT provider AS "Provider", url AS "URL" FROM (` +
				"SELECT provider, url, ROW_NUMBER() OVER (PARTITION BY provider" +
				" ORDER BY time DESC) AS rn FROM gh_social_account" +
				" WHERE $__timeFilter(time)) x WHERE rn = 1 ORDER BY 1",
		)}, &P{
			Prom: []Target{promTbl("max by (provider) (github_social_account_present)")},
			PromTF: []any{organize(map[string]string{
				"provider": "Provider", "Value": "Present",
			}, []string{"user", "instance", "job", "__name__"})},
			Desc: "What the profile links to. It is small and it is a check rather than a " +
				"measurement: these are the same links a personal site publishes as sameAs, " +
				"and a row that disappears is the signal.",
			PromDesc:  "The exporter keeps the provider and whether it is present.",
			Overrides: []any{width("Provider", 140), rawURLColumn("URL")},
			GR:        socGR, GRTF: socGRtf,
			GRDesc: "Graphite has no strings either, so this is presence by provider.",
			ES:     socES, ESTF: socEStf,
		}),
		panel("table", "Configuration changes", box{W: 12, H: 7, X: 12, Y: 57}, []Target{sqlT(
			`SELECT repo AS "Repository",` +
				` COUNT(DISTINCT visibility) AS "Visibility",` +
				` COUNT(DISTINCT archived) AS "Archived",` +
				` COUNT(DISTINCT default_branch) AS "Default branch",` +
				` COUNT(DISTINCT license) AS "License",` +
				` COUNT(DISTINCT language) AS "Language",` +
				` COUNT(DISTINCT repo_id) AS "Identity", MAX(url) AS "Link"` +
				" FROM gh_repo WHERE $__timeFilter(time) AND " + RF + " GROUP BY full_name, repo" +
				" HAVING COUNT(DISTINCT visibility) > 1 OR COUNT(DISTINCT archived) > 1" +
				" OR COUNT(DISTINCT default_branch) > 1 OR COUNT(DISTINCT license) > 1" +
				" OR COUNT(DISTINCT language) > 1 ORDER BY 1, full_name",
		)}, &P{
			PromNote: cannot("the repositories whose visibility, archived flag, default branch, "+
				"license or main language changed inside the range, counted as "+
				"distinct values per repository.",
				"Those are labels on a gauge, and a change of label is a new "+
					"series rather than a value: counting distinct label values over a "+
					"range is `count(count by (visibility) (...))`, which cannot be "+
					"grouped per repository and per label at once."),
			GRNote: cannot("the repositories whose configuration changed inside the range.",
				"Each combination is its own path in Graphite, and counting how many "+
					"paths a repository has is not something the function list does.",
				"graphite"),
			ESNote: cannot("the repositories whose configuration changed inside the range.",
				"A cardinality aggregation counts distinct values of one field; six "+
					"of them per repository, with a filter on the result, is beyond what "+
					"the datasource builds.", "elasticsearch"),
			Desc: "The repositories whose configuration changed inside the range. Empty almost " +
				"always, and that is the point: No data means nothing changed. A row here " +
				"means a repository was " +
				"renamed, archived, made private, relicensed or had its default branch moved. " +
				"Identity counts distinct repo_id values, which is how a rename is told from a " +
				"new repository, since GitHub publishes no rename history at all.",
			Overrides: []any{repoColumn(), width("Default branch", 120), linkOn("Repository")},
		}),
	}
}

// What the Pages table calls the columns its overrides and its sort match: the
// verdict on what a visitor is served, who issued that certificate and the
// days it has left, and GitHub's certificate for the domain beside it.
const (
	inventoryStatus      = "Status"
	inventoryValid       = "Valid"
	inventoryServedBy    = "Served by"
	inventoryExpiresIn   = "Expires in"
	inventoryCertificate = "GitHub's certificate"
	inventoryGitHubLeft  = "GitHub's expiry"
	inventoryGitHubs     = "Serves GitHub's"
)

// servedSoon is where the Pages table begins to call the certificate a site
// serves near its end: every certificate served on 2026-12-15 was a 90-day
// one, which its issuer renews about thirty days ahead, so with fourteen left
// a renewal is two weeks late and two weeks of daily reads still leave time
// to act.
const servedSoon = 14

// cellColorText is the cell type of a column drawn in its value's color.
const cellColorText = "color-text"

// pagesRead is gh_pages as Pages sites reads it: with the served_ columns
// whether or not the table has them, as runsRead reads the runs and for the
// same reason. They came after the table, within 2.12.0's own validation, and
// a table a build without them made holds none until the first inventory
// pass of a build with them, up to a day later: production's InfluxDB 3
// answered "No field named served_valid" on 2026-12-15, and refused the
// table whole until then. PostgreSQL reads them through to_jsonb of the row
// instead (pgPagesRead).
const pagesRead = "(SELECT * FROM gh_pages UNION ALL BY NAME SELECT CAST(NULL AS BOOLEAN) AS served_valid," +
	" CAST(NULL AS VARCHAR) AS served_error, CAST(NULL AS VARCHAR) AS served_issuer," +
	" CAST(NULL AS BIGINT) AS served_days_left, CAST(NULL AS BOOLEAN) AS served_by_github WHERE false)"

// pagesServed is the served_ columns as the Pages table's inner query lists
// them, the one place pgPagesRead reads each through the row instead.
const pagesServed = "served_valid, served_error, served_issuer, served_days_left, served_by_github"

// renewalStopped is GitHub's states of a certificate it no longer renews:
// bad_authz ("The ACME authorization is in a bad state. We need to start
// over."), errored, authorization_revoked and destroy_pending. The others
// are approved or a step of an issue in progress, which a renewal passes
// through on its way to approved, and one stuck there is caught by the days
// it has left.
const renewalStopped = "('bad_authz', 'errored', 'authorization_revoked', 'destroy_pending')"

// pagesSiteQueries is the Pages table in the two stores that cannot run its
// SQL.
func pagesSiteQueries(b *builder) (gr []Target, grTF []any, es []Target, esTF []any) {
	const pg = "gh_pages"
	grT, grTF := gTbl(rowsOf(inventoryKeepLast+rp(pg, "served_days_left")+")", gn(pg, "repo")),
		"Repository", []col{{"lastNotNull", inventoryExpiresIn}})
	// Each repository's newest document, its strings as buckets under it and
	// its numbers as a max inside it, for the reasons Repository settings
	// gives: a top_metrics panics the plugin over a string or a boolean and
	// fails the frame over a field the document lacks, which served_days_left
	// is on a site whose host did not answer and cert_days_left on a site with
	// no certificate GitHub names.
	daysLeft := b.mMax("served_days_left")
	esT, esTF := esTbl(pg, append(b.tmRepo(500), b.newestDoc(), b.tmURL(),
		b.tmNewest("domain", daysLeft), b.tmNewest("served_issuer", daysLeft),
		b.tmNewest("cert_state", daysLeft), b.tmNewest("build_type", daysLeft)),
		[]any{b.mMax("served_valid"), b.mMax("served_by_github"), daysLeft, b.mMax("cert_days_left"), b.mMax("https_enforced")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{inventoryURLTerm, "Link"},
			{"domain.keyword", "Domain"},
			{"served_issuer.keyword", inventoryServedBy},
			{"cert_state.keyword", inventoryCertificate},
			{"build_type.keyword", "Build"},
			{"v", inventoryValid},
			{"s", inventoryGitHubs},
			{"d", inventoryExpiresIn},
			{"g", inventoryGitHubLeft},
			{"h", "HTTPS"},
		}, []string{ESF}, hideColumns(panelFullNameField, panelESTime))
	return grT, grTF, esT, esTF
}

// pagesStatus is the SQL stores' verdict on what a visitor of the site is
// served: the reason a browser would refuse it; renewal failing where it is
// GitHub's own certificate and GitHub has stopped renewing it, which a
// certificate with weeks left reads as valid until it is not; expiring under
// servedSoon days; valid otherwise; and not read on a row written before the
// host was asked or of a site whose host could not be named. Every word but
// valid sorts before it, which is how the table puts every fault on top
// (TestEveryPagesFaultSortsBeforeValid).
var pagesStatus = fmt.Sprintf("CASE WHEN served_valid IS NULL THEN 'not read'"+
	" WHEN NOT served_valid THEN COALESCE(served_error, 'invalid')"+
	" WHEN served_by_github AND cert_state IN %s THEN 'renewal failing'"+
	" WHEN served_days_left < %d THEN 'expiring' ELSE 'valid' END", renewalStopped, servedSoon)

// pagesSites is each repository's GitHub Pages site as the newest daily read
// found it: what its visitors are served first, every fault first and then
// the certificate that expires soonest, and GitHub's own certificate for the
// domain beside it. A site whose host did not answer has no days left, which
// sorted by them alone went below every valid site; the verdict leads the
// sort, Status in the SQL stores and Valid in the two that draw it instead.
//
// A row is a daily snapshot, so the SQL stores keep each repository's newest
// row only when it is of the newest day the selection holds: a site switched
// off stops being read and leaves the table the next day, where the newest
// row in the range would have listed it for the rest of the range. The other
// stores read each repository's newest row and say so.
func pagesSites(gr []Target, grTF []any, es []Target, esTF []any) Panel {
	return panel("table", "Pages sites", box{W: 24, H: 7, X: 0, Y: 43}, []Target{sqlT(
		`SELECT repo AS "Repository", ` + pagesStatus + ` AS "Status", domain AS "Domain",` +
			` served_issuer AS "Served by", served_days_left AS "Expires in",` +
			` cert_state AS "GitHub's certificate", cert_days_left AS "GitHub's expiry",` +
			` CAST(https_enforced AS INT) AS "HTTPS", build_type AS "Build",` +
			` url AS "Link" FROM (` +
			"SELECT repo, full_name, time, domain, cert_state, cert_days_left, https_enforced," +
			" build_type, url, " + pagesServed + "," +
			" ROW_NUMBER() OVER (PARTITION BY full_name ORDER BY time DESC) AS rn," +
			" MAX(time) OVER () AS newest FROM " + pagesRead + " AS gh_pages" + ciInRange + RF +
			`) x WHERE rn = 1 AND time = newest ORDER BY "Status", served_days_left, cert_days_left, full_name`,
	)}, &P{
		Prom: []Target{
			promTbl(fmt.Sprintf("max by (full_name, repo) (github_pages_pages{%s})", PF), "A"),
			promTbl(fmt.Sprintf("max by (full_name, repo) (github_pages_served_valid{%s})", PF), "B"),
			promTbl(fmt.Sprintf("max by (full_name, repo) (github_pages_served_by_github{%s})", PF), "F"),
			promTbl(fmt.Sprintf("max by (full_name, repo) (github_pages_served_days_left{%s})", PF), "C"),
			promTbl(fmt.Sprintf("max by (full_name, repo) (github_pages_cert_days_left{%s})", PF), "D"),
			promTbl(fmt.Sprintf("max by (full_name, repo) (github_pages_https_enforced{%s})", PF), "E"),
		},
		// The first query is the one gauge every site has, asked for and
		// hidden, so a site with no certificate keeps its row with the
		// expiry empty, as the SQL stores draw it.
		PromTF: merged(map[string]string{
			"repo":                  "Repository",
			inventoryValueCol + "B": inventoryValid, inventoryValueCol + "C": inventoryExpiresIn,
			inventoryValueCol + "D": inventoryGitHubLeft, inventoryValueCol + "E": "HTTPS",
			inventoryValueCol + "F": inventoryGitHubs,
		}, []string{"owner", "full_name", "instance", "job", "__name__", inventoryValueCol + "A"}),
		PromDesc: "Prometheus keeps each site's numbers alone: whether what it serves is " +
			"valid and is GitHub's own, the days that certificate and GitHub's have left, and " +
			"HTTPS. Served by, the reason a certificate is refused, the Domain, GitHub's " +
			"certificate and the Build are text that changes in place, which as labels would " +
			"list a renewed site twice. So there is no Status: Valid says whether the certificate " +
			"is, invalid ones first, Serves GitHub's whether it is the one GitHub renews, without " +
			"GitHub's state of it, and Expires in turns red under " + strconv.Itoa(servedSoon) + " days.",
		// The verdict leads, under the name each store draws it by: a name a
		// store's frame lacks is skipped there.
		Opts: Opts{"sort_leading": []any{inventoryStatus, inventoryValid, inventoryExpiresIn}},
		Desc: "Each GitHub Pages site of these repositories as the newest daily read found it, " +
			"every fault first, then the certificate its visitors are served that expires " +
			"soonest. Status is the verdict on that certificate, read by a TLS handshake with " +
			"the site's host: valid; expiring, under " + strconv.Itoa(servedSoon) + " days, where " +
			"a 90-day certificate renewed thirty days ahead is two weeks late; renewal failing, " +
			"where visitors are served GitHub's own certificate and GitHub has stopped renewing " +
			"it (bad_authz, errored, authorization_revoked or destroy_pending), which keeps " +
			"serving until the day it expires; or the reason a browser would refuse it. GitHub's " +
			"certificate is the one GitHub holds for the domain and its renewal: behind a proxy " +
			"such as Cloudflare's, visitors are served the proxy's certificate, GitHub's renewal " +
			"cannot reach the domain, and `bad_authz` there is expected, not a fault, which Status " +
			"tells apart (on 2026-12-15, the eleven sites under docs.jmrp.io). A project site is " +
			"served under the account site's domain, so one fault shows on every site under it.",
		Overrides: []any{
			servedStatus(), servedValid(), servesGitHubs(), width(inventoryServedBy, 150), servedDays(),
			certificateStates(), unitOf(inventoryGitHubLeft, "d", 110), onOff("HTTPS", 90),
			width("Build", 100), rowLinkOn("Repository", "Open the site"),
		},
		GR: gr, GRTF: grTF,
		GRDesc: grRows + " Graphite keeps numbers alone, so of each site it keeps the days " +
			"the certificate its visitors are served has left, red under " + strconv.Itoa(servedSoon) +
			" days: Status, Served by, the Domain, GitHub's certificate and GitHub's expiry, " +
			"HTTPS and the Build are not here. A read whose host did not answer writes no days, " +
			"so a site keeps the days of the last answer its host gave, which hides a host that " +
			"has stopped answering since; a site never answered has none and sorts last, and a " +
			"site switched off keeps its last row.",
		ES: es, ESTF: esTF,
		ESDesc: "Elasticsearch reads each repository's newest document, so a site switched off " +
			"keeps its last row for the range, and has no Status: Valid says whether the " +
			"certificate is, without the reason, invalid ones first, Serves GitHub's whether it " +
			"is the one GitHub renews, with GitHub's certificate beside it, and Expires in turns " +
			"red under " + strconv.Itoa(servedSoon) + " days.",
	})
}

// servedStatus colors the SQL stores' verdict on what a site serves: valid in
// green, expiring in orange, a row not read yet in the reading color, and
// anything else, a renewal GitHub stopped of the certificate visitors get or
// the reason a browser would refuse it, in red.
func servedStatus() any {
	return override(inventoryStatus, []any{
		map[string]any{"id": panelCellOptionsField, "value": map[string]any{"type": cellColorText}},
		map[string]any{"id": "color", "value": map[string]any{"mode": "fixed", "fixedColor": "red"}},
		map[string]any{"id": "mappings", "value": []any{map[string]any{
			"type": "value", "options": map[string]any{
				"valid":    map[string]any{"text": "valid", "color": "green", "index": 0},
				"expiring": map[string]any{"text": "expiring", "color": "orange", "index": 1},
				"not read": map[string]any{"text": "not read", "color": "text", "index": 2},
			},
		}}},
		map[string]any{"id": panelWidthField, "value": 130},
	})
}

// servesGitHubs is served_by_github where a store cannot draw Status,
// Prometheus and Elasticsearch: whether visitors get the certificate GitHub
// renews, so that GitHub's certificate beside it is read as a fault or as a
// proxy's doing.
func servesGitHubs() any {
	return override(inventoryGitHubs, []any{
		map[string]any{"id": panelCellOptionsField, "value": map[string]any{"type": cellColorText}},
		map[string]any{"id": "mappings", "value": []any{map[string]any{
			"type": "value", "options": map[string]any{
				"1":     map[string]any{"text": "yes", "color": "text", "index": 0},
				"0":     map[string]any{"text": "no", "color": "text", "index": 1},
				"true":  map[string]any{"text": "yes", "color": "text", "index": 2},
				"false": map[string]any{"text": "no", "color": "text", "index": 3},
			},
		}}},
		map[string]any{"id": panelWidthField, "value": 120},
	})
}

// servedValid is the flag served_valid where a store keeps numbers alone and
// cannot draw Status, Prometheus and Elasticsearch: a column of its own name,
// since the reason Status gives is a word these answer as invalid, and two
// stores that draw one column differently disagree about the site.
func servedValid() any {
	return override(inventoryValid, []any{
		map[string]any{"id": panelCellOptionsField, "value": map[string]any{"type": cellColorText}},
		map[string]any{"id": "mappings", "value": []any{map[string]any{
			"type": "value", "options": map[string]any{
				"1":     map[string]any{"text": "valid", "color": "green", "index": 0},
				"0":     map[string]any{"text": "invalid", "color": "red", "index": 1},
				"true":  map[string]any{"text": "valid", "color": "green", "index": 2},
				"false": map[string]any{"text": "invalid", "color": "red", "index": 3},
			},
		}}},
		map[string]any{"id": panelWidthField, "value": 90},
	})
}

// servedDays draws the days the served certificate has left in red under
// servedSoon, and in the reading color otherwise.
func servedDays() any {
	ov := unitOf(inventoryExpiresIn, "d", 110)
	m, _ := ov.(map[string]any)
	props, _ := m["properties"].([]any)
	m["properties"] = append(append([]any{}, props...),
		map[string]any{"id": panelCellOptionsField, "value": map[string]any{"type": cellColorText}},
		map[string]any{"id": "color", "value": map[string]any{"mode": "thresholds"}},
		map[string]any{"id": "thresholds", "value": map[string]any{"mode": "absolute", "steps": []any{
			map[string]any{"color": "red", "value": nil},
			map[string]any{"color": "text", "value": servedSoon},
		}}},
	)
	return m
}

// certificateStates colors GitHub's state of the certificate it holds for a
// domain: approved is the one GitHub renews by itself, none is a site under
// github.io, served on GitHub's own certificate, and every other state is one
// GitHub has not finished or has stopped renewing, which matters only where
// it is what visitors are served: Status says renewal failing there.
func certificateStates() any {
	return override(inventoryCertificate, []any{
		map[string]any{"id": panelCellOptionsField, "value": map[string]any{"type": cellColorText}},
		map[string]any{"id": "color", "value": map[string]any{"mode": "fixed", "fixedColor": "orange"}},
		map[string]any{"id": "mappings", "value": []any{map[string]any{
			"type": "value", "options": map[string]any{
				"approved": map[string]any{"text": "approved", "color": "green", "index": 0},
				noneValue:  map[string]any{"text": "none", "color": "text", "index": 1},
			},
		}}},
		map[string]any{"id": panelWidthField, "value": 120},
	})
}

// policyAndDependencies is the configuration files a repository carries and
// the dependency graph they govern.
//
// The dating rule differs inside this one group, which is the whole risk of
// reading it:
//
//   - gh_policy_file, and gh_dependabot_ecosystem with it, is dated at the last
//     commit that touched the path, or at the deletion for a file that is gone,
//     and only a path that never existed is stamped at the start of the day. So
//     a narrow range hides every file nobody has touched lately, and the two
//     tables read the whole history instead of $__timeFilter. The stores that
//     cannot do that say so.
//   - gh_dependency is a daily snapshot, read the way the license histogram
//     beside it is: newest row per repository and ecosystem, and only then a
//     sum.
//   - gh_dependency_change is stamped `now` and is not a snapshot. Each row
//     covers a real commit range, from the previous sweep's head to this one,
//     so consecutive rows never overlap and summing them over the range is the
//     honest reading. A newest-row-per-series subquery there would throw away
//     every earlier bump. A sweep with nothing to report writes one row with
//     both counters at zero under a `change` of (none), which is what makes
//     the table exist before the first bump; every store leaves that series
//     out, because a bar of zeros is a legend entry and nothing else.
func policyAndDependencies(b *builder) []Panel {
	pf, de := "gh_policy_file", "gh_dependabot_ecosystem"
	dep, dc := "gh_dependency", "gh_dependency_change"

	// The whole history rather than the dashboard range, for the reason above.
	// Thirty years is what "Contributions by year" uses for the same job: it
	// outlives any account and stays one expression both SQL dialects plan.
	everSince := "WHERE " + wholeHistory + " AND " + RF
	policy := `SELECT repo AS "Repository", file AS "File",` +
		` CAST(present AS INT) AS "Present", path AS "Path",` +
		` changes AS "Changes", url AS "Link" FROM (` +
		"SELECT repo, full_name, file, present, path, changes, url," +
		" ROW_NUMBER() OVER (PARTITION BY full_name, file ORDER BY time DESC) AS rn" +
		// The missing files first: ordered by repository the table showed six
		// rows of whichever repository sorts first, out of 228.
		ciFrom + pf + " " + everSince + ") x WHERE rn = 1 ORDER BY 3, 1, 2, full_name"
	// `interval` is a type name in PostgreSQL and a keyword in DataFusion, so
	// the tag is quoted here rather than left to toPG, whose list of reserved
	// words this one is not on.
	//
	// The newest version of the file, not the newest row per ecosystem. Every
	// block of one dependabot.yml is stamped at that file's last commit, so a
	// repository's current blocks all carry the same stamp and a block only an
	// earlier version had carries an older one. Newest row per (repo,
	// ecosystem, interval) would keep both, and the older one is a lie: an
	// ecosystem dropped from the file, or a schedule moved from daily to
	// weekly, would stand in this table as two current rows, one of them
	// describing something Dependabot stopped doing. Reading the whole history
	// is what makes that reachable, so the two go together.
	ecosystems := `SELECT repo AS "Repository", blocks AS "Blocks", ecosystem AS "Ecosystem",` +
		` "interval" AS "Interval" FROM (` +
		`SELECT repo, full_name, ecosystem, "interval", blocks, time,` +
		" MAX(time) OVER (PARTITION BY full_name) AS newest" +
		ciFrom + de + " " + everSince + ") x WHERE time = newest ORDER BY 1, 2, full_name, 3, 4"
	packages := `SELECT ecosystem AS "Ecosystem", SUM(packages) AS "Packages" FROM (` +
		"SELECT ecosystem, packages, ROW_NUMBER() OVER (PARTITION BY full_name, ecosystem" +
		" ORDER BY time DESC) AS rn FROM " + dep +
		ciInRange + RF + ") x WHERE rn = 1" +
		" GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 12"
	// Summed, not deduplicated: see the note on the function.
	changes := "SELECT " + timeBin + ", change AS series," +
		" SUM(packages) AS packages FROM " + dc +
		ciInRange + RF + " AND change <> " + noneSQL + " GROUP BY 1, 2 UNION ALL" +
		" SELECT " + timeBin + ", 'vulnerable' AS series," +
		" SUM(vulnerable) AS packages FROM " + dc +
		ciInRange + RF + " GROUP BY 1 ORDER BY 1"

	// One column, because gTbl reduces one series list and the second reducer
	// would only reduce the same numbers twice. `present` is the one the panel
	// is read for, so that is the one Graphite keeps.
	policyGR, policyGRtf := gTbl(rowsOf(inventoryKeepLast+rp(pf, "present")+")",
		gn(pf, "repo"), gn(pf, "file")), "Repository, file",
		[]col{{"lastNotNull", "Present"}})
	// `present` is a boolean, so max and never top_metrics: the sink writes a
	// Go bool as a JSON boolean, Elasticsearch hands it back out of a
	// top_metrics as the string "true", and the plugin panics converting that
	// to a float. The max is taken inside each file's newest document, which
	// for a file deleted inside the range is the row dated at the deletion.
	// `path` is a string and cannot be a metric at all, so it is a terms
	// bucket below that document, which costs no rows because one document
	// has one path.
	policyES, policyEStf := esTbl(pf,
		append(b.tmRepo(500), b.tm("file", 10), b.newestDoc(), b.tm("path", 50), b.tmURL()),
		[]any{b.mMax("present"), b.mMax("changes")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{"file.keyword", "File"},
			{"path.keyword", "Path"},
			{inventoryURLTerm, "Link"},
			{"present", "Present"},
			{"changes", "Changes"},
		}, []string{ESF}, hideColumns(panelFullNameField, panelESTime))

	ecoGR, ecoGRtf := gTbl(rowsOf(inventoryKeepLast+rp(de, "blocks")+")",
		gn(de, "repo"), gn(de, "ecosystem"), gn(de, "interval")),
		"Repository, ecosystem, interval", []col{{"lastNotNull", "Blocks"}})
	// The newest version of each file, as the SQL twin reads it: each
	// repository's newest timestamp, then the blocks stamped at it.
	ecoES, ecoEStf := esTbl(de,
		append(b.tmRepo(500), b.newestDoc(), b.tm("ecosystem", 20), b.tm("interval", 10)),
		[]any{b.mMax("blocks")},
		[]named{
			{inventoryRepoTerm, "Repository"},
			{"ecosystem.keyword", "Ecosystem"},
			{"interval.keyword", "Interval"},
			{"blocks", "Blocks"},
		}, []string{ESF}, hideColumns(panelFullNameField, panelESTime))

	packGR, packGRtf := gTbl(fmt.Sprintf(
		`sortByMaxima(groupByNode(keepLastValue(%s), %d, "sum"))`,
		rp(dep, "packages"), gn(dep, "ecosystem"),
	),
		"Ecosystem", []col{{"lastNotNull", "Packages"}})
	packES, packEStf := esTbl(dep, []any{b.tm("ecosystem", 12), b.tm("full_name", 500)},
		[]any{b.mNewest("packages")},
		[]named{{"ecosystem.keyword", "Ecosystem"}, {"packages", "Packages"}}, []string{ESF},
		groupSum("Ecosystem", "Packages", "Ecosystem", "Packages")...)

	// Off by default, and the panels say so rather than looking broken: the
	// SBOM is a megabyte or two per repository and has a rate limit bucket of
	// its own.
	const offByDefault = "Off by default: the SBOM is a megabyte or two per repository."

	// `vulnerable` is a share of the changes beside it, not a fifth kind of
	// change: a package that was added and carries an advisory is one package,
	// counted once under `added` and again here. Stacked it would raise the
	// bar by its own height, so the bar would stop being the number of changes
	// the range holds. It is drawn as a line across the stack instead, which
	// is the same reading in every store because every store names the series
	// `vulnerable`.
	vulnerableLine := override("vulnerable", []any{
		map[string]any{"id": "custom.stacking", "value": map[string]any{
			"mode": "none", "group": "A",
		}},
		map[string]any{"id": "custom.drawStyle", "value": "line"},
		map[string]any{"id": "custom.fillOpacity", "value": 0},
		map[string]any{"id": "custom.lineWidth", "value": 2},
	})

	return []Panel{
		panel("table", "Policy files", box{W: 12, H: 12, X: 0, Y: 64}, []Target{sqlT(policy)}, &P{
			Prom: []Target{
				promTbl(fmt.Sprintf("max by (full_name, repo, file) (github_policy_file_present{%s})", PF), "A"),
				promTbl(fmt.Sprintf("max by (full_name, repo, file) (github_policy_file_changes{%s})", PF), "B"),
			},
			PromTF: merged(map[string]string{
				"repo": "Repository", "file": "File",
				inventoryValueCol + "A": "Present", inventoryValueCol + "B": "Changes",
			}, nil),

			Desc: "Four rows per repository: dependabot, codeowners, security and funding. " +
				"Path is the one in force, or where the file would go if it existed, because " +
				"a file at the wrong path is a file that does nothing and gh_repo_policy does " +
				"not carry it. Changes counts every commit against that path over the whole " +
				"life of the repository, so a file that is gone but has a history was deleted " +
				"and this row is dated at the deletion. The crossing worth reading: a " +
				"dependabot row with no blocks, which is a repository absent from the table " +
				"beside this one, next to vulnerability alerts off in gh_repo_policy, is a " +
				"repository that receives no dependency updates by either route. Each row is " +
				"dated at the last commit that touched the path, so this reads the whole " +
				"history rather than the dashboard range: a file nobody has touched in a year " +
				"would otherwise vanish as you narrow the range.",
			PromDesc: "Prometheus keeps the two counters and not the path, which is a string.",
			Overrides: []any{
				repoColumn(), width("File", 135), profileBool("Present", 80),
				width("Changes", 90), linkOn("File"),
			},
			GR: policyGR, GRTF: policyGRtf,
			GRDesc: "Graphite has no path either: it is a string. " + grRows + " " + grRange,
			ES:     policyES, ESTF: policyEStf,
			ESDesc: "A url is written only for a file that is there, so the absent rows are " +
				"kept by bucketing them under an empty one. " + esRange,
		}),
		panel("table", "Dependabot ecosystems", box{W: 12, H: 12, X: 12, Y: 64}, []Target{sqlT(ecosystems)}, &P{
			Prom: []Target{promTbl(fmt.Sprintf(
				"max by (full_name, repo, ecosystem, interval) (github_dependabot_ecosystem_blocks{%s})", PF,
			))},
			PromTF: []any{organize(map[string]string{
				"repo": "Repository", "ecosystem": "Ecosystem",
				"interval": "Interval", "Value": "Blocks",
			}, nil)},
			Opts: Opts{"sort": "Blocks"},
			Desc: "What each dependabot.yml actually updates, and how often. One ecosystem " +
				"appears more than once when it is configured per directory, which is exactly " +
				"what blocks counts: five ecosystems across seven blocks is one repository " +
				"here. Dated from dependabot.yml itself, at the last commit that touched it, " +
				"so this reads the whole history rather than the dashboard range, and only " +
				"the newest version of each file: an ecosystem dropped from it, or a schedule " +
				"moved from daily to weekly, leaves no second row behind. A repository that " +
				"deleted the file altogether writes no block at all and so keeps its last " +
				"ones here; the dependabot row beside it in Policy files, with Present at " +
				"zero, is what says so.",
			Overrides: []any{
				repoColumn(), width("Interval", 100), barCell("Blocks", "short", 110),
			},
			GR: ecoGR, GRTF: ecoGRtf,
			GRDesc: grRows + " " + grRange + " Neither can it read one version of a file: a " +
				"block removed inside the range keeps its last value here, where the SQL " +
				"twin drops it.",
			ES: ecoES, ESTF: ecoEStf,
			ESDesc: esRange,
		}),
		panel("barchart", "Dependencies by ecosystem", box{W: 12, H: 7, X: 0, Y: 76},
			[]Target{sqlT(packages)}, &P{
				Prom: []Target{promTbl(fmt.Sprintf(
					"topk(12, sum by (ecosystem) (github_dependency_packages{%s}))", PF,
				))},
				PromTF: []any{organize(map[string]string{
					"ecosystem": "Ecosystem", "Value": "Packages",
				}, nil)},
				Desc: "Every package the dependency graph knows about, by the package manager " +
					"that installs it, read out of the SBOM. A daily snapshot, so this is the " +
					"newest reading of each repository and ecosystem and only then a sum: " +
					"adding the rows up would count the same tree once per day. " + offByDefault,
				GR: packGR, GRTF: packGRtf,
				ES: packES, ESTF: packEStf,
			}),
		panel("timeseries", "Dependency changes", box{W: 12, H: 7, X: 12, Y: 76},
			[]Target{sqlTS(changes)}, &P{
				Prom: []Target{
					promq(fmt.Sprintf(`sum by (change) (github_dependency_change_packages{%s, change!=%q})`, PF, noneValue),
						withRef("A"), legend("{{change}}")),
					promq(fmt.Sprintf("sum(github_dependency_change_vulnerable{%s})", PF),
						withRef("B"), legend("vulnerable")),
				},
				Opts:      mergeOpts(Opts{"bars": true, "stack": true}, dayBins),
				SQLOpts:   seriesOpts,
				Overrides: []any{vulnerableLine},
				// Lines rather than bars, the way every other dated panel
				// renders its Prometheus twin: the value is the last sweep's
				// batch held until the next one, so a bar per scrape would
				// draw one bump as a week of them.
				PromOpts: Opts{"bars": false},
				Desc: "What entered and left the dependency graph, and how much of it carried a " +
					"known advisory. Each row covers a real commit range, from the head of the " +
					"previous sweep to this one, so the rows do not overlap and adding them up " +
					"over the range is the whole story rather than a double count. A sweep " +
					"with nothing to report writes a row of zeros, so the table exists from " +
					"the first sweep; that series is left out here. One bump measured 370 changes, one " +
					"of which removed a package with a known advisory, and six rows is all that " +
					"is kept of it. Vulnerable is a share of those same changes and not a kind " +
					"of its own, so it crosses the stack as a line rather than adding its own " +
					"height to it. " + offByDefault + " " + bucketFollowsRange,
				PromDesc: sweepCount,
				// The zero row's (none) is the node `_none_` in a Graphite path.
				GR: []Target{
					grq(perBucket(fmt.Sprintf(`exclude(%s, "\.`+noneGraphiteNode+`\.")`, rp(dc, "packages")), gn(dc, "change")), "A"),
					grq(fmt.Sprintf(
						`alias(consolidateBy(summarize(sumSeries(%s), %s, "sum"), "sum"), "vulnerable")`,
						rp(dc, "vulnerable"), grBin("1d"),
					), "B"),
				},
				ES: []Target{
					b.esDaily(dc, b.mSum("packages"), "change", "", []string{ESF, "NOT change.keyword:" + noneElasticsearch}, "A"),
					esq(dc, []any{b.mSum("vulnerable")}, []any{b.dh()}, "B", []string{ESF}, "vulnerable"),
				},
			}),
	}
}
