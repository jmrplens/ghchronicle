package dashboards

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// panicOf runs f and returns what it panicked with, as text, failing the test
// when it returns normally. The generator stops on a mistake in the
// specification by panicking, so the message is the whole of what a reader
// of the failed run learns about the mistake.
func panicOf(t *testing.T, f func()) (msg string) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("returned normally, want a panic")
		}
		msg = fmt.Sprint(r)
	}()
	f()
	return ""
}

// TestOutsideQuotesCopiesAnUnterminatedQuoteAsItIs: a statement whose last
// quote never closes still translates what comes before it, and the open
// span is handed on untouched rather than read past its end.
func TestOutsideQuotesCopiesAnUnterminatedQuoteAsItIs(t *testing.T) {
	t.Parallel()
	got := outsideQuotes(`select a from t where b = 'it''s open`, strings.ToUpper)
	want := `SELECT A FROM T WHERE B = 'it''s open`
	if got != want {
		t.Errorf("outsideQuotes = %q, want %q", got, want)
	}
	got = outsideQuotes(`select "col" from t`, strings.ToUpper)
	want = `SELECT "col" FROM T`
	if got != want {
		t.Errorf("outsideQuotes = %q, want %q", got, want)
	}
}

// TestToPGRefusesSQLItCannotTranslate: each of the five DataFusion spellings
// that PostgreSQL would refuse stops the generator on its own, so a panel
// written in a shape the rewrites do not know is found when the file is
// generated and not when a PostgreSQL user opens it.
func TestToPGRefusesSQLItCannotTranslate(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		"SELECT date_bin(INTERVAL '3 days', time) FROM gh_repo",
		"SELECT approx_percentile_cont(Duration, 0.5) FROM gh_workflow_run",
		"SELECT median(duration_seconds) FROM gh_workflow_run",
		"SELECT $__dateBin(Time) FROM gh_repo",
		"SELECT arrow_cast(stars, 'Utf8') FROM gh_repo",
	} {
		msg := panicOf(t, func() { toPG(q) })
		if !strings.HasPrefix(msg, "untranslated SQL for PostgreSQL: ") || !strings.Contains(msg, "FROM gh_") {
			t.Errorf("toPG(%q) panicked with %q, want the untranslated statement", q, msg)
		}
	}
	if got := toPG("SELECT stars FROM gh_repo"); got != "SELECT stars FROM gh_repo" {
		t.Errorf("a statement with nothing to translate came back as %q", got)
	}
}

// TestGraphiteNodesRefuseATagTheMeasurementLacks: a Graphite path is built
// from the tag table, so a tag or a measurement it does not list is a
// mistake that would draw an empty panel, and it stops the generator.
func TestGraphiteNodesRefuseATagTheMeasurementLacks(t *testing.T) {
	t.Parallel()
	// github.<measurement>.<tags...>: the first tag is node 2.
	if got := gn("gh_repo", "archived"); got != 2 {
		t.Errorf("the first tag of gh_repo is node %d, want 2", got)
	}
	if got := gn("gh_repo", "visibility"); got != 10 {
		t.Errorf("the ninth tag of gh_repo is node %d, want 10", got)
	}
	if msg := panicOf(t, func() { gn("gh_repo", "stars") }); msg != "no tag stars on gh_repo" {
		t.Errorf("an unknown tag panicked with %q", msg)
	}
	if msg := panicOf(t, func() { tagsOf("gh_nothing") }); msg != "no tag list for gh_nothing" {
		t.Errorf("an unknown measurement panicked with %q", msg)
	}
}

// TestElasticsearchHelpersRefuseAMalformedAggregation: the column headings
// of an Elasticsearch table are computed from its aggregations, so one that
// is not a map, has no list of strings where a heading is made from, or
// groups by no field stops the generator with what was wrong.
func TestElasticsearchHelpersRefuseAMalformedAggregation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		f    func()
		want string
	}{
		{"not a map", func() { agg("count") }, "an Elasticsearch aggregation is a map, not string"},
		{
			"no list", func() { settingStrings(map[string]any{"type": "percentiles"}, "percents") },
			"a percentiles aggregation has no percents list in its settings",
		},
		{"not strings", func() {
			settingStrings(map[string]any{"type": "percentiles", "settings": map[string]any{"percents": []any{50}}}, "percents")
		}, "a percentiles aggregation's percents holds a int, not a string"},
		{"no field", func() { bucketField(map[string]any{"type": "terms"}) }, "a terms bucket names no field to group by"},
	}
	for _, c := range cases {
		if msg := panicOf(t, c.f); msg != c.want {
			t.Errorf("%s: panicked with %q, want %q", c.name, msg, c.want)
		}
	}
	got := settingStrings(map[string]any{"type": "percentiles", "settings": map[string]any{"percents": []any{"50", "95"}}}, "percents")
	if !reflect.DeepEqual(got, []string{"50", "95"}) {
		t.Errorf("settingStrings = %v, want [50 95]", got)
	}
}

// TestEsTblLeavesColumnsBeyondTheNamesAsTheyAre: a table may name fewer
// metric columns than its aggregations produce, and the ones past the names
// keep the heading Grafana gives them rather than stopping the generator.
func TestEsTblLeavesColumnsBeyondTheNamesAsTheyAre(t *testing.T) {
	t.Parallel()
	b := &builder{}
	_, tf := esTbl("gh_workflow_run",
		[]any{b.terms("repo.keyword", 10)},
		[]any{b.mCount(), b.mPct("duration_seconds", 50)},
		[]named{{"repo.keyword", "Repository"}, {"Count", "Runs"}}, nil)
	organize, _ := tf[0].(map[string]any)
	options, _ := organize["options"].(map[string]any)
	want := map[string]any{"repo.keyword": "Repository", "Count": "Runs"}
	if got := options["renameByName"]; !reflect.DeepEqual(got, want) {
		t.Errorf("renameByName = %v, want %v", got, want)
	}
}

// TestOutsideQuotesClosesAnEmptyLiteral: two quotes side by side open and
// close an empty string when nothing but the pair stands there, so the text
// after it is still translated. Reading the pair as an escaped quote would
// swallow the rest of the statement into a literal that never ends.
func TestOutsideQuotesClosesAnEmptyLiteral(t *testing.T) {
	t.Parallel()
	got := outsideQuotes(`select coalesce(b, '') from t`, strings.ToUpper)
	want := `SELECT COALESCE(B, '') FROM T`
	if got != want {
		t.Errorf("outsideQuotes = %q, want %q", got, want)
	}
}

// TestGraphitePathIgnoresATagGivenWithoutAValue: the pinned tags come in
// name and value pairs, so a name left over at the end pins nothing and its
// node stays a wildcard, rather than reading a value past the end of the list.
func TestGraphitePathIgnoresATagGivenWithoutAValue(t *testing.T) {
	t.Parallel()
	got := gp("gh_repo_community", "health", "repo", "ghchronicle", "owner")
	if want := "github.repo_community.*.*.ghchronicle.health"; got != want {
		t.Errorf("gp = %q, want %q", got, want)
	}
}

// TestEveryMedianIsExactInBothSQLStores is "Queue wait" in the cross-store
// review of 2.6.1: 52 s in InfluxDB against the 47.5 s PostgreSQL and
// Elasticsearch read from the same four jobs, which waited 30, 35, 60 and 65
// seconds. The InfluxDB SQL asked for approx_percentile_cont, a t-digest
// estimate that answers 52 for those four, and PostgreSQL for the exact
// percentile_cont. DataFusion's exact percentile_cont arrived in InfluxDB 3
// Core 3.9.0 (3.8.3 refuses it as an invalid function), while its median is
// exact from 3.0.3 on; over an integer column the median is an integer and
// reads 47, so the column is made a double first, and then every one of them
// answers 47.5. Every median of the InfluxDB dashboard is that exact median,
// and each is PostgreSQL's percentile_cont(0.5) once translated. The two
// charts that draw a higher percentile keep the estimate, which no version
// refuses, and say in their description that it is one.
func TestEveryMedianIsExactInBothSQLStores(t *testing.T) {
	t.Parallel()
	estimated := regexp.MustCompile(`approx_percentile_cont\([a-z_.]+, 0\.5\)`)
	exact := regexp.MustCompile(`median\(CAST\(([a-z_.]+) AS DOUBLE\)\)`)
	medians := 0
	for _, p := range renderedPanels(t, "influxdb") {
		sql := allSQL(p)
		if m := estimated.FindString(sql); m != "" {
			t.Errorf("influxdb: %q estimates a median with %s, which InfluxDB answers "+
				"differently from PostgreSQL's exact one", p["title"], m)
		}
		desc, _ := p["description"].(string)
		if strings.Contains(sql, "approx_percentile_cont(") && !strings.Contains(desc, "is an estimate (approx_percentile_cont") {
			t.Errorf("influxdb: %q draws an estimated percentile and its description does not say so: %s",
				p["title"], desc)
		}
		medians += len(exact.FindAllString(sql, -1))
	}
	if medians < 10 {
		t.Fatalf("the InfluxDB dashboard asks for %d exact medians, so this checked "+
			"almost nothing", medians)
	}
	got := toPG(`SELECT median(CAST(queued_seconds AS DOUBLE)) AS "Queue wait" FROM gh_workflow_job`)
	want := `SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY queued_seconds) AS "Queue wait" FROM gh_workflow_job`
	if got != want {
		t.Errorf("toPG = %s, want %s", got, want)
	}
}

// TestAColumnTheSQLDoesNotSelectStandsWhereItIsPlaced: the SQL order leaves a
// column it does not select for the end, which is right for a count the
// exporter adds and wrong for the column a row is named by. The Prometheus
// hook stands where the SQL stores draw the endpoint, a Graphite row name of
// several path nodes where the SQL draws the first of them, and a placement
// that no longer names a column the store draws stops the generator rather
// than ordering nothing.
func TestAColumnTheSQLDoesNotSelectStandsWhereItIsPlaced(t *testing.T) {
	t.Parallel()
	selected := []string{"Endpoint", "Failed", "Deliveries", "Repository"}
	drawn := map[string]bool{"Repository": true, "Hook": true, "Deliveries": true, "Failed": true}
	if got := orderLike(selected, drawn, map[string]string{"Hook": "Endpoint"}); !reflect.DeepEqual(got,
		[]string{"Hook", "Failed", "Deliveries", "Repository"}) {
		t.Errorf("the hook placed where the endpoint stands: %v", got)
	}
	drawn = map[string]bool{"Repository": true, "Hook": true, "Deliveries": true}
	if got := orderLike(selected, drawn, nil); !reflect.DeepEqual(got, []string{"Deliveries", "Repository"}) {
		t.Errorf("the hook not placed is left for the end: %v", got)
	}
	for _, tc := range []struct {
		name, want string
		selected   []string
	}{
		{"Repository, number", "Number", []string{"Number", "Open for", "Repository"}},
		{"Endpoint, repository, ok", "Endpoint", []string{"Endpoint", "Failed", "Deliveries", "Repository"}},
		{"Pull request", "Number", []string{"Number", "Lines changed", "Repository"}},
	} {
		if got := rowNameAt(tc.selected, tc.name); got != tc.want {
			t.Errorf("rowNameAt(%v, %q) = %q, want %q", tc.selected, tc.name, got, tc.want)
		}
	}
	sql := []Target{sqlT(`SELECT host AS "Endpoint", COUNT(*) AS "Deliveries" FROM gh_webhook_delivery`)}
	msg := panicOf(t, func() {
		panel("table", "Webhook endpoints", box{W: 12, H: 8}, sql, &P{
			Prom:     []Target{promTbl("sum by (hook) (github_webhook_deliveries_total)")},
			PromTF:   []any{organize(map[string]string{"hook": "Hook", "Value": "Deliveries"}, nil)},
			PromAt:   map[string]string{"Hooks": "Endpoint"},
			GRNote:   "none",
			ESNote:   "none",
			PromNote: "none",
		})
	})
	if !strings.Contains(msg, `places "Hooks" where the SQL draws "Endpoint"`) {
		t.Errorf("a placement of a column the store does not draw: %s", msg)
	}
}

// TestALostLinkColumnIsNamed: the sentence a store carries for the link
// columns it cannot return named the Link column alone, which the SQL stores
// hide, and so said nothing of "Live", the column "Deployments by
// environment" draws beside it.
func TestALostLinkColumnIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		lost []string
		want string
	}{
		{[]string{"Link"}, promNoLink},
		{[]string{"Live"}, "so the Live column of the InfluxDB dashboard is absent here."},
		{[]string{"Link", "Live"}, "so the Link and Live columns of the InfluxDB dashboard are absent here."},
	} {
		if got := namingLinks(promNoLink, tc.lost); !strings.HasSuffix(got, tc.want) {
			t.Errorf("namingLinks(%v) = %q, want it to end %q", tc.lost, got, tc.want)
		}
	}
}

// TestAReservedColumnIsQuotedOnceWhereItStandsBare: `user` bare is quoted
// wherever a statement names it as a column, qualified or not, and nothing
// that only contains the word changes: a longer name, an alias, a literal, a
// name already quoted, a Grafana variable.
func TestAReservedColumnIsQuotedOnceWhereItStandsBare(t *testing.T) {
	t.Parallel()
	got := quoteReserved(`SELECT user AS "User", user_url, x.user, "user" FROM t ` +
		`WHERE a = 'user' AND b = '${user}' AND c = $user ORDER BY time, user`)
	want := `SELECT "user" AS "User", user_url, x."user", "user" FROM t ` +
		`WHERE a = 'user' AND b = '${user}' AND c = $user ORDER BY time, "user"`
	if got != want {
		t.Errorf("quoteReserved =\n%s\nwant\n%s", got, want)
	}
	if again := quoteReserved(got); again != got {
		t.Errorf("quoteReserved is not idempotent:\n%s", again)
	}
	if pg := toPG(got); !strings.Contains(pg, `SELECT "user" AS "User"`) || strings.Contains(pg, `""user""`) {
		t.Errorf("toPG of the quoted statement = %s, want user quoted once", pg)
	}
}

// TestNoSQLTargetNamesAReservedColumnBare holds both SQL dashboards to the
// quoting: InfluxDB 3 Core 3.4.0 refused the star panels that read `user`
// bare, and the PostgreSQL translation reads the same statement.
func TestNoSQLTargetNamesAReservedColumnBare(t *testing.T) {
	t.Parallel()
	quoted := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for _, p := range renderedPanels(t, store) {
			for _, target := range panelTargets(p) {
				sql, _ := target["rawSql"].(string)
				if again := quoteReserved(sql); again != sql {
					t.Errorf("%s %q %v names a reserved column bare:\n%s", store, p["title"], target["refId"], sql)
				}
				if strings.Contains(sql, `"user"`) {
					quoted++
				}
			}
		}
	}
	// Three star panels in each store read the column, so a quoting that
	// stopped reaching them would leave the loop above nothing to hold.
	if quoted < 6 {
		t.Errorf("%d SQL targets read \"user\", want the six star targets at least", quoted)
	}
}
