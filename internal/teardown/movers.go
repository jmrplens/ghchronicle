package teardown

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Mover is a store that can move the rows of a measurement dated on a whole
// second to the instants of their own sink.Within gives them, keeping a copy
// of what it held first. Every name it touches is the measurement named or
// the copy it makes, and a row is deleted only once it is written again.
type Mover interface {
	// Name is the sink's name in the config.
	Name() string
	// Move moves every movable row, and returns the copy it kept, an Aside
	// with no Name when there was nothing to move. A failure wrapping
	// ErrUntouched left the store as it was.
	Move(ctx context.Context, spec MoveSpec, at time.Time) (Aside, error)
}

// Movers is one Mover per configured sink whose store a move can be applied
// to from here. InfluxDB 2 is not one: it keeps no copy and cannot rename.
func Movers(clearers []Clearer) map[string]Mover {
	out := map[string]Mover{}
	for _, c := range clearers {
		if m, ok := c.(Mover); ok {
			out[c.Name()] = m
		}
	}
	return out
}

// IDOf is the id a move reads from a row's columns, and whether it found
// one: what the collector's Own has to equal for a moved row and a row
// written since to be the same row.
func IDOf(spec MoveSpec, columns map[string]any) (int64, bool) { return idOf(spec, columns) }

// idOf is the id a row carries in the field spec.Moved, or else at the end of
// the url in spec.MovedFrom, and whether it carries one.
func idOf(spec MoveSpec, columns map[string]any) (int64, bool) {
	switch v := columns[spec.Moved].(type) {
	case int64:
		return v, v > 0
	case float64:
		return int64(v), v > 0
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil && n > 0
	}
	if spec.MovedFrom == "" {
		return 0, false
	}
	return jobOfURL(columns[spec.MovedFrom])
}

// jobOfURL is the id at the end of a job's url, ".../job/<id>", read the way
// jobInURL matches it in SQL: the digits after the last "/job/" and nothing
// after them. A repository or an owner named job puts a "/job/" earlier in the
// url, and cut at the first one, such a row was movable to PostgreSQL and to
// the plan and never moved by InfluxDB 3 or Elasticsearch, which left the move
// pending for good.
func jobOfURL(v any) (int64, bool) {
	u, _ := v.(string)
	at := strings.LastIndex(u, "/job/")
	if at < 0 {
		return 0, false
	}
	tail := u[at+len("/job/"):]
	if tail == "" || strings.Trim(tail, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(tail, 10, 64)
	return n, err == nil && n > 0
}

// moveRow is a row given its own instant, and the id field when it was read
// from the url. A row with no id, or not on a whole second, is not moved.
func moveRow(spec MoveSpec, r Row) (Row, bool) {
	if !r.Time.Equal(r.Time.Truncate(time.Second)) {
		return r, false
	}
	id, ok := idOf(spec, r.Columns)
	if !ok {
		return r, false
	}
	out := Row{Time: sink.Within(r.Time, id), Columns: make(map[string]any, len(r.Columns)+1)}
	maps.Copy(out.Columns, r.Columns)
	out.Columns[spec.Moved] = id
	return out, true
}

// ── PostgreSQL ──────────────────────────────────────────────────────────────

// Move copies the table to <measurement>-<instant>, which ghchronicle purges
// a day later as it does every copy, and moves the rows in place, all in one
// transaction: a failure before the commit leaves the table as it was and no
// copy. A commit whose answer did not arrive is read back from the catalog:
// the copy is there only if the commit was.
func (p *postgres) Move(ctx context.Context, spec MoveSpec, at time.Time) (Aside, error) {
	if err := clearable(spec.Measurement); err != nil {
		return Aside{}, untouched(err)
	}
	aside := Aside{
		Name: spec.Measurement + "-" + at.UTC().Format(stampLayout), Measurement: spec.Measurement,
		At: at.UTC().Truncate(time.Second),
	}
	if len(aside.Name) > identifierMax {
		return Aside{}, untouched(fmt.Errorf("%s is longer than PostgreSQL keeps a name", aside.Name))
	}
	conn, schema, err := p.open(ctx)
	if err != nil {
		return Aside{}, untouched(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	cols, err := p.columns(ctx, conn, spec.Measurement)
	if err != nil || len(cols) == 0 {
		return Aside{}, untouched(err)
	}
	table := quoteIdent(schema) + "." + quoteIdent(spec.Measurement)
	moves := moveStatements(table, spec, cols)
	alts := movableSQL(spec, cols)
	if len(moves) == 0 || len(alts) == 0 {
		return Aside{}, nil
	}
	// Moved already, or by a run whose answer did not arrive: no copy is
	// made of a table with nothing left to move.
	var movable bool
	if err = conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+table+" WHERE "+onTheSecond+" AND (("+
		strings.Join(alts, ") OR (")+")))").Scan(&movable); err != nil || !movable {
		return Aside{}, untouched(err)
	}
	copied := quoteIdent(schema) + "." + quoteIdent(aside.Name)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return Aside{}, untouched(err)
	}
	statements := append([]string{
		"CREATE TABLE " + copied + " (LIKE " + table + " INCLUDING ALL)",
		"INSERT INTO " + copied + " SELECT * FROM " + table,
	}, moves...)
	for _, s := range statements {
		if _, err = tx.Exec(ctx, s); err != nil {
			_ = tx.Rollback(ctx)
			return Aside{}, untouched(fmt.Errorf("%w, in %.80s", err, s))
		}
	}
	if err = tx.Commit(ctx); err == nil {
		return aside, nil
	}
	_, kept, lookErr := p.lookAgain(ctx, schema, spec.Measurement, aside.Name)
	switch {
	case lookErr != nil:
		return aside, fmt.Errorf("%w; whether the move was committed could not be read back: %w", err, lookErr)
	case kept:
		return aside, nil
	}
	return Aside{}, untouched(err)
}
