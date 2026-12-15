package dashboards

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
)

// One panel specification for every dashboard.
//
// A user who picks Prometheus, PostgreSQL, Graphite or Elasticsearch should
// get the same dashboard as one who picks InfluxDB, not a smaller cousin. So
// there is one ordered list of sections and panels here, and each panel
// carries one query set per store: SQL for InfluxDB 3 (DataFusion dialect),
// Prom for Prometheus, PG for PostgreSQL, GR for Graphite and ES for
// Elasticsearch. Nothing about a panel's place, size or title lives anywhere
// but here.
//
// The only legitimate differences between the outputs are what each store can
// honestly answer and the query language:
//
//   - InfluxDB and PostgreSQL keep a row per fact, dated when it happened, so
//     their queries look back over the dashboard range. The PostgreSQL set is
//     the InfluxDB SQL translated (see toPG), because the SQL sink writes the
//     same facts as tables.
//   - Prometheus stamps every sample at scrape time, so the exporter reduces
//     the per-item rows to gauges plus, for the counted measurements, a
//     monotonic `_total` of distinct items seen since the process started.
//     `increase()` over that is the Prometheus twin of counting rows per day
//     in SQL, and it is what every "per day" and "over the range" panel uses.
//     `_count` and the `_mean` fields describe the collector's last sweep
//     only, so they feed the "current value" stats and nothing dated.
//   - Graphite keeps the dated points, one series per tag set, as a path. It
//     has no rows: a table here is one number per series reduced over the
//     range, so a table that needs several fields of the same row shows the
//     field it is sorted by and says which it left out.
//   - Elasticsearch keeps the dated documents. Every panel is a Lucene filter
//     plus bucket and metric aggregations; a per-item table is the newest
//     documents themselves.
//   - A panel that has no answer at all in a store is still emitted, as a text
//     panel with the same title saying what it would show and why the store
//     cannot, so every layout stays identical.

// Pull requests and issues gained a `number` tag once it became clear that two
// open ones by the same author were sharing a series. Rows written before that
// have no identity and sit alongside the identified ones as duplicates, so the
// per-item panels ask for the identified ones. On a database that only ever
// saw the current collector this changes nothing.
const (
	identified   = "number IS NOT NULL"
	esIdentified = "_exists_:number"
)

// The series column the InfluxDB dialect names, so a legend reads by series
// rather than by query. The PostgreSQL twin is derived from this one in
// panel(), which rewrites the label name the PostgreSQL datasource uses.
var seriesOpts = Opts{"display": "${__field.labels.series}"}

// The sentences the Prometheus side appends to a description. One each, so a
// panel that is honestly different says why in the same words everywhere.
const (
	sinceStart = "In Prometheus each item is dated by the sweep that first saw it, " +
		"counted from the moment the exporter started, not by its own date."
	lastSweep = "In Prometheus this is the mean over the collector's last sweep, " +
		"not a median over the dashboard range."
	windowNote = "In Prometheus this is GitHub's whole trailing window as one number that " +
		"moves, not days."
	sweepCount = "In Prometheus this counts the collector's last sweep, not the dashboard range."

	// The same for Graphite and Elasticsearch.
	//
	// grRows stands where a Graphite table says what its reduction drops, and
	// panel() writes the sentence out of the table itself (see
	// graphiteRowsSentence): the numbers it keeps, and every column the SQL
	// stores draw that it does not and its description does not name. It was
	// one sentence on fifty tables, "keeps the column it is sorted by and drops
	// the others", which was false on eleven of them: six keep two numbers,
	// and five keep a number that is not the one they sort by.
	grRows = "[the Graphite table's columns]"
	grSlot = grSlotLead + "the medians are over what the storage kept."
	// grSlotCounts and grSlotTotals are grSlot for a table that counts or adds
	// up the points of a series and takes no median: a table that reads the
	// last value of each series loses nothing to the slot, since the point the
	// storage keeps is the newest, and says nothing about it.
	grSlotCounts = grSlotLead + "the counts are over what the storage kept."
	grSlotTotals = grSlotLead + "the totals are over what the storage kept."
	grSlotLead   = "In Graphite two facts landing in the same storage slot of one series are " +
		"reduced to one point, so "
	grRange    = "Graphite answers only inside the dashboard range, so years outside it are missing."
	grSnapshot = "In Graphite the curve is the repositories' star count as each sweep read it, " +
		"so it starts the day the collector did and sits at GitHub's count."
	grWorst    = "Graphite has no percentile of a bucket, so the upper line is the worst of each bucket."
	grPerRepo  = "Graphite keeps the identity in the path, so this is the count per repository over the range."
	esRange    = "Elasticsearch answers only inside the dashboard range, so years outside it are missing."
	esSnapshot = "In Elasticsearch the curve is the repositories' star count as each sweep read " +
		"it, so it sits at GitHub's count and starts the day the collector did: " + esStackNote
	// How a per-repository snapshot becomes one curve in Elasticsearch: see
	// esSnapshotStack in query.go.
	esStackNote = "one series per repository, its largest reading of each bucket, stacked so the " +
		"top of the stack is the total."
	esNewest  = "In Elasticsearch this lists the newest 500 documents and the panel sorts them."
	esPerRepo = "In Elasticsearch the rows are per repository as well, because the newest snapshot is taken per repository."

	// What the two say where they keep the archived rows of the last seven
	// days in place of asking whether the collector still writes the
	// repository: see esCollectedWindow in query.go.
	esArchivedWindow = "In Elasticsearch an archived repository counts from its documents of the " +
		"last seven days, since a query here cannot ask whether the collector still writes " +
		"a repository while it reads the range, so a range that ended more than a week ago " +
		"leaves the archived ones out."
	grArchivedWindow = "In Graphite an archived repository counts from its points of the last " +
		"seven days, since a target here cannot ask whether the collector still writes a " +
		"repository while it reads the range, so a range that ended more than a week ago " +
		"leaves the archived ones out."

	// What a store says when the InfluxDB table links each row to its page
	// and this one cannot: the exporter carries no url and Graphite keeps
	// no string, so the column is not there to draw. Elasticsearch keeps
	// the url on every document, so a panel of its own that lacks the
	// column is one whose query cannot return it: the three today are joins,
	// the url belongs to another measurement, and an aggregation that did
	// not bucket on it would read the same.
	promNoLink = "The Prometheus exporter carries no url, so the Link column of the " +
		"InfluxDB dashboard is absent here."
	grNoLink = "Graphite keeps no string beside a number, so the Link column of the " +
		"InfluxDB dashboard is absent here."
	esNoLink = "This Elasticsearch query does not return the url the row links from, " +
		"so the Link column of the InfluxDB dashboard is absent here."
	// The same for a panel the store cannot answer at all, appended to the
	// note that stands in for it.
	noteLink = "Each row of it links to the item on GitHub."
)

var (
	alertThresholds = []any{
		map[string]any{"color": "green", "value": nil},
		map[string]any{"color": "orange", "value": 1},
		map[string]any{"color": "red", "value": 10},
	}
	// Green from ninety: at ninety-five a week at 90.9 read orange, and on
	// an account whose runs are mostly its own CI a tenth of them failing
	// is the ordinary week, not a warning.
	rateThresholds = []any{
		map[string]any{"color": "red", "value": nil},
		map[string]any{"color": "orange", "value": 80},
		map[string]any{"color": "green", "value": 90},
	}
)

func pctThresholds(steps []any) Opts {
	out := Opts{"unit": "percentunit", "maxv": 1.0}
	scaled := make([]any, len(steps))
	for i, raw := range steps {
		s, ok := raw.(map[string]any)
		if !ok {
			panic("threshold step " + strconv.Itoa(i) + " is not a color and a value")
		}
		v := s["value"]
		switch n := v.(type) {
		case int:
			v = float64(n) / 100
		case float64:
			v = n / 100
		}
		scaled[i] = map[string]any{"color": s["color"], "value": v}
	}
	out["thresholds"] = scaled
	return out
}

// store is one store's answer for one panel: its queries, the sentence that
// explains how its answer differs, and the transformations and options it
// needs on top of the panel's own.
type store struct {
	Q         []Target
	Desc      string
	Note      string
	TF        []any
	Overrides []any
	Opts      Opts
}

// Logs is the one panel that reads a log store rather than the metrics
// store: the tail of every failed job, which the Loki sink writes and no
// metrics store holds. An exported dashboard is bound to one datasource and
// an importer may have no Loki, so the file keeps a text panel saying where
// the lines went. A dashboard built with a second datasource (Render's
// `logs`, which cmd/publish_dashboard takes from -loki) draws the lines in
// its place, under the same title and at the same grid position, so the
// five-store layout is not a sixth.
type Logs struct {
	// Selector is the stream selector the Loki sink's labels answer to.
	Selector string
	// Desc is the panel's description; the repository sentence is appended
	// per store, see lokiRepoStage.
	Desc string
}

// Panel is one panel, in every store.
type Panel struct {
	Kind       string
	Title      string
	W, H, X, Y int
	Desc       string
	Stores     map[string]*store
	Overrides  []any
	Opts       Opts
	// Logs is set on the text panel a log store can replace; nil elsewhere.
	Logs *Logs
	// PromTitle is the title the Prometheus dashboard shows in place of
	// Title, for the few panels whose Prometheus number is a different
	// quantity under the same name: the traffic tiles read GitHub's whole
	// fourteen day window there and the dashboard range everywhere else,
	// and a reader with both dashboards open saw 2.25K and 1.06K under one
	// word. Empty for every other panel; the layout test holds the two
	// dashboards to the same title unless this is set.
	PromTitle string
}

// P carries the arguments panel() takes beyond the ones every panel needs.
// A store whose query set is nil gets a text panel carrying that store's note,
// which must then be given.
type P struct {
	Desc string
	Logs *Logs

	Prom      []Target
	PromTitle string
	PromDesc  string
	PromNote  string
	PromTF    []any
	PromOver  []any
	PromOpts  Opts
	// PromAt places a Prometheus column the SQL does not select where the
	// SQL selects the one named, ahead of it: the hook a row is named by
	// where the SQL stores draw its endpoint. A column not placed goes after
	// every column the SQL selects. GRAt is the same for Graphite, where the
	// column a row is named by is placed without it.
	PromAt map[string]string

	// SQLDesc is appended to Desc in the two SQL stores, for a panel whose
	// SQL draws a quantity the other three cannot, so that each store says
	// which one it draws. PGDesc, when set, follows it in PostgreSQL.
	SQLDesc string
	SQLTF   []any
	SQLOver []any
	SQLOpts Opts

	PG     []Target
	PGDesc string
	PGTF   []any
	PGOver []any
	PGOpts Opts

	GR     []Target
	GRDesc string
	GRNote string
	GRTF   []any
	GROver []any
	GROpts Opts
	GRAt   map[string]string

	ES     []Target
	ESDesc string
	ESNote string
	ESTF   []any
	ESOver []any
	ESOpts Opts

	Overrides []any
	Opts      Opts
}

// panel builds one panel for every store. PostgreSQL defaults to the InfluxDB
// SQL translated, since both hold the same rows.
func panel(kind, title string, at box, sql []Target, p *P) Panel {
	sql = sqlQuoted(sql)
	pg, pgOpts := p.PG, p.PGOpts
	if pg == nil && sql != nil {
		pg = pgOf(sql)
	}
	if pgOpts == nil {
		pgOpts = Opts{}
		for k, v := range p.SQLOpts {
			if s, ok := v.(string); ok {
				v = strings.ReplaceAll(s, "labels.series", "labels.metric")
			}
			pgOpts[k] = v
		}
	}
	pgTF := p.PGTF
	if pgTF == nil {
		pgTF = p.SQLTF
	}
	// An override that names a series the SQL spells, "Open that day" or
	// "Merged", belongs to the two SQL stores and to nobody else: Prometheus
	// legends carry the raw label and the match would find nothing there.
	pgOver := p.PGOver
	if pgOver == nil {
		pgOver = p.SQLOver
	}
	stores := map[string]*store{
		"influxdb": {Q: sql, Desc: p.SQLDesc, TF: p.SQLTF, Overrides: orEmptyList(p.SQLOver), Opts: orEmpty(p.SQLOpts)},
		"prometheus": {
			Q: p.Prom, Desc: p.PromDesc, Note: p.PromNote, TF: p.PromTF,
			Overrides: orEmptyList(p.PromOver), Opts: orEmpty(p.PromOpts),
		},
		"postgres": {
			Q: pg, Desc: strings.TrimSpace(p.SQLDesc + " " + p.PGDesc), TF: pgTF,
			Overrides: orEmptyList(pgOver), Opts: pgOpts,
		},
		"graphite": {
			Q: p.GR, Desc: p.GRDesc, Note: p.GRNote, TF: p.GRTF,
			Overrides: orEmptyList(p.GROver), Opts: orEmpty(p.GROpts),
		},
		"elasticsearch": {
			Q: p.ES, Desc: p.ESDesc, Note: p.ESNote, TF: p.ESTF,
			Overrides: orEmptyList(p.ESOver), Opts: orEmpty(p.ESOpts),
		},
	}
	for name, st := range stores {
		if st.Q == nil && st.Note == "" && kind != "text" {
			panic(title + ": a panel without a " + Stores[name] + " query needs a note")
		}
	}
	if kind == "table" && p.SQLTF == nil {
		orderLikeSQL(title, selectedColumns(sql), stores, p)
	}
	if p.Logs != nil && kind != "text" {
		panic(title + ": only a text panel can give way to the log store")
	}
	shared := placeLinks(title, p.Overrides, stores)
	if gr := stores["graphite"]; strings.Contains(gr.Desc, grRows) {
		gr.Desc = graphiteRowsSentence(title, kind, sql, p, gr)
	}
	desc := p.Desc
	if before, after, found := strings.Cut(desc, bucketFollowsRange); found {
		desc = before + bucketSentence(title, p.Opts) + after
	}
	return Panel{
		Kind: kind, Title: title, W: at.W, H: at.H, X: at.X, Y: at.Y, Desc: desc,
		Stores: stores, Overrides: shared, Opts: orEmpty(p.Opts),
		PromTitle: p.PromTitle, Logs: p.Logs,
	}
}

// orderLikeSQL gives every table the order the SQL stores' statement selects
// its columns in, `selected`, which is the order both of them draw.
//
// A table's columns otherwise come in the order its datasource meets them. An
// Elasticsearch table's come as the response parser meets them, the buckets
// and then the metrics, or the document's own fields for raw data: measured
// on the 2.6.1 review, "Every repository, ever" led with Fork, "Security
// features" with Enabled and "Oldest open alerts" with a wide number. A
// Prometheus table's come a label at a time, alphabetically, and then each
// query's value in turn, so on the 2.6.2 branch "Every bucket" put Most used
// last and "Secret rotation" led with the repository where the SQL stores
// lead with the secret. A Graphite table's come as the row's name and then
// its reducers, so "Slowest jobs" counted its runs ahead of their duration.
//
// The column a Graphite row is named by stands where the SQL draws the first
// column its path nodes name, and a Prometheus column the SQL does not select
// stands where the panel places it, PromAt, or after the others. A SQL twin
// that reshapes its own frame, as a transpose does, draws columns its
// statement does not name, so panel() leaves that table as it is.
func orderLikeSQL(title string, selected []string, stores map[string]*store, p *P) {
	at := map[string]map[string]string{"prometheus": p.PromAt, "graphite": maps.Clone(p.GRAt)}
	if gr := stores["graphite"]; gr.Q != nil {
		if name := graphiteRowName(gr.TF); name != "" && !slices.Contains(selected, name) && at["graphite"][name] == "" {
			if at["graphite"] == nil {
				at["graphite"] = map[string]string{}
			}
			at["graphite"][name] = rowNameAt(selected, name)
		}
	}
	for _, name := range []string{"elasticsearch", "prometheus", "graphite"} {
		st := stores[name]
		drawn := namesGiven(st.TF)
		for column, where := range at[name] {
			if st.Q == nil || !drawn[column] || slices.Contains(selected, column) || !slices.Contains(selected, where) {
				panic(fmt.Sprintf("%s: %s places %q where the SQL draws %q, and it can only place a "+
					"column it draws and the SQL does not select, where the SQL selects one", title, Stores[name], column, where))
			}
		}
		if st.Q == nil {
			continue
		}
		if order := orderLike(selected, drawn, at[name]); len(order) > 0 {
			st.TF = append(slices.Clone(st.TF), columnOrder(order...))
		}
	}
}

// graphiteRowsSentence is a Graphite table's description with grRows written
// out: that each series is reduced to the numbers the table keeps, and which
// columns of the SQL stores' it therefore does not draw, leaving out those its
// description names already and the link columns, which placeLinks says of.
// A table that draws every column the SQL stores draw has nothing to say.
func graphiteRowsSentence(title, kind string, sql []Target, p *P, gr *store) string {
	if kind != "table" || gr.Q == nil || p.SQLTF != nil {
		panic(title + ": grRows is for a Graphite table beside a SQL table that draws what it selects")
	}
	drawn := namesGiven(gr.TF)
	links := map[string]bool{}
	for _, o := range append(append([]any{}, p.Overrides...), p.SQLOver...) {
		if column := linkedColumn(o); column != "" {
			links[column] = true
		}
	}
	// A column the description already says is missing is not said again;
	// one it only mentions, "an archived repository counts from its points
	// of the last seven days", is still a column the table drops.
	var missing []string
	for sentence := range strings.SplitSeq(strings.Replace(gr.Desc, grRows, "", 1), ". ") {
		if saysMissing.MatchString(sentence) {
			missing = append(missing, sentence)
		}
	}
	said := strings.Join(missing, ". ")
	rest := strings.Replace(gr.Desc, grRows, "", 1)
	selected := selectedColumns(sql)
	var dropped []string
	for _, column := range selected {
		if !links[column] && !grafana.DrawsColumn(drawn, selected, column, true) && !grafana.NamesColumn(said, column) {
			dropped = append(dropped, column)
		}
	}
	if len(dropped) == 0 {
		return strings.Join(strings.Fields(rest), " ")
	}
	kept := graphiteNumbers(gr.TF)
	numbers, ok := numberWords[len(kept)]
	if !ok {
		panic(fmt.Sprintf("%s: a Graphite table that reduces its series to %d numbers", title, len(kept)))
	}
	sentence := fmt.Sprintf("Graphite has no rows: each series is reduced over the range to %s, %s, so ",
		numbers, listed(kept))
	verb := " is"
	if len(dropped) > 1 {
		verb = " are"
	}
	sentence += listed(dropped) + verb + " not in this table."
	return strings.Replace(gr.Desc, grRows, sentence, 1)
}

// saysMissing is how a sentence of a Graphite description says a column is
// not in the table.
var saysMissing = regexp.MustCompile(`\bmissing\b|\babsent\b|\bnot in (this|the) table\b|\bdrops\b`)

// numberWords spells the few counts graphiteRowsSentence says.
var numberWords = map[int]string{
	1: "one number", 2: "two numbers", 3: "three numbers", 4: "four numbers", 5: "five numbers",
}

// listed is names as prose: a, b and c.
func listed(names []string) string {
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// graphiteNumbers is the columns a Graphite table reduces each series to, in
// the order it draws them: gTbl's reducers, under the names its organize gives
// them.
func graphiteNumbers(tf []any) []string {
	var reducersAsked []string
	var rename map[string]any
	for _, raw := range tf {
		t, _ := raw.(map[string]any)
		options, _ := t["options"].(map[string]any)
		switch t["id"] {
		case "reduce":
			for _, r := range asList(options["reducers"]) {
				id, _ := r.(string)
				reducersAsked = append(reducersAsked, id)
			}
		case "organize":
			if names, _ := options["renameByName"].(map[string]any); names["Field"] != nil {
				rename = names
			}
		}
	}
	var out []string
	for _, id := range reducersAsked {
		if name, ok := rename[reducers[id]].(string); ok {
			out = append(out, name)
		}
	}
	return out
}

// lokiRepoStage is the LogQL that applies the dashboard's repository
// variable to the log lines, per store, and the sentence the panel carries
// where it cannot. The Loki sink keeps `repo` in the line's logfmt tail
// rather than as a label (a label per repository is a stream per
// repository), so the stage parses the tail and filters on it. Whether the
// variable can be applied is the store's business: the Loki datasource
// joins a multi-value selection into a regular expression, and reads a
// dashboard's "All" as every option unless the variable names its own
// allValue, which Graphite and Elasticsearch do as the glob star. A star is
// not a regular expression, so in those two dashboards the panel shows
// every repository and says so.
func lokiRepoStage(storeName string) (stage, note string) {
	if s, ok := ByName(storeName); ok && s.Variable["allValue"] == "*" {
		return "", " The repository variable is not applied here: in this dashboard " +
			"its All value is the glob star, which is not a regular expression, " +
			"so every repository's lines are shown."
	}
	return ` | repo=~"$repo"`, ""
}

// lokiOneLine is what the panel draws of each line.
//
// The sink's message for a job log is the line itself, and the logfmt tail
// repeats it under `line`, so Grafana drew the message twice with seven
// fields between the copies. Measured at 430 pixels on 2026-09-14: one entry
// was eight wrapped rows and the panel held two of them. This rebuilds the
// line as the repository, the job and the message, which is what identifies
// a line in a panel already filtered to one repository at a time; what it
// drops is `full_name`, which is `owner` and `repo` again, the run and
// workflow ids, and the duplicate. The parsed fields are still each line's
// own, so expanding one shows all of them.
const lokiOneLine = ` | line_format "{{.repo}} {{.job_name}}: {{.line}}"`

// logsPanel is the Loki panel that stands in for a text panel when the
// dashboard is built with a log store.
func logsPanel(id int, p *Panel, storeName string, logs any, y int) map[string]any {
	stage, note := lokiRepoStage(storeName)
	out := base("logs", panelArgs{
		ID: id, Title: p.Title, DS: logs,
		Targets: []any{map[string]any{
			"datasource": logs, "refId": "A", "queryType": "range",
			// logfmt before both: the repository filter reads the tail and so
			// does the line the panel draws.
			"expr": p.Logs.Selector + " | logfmt" + stage + lokiOneLine, "maxLines": 1000,
		}},
		Box: box{W: p.W, H: p.H, X: p.X, Y: y}, Desc: strings.TrimSpace(p.Logs.Desc + note),
	})
	// Newest first, the moment beside each line, and the line wrapped: a
	// job's last lines are read top down from the failure, and a compiler
	// error is longer than the panel is wide.
	out["options"] = map[string]any{
		"showTime": true, "showLabels": false, "showCommonLabels": false,
		"wrapLogMessage": true, "prettifyLogMessage": false, "enableLogDetails": true,
		"dedupStrategy": "none", "sortOrder": "Descending",
	}
	return out
}

// The sentence each store gets when a link column of the shared list is not
// in its own answer.
var noLink = map[string]string{
	"prometheus": promNoLink, "graphite": grNoLink, "elasticsearch": esNoLink,
}

// placeLinks moves every link column override out of the shared list into
// the stores whose query returns that column, and returns what stays shared.
//
// A link override is matched byName against the frame, so on a store whose
// query has no such column it draws nothing, silently. That was the
// arrangement for thirty-two tables, and it hid two things: Prometheus and
// Graphite carried the override in every one of them with three descriptions
// saying the link was gone, and Elasticsearch carried it on twenty-five
// tables whose documents held the url and whose aggregation never returned
// it. Keeping the override only where the column is makes the second case
// visible as a missing bucket, and lets the first say so in the same words
// on every panel. A store answering with a text panel gets the sentence on
// its note instead, so the reader of that panel learns what the row would
// have linked to.
func placeLinks(title string, overrides []any, stores map[string]*store) []any {
	shared := []any{}
	var links []any
	for _, o := range overrides {
		if linkedColumn(o) == "" {
			shared = append(shared, o)
		} else {
			links = append(links, o)
		}
	}
	if len(links) == 0 {
		return shared
	}
	for name, st := range stores {
		var kept []any
		var lost []string
		for _, o := range links {
			if st.returns(linkedColumn(o)) {
				kept = append(kept, o)
			} else if !slices.Contains(lost, linkedColumn(o)) {
				lost = append(lost, linkedColumn(o))
			}
		}
		st.Overrides = append(kept, st.Overrides...)
		if len(kept) == len(links) {
			continue
		}
		switch {
		case st.Q == nil:
			st.Note = strings.TrimSpace(st.Note + "\n\n" + noteLink)
		case noLink[name] != "":
			st.Desc = strings.TrimSpace(st.Desc + " " + namingLinks(noLink[name], lost))
		default:
			// The SQL stores select the column by name, so a link column
			// their statement does not alias is a mistake in the panel.
			panic(title + ": a link column " + Stores[name] + " does not select")
		}
	}
	return shared
}

// namingLinks is a store's sentence about the link columns it lacks, naming
// them. The one every panel has is Link, which the SQL stores hide behind the
// row's first column; a panel with a second one draws it, "Live" beside a
// deployment's environment, and a sentence that named Link alone left a
// column the reader sees in the InfluxDB dashboard unexplained here.
func namingLinks(sentence string, lost []string) string {
	if len(lost) == 1 && lost[0] == "Link" {
		return sentence
	}
	names := lost[0] + " column"
	if len(lost) > 1 {
		names = strings.Join(lost[:len(lost)-1], ", ") + " and " + lost[len(lost)-1] + " columns"
	}
	sentence = strings.Replace(sentence, "the Link column", "the "+names, 1)
	if len(lost) > 1 {
		sentence = strings.Replace(sentence, "dashboard is absent", "dashboard are absent", 1)
	}
	return sentence
}

// returns reports whether this store's answer has a column of that name:
// a SQL alias, or a field a transformation renames to it. Both are what
// the checkers read back from a frame, so a column is live here exactly
// when they would find it.
func (st *store) returns(column string) bool {
	alias := regexp.MustCompile(`AS\s+"` + regexp.QuoteMeta(column) + `"`)
	for i := range st.Q {
		if alias.MatchString(st.Q[i].SQL) {
			return true
		}
	}
	for _, raw := range st.TF {
		tf, _ := raw.(map[string]any)
		if tf["id"] != "organize" {
			continue
		}
		options, _ := tf["options"].(map[string]any)
		rename, _ := options["renameByName"].(map[string]any)
		for _, to := range rename {
			if to == column {
				return true
			}
		}
	}
	return false
}

func orEmpty(o Opts) Opts {
	if o == nil {
		return Opts{}
	}
	return o
}

func orEmptyList(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}

// ── rendering ───────────────────────────────────────────────────────────────

var exprDS = map[string]any{"type": "__expr__", "uid": "__expr__"}

// A panel target of either SQL store carries the statement once, under
// `rawSql`. That is the only key read: the InfluxDB plugin sends a SQL-mode
// target on `rawSql` alone, and posting the same target with `query` and no
// `rawSql` comes back 400, "No SQL statements were provided in the query
// string". So the second copy under `query` was weight in the exported file,
// 38 KB of it, and one more place for the two to disagree. The repository
// variable in stores.go is the reverse case and keeps its `query`; the comment
// there says why.
func target(q *Target, store string, ds any) any {
	switch store {
	case "influxdb":
		return map[string]any{
			"datasource": ds, "format": q.Format, "rawQuery": true,
			"rawSql": q.SQL, "refId": q.Ref,
		}
	case "postgres":
		return map[string]any{
			"datasource": ds, "format": q.Format, "rawSql": q.SQL, "rawQuery": true,
			"editorMode": "code", "refId": q.Ref,
		}
	case "prometheus":
		t := map[string]any{
			"datasource": ds, "expr": q.Expr, "refId": q.Ref, "instant": q.Instant,
			"range": !q.Instant, "editorMode": "code",
		}
		if q.HasLeg {
			t["legendFormat"] = q.Legend
		}
		if q.Fmt != "" {
			t["format"] = q.Fmt
		}
		if q.Step != "" {
			t["interval"] = q.Step
		}
		return t
	case "graphite":
		return map[string]any{
			"datasource": ds, "target": q.GTarget, "refId": q.Ref, "textEditor": true,
		}
	default: // elasticsearch
		if q.Kind == "expr" {
			t := map[string]any{
				"datasource": exprDS, "refId": q.Ref,
				"type": q.ExprType, "expression": q.Expression,
			}
			maps.Copy(t, q.Settings)
			if q.Hide {
				t["hide"] = true
			}
			return t
		}
		t := map[string]any{
			"datasource": ds, "refId": q.Ref, "query": q.Query, "metrics": q.Metrics,
			"bucketAggs": q.Buckets, "timeField": "@timestamp",
		}
		if q.Alias != "" {
			t["alias"] = q.Alias
		}
		if q.Hide {
			t["hide"] = true
		}
		return t
	}
}

// followingTheRange gives an Elasticsearch date histogram binned at the
// panel's own floor the interval "auto", which is the bucket every other store
// bins the chart into: the range over the panel's maxDataPoints, rounded, and
// never under the floor, which is what $__dateBin is in the SQL stores and
// the bucket variables are in Graphite.
//
// A date histogram's interval is sent as it is written otherwise, whatever
// the range: the datasource makes a bucket of anything but "auto", and "1h"
// and "1d" are fixed intervals to it, never widened (aggregation_factory.go in
// grafana-elasticsearch-datasource). Measured on the 2.6.2 review over thirty
// days, "Events over time" was 721 buckets of an hour in Elasticsearch and
// 120 of six hours in InfluxDB, so a bar was a sum over a quarter of the time
// and a median over another set of runs. "auto" is sent as the query's own
// interval, and the datasource widens it where a range would ask for more
// buckets than it allows, which a fixed hour across three years did. A
// histogram at another interval than the floor keeps it: a bucket the width of
// the whole range, or the week of the weekly commits, is what the panel is.
func followingTheRange(t any, floor string) any {
	target, _ := t.(map[string]any)
	buckets, _ := target["bucketAggs"].([]any)
	if floor == "" || len(buckets) == 0 {
		return t
	}
	out := maps.Clone(target)
	list := make([]any, len(buckets))
	for i, raw := range buckets {
		list[i] = raw
		bucket, _ := raw.(map[string]any)
		settings, _ := bucket["settings"].(map[string]any)
		if bucket["type"] != "date_histogram" || settings["interval"] != floor {
			continue
		}
		following := maps.Clone(settings)
		following["interval"] = "auto"
		auto := maps.Clone(bucket)
		auto["settings"] = following
		list[i] = auto
	}
	out["bucketAggs"] = list
	return out
}

// materialize turns one specification entry into one Grafana panel for the
// given store. `logs` is the log store datasource, or nil for a dashboard
// bound to its metrics store alone, which is what every exported file is.
func materialize(id *ids, p *Panel, storeName string, ds, logs any, y0 int) map[string]any {
	y := y0 + p.Y
	if p.Kind == "text" {
		if p.Logs != nil && logs != nil {
			return logsPanel(id.next(), p, storeName, logs, y)
		}
		return textPanel(
			panelArgs{ID: id.next(), Title: p.Title, Box: box{W: p.W, H: p.H, X: p.X, Y: y}},
			optString(p.Opts, "content", ""), p.Opts,
		)
	}
	st := p.Stores[storeName]
	title := p.Title
	if storeName == "prometheus" && p.PromTitle != "" {
		title = p.PromTitle
	}
	if st.Q == nil {
		return textPanel(
			panelArgs{ID: id.next(), Title: title, Box: box{W: p.W, H: p.H, X: p.X, Y: y}},
			st.Note, nil,
		)
	}

	opts := mergeOpts(p.Opts, st.Opts)
	targets := make([]any, len(st.Q))
	for i := range st.Q {
		targets[i] = target(&st.Q[i], storeName, ds)
		if storeName == "elasticsearch" {
			targets[i] = followingTheRange(targets[i], optString(opts, "interval", ""))
		}
	}
	desc := strings.TrimSpace(strings.Join(nonEmpty(p.Desc, st.Desc), " "))
	// Every kind takes the shared overrides and the store's own: a stat of
	// several values names them through overrides as much as a table does.
	opts["overrides"] = namingFirst(append(append([]any{}, p.Overrides...), st.Overrides...))
	if p.Kind == "table" {
		opts["overrides"] = leaveOneFree(hideLinkedFrom(optList(opts, "overrides")), columnsDrawn(st))
	}

	// Every kind is placed and identified the same way, so the arguments are
	// built once and the switch chooses nothing but the builder.
	a := panelArgs{
		ID: id.next(), Title: title, DS: ds, Targets: targets,
		Box: box{W: p.W, H: p.H, X: p.X, Y: y}, Desc: desc,
	}
	var out map[string]any
	switch p.Kind {
	case "stat":
		out = stat(a, opts)
	case "gauge":
		out = gauge(a, opts)
	case "timeseries":
		out = timeseries(a, opts)
	case "barchart":
		out = barchart(a, opts)
	case "table":
		out = table(a, opts)
	case "piechart":
		out = piechart(a, opts)
	case "status-history":
		out = statusHistory(a, opts)
	case "bargauge":
		out = barGauge(a, opts)
	default:
		panic("unknown panel kind " + p.Kind)
	}
	if len(st.TF) > 0 {
		out["transformations"] = st.TF
	}
	return withPanelOptions(out, storeName, opts)
}

// withPanelOptions is what a panel of any kind carries beside its queries and
// its field configuration.
func withPanelOptions(out map[string]any, storeName string, opts Opts) map[string]any {
	// Every Graphite panel asks for more points than a series of it holds,
	// so that graphite-web does not fit it into bands (see grBin): a chart
	// over time, summarized into buckets, would be drawn a step late, and a
	// table, a bar chart or a stat, which reduces the whole range, would lose
	// the first points of the range, which the fitting drops.
	if storeName == "graphite" {
		out["maxDataPoints"] = grMaxDataPoints
	}
	// A panel whose whole subject is one page on GitHub carries the page as
	// a panel link, in the header, since no row of it has a url of its own.
	if links := optList(opts, "links"); links != nil {
		out["links"] = links
	}
	// A panel whose shape only reads at one range keeps that range whatever
	// the dashboard is set to, the way GitHub's calendar is always a year.
	// Grafana overrides the range before the query is sent, so every store's
	// query sees it through its own time filter macro, and the panel header
	// shows the override so the reader knows the rest of the page moved and
	// this did not.
	if v := optString(opts, "time_from", ""); v != "" {
		out["timeFrom"] = v
	}
	return out
}

// namingFirst moves every override that gives a field its name ahead of the
// others, keeping each group in the order it had.
//
// Grafana applies overrides in the order the list gives, and a byName matcher
// reads the name a field carries when its turn comes. The shared overrides
// address a value by the name the panel draws, and in Elasticsearch that name
// is given by an override of the store's own, a displayName on the query's
// refId, since the response parser names a median "p50.0 seconds_to_merge".
// Appended after the shared list, those names came too late: measured on the
// 2.6.1 review, Time to merge read "194 K" there against 2.25 days in the
// other four stores, and Run duration "260" without its seconds, while the
// Success rate the store set again after its own names kept its unit.
func namingFirst(overrides []any) []any {
	out := make([]any, 0, len(overrides))
	var rest []any
	for _, o := range overrides {
		if givesName(o) {
			out = append(out, o)
		} else {
			rest = append(rest, o)
		}
	}
	return append(out, rest...)
}

// givesName reports whether an override sets the name its fields are drawn
// under.
func givesName(o any) bool {
	m, _ := o.(map[string]any)
	props, _ := m["properties"].([]any)
	for _, raw := range props {
		if p, _ := raw.(map[string]any); p["id"] == "displayName" {
			return true
		}
	}
	return false
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, s := range parts {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Section is one row of the dashboard and the panels under it.
type Section struct {
	Title     string
	Collapsed bool
	Build     func(b *builder) []Panel
}

// builder is what one walk of the specification carries from panel to panel:
// the Elasticsearch metric and bucket ids handed out so far. Grafana only needs
// them unique inside a query, and renumberES rewrites them in panel order
// anyway, but inside one query the order they were asked for in is the order
// the exported file keeps, so they are still handed out one at a time.
//
// It belongs to one walk. Render, Count and Titles each make their own, so two
// dashboards built at once, of the same store or of two, never number each
// other's aggregations.
type builder struct{ esIDs int }

// nextESID is the next Elasticsearch aggregation id of this walk.
func (b *builder) nextESID() string {
	b.esIDs++
	return strconv.Itoa(b.esIDs)
}

// Render returns the panel list for one store, rows included, laid out top to
// bottom. `logs` is a Loki datasource to draw the job log panel from, or nil
// to keep the text panel the exported files carry.
func Render(storeName string, ds, logs any) []map[string]any {
	id := &ids{}
	b := &builder{}
	var panels []map[string]any
	y := 0
	for _, sec := range Sections {
		specs := sec.Build(b)
		body := make([]map[string]any, len(specs))
		// A section's panels start on the line below its row, and each one
		// sits its own Y further down from there, which is where materialize
		// places it.
		top := y + 1
		height := 0
		for i := range specs {
			p := &specs[i]
			body[i] = materialize(id, p, storeName, ds, logs, top)
			if bottom := top + p.Y + p.H; bottom > height {
				height = bottom
			}
		}
		height -= y
		if sec.Collapsed {
			// A collapsed row carries its panels inside itself. Grafana ignores
			// their gridPos until the row is opened, but keeps it on save.
			panels = append(panels, row(id.next(), sec.Title, y, true, body))
		} else {
			panels = append(panels, row(id.next(), sec.Title, y, false, nil))
			panels = append(panels, body...)
		}
		y += height + 1
	}
	if storeName == "elasticsearch" {
		renumberES(panels)
	}
	return panels
}

// renumberES gives the Elasticsearch metric and bucket ids one sequence in
// panel order. They only have to be unique inside a query, but a spec that
// builds a panel's helpers before its neighbors would otherwise hand out the
// numbers in a different order every time the file is reshuffled; this keeps
// the exported JSON stable against that.
//
// A terms bucket that keeps its top values by a metric names that metric's
// id, so the reference is renumbered with it. Grafana orders by a metric id
// only when a metric of the query carries it, and otherwise leaves the bucket
// in Elasticsearch's order by document count without a word: four tables kept
// the values with the most documents that way, ordered by an id no metric had.
func renumberES(panels []map[string]any) {
	n := 0
	for _, t := range targetsOf(panels) {
		metrics := map[string]map[string]any{}
		for _, e := range asList(t["metrics"]) {
			m, _ := e.(map[string]any)
			if id, ok := m["id"].(string); ok {
				metrics[id] = m
			}
		}
		renamed := map[string]string{}
		for _, e := range numbered(t) {
			n++
			old, _ := e["id"].(string)
			renamed[old] = strconv.Itoa(n)
			e["id"] = renamed[old]
		}
		// A bucket script reads the metrics it names by id, so they are
		// renamed with them: left as they were, it read whichever metric of
		// the query now carried the old number, or none.
		for _, e := range asList(t["metrics"]) {
			m, _ := e.(map[string]any)
			for _, v := range asList(m["pipelineVariables"]) {
				variable, _ := v.(map[string]any)
				if id, ok := variable["pipelineAgg"].(string); ok {
					variable["pipelineAgg"] = renamed[id]
				}
			}
		}
		for _, e := range asList(t["bucketAggs"]) {
			bucket, _ := e.(map[string]any)
			settings, _ := bucket["settings"].(map[string]any)
			by, _ := settings["orderBy"].(string)
			if m, ok := metrics[by]; ok {
				settings["orderBy"] = m["id"]
			}
		}
	}
}

// targetsOf is every target of every panel, in the order Grafana reads them.
// A collapsed row carries its panels inside itself, so those come before the
// row's own targets, of which it has none.
func targetsOf(panels []map[string]any) []map[string]any {
	var out []map[string]any
	for _, p := range panels {
		if inner, ok := p["panels"].([]map[string]any); ok {
			out = append(out, targetsOf(inner)...)
		}
		// A row has no targets of its own, and ranging over none adds nothing.
		targets, _ := p["targets"].([]any)
		for _, raw := range targets {
			if t, ok := raw.(map[string]any); ok {
				out = append(out, t)
			}
		}
	}
	return out
}

// numbered is one target's metrics and bucket aggregations, the two lists that
// carry an id, ordered by the id they already have. That order is the one the
// specification handed them out in, so renumbering preserves it rather than
// the order the two lists happen to sit in.
func numbered(t map[string]any) []map[string]any {
	var out []map[string]any
	for _, key := range []string{"metrics", "bucketAggs"} {
		for _, e := range asList(t[key]) {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return idNumber(out[i]) < idNumber(out[j])
	})
	return out
}

// idNumber is the number an aggregation's id holds. metric(), terms() and dh()
// give every one a string id, so an aggregation without one is a mistake in
// the specification and stops the generator the way agg does. A string that
// is not a number reads as zero and sorts ahead of the numbered ones.
func idNumber(e map[string]any) int {
	id, ok := e["id"].(string)
	if !ok {
		panic(fmt.Sprintf("a %v aggregation has no string id", e["type"]))
	}
	n, _ := strconv.Atoi(id)
	return n
}

// asList accepts either of the two shapes a metric or bucket list is held in.
func asList(v any) []any {
	switch l := v.(type) {
	case []any:
		return l
	default:
		return nil
	}
}

// Dashboard is the whole document, in Grafana's shareable export format.
// `logs` is the log store datasource or nil, as for Render. Everything the
// document says about itself already differs per store and no further, so it
// is read off the store rather than handed over field by field; `variable` is
// the one part that cannot be, since it is the store's own repository
// variable with the datasource of this build filled in.
func Dashboard(s *Store, ds, logs any, variable map[string]any) map[string]any {
	return map[string]any{
		"__inputs":    s.Inputs,
		"__requires":  s.Requires,
		"uid":         s.UID,
		"title":       s.Title,
		"description": s.Description,
		"tags":        []any{"github", "ghchronicle"},
		// UTC, because every bucket in every query is: a point is stamped at
		// the moment GitHub says the thing happened, a day bin cuts at
		// midnight UTC and date_part reads the weekday there. Read in the
		// browser's zone the labels named one bucket and drew another, and
		// the calendar's tooltip said 02:00 over a row stamped at midnight.
		"timezone":      "utc",
		"editable":      true,
		"graphTooltip":  1,
		"schemaVersion": 39,
		"refresh":       "5m",
		"time":          map[string]any{"from": "now-30d", "to": "now"},
		"templating":    map[string]any{"list": append([]any{variable}, s.Hidden...)},
		"panels":        Render(s.Name, ds, logs),
	}
}

// PromRetitled is, by position in the flattened layout rows included, every
// panel that carries a title of its own on the Prometheus dashboard. The
// generator and the layout test both hold the five dashboards to one title
// per position, and this is the one allowance: the position and size still
// have to match there.
func PromRetitled() map[int]bool {
	out := map[int]bool{}
	i := 0
	b := &builder{}
	for _, sec := range Sections {
		i++ // the row
		for _, p := range sec.Build(b) {
			if p.PromTitle != "" {
				out[i] = true
			}
			i++
		}
	}
	return out
}

// Count is the number of panels per dashboard, rows excluded. Identical for
// every store by construction; exposed so the README's number is not typed by
// hand.
func Count() int {
	n := 0
	b := &builder{}
	for _, sec := range Sections {
		n += len(sec.Build(b))
	}
	return n
}

// columnsDrawn is every column a store's table draws: what its statement
// selects, or, where transformations shape the table, what they name and do
// not exclude.
func columnsDrawn(st *store) []string {
	var cols []string
	if len(st.TF) == 0 {
		cols = selectedColumns(st.Q)
	} else {
		named := namesGiven(st.TF)
		for _, raw := range st.TF {
			t, _ := raw.(map[string]any)
			options, _ := t["options"].(map[string]any)
			exclude, _ := options["excludeByName"].(map[string]any)
			for name, gone := range exclude {
				if gone == true {
					delete(named, name)
				}
			}
		}
		cols = slices.Sorted(maps.Keys(named))
	}
	return cols
}

// leaveOneFree frees the widest column of a table whose every drawn column
// has a width of its own, so that one takes what the others leave. A width
// is set for the columns the SQL stores draw, and a store that draws fewer
// can be left with nothing but fixed ones: "Gists" in Prometheus and
// Elasticsearch fixed 634 pixels in a table of 556, and Graphite's "Top
// paths" drew two columns in 1,526 (2.12.0 review). The overrides are copied,
// since one list is handed to every store's panel.
func leaveOneFree(overrides []any, drawn []string) []any {
	widest := widestIfAllFixed(overrides, drawn)
	if widest == "" {
		return overrides
	}
	out := make([]any, 0, len(overrides))
	for _, raw := range overrides {
		o, _ := raw.(map[string]any)
		if overrideName(o) != widest || propertyOf(o, panelWidthField) == nil {
			out = append(out, raw)
			continue
		}
		props, _ := o["properties"].([]any)
		kept := slices.DeleteFunc(slices.Clone(props), func(raw any) bool {
			prop, _ := raw.(map[string]any)
			return prop["id"] == panelWidthField
		})
		if len(kept) > 0 {
			out = append(out, map[string]any{"matcher": o["matcher"], "properties": kept})
		}
	}
	return out
}

// widestIfAllFixed is the widest of the columns drawn that are not hidden,
// when every one of them has a width, and "" when one has none.
func widestIfAllFixed(overrides []any, drawn []string) string {
	widths := map[string]int{}
	hidden := map[string]bool{}
	for _, raw := range overrides {
		o, _ := raw.(map[string]any)
		if w, ok := propertyOf(o, panelWidthField).(int); ok {
			widths[overrideName(o)] = w
		}
		if hiddenColumn(o) {
			hidden[overrideName(o)] = true
		}
	}
	widest := ""
	for _, c := range drawn {
		w, fixed := widths[c]
		switch {
		case hidden[c]:
		case !fixed:
			return ""
		case widest == "" || w > widths[widest]:
			widest = c
		}
	}
	return widest
}

// overrideName is the column a byName override matches, or "".
func overrideName(o map[string]any) string {
	matcher, _ := o["matcher"].(map[string]any)
	if matcher["id"] != "byName" {
		return ""
	}
	name, _ := matcher["options"].(string)
	return name
}

// propertyOf is the value an override gives a property, the last it gives,
// as Grafana applies them, or nil.
func propertyOf(o map[string]any, id string) any {
	var v any
	props, _ := o["properties"].([]any)
	for _, raw := range props {
		if prop, _ := raw.(map[string]any); prop["id"] == id {
			v = prop["value"]
		}
	}
	return v
}
