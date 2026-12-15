package sink

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// The tables a store is told of before it holds a row of them.
//
// A panel of the InfluxDB 3 or PostgreSQL dashboard that names a table the
// store does not have is refused whole, in red, and a table exists there only
// once a row of its measurement has been written. So after an upgrade every
// panel of a measurement new in the release was an error until its family
// first ran, up to three hours later for the slow ones (2.12.0 in production
// on 2026-12-15: gh_contributor, gh_tag, gh_pages and the rest), and for good
// in a store whose configuration leaves the family off. Nothing a query can
// say makes a table that is not there read as empty, as runsRead does for a
// column that is not there: both engines plan the statement against the
// catalog. So the store is told of each table at start, its tags and its
// fields with their types, and a panel over it answers nothing until rows come.

//go:embed tables.json
var tablesFile []byte

// Table is what a measurement's table holds: its tags, and each field with the
// kind of value it carries (FieldKind).
type Table struct {
	Tags   []string          `json:"tags"`
	Fields map[string]string `json:"fields"`
}

var (
	tablesOnce sync.Once
	tables     map[string]Table
)

// Tables is every measurement a collector writes and the table it makes, as a
// sweep of the fake GitHub wrote them: internal/migrate's
// TestEveryTableAStoreIsToldOfIsWhatTheSweepWrites holds tables.json to that
// sweep and rewrites it with -update.
func Tables() map[string]Table {
	tablesOnce.Do(func() {
		if err := json.Unmarshal(tablesFile, &tables); err != nil {
			panic("tables.json: " + err.Error())
		}
	})
	return tables
}

// FieldKind is the kind of value a field carries, as the stores type its
// column, and "" for a value no sink writes.
func FieldKind(v any) string {
	switch v.(type) {
	case int, int64:
		return "int"
	case float64:
		return "float"
	case bool:
		return "bool"
	case string:
		return "string"
	case time.Time:
		return "time"
	}
	return ""
}

// kindValue is a value of each kind, so that a column declared ahead of its
// rows is typed by the very functions that type it from a row.
var kindValue = map[string]any{
	"int": int64(0), "float": float64(0), "bool": false, "string": "", "time": time.Time{},
}

// Declarer is a sink that can tell its store of the tables it does not hold
// yet. It answers which tables it declared.
type Declarer interface {
	// Declare creates every table of Tables the store lacks and answers
	// which it created.
	Declare(ctx context.Context) ([]string, error)
}

// Declare tells the store behind s of every table it lacks, when the sink
// behind every wrapper can. ok is false for a sink that cannot.
func Declare(ctx context.Context, s Sink) (declared []string, ok bool, err error) {
	d, ok := Inner(s).(Declarer)
	if !ok {
		return nil, false, nil
	}
	declared, err = d.Declare(ctx)
	return declared, true, err
}

// missingTables is every table of Tables that have does not name, less the
// ones skip says this sink never writes, sorted.
func missingTables(have []string, skip func(string) bool) []string {
	var out []string
	for m := range Tables() {
		if !slices.Contains(have, m) && !skip(m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// ── InfluxDB 3 ──────────────────────────────────────────────────────────────

// influxType is the type InfluxDB 3's table API names each kind by, the type
// the line protocol gives such a field: a time is written as Unix seconds.
var influxType = map[string]string{
	"int": "int64", "float": "float64", "bool": "bool", "string": "utf8", "time": "int64",
}

// Declare creates, through InfluxDB 3's table API, every table of Tables the
// database does not list. It asks InfluxDB 2, whose API has neither call,
// nothing more after the first 404: no dashboard reads InfluxDB 2 in SQL.
//
// A field declared takes one type for good, and a row of another type is then
// refused (measured on 3.4.0 and 3.12.3), which is what the first row written
// does to the table as well; tables.json is the types those rows carry. A tag
// or a field the declaration lacks is added by the first row carrying it, as
// it is to any table. A table that exists, even one this release would not
// shape so, is never touched.
func (i *Influx) Declare(ctx context.Context) ([]string, error) {
	server, err := pushURL(i.URL)
	if err != nil {
		return nil, fmt.Errorf("influx declare: %w", err)
	}
	server = strings.TrimRight(server, "/")
	var listed []struct {
		Name string `json:"table_name"`
	}
	status, body, err := i.call(ctx, server+"/api/v3/query_sql", map[string]any{
		"db": i.Bucket, "format": "json",
		"q": "SELECT table_name FROM information_schema.tables WHERE table_schema = 'iox'",
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("influx declare: listing the tables: %w", err)
	case status == http.StatusNotFound && bytes.Contains(body, []byte("database not found")):
		// Nothing written yet: the first table declared creates it.
	case status == http.StatusNotFound:
		return nil, nil
	case status >= 300:
		return nil, fmt.Errorf("influx declare: listing the tables: %d: %s", status, bytes.TrimSpace(body))
	default:
		if err = json.Unmarshal(body, &listed); err != nil {
			return nil, fmt.Errorf("influx declare: listing the tables: %w", err)
		}
	}
	have := make([]string, 0, len(listed))
	for _, t := range listed {
		have = append(have, t.Name)
	}
	var declared []string
	for _, m := range missingTables(have, i.Excludes) {
		t := Tables()[m]
		fields := make([]map[string]string, 0, len(t.Fields))
		for _, f := range sortedKeys3(t.Fields) {
			fields = append(fields, map[string]string{"name": f, "type": influxType[t.Fields[f]]})
		}
		status, body, err = i.call(ctx, server+"/api/v3/configure/table", map[string]any{
			"db": i.Bucket, "table": m, "tags": t.Tags, "fields": fields,
		})
		switch {
		case err != nil:
			return declared, fmt.Errorf("influx declare %s: %w", m, err)
		case status == http.StatusConflict:
			// Written since it was listed.
		case status >= 300:
			return declared, fmt.Errorf("influx declare %s: %d: %s", m, status, bytes.TrimSpace(body))
		default:
			declared = append(declared, m)
		}
	}
	return declared, nil
}

// call posts a JSON body to InfluxDB 3 with the sink's credential, and hands
// back the status and the start of the answer.
func (i *Influx) call(ctx context.Context, endpoint string, payload any) (status int, body []byte, err error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	if i.Token != "" {
		req.Header.Set("Authorization", "Token "+i.Token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := i.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	// The table listing is the one long answer, a name per table.
	body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, err
}

// ── PostgreSQL ──────────────────────────────────────────────────────────────

// Declare creates every table of Tables the sink's schema does not hold, as
// its first row would: the time and the tags as the key, then a column per
// field. A table that exists is never touched, and nothing is remembered of
// the ones made, so the first write of each reads its catalog as for any
// table.
func (p *Postgres) Declare(ctx context.Context) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.connect(ctx); err != nil {
		return nil, err
	}
	have, err := pgTables(ctx, p.pool)
	if err != nil {
		return nil, fmt.Errorf("postgres declare: listing the tables: %w", err)
	}
	var declared []string
	for _, m := range missingTables(have, func(string) bool { return false }) {
		// One transaction a table: a CREATE that committed before its fields
		// were added would be listed at the next start, and a table that
		// exists is never touched, so its columns would wait for a row that
		// a family left off never writes.
		err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
			for _, stmt := range declaredStatements(m, Tables()[m]) {
				if _, execErr := tx.Exec(ctx, stmt); execErr != nil {
					return fmt.Errorf("postgres declare: %s: %w", strings.TrimSuffix(stmt, ";"), execErr)
				}
			}
			return nil
		})
		if err != nil {
			return declared, err
		}
		declared = append(declared, m)
	}
	return declared, nil
}

// declaredStatements is what makes a table of Tables in PostgreSQL: the same
// CREATE TABLE and ADD COLUMNs a batch holding every tag and field of it would
// send.
func declaredStatements(measurement string, t Table) []string {
	sh := &sqlShape{tags: slices.Sorted(slices.Values(t.Tags)), fields: map[string]string{}}
	for f, kind := range t.Fields {
		sh.fields[f] = sqlType(kindValue[kind])
	}
	tbl, create := newSQLTable(measurement, sh)
	out := []string{create}
	for _, c := range tbl.missing(measurement, sh) {
		out = append(out, c.ddl)
	}
	return out
}

// pgTables is every table of the schema the sink writes to.
func pgTables(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
},
) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		return nil, err
	}
	var out []string
	var name string
	_, err = pgx.ForEachRow(rows, []any{&name}, func() error {
		out = append(out, name)
		return nil
	})
	return out, err
}
