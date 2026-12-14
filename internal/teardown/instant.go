package teardown

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// MoveSpec is what a store is asked about a move of rows to the instants of
// their own (sink.Within): one measurement, the field each row's id is read
// from, and the field the id is read from in a row older than that field.
type MoveSpec struct {
	Measurement string
	// Moved is the field the id is in, run_id or job_id.
	Moved string
	// MovedFrom is the field a row written before Moved existed carries the
	// id in, at the end of a url: ".../job/<id>". Empty when every row
	// carries Moved.
	MovedFrom string
	// Tags is the tags this release writes on the measurement, which a
	// store that does not keep tags apart from fields is written back with.
	Tags []string
	// Spool is where InfluxDB 3 writes every row before it touches the table.
	Spool string
}

// idMarkers is, by measurement, what stands before the id at the end of the
// url a row older than its id field carries the id in: a job's url ends in
// "/job/<id>", and a pull request review's in "#pullrequestreview-<id>". A
// measurement not here reads no id from a url.
var idMarkers = map[string]string{
	"gh_workflow_job":        "/job/",
	"gh_pull_request_review": "#pullrequestreview-",
}

// idInURL is the end of a url that names an item of the measurement, in the
// regular expression both SQL dialects here read; empty for a measurement
// whose urls carry no id.
func idInURL(measurement string) string {
	marker, ok := idMarkers[measurement]
	if !ok {
		return ""
	}
	return regexp.QuoteMeta(marker) + "[0-9]+$"
}

// idGroupInURL is idInURL with the id as its one group, which substring reads.
func idGroupInURL(measurement string) string {
	marker, ok := idMarkers[measurement]
	if !ok {
		return ""
	}
	return regexp.QuoteMeta(marker) + "([0-9]+)$"
}

// Whole is what a store says of the rows a move would move.
type Whole struct {
	// Exists says the table, or the index, is there.
	Exists bool
	// Movable says a row dated on a whole second that carries an id is
	// there, which is what a move moves.
	Movable bool
	// Unmovable is how many rows dated on a whole second carry no id, which
	// no move can give an instant of their own; -1 when not counted.
	Unmovable int64
	// Unfinished says why a move that set the table aside is not over: its
	// spool still holds rows to write back. Empty for any other store.
	Unfinished string
}

// WholeAsker is a store that can say whether it holds rows dated on a whole
// second that a move would move. Every call reads.
type WholeAsker interface {
	// Whole asks the store about the rows of spec's measurement.
	Whole(ctx context.Context, spec MoveSpec) (Whole, error)
}

// movableSQL is the predicate of a movable row, in the SQL InfluxDB 3 and
// PostgreSQL both read, for a table whose columns are cols: dated on a whole
// second, and an id in the field or at the end of the url. A store holding
// the table before the field existed has no column for it, and naming one
// is an error there, so only the columns there are named. Empty when no
// column can carry an id, which leaves no row movable.
func movableSQL(spec MoveSpec, cols map[string]bool) []string {
	var out []string
	if cols[spec.Moved] {
		out = append(out, quoteIdent(spec.Moved)+" IS NOT NULL")
	}
	if pattern := idInURL(spec.Measurement); spec.MovedFrom != "" && cols[spec.MovedFrom] && pattern != "" {
		from := quoteIdent(spec.MovedFrom) + " ~ '" + pattern + "'"
		if cols[spec.Moved] {
			from = quoteIdent(spec.Moved) + " IS NULL AND " + from
		}
		out = append(out, from)
	}
	return out
}

// onTheSecond is the predicate of a row dated on a whole second, the same in
// both dialects: measured on InfluxDB 3 Enterprise 3.12.3 against production,
// 17 ms for a LIMIT 1 over thirty days.
const onTheSecond = `date_trunc('second', "time") = "time"`

// onTheSecondWhere opens a WHERE clause on onTheSecond.
const onTheSecondWhere = " WHERE " + onTheSecond

// influxWindow is how much of a table one question to InfluxDB 3 reads.
// Core refuses a query that would open more Parquet files than its
// --query-file-limit, 432 by default, and a table written every few minutes
// for a year is past that; thirty days stays under it, and a LIMIT 1 over
// thirty days of production's gh_workflow_job answered in 15 to 50 ms.
const influxWindow = 30 * 24 * time.Hour

// timeWindow is a span of a table's rows: from its start, to its end, or
// without an end when to is zero.
type timeWindow struct{ from, to time.Time }

// where is the window as a condition on "time".
func (w timeWindow) where() string {
	out := `"time" >= '` + w.from.Format(time.RFC3339Nano) + `'`
	if !w.to.IsZero() {
		out += ` AND "time" < '` + w.to.Format(time.RFC3339Nano) + `'`
	}
	return out
}

// influxWindows is every row of a table from oldest on, thirty days at a
// time from the newest, each starting at midnight UTC so that no day is split
// between two. The newest has no end: a row dated ahead of the clock is a row
// of the table too, and one bounded by the clock was never read and never
// written back.
func influxWindows(oldest, now time.Time) []timeWindow {
	var out []timeWindow
	var to time.Time
	from := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	for {
		from = from.Add(-influxWindow)
		out = append(out, timeWindow{from: from, to: to})
		if !from.After(oldest) {
			return out
		}
		to = from
	}
}

// Whole asks InfluxDB 3, thirty days at a time from the newest back to the
// oldest row, whether any row a move would move is there. Every alternative
// is its own question, since InfluxDB 3 Enterprise has been measured to cut
// an OR short. InfluxDB 2 is not asked: it has no way to move a row.
func (i *influx) Whole(ctx context.Context, spec MoveSpec) (Whole, error) {
	if _, err := i.Describe(ctx); err != nil {
		return Whole{}, err
	}
	if i.v2 {
		return Whole{}, fmt.Errorf("%w: InfluxDB 2 is not asked about a move it cannot make", ErrUntouched)
	}
	if spec.Spool != "" {
		// A move cut short after the table was set aside: the table may
		// hold nothing to move, and still be missing every row the spool
		// has not written back.
		st, err := readSpoolState(spec.Spool, spec.Measurement)
		if err != nil && !errors.Is(err, errNoSpool) {
			return Whole{}, err
		}
		if err == nil && !st.ClearSent.IsZero() {
			return Whole{Exists: true, Movable: true, Unmovable: -1, Unfinished: fmt.Sprintf(
				"a move set the table aside on %s and has not written all of %s back yet: %d rows",
				st.ClearSent.Format(time.DateTime), spec.Spool, st.Rows,
			)}, nil
		}
	}
	tags, err := i.catalog(ctx, spec.Measurement)
	if err != nil || len(tags) == 0 {
		return Whole{}, err
	}
	// The catalog says which columns are tags; here every column counts.
	cols := make(map[string]bool, len(tags))
	for name := range tags {
		cols[name] = true
	}
	out := Whole{Exists: true, Unmovable: -1}
	table := quoteIdent(spec.Measurement)
	oldest, found, err := i.oldest(ctx, table)
	if err != nil || !found {
		return out, err
	}
	if out.Movable, err = i.anyMovable(ctx, table, movableSQL(spec, cols), influxWindows(oldest, time.Now())); err != nil {
		return Whole{}, err
	}
	var n []struct {
		N int64 `json:"n"`
	}
	if i.sql(ctx, "SELECT count(*) AS n FROM "+table+onTheSecondWhere+" AND "+
		notMovable(spec, cols), &n) == nil && len(n) == 1 {
		out.Unmovable = n[0].N
	}
	return out, nil
}

// anyMovable asks each window, newest first, about each alternative of the
// movable predicate until one answers a row.
func (i *influx) anyMovable(ctx context.Context, table string, alts []string, windows []timeWindow) (bool, error) {
	for _, alt := range alts {
		for _, win := range windows {
			var rows []struct {
				Time string `json:"time"`
			}
			q := fmt.Sprintf(`SELECT "time" FROM %s WHERE %s AND %s AND %s LIMIT 1`, table, onTheSecond, alt,
				win.where())
			if err := i.sql(ctx, q, &rows); err != nil {
				// Unanswered, never none: a window the server refused may
				// be the one that holds them.
				return false, err
			}
			if len(rows) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// oldest is the oldest row of a table, and whether it holds one. A server
// that will not say, as Core past its query file limit, leaves the move
// unanswered rather than guessed: a floor at the start of GitHub Actions,
// used up to the review of 2.10.0, left a row dated before it out of the
// spool, and the table was then set aside and written back without it while
// the move reported success.
func (i *influx) oldest(ctx context.Context, table string) (time.Time, bool, error) {
	var answer []struct {
		Oldest *string `json:"oldest"`
	}
	if err := i.sql(ctx, "SELECT min(time) AS oldest FROM "+table, &answer); err != nil {
		return time.Time{}, false, fmt.Errorf("reading the oldest row of %s: %w", table, err)
	}
	if len(answer) != 1 || answer[0].Oldest == nil {
		return time.Time{}, false, nil
	}
	// The JSON format writes a timestamp without a zone, in UTC.
	at, err := time.Parse("2006-01-02T15:04:05.999999999", *answer[0].Oldest)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("the oldest row of %s: %w", table, err)
	}
	return at, true, nil
}

// notMovable is the predicate of a row on a whole second that carries no id,
// for the count the plan says beside a move: such a row stays where it is.
func notMovable(spec MoveSpec, cols map[string]bool) string {
	parts := []string{"true"}
	if cols[spec.Moved] {
		parts = append(parts, quoteIdent(spec.Moved)+" IS NULL")
	}
	if pattern := idInURL(spec.Measurement); spec.MovedFrom != "" && cols[spec.MovedFrom] && pattern != "" {
		parts = append(parts, "("+quoteIdent(spec.MovedFrom)+" IS NULL OR "+quoteIdent(spec.MovedFrom)+
			" !~ '"+pattern+"')")
	}
	return strings.Join(parts, " AND ")
}

// Whole asks PostgreSQL in one question, which it answers from the table
// whatever its size.
func (p *postgres) Whole(ctx context.Context, spec MoveSpec) (Whole, error) {
	conn, err := pgx.Connect(ctx, p.sink.DSN)
	if err != nil {
		return Whole{}, err
	}
	defer func() { _ = conn.Close(ctx) }()
	cols, err := p.columns(ctx, conn, spec.Measurement)
	if err != nil || len(cols) == 0 {
		return Whole{}, err
	}
	out := Whole{Exists: true}
	table := quoteIdent(spec.Measurement)
	if alts := movableSQL(spec, cols); len(alts) > 0 {
		q := "SELECT EXISTS (SELECT 1 FROM " + table + onTheSecondWhere + " AND ((" +
			strings.Join(alts, ") OR (") + ")))"
		if scanErr := conn.QueryRow(ctx, q).Scan(&out.Movable); scanErr != nil {
			return Whole{}, scanErr
		}
	}
	if scanErr := conn.QueryRow(ctx, "SELECT count(*) FROM "+table+onTheSecondWhere+" AND "+
		notMovable(spec, cols)).Scan(&out.Unmovable); scanErr != nil {
		return Whole{}, scanErr
	}
	return out, nil
}

// wholeSecondScript is true of a document dated on a whole second. The date
// field keeps milliseconds, and an instant of an item's own is never less than
// one into its second (sink.Within), so a moved document is never on one.
const wholeSecondScript = "doc['@timestamp'].value.toInstant().toEpochMilli() % 1000 == 0"

// Whole asks Elasticsearch with a script query, which a cluster can refuse
// (script.allowed_types): a refusal is a store that did not answer, never one
// that holds none.
func (e *elastic) Whole(ctx context.Context, spec MoveSpec) (Whole, error) {
	index := e.indexURL(spec.Measurement)
	_, found, err := e.count(ctx, index, nil)
	if err != nil || !found {
		return Whole{}, err
	}
	onSecond := map[string]any{"script": map[string]any{"script": map[string]any{"source": wholeSecondScript}}}
	ids := []any{map[string]any{"exists": map[string]string{"field": spec.Moved}}}
	if spec.MovedFrom != "" {
		ids = append(ids, map[string]any{"exists": map[string]string{"field": spec.MovedFrom}})
	}
	count := func(withID bool) (int64, error) {
		clause := "should"
		if !withID {
			clause = "must_not"
		}
		boolQuery := map[string]any{"filter": []any{onSecond}, clause: ids}
		if withID {
			boolQuery["minimum_should_match"] = 1
		}
		q := map[string]any{"bool": boolQuery}
		n, _, countErr := e.count(ctx, index, q)
		return n, countErr
	}
	movable, err := count(true)
	if err != nil {
		return Whole{}, err
	}
	unmovable, err := count(false)
	if err != nil {
		return Whole{}, err
	}
	return Whole{Exists: true, Movable: movable > 0, Unmovable: unmovable}, nil
}
