package dashboards

import (
	"fmt"
	"strings"
)

// ── Organizations ───────────────────────────────────────────────────────────

// organizations is what each organization in targets.orgs says about itself
// and what it spent: gh_org, one row per organization stamped at each sweep;
// gh_org_policy, gh_org_app and gh_org_secret, the daily snapshots of its
// policy, of what each app installed on it may do and of its secrets; and
// gh_org_billing_usage, its own bill, which the Cost section does not add to
// the account's, since somebody else pays it.
//
// gh_org's counts are an owner's to read, most of them: an organization the
// token is only a member of writes the members, the teams, the projects and
// the repositories, and leaves out the rest. A table in InfluxDB or
// PostgreSQL names columns, and a column no row has written is refused, so
// these tables answer once one organization of the configuration is the
// account's to own, which is what targets.orgs is for.
func organizations(b *builder) []Panel {
	panels := orgTables(b)
	panels = append(panels, orgApps(b, 15), orgSecretsTable(b, 23), orgBudgets(b, 23))
	return append(panels, orgSpend(b, 30)...)
}

// orgField is the organization column of an Elasticsearch table, and
// orgStopsUsage the budget column a panel and its twins must name alike.
const (
	orgField      = "org.keyword"
	orgStopsUsage = "Stops usage"
)

// orgNewest is the newest row of each organization inside the range of one of
// its measurements, as a FROM clause: a count can go down, and the largest of
// the range would keep a member who left, or a setting since switched off.
func orgNewest(m string) string {
	return "(SELECT *, ROW_NUMBER() OVER (PARTITION BY org ORDER BY time DESC) AS rn" +
		ciFrom + m + " WHERE $__timeFilter(time)) x WHERE rn = 1 ORDER BY org"
}

// orgColumn is one column of an organization's table: the field, its heading,
// the width it is drawn in (none for the one that takes the rest), whether it
// is text, which Prometheus does not carry and Elasticsearch buckets on rather
// than measures, and whether it is a 0 or 1 drawn as on or off rather than at
// the width of a count.
type orgColumn struct {
	field, name string
	w           int
	text, onOff bool
}

// orgTables is the two tables of gh_org: the people and the machinery.
func orgTables(b *builder) []Panel {
	people := []orgColumn{
		{field: "members", name: "Members", w: 100},
		{field: "admins", name: "Owners", w: 90},
		{field: "teams", name: "Teams", w: 80},
		{field: "outside_collaborators", name: "Outside collaborators", w: 175},
		{field: "pending_invitations", name: "Invitations", w: 110},
		{field: "copilot_seats", name: "Copilot seats", w: 120},
		{field: "copilot_active", name: "Copilot used", w: 120},
		{field: "two_factor_required", name: "Two-factor", w: 100, onOff: true},
		{field: "plan", name: "Plan", w: 90, text: true},
	}
	machinery := []orgColumn{
		{field: "public_repos", name: "Public repositories", w: 160},
		{field: "private_repos", name: "Private repositories", w: 165},
		{field: "runners", name: "Runners", w: 90},
		{field: "secrets", name: "Secrets", w: 90},
		{field: "variables", name: "Variables", w: 90},
		{field: "hooks", name: "Webhooks", w: 100},
		{field: "installations", name: "Apps", w: 80},
		{field: "projects", name: "Projects", w: 90},
		{field: "actions_cache_bytes", name: "Actions cache", w: 130},
	}
	policy := []orgColumn{
		{field: "actions_repositories", name: "Actions in", w: 90, text: true},
		{field: "allowed_actions", name: "Allowed actions", w: 125, text: true},
		{field: "sha_pinning_required", name: "SHA pinning", w: 100, onOff: true},
		{field: "workflow_permissions", name: "Workflow token", w: 120, text: true},
		// Shorter than securityCanApprovePR, a heading of two hundred pixels
		// for an on or off, which twelve columns cannot spare.
		{field: "can_approve_pr", name: "Approves PRs", w: 111, onOff: true},
		// The one column left to take what the others leave: its values
		// are the longest, all_external_contributors among them.
		{field: "fork_pr_approval", name: "Fork approval", text: true},
		{field: "fork_pr_secrets", name: "Fork secrets", w: 100, onOff: true},
		{field: "retention_days", name: "Retention", w: 90},
		{field: "immutable_releases", name: "Immutable releases", w: 150, text: true},
		{field: "dependabot_access", name: "Dependabot access", w: 140, text: true},
		{field: "security_default", name: "Security default", w: 160, text: true},
	}
	return []Panel{
		orgTable(b, "gh_org", "Organizations: people", 0, people,
			"Who is in each organization, newest row in the range: its members and how many "+
				"of them own it, its teams, the outside collaborators given a repository, the "+
				"invitations not yet answered, and the Copilot seats it pays for against the "+
				"ones used this cycle. Two-factor says whether the organization requires it "+
				"of its members. The outside collaborators, the invitations, Copilot and "+
				"two-factor answer an owner alone, and are empty for an organization the "+
				"account is only a member of.",
			nil),
		orgTable(b, "gh_org", "Organizations: machinery", 5, machinery,
			"What the organization's owners set up, newest row in the range: its "+
				"repositories, its self-hosted runners, the Actions secrets and variables "+
				"shared by its repositories, its webhooks, the GitHub Apps installed on it, "+
				"its projects, and what all its repositories hold in the Actions cache "+
				"together. Each repository's own are in their sections. Every column but "+
				"the repositories and the projects answers an owner alone.",
			[]any{unitOf("Actions cache", "bytes", 130)}),
		orgTable(b, "gh_org_policy", "Organizations: policy", 10, policy,
			"What each organization allows, newest row in the range: which of its "+
				"repositories may run Actions and which actions, whether an action has to "+
				"be pinned to a full commit SHA, what a workflow's token may do and whether "+
				"it may approve a pull request, whose pull requests from a fork wait for "+
				"approval and whether a private repository's fork gets its secrets, how "+
				"many days logs and artifacts are kept, which repositories' releases are "+
				"immutable, which repositories Dependabot may reach by default, and the "+
				"code security configuration a new repository gets. GitHub dates none of "+
				"these changes, so the row is a daily snapshot. Every part answers an owner "+
				"alone, and an organization the account is only a member of has no row.",
			[]any{dayCount("Retention")}),
	}
}

// promValues is the value columns a Prometheus table of instant
// queries is drawn with here, one query each.
var promValues = []string{panelValueA, panelValueB, panelValueC, panelValueD, panelValueE, panelValueF, panelValueG}

// orgTable is one table of the newest rows of an organization's measurement,
// gh_org or gh_org_policy, one row per organization.
func orgTable(b *builder, m, title string, y int, cols []orgColumn, desc string, overrides []any) Panel {
	var query strings.Builder
	query.WriteString(`SELECT org AS "Organization"`)
	var prom []Target
	var promLacks, promText []string
	rename := map[string]string{"org": "Organization"}
	buckets := []any{b.tm("org", 50), b.newestDoc()}
	names := []named{{orgField, "Organization"}}
	var metrics []any
	for _, c := range cols {
		fmt.Fprintf(&query, `, %s AS %q`, c.field, c.name)
		switch {
		case c.text:
			promText = append(promText, c.name)
			buckets = append(buckets, b.tmURL(c.field))
			names = append(names, named{c.field + ".keyword", c.name})
		case len(prom) < len(promValues):
			ref := "ABCDEFG"[len(prom) : len(prom)+1]
			rename[promValues[len(prom)]] = c.name
			prom = append(prom, promTbl(fmt.Sprintf("max by (org) (github_%s_%s)", strings.TrimPrefix(m, "gh_"), c.field), ref))
		default:
			promLacks = append(promLacks, c.name)
		}
		if !c.text {
			metrics = append(metrics, b.mMax(c.field))
		}
		switch {
		case c.onOff:
			overrides = append(overrides, onOff(c.name, c.w))
		case c.w > 0:
			overrides = append(overrides, width(c.name, c.w))
		}
	}
	buckets = append(buckets, b.tmURL())
	names = append(names, named{panelURLField, "Link"})
	for _, c := range cols {
		if !c.text {
			names = append(names, named{c.field, c.name})
		}
	}
	query.WriteString(`, url AS "Link" FROM ` + orgNewest(m))
	esT, esTF := esTbl(m, buckets, metrics, names, nil, hideColumns(panelESTime))
	var promDesc []string
	if len(promLacks) > 0 {
		promDesc = append(promDesc, "Prometheus draws seven numbers, a query each, and leaves out "+
			strings.Join(promLacks, " and ")+".")
	}
	if len(promText) > 0 {
		promDesc = append(promDesc, "The exporter carries numbers alone, so there is no "+
			strings.Join(promText, " or ")+" column.")
	}
	return panel("table", title, box{W: 24, H: 5, X: 0, Y: y}, []Target{sqlT(query.String())}, &P{
		Prom:     prom,
		PromTF:   merged(rename, nil),
		PromDesc: strings.Join(promDesc, " "),
		GRNote: cannot("each organization with its numbers beside one another.",
			"A Graphite table reduces one series to one row, and an organization is a series per number.",
			"graphite"),
		Desc:      desc,
		Opts:      Opts{"sort": "Organization"},
		Overrides: append(overrides, linkOn("Organization")),
		SQLOver:   textTakesTheRest(cols),
		ESOver:    textTakesTheRest(cols),
		ES:        esT, ESTF: esTF,
		ESDesc: "Elasticsearch reads the newest document of each organization in the range.",
	})
}

// textTakesTheRest holds Organization at its heading where a text column
// without a width is drawn to take the rest, Fork approval in "Organizations:
// policy", so that the columns fit the panel. Only the stores that draw text
// take it: Prometheus carries none, and there Organization is the column left
// free, or every column it draws would be fixed (2.12.0 review).
func textTakesTheRest(cols []orgColumn) []any {
	for _, c := range cols {
		if c.text && c.w == 0 {
			return []any{width("Organization", headingWidth("Organization", true))}
		}
	}
	return nil
}

// orgNewestDay is, as a FROM clause, the rows of a daily snapshot that lists
// an organization's items, one row per item, of the day of its newest reading
// in the range, so an item gone leaves the table the day after rather than
// staying until its last row falls out of the range. The day is gh_org's,
// which every pass that answers for the organization writes: a list emptied
// writes no row of the snapshot, and the snapshot's own newest day would then
// keep the last app or secret an owner removed for as long as the range held
// it. A window and a join and not a scalar subquery pick that day, which is
// what keeps the panel's bound the dashboard's own, and 24 hours and not a
// day is its length, since PostgreSQL adds a day in the session's time zone,
// 23 or 25 hours across a change of clocks.
func orgNewestDay(m string) string {
	return "(SELECT *, MAX(time) OVER (PARTITION BY org) AS newest FROM " + m +
		" WHERE $__timeFilter(time)) x" +
		" JOIN (SELECT org AS read_org, MAX(time) AS read_at FROM gh_org" +
		" WHERE $__timeFilter(time) GROUP BY org) r ON r.read_org = x.org" +
		" WHERE x.time = x.newest AND r.read_at < x.newest + INTERVAL '24 hours'"
}

// orgApps is what each GitHub App installed on an organization may do: the
// rows of gh_org_app of the day of each organization's newest reading.
func orgApps(b *builder, y int) Panel {
	oa := "gh_org_app"
	query := `SELECT app AS "App", permissions_write AS "Can write", permissions_held AS "Permissions",` +
		` webhook_events AS "Events", selection AS "Selection", repositories AS "Repositories",` +
		` suspended AS "Suspended",` +
		` org AS "Organization", age_days AS "Age", days_since_update AS "Last changed", url AS "Link"` +
		ciFrom + orgNewestDay(oa) + " ORDER BY 2 DESC, 1, org"
	numbers := []named{
		{"permissions_write", orgCanWrite},
		{"permissions_held", "Permissions"},
		{"webhook_events", "Events"},
		{"repositories", "Repositories"},
		{"suspended", "Suspended"},
		{"age_days", "Age"},
		{"days_since_update", deliveryLastChanged},
	}
	rename := map[string]string{"org": "Organization", "app": "App"}
	var prom []Target
	var metrics []any
	for i, n := range numbers {
		ref := "ABCDEFG"[i : i+1]
		rename[promValues[i]] = n.To
		prom = append(prom, promTbl(fmt.Sprintf("max by (org, app) (github_org_app_%s)", n.From), ref))
		// A max and not a top_metrics: a 0 or 1 handed back by top_metrics
		// is a string the plugin cannot draw, and inside the newest document
		// a max is that document's value.
		metrics = append(metrics, b.mMax(n.From))
	}
	names := []named{
		{orgField, "Organization"},
		{"app.keyword", "App"},
		{"selection.keyword", "Selection"},
		{panelURLField, "Link"},
	}
	names = append(names, numbers...)
	esT, esTF := esTbl(oa,
		[]any{b.tm("org", 50), b.tm("app", 200), b.newestDoc(), b.tm("selection", 5), b.tmURL()},
		metrics, names, nil, hideColumns(panelESTime))
	grT, grTF := gTbl(rowsOf(gp(oa, "permissions_write"), gn(oa, "org"), gn(oa, "app")),
		"Organization, app", []col{{"lastNotNull", orgCanWrite}})
	return panel("table", "Organizations: apps", box{W: 24, H: 8, X: 0, Y: y}, []Target{sqlT(query)}, &P{
		Prom:   prom,
		PromTF: merged(rename, nil),
		PromDesc: "The exporter carries numbers alone, so there is no Selection column: " +
			"as a label it would leave a second row of the app, its numbers frozen, once an " +
			"owner moved it between every repository and a selected few.",
		Desc: "The GitHub Apps installed on each organization and what each may do now: " +
			"whether it reaches every repository or a selected few, and how many that is, how many permissions it " +
			"holds and how many of them write, how many webhook events it subscribes to, " +
			"whether it is suspended, how many days since it was installed and since its " +
			"installation last changed. GitHub changes an installation in place when its " +
			"app asks for more, so the row is a daily snapshot, and the day each app was " +
			"installed is a row of its own, gh_org_installation, and a line in Loki.",
		Opts: Opts{"sort": orgCanWrite},
		Overrides: []any{
			width("Organization", 140), width("Selection", 100), width("Repositories", 120), width("Permissions", 110),
			width(orgCanWrite, 100), width("Events", 90), onOff("Suspended", 110),
			unitOf("Age", "d", 90), unitOf(deliveryLastChanged, "d", 120), linkOn("App"),
		},
		GR: grT, GRTF: grTF,
		GRDesc: grRows + " The number it keeps is how many permissions write; whether " +
			"an app reaches every repository or a selected few is a word, which Graphite does not carry.",
		ES: esT, ESTF: esTF,
		ESDesc: "Elasticsearch reads the newest document of each app in the range, so an " +
			"app uninstalled stays in the table while a document of it is in the range.",
	})
}

// orgCanWrite is the heading of how many of an app's permissions write.
const orgCanWrite = "Can write"

// orgSecretsTable is the organizations' Actions and Dependabot secrets, each
// with its age and how long since it was rotated: the twin of Secret
// rotation in Security, which is each repository's own. The rows of the day
// of each organization's newest reading, so a secret deleted leaves the
// table the day after, the last one too. Half width, beside the budgets.
func orgSecretsTable(b *builder, y int) Panel {
	os := "gh_org_secret"
	query := `SELECT secret AS "Secret", days_since_rotation AS "Last rotated", age_days AS "Age",` +
		` org AS "Organization", kind AS "Kind", visibility AS "Visibility", url AS "Link"` +
		ciFrom + orgNewestDay(os) + " ORDER BY 2 DESC, 1, 4, 5"
	grT, grTF := gTbl(rowsOf(gp(os, "days_since_rotation"), gn(os, "org"), gn(os, "kind"), gn(os, "secret")),
		"Organization, kind, secret", []col{{"lastNotNull", securityLastRotated}})
	// The newest reading, with a top_metrics, for the reason written over the
	// repositories' table: a max over the range would hand back the day
	// before a rotation and hide it. Both numbers are on every document.
	esT, esTF := esTbl(os,
		[]any{b.tm("org", 50), b.tm("kind", 5), b.tm("secret", 500), b.tmURL("visibility"), b.tmURL()},
		[]any{b.mNewest("age_days", "days_since_rotation")},
		[]named{
			{orgField, "Organization"},
			{"kind.keyword", "Kind"},
			{"secret.keyword", "Secret"},
			{"visibility.keyword", "Visibility"},
			{panelURLField, "Link"},
			{"a", "Age"},
			{"r", securityLastRotated},
		}, nil)
	return panel("table", "Organizations: secrets", box{W: 12, H: 7, X: 0, Y: y}, []Target{sqlT(query)}, &P{
		Prom: []Target{
			promTbl("max by (org, kind, secret) (github_org_secret_age_days)", "A"),
			promTbl("max by (org, kind, secret) (github_org_secret_days_since_rotation)", "B"),
		},
		PromTF: merged(map[string]string{
			"org": "Organization", "kind": "Kind", "secret": "Secret",
			panelValueA: "Age", panelValueB: securityLastRotated,
		}, nil),
		PromDesc: "The exporter carries numbers alone, so there is no Visibility column.",
		Desc: "The secrets each organization shares with its repositories, Actions and " +
			"Dependabot, and when each was last rotated: Last rotated equals Age until " +
			"somebody replaces the value, so the gap between the two is the only sign a " +
			"credential was ever rotated. Visibility says which of its repositories may " +
			"read it: all, the private ones, or a selected few. The names are public " +
			"already; the values never leave GitHub. An owner's to read alone.",
		Opts: Opts{"sort": securityLastRotated},
		Overrides: []any{
			unitOf(securityLastRotated, "d", 120), unitOf("Age", "d", 90),
			width("Organization", 140), width("Kind", 110), width("Visibility", 100), linkOn("Secret"),
		},
		GR: grT, GRTF: grTF, GRDesc: grRows,
		ES: esT, ESTF: esTF,
		ESDesc: "Elasticsearch reads the newest document of each secret in the range, so a " +
			"secret deleted stays in the table while a document of it is in the range.",
	})
}

// orgSpend is the organizations' bill: what it came to, by day, and by
// repository, the account's Cost section drawn over gh_org_billing_usage,
// from row y down.
func orgSpend(b *builder, y int) []Panel {
	ob := "gh_org_billing_usage"
	perDay := "SELECT " + timeBin + ", org AS series," +
		" SUM(gross) AS cost FROM gh_org_billing_usage WHERE $__timeFilter(time)" +
		" GROUP BY 1, 2 ORDER BY 1"
	minutes := "SELECT " + timeBin + ", org AS series," +
		" SUM(quantity) AS quantity FROM gh_org_billing_usage" +
		" WHERE $__timeFilter(time) AND unit = 'Minutes' GROUP BY 1, 2 ORDER BY 1"
	byRepo := `SELECT full_name AS "Repository", SUM(gross) AS "Gross", sku AS "SKU",` +
		` SUM(quantity) AS "Quantity", MAX(unit) AS "Unit",` +
		` MAX(price_per_unit) AS "Price", SUM(net) AS "Net", MAX(url) AS "Link"` +
		" FROM gh_org_billing_usage WHERE $__timeFilter(time) AND repo <> " + noneSQL +
		" GROUP BY 1, 3 ORDER BY 2 DESC, 1, 3 LIMIT 40"
	mins := gp(ob, "quantity", "unit", "Minutes")

	byRepoGR, byRepoGRtf := gTbl(fmt.Sprintf(
		`limit(sortByTotal(exclude(%s, "^`+noneGraphiteNode+`\.")), 40)`,
		rowsOf(gp(ob, "gross"), gn(ob, "full_name"), gn(ob, "sku")),
	), "Repository, SKU", []col{{"sum", "Gross"}})
	byRepoES, byRepoEStf := esTbl(ob,
		[]any{b.tm("full_name", 40), b.tm("sku", 50), b.tm("unit", 5), b.tmURL()},
		[]any{b.mSum("quantity"), b.mMax("price_per_unit"), b.mSum("gross"), b.mSum("net")},
		[]named{
			{panelFullNameField, "Repository"},
			{"sku.keyword", "SKU"},
			{"unit.keyword", "Unit"},
			{panelURLField, "Link"},
			{"q", "Quantity"},
			{"p", "Price"},
			{"g", "Gross"},
			{"n", "Net"},
		},
		[]string{"NOT repo.keyword:" + noneElasticsearch})

	return []Panel{
		statGroup("Organization spend in range", box{W: 24, H: 4, X: 0, Y: y}, []Target{sqlT(
			`SELECT SUM(gross) AS "Gross", SUM(discount) AS "Covered by the plan",` +
				` SUM(net) AS "Actually billed",` +
				` SUM(CASE WHEN unit = 'Minutes' THEN quantity ELSE 0 END) AS "Actions minutes"` +
				" FROM gh_org_billing_usage WHERE $__timeFilter(time)",
		)}, &P{
			Prom: []Target{
				promAggregated("A", "Gross", "sum(github_org_billing_usage_gross)"),
				promAggregated("B", costCovered, "sum(github_org_billing_usage_discount)"),
				promAggregated("C", costBilled, "sum(github_org_billing_usage_net)"),
				promAggregated("D", costActionsMinutes, `sum(github_org_billing_usage_quantity{unit="Minutes"})`),
			},
			Desc: "The organizations' own bills, apart from the account's in Cost: a " +
				"repository an organization owns is billed to it. What the usage would have " +
				"cost at list price, what each plan covered, what was billed, and the runner " +
				"minutes behind it. Only an organization's owners may read its bill.",
			PromDesc: sweepCount,
			GR: []Target{
				grNamed("A", "Gross", total(costSumSeries+gp(ob, "gross")+")")),
				grNamed("B", costCovered, total(costSumSeries+gp(ob, "discount")+")")),
				grNamed("C", costBilled, total(costSumSeries+gp(ob, "net")+")")),
				grNamed("D", costActionsMinutes, total(costSumSeries+mins+")")),
			},
			ES: []Target{
				esRef("A", b.esOverRange(ob, b.mSum("gross"))),
				esRef("B", b.esOverRange(ob, b.mSum("discount"))),
				esRef("C", b.esOverRange(ob, b.mSum("net"))),
				esRef("D", b.esOverRange(ob, b.mSum("quantity"), "unit:Minutes")),
			},
			ESOver: []any{
				frameName("A", "Gross"), frameName("B", costCovered),
				frameName("C", costBilled), frameName("D", costActionsMinutes),
			},
			Opts: Opts{"unit": "currencyUSD"},
			Overrides: []any{
				unitOf(costActionsMinutes, "short", 0),
				noValueOf("Gross", costNoUsage), noValueOf(costCovered, costNoUsage),
				noValueOf(costBilled, costNoUsage), noValueOf(costActionsMinutes, costNoUsage),
			},
		}),
		panel("timeseries", "Organization cost over time", box{W: 12, H: 8, X: 0, Y: y + 4},
			[]Target{sqlTS(perDay)}, &P{
				Prom: []Target{promq("sum by (org) (github_org_billing_usage_gross)",
					legend("{{org}}"))},
				Opts:     mergeOpts(Opts{"stack": true, "bars": true, "unit": "currencyUSD"}, dayBins),
				SQLOpts:  seriesOpts,
				PromOpts: Opts{"bars": false},
				Desc:     "Gross cost per day, by organization. " + bucketFollowsRange,
				PromDesc: windowNote,
				GR:       []Target{grq(perBucket(gp(ob, "gross"), gn(ob, "org")))},
				ES:       []Target{b.esDaily(ob, b.mSum("gross"), "org", "", nil, "")},
			}),
		panel("timeseries", "Organization Actions minutes", box{W: 12, H: 8, X: 12, Y: y + 4},
			[]Target{sqlTS(minutes)}, &P{
				Prom: []Target{promq(`sum by (org) (github_org_billing_usage_quantity{unit="Minutes"})`,
					legend("{{org}}"))},
				Opts:     mergeOpts(Opts{"stack": true, "bars": true, "unit": "short"}, dayBins),
				SQLOpts:  seriesOpts,
				PromOpts: Opts{"bars": false},
				Desc:     "Runner minutes per day, by organization. " + bucketFollowsRange,
				PromDesc: windowNote,
				GR:       []Target{grq(perBucket(mins, gn(ob, "org")))},
				ES: []Target{b.esDaily(ob, b.mSum("quantity"), "org", "",
					[]string{"unit:Minutes"}, "")},
			}),
		panel("table", "Organization usage by repo", box{W: 24, H: 9, X: 0, Y: y + 12}, []Target{sqlT(byRepo)}, &P{
			Prom: []Target{
				promTbl(orgPromByRepo("quantity", "sum"), "A"),
				promTbl(orgPromByRepo("price_per_unit", "max"), "B"),
				promTbl(orgPromByRepo("gross", "sum"), "C"),
				promTbl(orgPromByRepo("net", "sum"), "D"),
			},
			PromTF: merged(map[string]string{
				"full_name": "Repository", "sku": "SKU", "unit": "Unit",
				panelValueA: "Quantity", panelValueB: "Price", panelValueC: "Gross",
				panelValueD: "Net",
			}, nil),
			Opts:     Opts{"sort": "Gross"},
			PromDesc: sweepCount,
			Desc: "Each organization repository's charges in the range, by SKU, read off the " +
				"organization's own bill, which each row links to. A charge that belongs to " +
				"no repository, a Copilot seat, is in the totals above and not here.",
			Overrides: []any{
				fullNameColumn(),
				unitOf("Gross", "currencyUSD", 110), unitOf("Net", "currencyUSD", 110),
				unitOf("Price", "currencyUSD", 100),
				width("SKU", 160), width("Unit", 90), barCell("Quantity", "short", 120),
				ownerLinkOn("Repository", "the bill"),
			},
			GR: byRepoGR, GRTF: byRepoGRtf,
			GRDesc: "Graphite names each row repository and SKU from the path. " + grRows,
			ES:     byRepoES, ESTF: byRepoEStf,
		}),
	}
}

// orgPromByRepo is promByRepo over the organizations' bill.
func orgPromByRepo(field, aggregation string) string {
	return fmt.Sprintf("%s by (full_name, sku, unit) (github_org_billing_usage_%s{repo!=%q})",
		aggregation, field, noneValue)
}

// orgBudgets is "Organizations: budgets", each organization's budgets as its
// newest snapshot in the range says they are.
//
// gh_org_budget is a daily snapshot, every budget of an organization stamped at
// the same 00:00 UTC, so the rows at an organization's newest timestamp are
// what it has now, and a budget deleted is gone from the table the day after,
// where the newest row of each budget kept it until the range passed its last
// day. Elasticsearch takes the same rows with a terms bucket on the timestamp
// under each organization. Graphite and Prometheus cannot find the newest day:
// they read each budget's own newest value, and say so.
//
// An organization whose last budget was deleted writes one row of none that
// day, every tag (none) and no amount, so its newest day is that row and the
// table leaves it out: the SQL stores by its tag, Elasticsearch by the empty
// Budget its bucket answers. Graphite and Prometheus read only the amounts,
// which the row does not carry.
//
// The table does not join the bill. gh_org_billing_usage holds no table until
// an organization's bill has a line, and a join naming a table that does not
// exist would refuse the whole panel, so what was spent against a budget is
// the cost panels below it.
func orgBudgets(b *builder, y int) Panel {
	const m = "gh_org_budget"
	by := "org, product, scope, entity"
	query := `SELECT org AS "Organization", product AS "Product", scope AS "Scope",` +
		` entity AS "Applies to", amount AS "Budget", prevent_further_usage AS "Stops usage",` +
		` alerting AS "Alerts", url AS "Link" FROM (` +
		"SELECT *, MAX(time) OVER (PARTITION BY org) AS newest FROM " + m +
		" WHERE $__timeFilter(time)) x WHERE time = newest AND budget <> '" + noneValue + "'" +
		" ORDER BY org, product, scope, entity"
	grT, grTF := gTbl(rowsOf(gp(m, "amount"), gn(m, "org"), gn(m, "product"), gn(m, "scope"), gn(m, "entity")),
		"Organization, product, scope, applies to", []col{{"lastNotNull", "Budget"}})
	esT, esTF := esTbl(m, []any{
		b.tm("org", 50), b.newestDoc(), b.tm("budget", 100), b.tm("product", 1), b.tm("scope", 1),
		b.tm("entity", 1), b.tmURL(),
	}, []any{b.mMax("amount"), b.mMax("prevent_further_usage"), b.mMax("alerting")}, []named{
		{orgField, "Organization"},
		{"product.keyword", "Product"},
		{"scope.keyword", "Scope"},
		{"entity.keyword", "Applies to"},
		{panelURLField, "Link"},
		{"amount", "Budget"},
		{"prevent_further_usage", orgStopsUsage},
		{"alerting", "Alerts"},
	}, nil, hideColumns(panelESTime, "budget.keyword"), keepsValue("Budget"))
	return panel("table", "Organizations: budgets", box{W: 12, H: 7, X: 12, Y: y}, []Target{sqlT(query)}, &P{
		Desc: "Each organization's budgets as they are now, from its newest daily snapshot in the " +
			"range: the product or SKU each one limits, whether it covers the organization, a " +
			"repository or a cost center and which, the amount, in dollars or in licenses for a " +
			"product billed by license, whether GitHub stops the spending when it is reached, and " +
			"whether anybody is alerted. GitHub keeps no history of a budget, so these rows are the " +
			"only record of when one was raised or lowered. What was spent against it is in the " +
			"organization's cost panels below. Only an organization's owners may read its budgets.",
		Opts: Opts{"sort": "Organization"},
		Overrides: []any{
			width("Product", 110), width("Scope", 95), width("Budget", 90),
			onOff(orgStopsUsage, 110), onOff("Alerts", 90), linkOn("Organization"),
		},
		Prom: []Target{
			promTbl(fmt.Sprintf("max by (%s) (github_org_budget_amount)", by), "A"),
			promTbl(fmt.Sprintf("max by (%s) (github_org_budget_prevent_further_usage)", by), "B"),
			promTbl(fmt.Sprintf("max by (%s) (github_org_budget_alerting)", by), "C"),
		},
		PromTF: merged(map[string]string{
			"org": "Organization", "product": "Product", "scope": "Scope", "entity": "Applies to",
			panelValueA: "Budget", panelValueB: orgStopsUsage, panelValueC: "Alerts",
		}, nil),
		PromDesc: "Prometheus holds each budget's last value pushed, and the exporter drops a deleted " +
			"budget a day after the last sweep that listed it.",
		GR: grT, GRTF: grTF,
		GRDesc: "Graphite reads each budget's last amount in the range and nothing else, so a budget " +
			"deleted stays until the range passes its last day. " + grRows,
		ES: esT, ESTF: esTF,
		ESDesc: "Elasticsearch reads the documents of each organization's newest day in the range.",
	})
}
