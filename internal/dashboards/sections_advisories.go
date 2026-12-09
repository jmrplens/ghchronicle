package dashboards

// advisories is the security advisories in both directions: the reports sent
// to these repositories, and the ones this account sent to other people's.
//
// An advisory still in triage or a draft is a daily snapshot, the same row
// rewritten through the day and a new one each day, and a published or closed
// one is a row dated when that happened. So the tables read the newest row of
// each advisory, the way "Work elsewhere" reads an item, and order by that
// row's date, with the advisory's identity breaking the tie among the many
// open ones stamped at the same midnight.
//
// Whatever the dashboard range, as their descriptions had always said. Read
// inside the range, a published advisory's one row left the default thirty
// days a month after it was published, and with it the advisory:
// GHSA-fq4c-jvch-7jr8, published on 2026-10-25, was in none of them on
// 2026-12-08. The three measurements are small, 114 rows of 12 advisories,
// 3 and 4 rows in production that day, and grow by a row a day per advisory
// still open. Elasticsearch, whose every query the range bounds, keeps a
// window of its own as long as wholeHistory's (esWholeHistory).
//
// The summary of an advisory that is not published is written only when
// advisories.unpublished_details is on, so a row of one may read
// "(not published)" on purpose. Its page opens for its author and the repository's
// maintainers alone until it is published.
//
// Each table is as tall as the rows it holds, since an advisory is a handful
// of rows where an alert is hundreds, and the oldest, a published one, is the
// last row: at nine units "Advisories reported" showed 6 of production's 14
// advisories whole and a seventh cut on 2026-12-09, GHSA-fq4c-jvch-7jr8 below
// the scroll. Measured in Grafana 13.3.2, a table of H units shows
// (38H - 94) / 36 rows whole, so about one more row per unit. The reported
// ones were 7 at their first read, on 2026-11-16, and 14 on 2026-12-09, seven
// opened in those three weeks, so that table is 20 units and shows 18; the
// received ones, 3 then, and the fixes, 4, show 6 at nine. At that pace the
// reported table scrolls again within weeks, and that is accepted: it lists
// a whole history, newest first, and no height holds one for good, as
// "Every repository, ever" scrolls at twelve units, while one tall enough for
// a year would leave a screen of empty rows on every account that reported
// less.
func advisories(b *builder) []Panel {
	return []Panel{
		advisoryTable(b, "Security advisories", "gh_repo_advisory", box{W: 24, H: 9, X: 0, Y: 60}, true),
		advisoryTable(b, "Advisories reported", "gh_advisory_reported", box{W: 24, H: 20, X: 0, Y: 69}, false),
		advisoryFixTable(b, box{W: 24, H: 9, X: 0, Y: 89}),
	}
}

// ghsaWidth fits a GHSA id whole. At 170 the cell left 157 pixels of text
// in Grafana 13.3.2's 14 px Inter, and 6 of production's 17 ids took 158 to
// 165 (2026-12-09), losing their last letter: w and m are wide, and GitHub
// draws an id's twelve letters at random.
const ghsaWidth = 185

// advisoryFixTable is the fixes this account sent through the temporary
// private fork of an advisory it reported, read like the two tables above:
// an open one is a daily snapshot, a merged or closed one a row dated when
// that happened, so the newest row of each pull request inside the range.
func advisoryFixTable(b *builder, at box) Panel {
	const m = "gh_advisory_fix"
	query := `SELECT x.full_name AS "Repository", x.ghsa AS "GHSA", x.number AS "Pull request",` +
		` ` + agoSQL("x.time", "x.seconds_open") + ` AS "Opened",` +
		` CASE WHEN x.fix_state IN ('merged', 'closed', 'unknown') THEN x.time END AS "Merged or closed",` +
		` x.fix_state AS "State", x.title AS "Title", x.url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, ghsa, number ORDER BY time DESC) AS rn" +
		" FROM " + m + " WHERE " + wholeHistory + ") x" +
		" WHERE x.rn = 1 ORDER BY x.time DESC, x.full_name, x.ghsa, x.number LIMIT 40"
	esT, esTF := esTbl(m, []any{
		b.tm("full_name", 100), b.tm("ghsa", 200), b.tm("number", 20), b.newestDoc(),
		b.tmURL("fix_state"), b.tmURL("title"), b.tmURL(),
	}, nil, []named{
		{panelFullNameField, "Repository"},
		{"ghsa.keyword", "GHSA"},
		{"number.keyword", "Pull request"},
		{"fix_state.keyword", "State"},
		{"title.keyword", "Title"},
		{panelURLField, "Link"},
	}, nil, hideColumns(panelESTime))
	return panel("table", "Fixes sent for advisories", at, []Target{sqlT(query)}, &P{
		PromNote: cannot("each fix, newest first, with its state and a link to its advisory.",
			"A fix's rows are dated in the past or are a daily snapshot, and the exporter keeps neither; "+
				"its state and title are strings besides."),
		GRNote: cannot("each fix, newest first, with its state and a link to its advisory.",
			"Graphite keeps no strings, and a fix is its state and its title.", "graphite"),
		ESOpts: Opts{"time_from": esWholeHistory},
		Desc: "The pull requests this account opened, whatever the dashboard range, in the " +
			"temporary private fork of an advisory it reported, where a fix waits under " +
			"embargo until the maintainers merge it from the advisory. Merged or closed is when the fork said so. Publishing an " +
			"advisory deletes its fork, and a fix still open when the fork went is settled by " +
			"asking the repository whether its head reached the branch it was for, merged if it " +
			"did and unknown if not: the row is then dated when the advisory was published or " +
			"closed, the merge's own moment being gone with the fork. The Title of a fix whose advisory is not published reads " +
			"(not published) unless advisories.unpublished_details is on. The link opens the " +
			"advisory, which lists its fork's pull requests and outlives the fork.",
		Overrides: []any{
			fullNameColumn(), width("GHSA", ghsaWidth), width("Pull request", 110), when("Opened"),
			unitOf("Merged or closed", "time: YYYY-MM-DD HH:mm", 165), width("State", 90),
			ownerLinkOn("GHSA", "the advisory"),
		},
		ES: esT, ESTF: esTF,
		ESDesc: "Elasticsearch reads each fix's newest document. It has no Opened " +
			"column, that being the row's date less how long the fix has been open, which a " +
			"bucket cannot subtract, and no Merged or closed column, which is the row's date " +
			"for some states and nothing for the rest.",
	})
}

// advisoryTable is one of the two tables. received reads the account's own
// repositories through the repository picker and names the comments; the
// reported one is about other people's repositories, which no picker lists,
// and says what the account was credited as.
func advisoryTable(b *builder, title, m string, at box, received bool) Panel {
	where, extra, extraES, extraName := " AND "+RF, `x.comments AS "Comments"`, b.mMax("comments"), "Comments"
	esWhere := []string{ESF}
	if !received {
		where, extra, extraName, esWhere = "", `x.credit AS "Credit"`, "Credit", nil
	}
	// Opened is the row's time less seconds_open, to the second, as "Work
	// elsewhere" reads it: the row's own time is the start of the day for
	// one still open, and drawn as When, every report open that day read
	// 00:00. Published or closed is the row's time only where it is that.
	query := `SELECT x.full_name AS "Repository", x.ghsa AS "GHSA",` +
		` ` + agoSQL("x.time", "x.seconds_open") + ` AS "Opened",` +
		` CASE WHEN x.advisory_state IN ('published', 'withdrawn', 'closed') THEN x.time END AS "Published or closed",` +
		` x.advisory_state AS "State", x.severity AS "Severity", x.summary AS "Summary", ` +
		extra + `, x.url AS "Link" FROM (` +
		"SELECT *, ROW_NUMBER() OVER (PARTITION BY full_name, ghsa ORDER BY time DESC) AS rn" +
		" FROM " + m + " WHERE " + wholeHistory + where + ") x" +
		" WHERE x.rn = 1 ORDER BY x.time DESC, x.full_name, x.ghsa LIMIT 40"

	buckets := []any{
		b.tm("full_name", 100), b.tm("ghsa", 200), b.newestDoc(),
		b.tmURL("advisory_state"), b.tmURL("severity"), b.tmURL("summary"), b.tmURL(),
	}
	names := []named{
		{panelFullNameField, "Repository"},
		{"ghsa.keyword", "GHSA"},
		{"advisory_state.keyword", "State"},
		{"severity.keyword", "Severity"},
		{"summary.keyword", "Summary"},
		{panelURLField, "Link"},
	}
	var metrics []any
	if received {
		metrics = append(metrics, extraES)
		names = append(names, named{"c", extraName})
	} else {
		buckets = append(buckets, b.tmURL("credit"))
		names = append(names, named{"credit.keyword", extraName})
	}
	esT, esTF := esTbl(m, buckets, metrics, names, esWhere, hideColumns(panelESTime))

	desc := "Every security advisory of these repositories, whatever the dashboard range: " +
		"the reports others sent " +
		"through private vulnerability reporting, and the drafts and publications of " +
		"their maintainers. No other endpoint lists a report, and the ones closed " +
		"without publication are seen nowhere else. Opened is when it was reported or " +
		"drafted, and Published or closed when it was published, withdrawn or closed, " +
		"empty while it is in triage or a draft. The Summary of one not yet published reads (not published) unless " +
		"advisories.unpublished_details is on."
	if !received {
		desc = "The advisories this account reported, is credited in or collaborates on in " +
			"other people's repositories, whatever the dashboard range, found without a list: " +
			"the inbox, the issues and " +
			"pull requests it took part in, the repositories it contributed to and the " +
			"reviewed global database each name repositories to ask. Credit is what the " +
			"advisory credits the account as. Opened and Published or closed read as in the " +
			"table above, and the Summary of one not yet published reads (not published) unless " +
			"advisories.unpublished_details is on."
	}
	return panel("table", title, at, []Target{sqlT(query)}, &P{
		PromNote: cannot("each advisory, newest first, with its state, severity and summary and a "+
			"link to it.",
			"An advisory's rows are dated in the past or are a daily snapshot, and the "+
				"exporter keeps neither; its state and summary are strings besides."),
		GRNote: cannot("each advisory, newest first, with its state, severity and summary and a "+
			"link to it.",
			"Graphite keeps no strings, and an advisory is its state, its severity and its summary.",
			"graphite"),
		Desc:   desc,
		ESOpts: Opts{"time_from": esWholeHistory},
		Overrides: []any{
			fullNameColumn(), width("GHSA", ghsaWidth), when("Opened"), unitOf("Published or closed", "time: YYYY-MM-DD HH:mm", 165),
			width("State", 90),
			width("Severity", 90), width(extraName, 110), ownerLinkOn("GHSA", "the advisory"),
		},
		ES: esT, ESTF: esTF,
		ESDesc: "Elasticsearch reads each advisory's newest document, over the " +
			"hundred repositories with the most documents. It has no Opened column, that being " +
			"the row's date less how long the advisory has been open, which a bucket cannot " +
			"subtract, and no Published or closed column, which is the row's date for some " +
			"states and nothing for the rest.",
	})
}
