package teardown

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// After a refill, the rows of an item GitHub no longer serves are only in the
// copy a migration set aside, and go with it when it is purged. A migration
// whose old tags can be said as fields carries them over: the rows of those
// items are read back here from the copy, and only read, and written by the
// sink into the table in the new shape.

// Row is one row of a copy: when it is dated, and every column that holds a
// value, typed as a sink is handed a field: a string, an int64, a float64, a
// bool or, from PostgreSQL, a time.Time.
type Row struct {
	Time    time.Time
	Columns map[string]any
	// ID is the _id Elasticsearch read the document with, empty from every
	// other store. A document is deleted by the id it was read with, never by
	// one computed again from its values.
	ID string
}

// RowReader is a store that can hand back the rows of chosen items from a
// copy a migration set aside.
type RowReader interface {
	// Name is the sink's name in the config.
	Name() string
	// Rows is every row of the copy whose item is one of those named, each
	// item the values of the tags named, in that order, joined by a space, as
	// Items says it. The copy is named as Clear named it, and nothing else is
	// read.
	Rows(ctx context.Context, aside string, tags, items []string) ([]Row, error)
}

// RowReaders is one RowReader per configured sink whose store keeps a copy
// whose rows can be read back.
func RowReaders(cfg *config.Config) []RowReader {
	var out []RowReader
	if s := cfg.Sinks.Influx; s != nil {
		out = append(out, &influx{sink: s})
	}
	if s := cfg.Sinks.Postgres; s != nil {
		out = append(out, &postgres{sink: s})
	}
	if s := cfg.Sinks.Elasticsearch; s != nil {
		out = append(out, &elastic{sink: s})
	}
	return out
}

// copyName is what a copy Clear made looks like: a measurement, a dash and
// the instant. Rows are only ever read from one.
var copyName = regexp.MustCompile(`^gh_[a-z0-9_]+-\d{8}[Tt]\d{6}$`)

// rowsAsked is how many items one query names, which keeps a query's text
// and an Elasticsearch search's clauses well inside what either takes.
const rowsAsked = 50

// splitItems is the items as their tag values, refusing one that does not
// split into as many values as there are tags: a value holding a space,
// which would name another item.
func splitItems(tags, items []string) ([][]string, error) {
	out := make([][]string, 0, len(items))
	for _, item := range items {
		values := strings.Split(item, " ")
		if len(values) != len(tags) {
			return nil, fmt.Errorf("the item %q does not split into %s", item, strings.Join(tags, " and "))
		}
		out = append(out, values)
	}
	return out, nil
}

// chunks cuts the items into the groups one query names.
func chunks(items [][]string) [][][]string {
	var out [][][]string
	for len(items) > rowsAsked {
		out = append(out, items[:rowsAsked])
		items = items[rowsAsked:]
	}
	if len(items) > 0 {
		out = append(out, items)
	}
	return out
}

// ── InfluxDB ────────────────────────────────────────────────────────────────

// Rows reads the copy InfluxDB 3 keeps under the name it gave a deleted
// table, typed by the catalog: JSON says a number and not whether it was an
// integer, and a field written back as the other type is refused by the table
// written again, which already holds it as the first.
func (i *influx) Rows(ctx context.Context, aside string, tags, items []string) ([]Row, error) {
	if err := readableCopy(aside, tags); err != nil {
		return nil, err
	}
	asked, err := splitItems(tags, items)
	if err != nil || len(asked) == 0 {
		return nil, err
	}
	if _, err = i.Describe(ctx); err != nil {
		return nil, err
	}
	if i.v2 {
		return nil, errors.New("InfluxDB 2 keeps no copy of what a migration cleared")
	}
	var cols []struct {
		Name string `json:"column_name"`
		Type string `json:"data_type"`
	}
	if catalogErr := i.sql(ctx, "SELECT column_name, data_type FROM information_schema.columns "+
		"WHERE table_schema = 'iox' AND table_name = "+sqlString(aside), &cols); catalogErr != nil {
		return nil, catalogErr
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s is %w", aside, ErrNotThere)
	}
	types := map[string]string{}
	for _, c := range cols {
		types[c.Name] = c.Type
	}
	if missing := missingTag(aside, tags, func(t string) bool { _, has := types[t]; return has }); missing != nil {
		return nil, missing
	}
	var out []Row
	for _, where := range influxItemsWhere(tags, asked) {
		rows, readErr := i.sqlNumbers(ctx, "SELECT * FROM "+quoteIdent(aside)+" WHERE "+where)
		if readErr != nil {
			return nil, readErr
		}
		for _, raw := range rows {
			row, rowErr := influxRow(raw, types)
			if rowErr != nil {
				return nil, fmt.Errorf("%s: %w", aside, rowErr)
			}
			out = append(out, row)
		}
	}
	return out, nil
}

// influxRow types one row of the JSON format by the catalog's data types.
func influxRow(raw map[string]any, types map[string]string) (Row, error) {
	row := Row{Columns: map[string]any{}}
	for name, v := range raw {
		if v == nil {
			continue
		}
		if name == "time" {
			s, ok := v.(string)
			if !ok {
				return Row{}, fmt.Errorf("time is %T", v)
			}
			// The JSON format writes a timestamp without a zone, in UTC.
			at, err := time.Parse("2006-01-02T15:04:05.999999999", s)
			if err != nil {
				return Row{}, err
			}
			row.Time = at.UTC()
			continue
		}
		typed, err := typedNumber(v, types[name])
		if err != nil {
			return Row{}, fmt.Errorf("%s: %w", name, err)
		}
		row.Columns[name] = typed
	}
	if row.Time.IsZero() {
		return Row{}, errors.New("a row without its time")
	}
	return row, nil
}

// typedNumber is a JSON value as the column's type says it: a number read as
// an integer where the column holds integers, and as a float otherwise.
func typedNumber(v any, typ string) (any, error) {
	n, isNumber := v.(json.Number)
	if !isNumber {
		return v, nil
	}
	switch strings.ToLower(typ) {
	case "int64", "uint64", "int32", "long", "integer", "short", "byte", "unsigned_long":
		return n.Int64()
	case "float64", "float32", "float", "double", "half_float", "scaled_float":
		return n.Float64()
	}
	return nil, fmt.Errorf("a number in a column of type %q", typ)
}

// sqlNumbers is sql with every number kept as written, for typedNumber.
func (i *influx) sqlNumbers(ctx context.Context, q string) ([]map[string]any, error) {
	endpoint := strings.TrimSuffix(i.sink.URL, "/") + "/api/v3/query_sql?" + url.Values{
		"db": {i.sink.Bucket}, "q": {q}, "format": {"json"},
	}.Encode()
	body, _, err := i.call(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var rows []map[string]any
	if err = dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("reading %q: %w", q, err)
	}
	return rows, nil
}

// isNull is how InfluxDB is asked for a row without the tag.
const isNull = " IS NULL"

// pgItemsWhere is a WHERE clause naming the items, each the AND of its tags'
// values as parameters, which args collects. The PostgreSQL sink writes a
// missing tag as the empty string, and a table an older release made may
// hold NULL, so both are the empty value. PostgreSQL answers the OR whole;
// InfluxDB 3 Enterprise did not, which is why influxItemsWhere has none.
func pgItemsWhere(tags []string, items [][]string, args *[]any) string {
	ors := make([]string, 0, len(items))
	for _, values := range items {
		ands := make([]string, len(tags))
		for n, t := range tags {
			*args = append(*args, values[n])
			ands[n] = "coalesce(" + quoteIdent(t) + ", '') = $" + strconv.Itoa(len(*args))
		}
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	return strings.Join(ors, " OR ")
}

// influxItemsWhere is the WHERE of each query that reads the items from
// InfluxDB 3, one per value of every tag but the last, which is asked with IN.
// InfluxDB 3 Enterprise 3.12.3 answers an OR of ANDs wrongly: measured in
// production on 2026-12-08 against the copy of gh_dependabot_alert_item, the
// rows of alerts 2 and 43 of one repository OR alert 155 of another came back
// as the last alone, while each alone, any two, and the same items asked with
// IN per repository came back whole. The first carry of 2.9.0 read 12 of the
// 15 items it asked for that way and wrote nothing of the other three.
func influxItemsWhere(tags []string, items [][]string) []string {
	last := len(tags) - 1
	type group struct {
		prefix []string
		values []string
		null   bool
	}
	var order []string
	groups := map[string]*group{}
	for _, values := range items {
		null := values[last] == ""
		key := strings.Join(values[:last], "\x00") + fmt.Sprintf("\x00%t", null)
		g, seen := groups[key]
		if !seen {
			g = &group{prefix: values[:last], null: null}
			groups[key] = g
			order = append(order, key)
		}
		if !null {
			g.values = append(g.values, values[last])
		}
	}
	var out []string
	for _, key := range order {
		g := groups[key]
		ands := make([]string, 0, len(tags))
		for n, v := range g.prefix {
			if v == "" {
				ands = append(ands, quoteIdent(tags[n])+isNull)
			} else {
				ands = append(ands, quoteIdent(tags[n])+" = "+sqlString(v))
			}
		}
		if g.null {
			out = append(out, strings.Join(append(ands, quoteIdent(tags[last])+isNull), " AND "))
			continue
		}
		for len(g.values) > 0 {
			n := min(len(g.values), rowsAsked)
			in := make([]string, n)
			for k, v := range g.values[:n] {
				in[k] = sqlString(v)
			}
			g.values = g.values[n:]
			out = append(out, strings.Join(append(slices.Clone(ands),
				quoteIdent(tags[last])+" IN ("+strings.Join(in, ", ")+")"), " AND "))
		}
	}
	return out
}

// readableCopy refuses anything but a copy Clear made, and a tag nobody here
// would ask about.
func readableCopy(aside string, tags []string) error {
	if !copyName.MatchString(aside) {
		return fmt.Errorf("%q is not a copy a migration made", aside)
	}
	return readable(aside, tags)
}

// ── PostgreSQL ──────────────────────────────────────────────────────────────

// Rows reads the copy Clear renamed in the schema the sink writes to. pgx
// types each value by the column's own type, which is the type the sink
// declared it with.
func (p *postgres) Rows(ctx context.Context, aside string, tags, items []string) ([]Row, error) {
	if err := readableCopy(aside, tags); err != nil {
		return nil, err
	}
	asked, err := splitItems(tags, items)
	if err != nil || len(asked) == 0 {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, p.sink.DSN)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(ctx) }()
	cols, err := p.columns(ctx, conn, aside)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s is %w", aside, ErrNotThere)
	}
	if missing := missingTag(aside, tags, func(t string) bool { return cols[t] }); missing != nil {
		return nil, missing
	}
	var out []Row
	for _, group := range chunks(asked) {
		var args []any
		where := pgItemsWhere(tags, group, &args)
		rows, queryErr := conn.Query(ctx, "SELECT * FROM "+quoteIdent(aside)+" WHERE "+where, args...)
		if queryErr != nil {
			return nil, queryErr
		}
		read, readErr := postgresRows(rows)
		if readErr != nil {
			return nil, fmt.Errorf("%s: %w", aside, readErr)
		}
		out = append(out, read...)
	}
	return out, nil
}

// postgresRows reads every row of an answer, its time apart.
func postgresRows(rows pgx.Rows) ([]Row, error) {
	defer rows.Close()
	names := make([]string, 0, len(rows.FieldDescriptions()))
	for _, f := range rows.FieldDescriptions() {
		names = append(names, f.Name)
	}
	var out []Row
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := Row{Columns: map[string]any{}}
		for n, v := range values {
			if v == nil {
				continue
			}
			if names[n] == "time" {
				at, ok := v.(time.Time)
				if !ok {
					return nil, fmt.Errorf("time is %T", v)
				}
				row.Time = at.UTC()
				continue
			}
			switch typed := v.(type) {
			case string, int64, float64, bool, time.Time:
				row.Columns[names[n]] = v
			case int32:
				row.Columns[names[n]] = int64(typed)
			default:
				return nil, fmt.Errorf("%s holds a %T, which no sink writes", names[n], v)
			}
		}
		if row.Time.IsZero() {
			return nil, errors.New("a row without its time")
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ── Elasticsearch ───────────────────────────────────────────────────────────

// Rows searches the clone Clear made for the documents of the items, typed by
// the clone's mapping. An item is one alert, a comment, a row or a handful,
// so a group's documents fit in one page, and a group whose do not is an
// error rather than a part of it.
func (e *elastic) Rows(ctx context.Context, aside string, tags, items []string) ([]Row, error) {
	rest, isCopy := strings.CutPrefix(aside, strings.ToLower(e.sink.Prefix+"-"))
	if !isCopy {
		return nil, fmt.Errorf("%q is not under the sink's prefix", aside)
	}
	if err := readableCopy(rest, tags); err != nil {
		return nil, err
	}
	asked, err := splitItems(tags, items)
	if err != nil || len(asked) == 0 {
		return nil, err
	}
	endpoint := strings.TrimSuffix(e.sink.URL, "/") + "/" + url.PathEscape(aside)
	fields, err := e.keywordFields(ctx, endpoint, tags)
	if err != nil {
		return nil, err
	}
	for _, t := range tags {
		if _, ok := fields[t]; !ok {
			return nil, fmt.Errorf("%s: %s is mapped as neither a keyword nor text with a keyword sub-field", aside, t)
		}
	}
	types, err := e.mappedTypes(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	var out []Row
	for _, group := range chunks(asked) {
		read, searchErr := e.searchItems(ctx, endpoint, tags, fields, group, types)
		if searchErr != nil {
			return nil, fmt.Errorf("%s: %w", aside, searchErr)
		}
		out = append(out, read...)
	}
	return out, nil
}

// esPage is the most documents one search answers, Elasticsearch's own
// index.max_result_window by default.
const esPage = 10000

// searchItems is one search for the documents of a group of items.
func (e *elastic) searchItems(ctx context.Context, endpoint string, tags []string, fields map[string]string,
	group [][]string, types map[string]string,
) ([]Row, error) {
	should := make([]any, 0, len(group))
	for _, values := range group {
		filter := make([]any, len(tags))
		for n, t := range tags {
			filter[n] = map[string]any{"term": map[string]string{fields[t]: values[n]}}
		}
		should = append(should, map[string]any{"bool": map[string]any{"filter": filter}})
	}
	payload, err := json.Marshal(map[string]any{
		"size": esPage, "track_total_hits": true,
		"query": map[string]any{"bool": map[string]any{"should": should, "minimum_should_match": 1}},
	})
	if err != nil {
		return nil, err
	}
	res, err := e.read(ctx, endpoint+"/_search", payload)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusNotFound {
		return nil, fmt.Errorf("the copy is %w", ErrNotThere)
	}
	var found struct {
		Hits struct {
			Total struct {
				Value int `json:"value"`
			} `json:"total"`
			Hits []struct {
				Source json.RawMessage `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err = json.Unmarshal(res.body, &found); err != nil {
		return nil, fmt.Errorf("reading the search: %w", err)
	}
	if found.Hits.Total.Value > len(found.Hits.Hits) {
		return nil, fmt.Errorf("%d documents for %d items, more than one search answers", found.Hits.Total.Value, len(group))
	}
	out := make([]Row, 0, len(found.Hits.Hits))
	for _, hit := range found.Hits.Hits {
		row, rowErr := esRow(hit.Source, types)
		if rowErr != nil {
			return nil, rowErr
		}
		out = append(out, row)
	}
	return out, nil
}

// esRow is one document as a row: @timestamp its time, measurement left out,
// every other key a column.
func esRow(source json.RawMessage, types map[string]string) (Row, error) {
	dec := json.NewDecoder(bytes.NewReader(source))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return Row{}, fmt.Errorf("reading a document: %w", err)
	}
	row := Row{Columns: map[string]any{}}
	for name, v := range doc {
		switch name {
		case "measurement":
			continue
		case "@timestamp":
			s, ok := v.(string)
			if !ok {
				return Row{}, fmt.Errorf("@timestamp is %T", v)
			}
			at, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return Row{}, err
			}
			row.Time = at.UTC()
			continue
		}
		switch typed := v.(type) {
		case nil:
			continue
		case string, bool:
			row.Columns[name] = v
		case json.Number:
			row.Columns[name] = esNumber(typed, types[name])
		default:
			return Row{}, fmt.Errorf("%s holds a %T, which the sink never writes", name, v)
		}
	}
	if row.Time.IsZero() {
		return Row{}, errors.New("a document without its @timestamp")
	}
	return row, nil
}

// esNumber types a number of a document's source. The mapping is no guide to
// it: the sink sends none, so a field's first document decides it, and
// up to 2.8.1 it wrote float64(7) as 7, so a float field whose first value was
// whole is mapped long, and a later 8.2 is coerced in the index and kept as
// 8.2 in the source. So the text decides: one with a point or an exponent is a
// float, whatever the mapping says. A whole one is a float only where the
// mapping says so, and is written back as 7.0 then and as 7 where it is long,
// the type the clone held; a clone's rows are only ever written back into
// Elasticsearch.
func esNumber(n json.Number, typ string) any {
	if strings.ContainsAny(n.String(), ".eE") {
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	if typed, err := typedNumber(n, typ); err == nil {
		return typed
	}
	if i, err := n.Int64(); err == nil {
		return i
	}
	f, _ := n.Float64()
	return f
}

// mappedTypes is the type the mapping gives each top-level field.
func (e *elastic) mappedTypes(ctx context.Context, endpoint string) (map[string]string, error) {
	res, err := e.read(ctx, endpoint+"/_mapping", nil)
	if err != nil {
		return nil, err
	}
	var mapped map[string]struct {
		Mappings struct {
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
		} `json:"mappings"`
	}
	if err = json.Unmarshal(res.body, &mapped); err != nil {
		return nil, fmt.Errorf("reading the mapping: %w", err)
	}
	out := map[string]string{}
	for _, idx := range mapped {
		for name, p := range idx.Mappings.Properties {
			out[name] = p.Type
		}
	}
	return out, nil
}
