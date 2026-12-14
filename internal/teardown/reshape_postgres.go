package teardown

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Reshape copies the table to <measurement>-<instant>, which ghchronicle
// purges a day later as it does every copy, and rewrites it in place, all in
// one transaction: the carries, the fold into the row each new identity
// keeps, the other rows of it deleted, the old tags' columns dropped and the
// key made again of the time and every other tag the key had. Before the
// commit the table is held to the copy: one row for each new identity the
// copy holds, no more and no fewer. A failure before the commit leaves the
// table as it was and no copy; a commit whose answer did not arrive is read
// back from the catalog, as Move does.
func (p *postgres) Reshape(ctx context.Context, spec ReshapeSpec, at time.Time) (Aside, error) {
	if err := clearable(spec.Measurement); err != nil {
		return Aside{}, untouched(err)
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
	held, err := pgHoldsOld(ctx, conn, table, spec.OldTags, cols)
	if err != nil || !held {
		return Aside{}, untouched(err)
	}
	key, err := pgKey(ctx, conn, table)
	if err != nil {
		return Aside{}, untouched(err)
	}
	key = slices.DeleteFunc(key, func(c string) bool { return c == "time" || slices.Contains(spec.OldTags, c) })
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
	err = pgReshape(ctx, tx, table, reshapeStatements(table, spec, key))
	if err == nil {
		err = pgHeldToCopy(ctx, tx, table, copied, key)
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return Aside{}, untouched(err)
	}
	if err = tx.Commit(ctx); err == nil {
		return aside, nil
	}
	_, kept, lookErr := p.lookAgain(ctx, schema, spec.Measurement, aside.Name)
	switch {
	case lookErr != nil:
		return aside, fmt.Errorf("%w; whether the reshape was committed could not be read back: %w", err, lookErr)
	case kept:
		return aside, nil
	}
	return Aside{}, untouched(err)
}

// pgHoldsOld says whether a row of the table holds an old tag with a value:
// the sink writes the empty string into a key column a point no longer
// carries, so a column of empty strings holds nothing of the old shape.
func pgHoldsOld(ctx context.Context, conn *pgx.Conn, table string, oldTags []string, cols map[string]bool) (bool, error) {
	var conds []string
	for _, t := range oldTags {
		if cols[t] {
			conds = append(conds, "COALESCE("+quoteIdent(t)+", '') <> ''")
		}
	}
	if len(conds) == 0 {
		return false, nil
	}
	var held bool
	err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+table+sqlWhere+strings.Join(conds, " OR ")+")").Scan(&held)
	return held, err
}

// pgKey is the columns of the table's primary key, in the key's own order.
func pgKey(ctx context.Context, conn *pgx.Conn, table string) ([]string, error) {
	rows, err := conn.Query(ctx, `SELECT a.attname FROM pg_index i `+
		`JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey) `+
		`WHERE i.indisprimary AND i.indrelid = to_regclass($1) `+
		`ORDER BY array_position(i.indkey::int2[], a.attnum)`, table)
	if err != nil {
		return nil, err
	}
	var out []string
	var name string
	_, err = pgx.ForEachRow(rows, []any{&name}, func() error {
		out = append(out, name)
		return nil
	})
	if err == nil && len(out) == 0 {
		err = fmt.Errorf("%s has no primary key, so the new identity cannot be read from it", table)
	}
	return out, err
}

// pgReshape runs a reshape's statements in the transaction given: the
// columns it names declared, the boolean carries checked, the rows
// rewritten, the old key dropped by the name the catalog gives it, the old
// tags' columns dropped and the new key made.
func pgReshape(ctx context.Context, tx pgx.Tx, table string, sql reshapeSQL) error {
	for _, s := range sql.declare {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("%w, in %.80s", err, s)
		}
	}
	if sql.check != "" {
		var bad bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS ("+sql.check+")").Scan(&bad); err != nil {
			return err
		}
		if bad {
			return errors.New("a row holds a value a boolean field cannot carry: " + sql.check)
		}
	}
	for _, s := range sql.rewrite {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("%w, in %.80s", err, s)
		}
	}
	var pk *string
	if err := tx.QueryRow(ctx, "SELECT (SELECT conname FROM pg_constraint WHERE conrelid = to_regclass($1) "+
		"AND contype = 'p')", table).Scan(&pk); err != nil {
		return err
	}
	statements := []string{sql.drop, sql.key}
	if pk != nil {
		statements = append([]string{"ALTER TABLE " + table + " DROP CONSTRAINT " + quoteIdent(*pk)}, statements...)
	}
	for _, s := range statements {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("%w, in %.80s", err, s)
		}
	}
	return nil
}

// pgHeldToCopy holds the reshaped table to the copy it was made from: one row
// for each new identity the copy holds.
func pgHeldToCopy(ctx context.Context, tx pgx.Tx, table, copied string, key []string) error {
	cols := []string{`"time"`}
	for _, k := range key {
		cols = append(cols, quoteIdent(k))
	}
	var rows, identities int64
	if err := tx.QueryRow(ctx, "SELECT (SELECT count(*) FROM "+table+"), (SELECT count(*) FROM (SELECT DISTINCT "+
		strings.Join(cols, ", ")+" FROM "+copied+") AS identities)").Scan(&rows, &identities); err != nil {
		return err
	}
	if rows != identities {
		return fmt.Errorf("the reshape left %d rows of %s where the copy holds %d identities", rows, table, identities)
	}
	return nil
}
