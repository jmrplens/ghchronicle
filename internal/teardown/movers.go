package teardown

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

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
	return idOfURL(spec.Measurement, columns[spec.MovedFrom])
}

// idOfURL is the id at the end of an item's url, read the way idInURL matches
// it in SQL: the digits after the last marker of the measurement, ".../job/"
// for a job and "#pullrequestreview-" for a review, and nothing after them. A
// repository or an owner named job puts a "/job/" earlier in the url, and cut
// at the first one, such a row was movable to PostgreSQL and to the plan and
// never moved by InfluxDB 3 or Elasticsearch, which left the move pending for
// good.
func idOfURL(measurement string, v any) (int64, bool) {
	marker, known := idMarkers[measurement]
	u, _ := v.(string)
	_, tail, found := strings.CutLast(u, marker)
	if !known || !found || tail == "" || strings.Trim(tail, "0123456789") != "" {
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

// sqlWhere joins a statement's table to the condition that names its rows.
const sqlWhere = " WHERE "

// Move copies the table to <measurement>-<instant>, which ghchronicle purges
// a day later as it does every copy, and moves the rows in place, all in one
// transaction: a failure before the commit leaves the table as it was and no
// copy. A commit whose answer did not arrive is read back from the catalog:
// the copy is there only if the commit was.
func (p *postgres) Move(ctx context.Context, spec MoveSpec, at time.Time) (Aside, error) {
	if err := clearable(spec.Measurement); err != nil {
		return Aside{}, untouched(err)
	}
	if name := spec.Measurement + "-" + at.UTC().Format(stampLayout); len(name) > identifierMax {
		return Aside{}, untouched(fmt.Errorf("%s is longer than PostgreSQL keeps a name", name))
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
	if err = conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+table+sqlWhere+onTheSecond+" AND (("+
		strings.Join(alts, ") OR (")+")))").Scan(&movable); err != nil || !movable {
		return Aside{}, untouched(err)
	}
	aside, err := p.freeAside(ctx, conn, schema, spec.Measurement, at)
	if err != nil {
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

// pgDrop is the delete of one row a prune names: its condition and the
// values the condition reads.
type pgDrop struct {
	where string
	args  []any
}

// pgDrops is one condition per row spec names that the table can hold, by
// its instant and every tag it is held to that the table has a column for.
// IS NOT DISTINCT FROM, never =: a tag first seen within one process is a
// plain column outside the key, and holds NULL in a row that lacks it, which
// = never matches. A tag the identity holds a value of and the table has no
// column for names no row there.
func pgDrops(spec PruneSpec, d *dropSet, cols map[string]bool) []pgDrop {
	var out []pgDrop
	seen := map[string]bool{}
	for _, id := range spec.Drop {
		key := d.key(id.Time, func(t string) (string, bool) { v, ok := id.Tags[t]; return v, ok })
		if seen[key] {
			continue
		}
		seen[key] = true
		drop := pgDrop{where: `"time" = $1`, args: []any{id.Time}}
		held := true
		for _, t := range d.tags {
			v, has := id.Tags[t]
			if !cols[t] {
				held = held && !has
				continue
			}
			if has {
				drop.args = append(drop.args, v)
			} else {
				drop.args = append(drop.args, nil)
			}
			drop.where += " AND " + quoteIdent(t) + " IS NOT DISTINCT FROM $" + strconv.Itoa(len(drop.args))
		}
		if held {
			out = append(out, drop)
		}
	}
	return out
}

// Prune copies the table to <measurement>-<instant>, which ghchronicle purges
// a day later as it does every copy, and deletes each row spec names, all in
// one transaction: a failure before the commit leaves the table as it was
// and no copy. Each delete names one row; one that would remove more, a tag
// the table keeps that the identity does not name, undoes the whole prune
// before anything is changed. A table that holds none of the rows is never
// copied. A commit whose answer did not arrive is read back from the
// catalog, as Move does.
func (p *postgres) Prune(ctx context.Context, spec PruneSpec, at time.Time) (Aside, error) {
	if err := clearable(spec.Measurement); err != nil {
		return Aside{}, untouched(err)
	}
	d := newDropSet(spec)
	if d.empty() {
		return Aside{}, nil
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
	drops := pgDrops(spec, d, cols)
	held, err := pgNamed(ctx, conn, table, drops, spec.Measurement)
	if err != nil || held == 0 {
		return Aside{}, untouched(err)
	}
	aside, err := p.freeAside(ctx, conn, schema, spec.Measurement, at)
	if err != nil {
		return Aside{}, untouched(err)
	}
	copied := quoteIdent(schema) + "." + quoteIdent(aside.Name)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return Aside{}, untouched(err)
	}
	for _, s := range []string{
		"CREATE TABLE " + copied + " (LIKE " + table + " INCLUDING ALL)",
		"INSERT INTO " + copied + " SELECT * FROM " + table,
	} {
		if _, err = tx.Exec(ctx, s); err != nil {
			_ = tx.Rollback(ctx)
			return Aside{}, untouched(fmt.Errorf("%w, in %.80s", err, s))
		}
	}
	if err = pgDelete(ctx, tx, table, drops, spec.Measurement); err != nil {
		_ = tx.Rollback(ctx)
		return Aside{}, untouched(err)
	}
	if err = tx.Commit(ctx); err == nil {
		return aside, nil
	}
	_, kept, lookErr := p.lookAgain(ctx, schema, spec.Measurement, aside.Name)
	switch {
	case lookErr != nil:
		return aside, fmt.Errorf("%w; whether the prune was committed could not be read back: %w", err, lookErr)
	case kept:
		return aside, nil
	}
	return Aside{}, untouched(err)
}

// pgNamed is how many rows of the table the drops name, asked in one round
// trip before anything is changed, and an error when one names more than one.
func pgNamed(ctx context.Context, conn *pgx.Conn, table string, drops []pgDrop, measurement string) (int64, error) {
	if len(drops) == 0 {
		return 0, nil
	}
	b := &pgx.Batch{}
	for _, d := range drops {
		b.Queue("SELECT count(*) FROM "+table+sqlWhere+d.where, d.args...)
	}
	results := conn.SendBatch(ctx, b)
	var held int64
	for range drops {
		var n int64
		if err := results.QueryRow().Scan(&n); err != nil {
			_ = results.Close()
			return 0, err
		}
		if n > 1 {
			_ = results.Close()
			return 0, fmt.Errorf("a row of %s to remove names %d rows: the table keys it by a tag the prune "+
				"does not name", measurement, n)
		}
		held += n
	}
	return held, results.Close()
}

// pgDelete deletes the rows the drops name, in the transaction given, and
// fails on a delete that removed more than one.
func pgDelete(ctx context.Context, tx pgx.Tx, table string, drops []pgDrop, measurement string) error {
	b := &pgx.Batch{}
	for _, d := range drops {
		b.Queue("DELETE FROM "+table+sqlWhere+d.where, d.args...)
	}
	results := tx.SendBatch(ctx, b)
	for range drops {
		tag, err := results.Exec()
		if err == nil && tag.RowsAffected() > 1 {
			err = fmt.Errorf("a row of %s to remove named %d rows", measurement, tag.RowsAffected())
		}
		if err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

// freeAside is the copy a rewrite of the measurement at that instant makes,
// a second later for each copy of that name the schema holds already: a move
// and a prune of one table in one -migrate -yes can fall in one second.
func (p *postgres) freeAside(ctx context.Context, conn *pgx.Conn, schema, measurement string, at time.Time) (Aside, error) {
	at = at.UTC().Truncate(time.Second)
	for range 60 {
		aside := Aside{Name: measurement + "-" + at.Format(stampLayout), Measurement: measurement, At: at}
		if len(aside.Name) > identifierMax {
			return Aside{}, fmt.Errorf("%s is longer than PostgreSQL keeps a name", aside.Name)
		}
		var taken bool
		if err := conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL",
			quoteIdent(schema)+"."+quoteIdent(aside.Name)).Scan(&taken); err != nil {
			return Aside{}, err
		}
		if !taken {
			return aside, nil
		}
		at = at.Add(time.Second)
	}
	return Aside{}, fmt.Errorf("every copy of %s named for the minute after %s is taken", measurement,
		at.Format(time.RFC3339))
}
