package teardown

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// addColumn opens the statement that declares a column a table may lack.
func addColumn(table string) string { return "ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS " }

// movingTable is the temporary table a PostgreSQL move holds the rows it
// moves in, for the length of its transaction.
const movingTable = "ghchronicle_moving"

// moveStatements is what moves every movable row of a PostgreSQL table to
// its own instant, sink.Within, in statements one transaction runs: the rows
// are copied out, given their instant, deleted and inserted again. A row an
// instant of its own already holds, written by a release that gave it one, is
// newer and stays (ON CONFLICT DO NOTHING). A row whose id is read from its
// url gains the id field as well, so it reads as a row this release writes.
//
// cols is the table's columns; nil is a table nothing can be asked about,
// the SQL file's, where the id field and the url are declared if missing and
// every alternative is named.
func moveStatements(table string, spec MoveSpec, cols map[string]bool) []string {
	var out []string
	if cols == nil {
		cols = map[string]bool{spec.Moved: true}
		out = append(out, addColumn(table)+quoteIdent(spec.Moved)+" BIGINT")
		if spec.MovedFrom != "" {
			cols[spec.MovedFrom] = true
			out = append(out, addColumn(table)+quoteIdent(spec.MovedFrom)+" TEXT")
		}
	} else if !cols[spec.Moved] {
		// A table from before the id field: the moved rows carry it.
		out = append(out, addColumn(table)+quoteIdent(spec.Moved)+" BIGINT")
	}
	alts := movableSQL(spec, cols)
	if len(alts) == 0 {
		return nil
	}
	where := onTheSecond + " AND ((" + strings.Join(alts, ") OR (") + "))"
	id := quoteIdent(spec.Moved)
	out = append(out, "CREATE TEMP TABLE "+movingTable+" AS SELECT * FROM "+table+" WHERE "+where)
	if spec.MovedFrom != "" && cols[spec.MovedFrom] {
		out = append(out, "UPDATE "+movingTable+" SET "+id+" = substring("+quoteIdent(spec.MovedFrom)+
			" from '/job/([0-9]+)$')::bigint WHERE "+id+" IS NULL")
	}
	out = append(out,
		// The instant sink.Within gives: the second, then 1 ms and the id
		// modulo 999,000 in microseconds, which PostgreSQL keeps whole.
		fmt.Sprintf(`UPDATE %s SET "time" = "time" + (%d + %s %% %d) * interval '1 microsecond' WHERE %s > 0`,
			movingTable, sink.WithinFloor, id, sink.WithinSpan, id),
		"DELETE FROM "+table+" WHERE "+where,
		"INSERT INTO "+table+" SELECT * FROM "+movingTable+" ON CONFLICT DO NOTHING",
		"DROP TABLE "+movingTable,
	)
	return out
}

// MoveBlock is the move of one measurement as one PostgreSQL statement, for
// the SQL file: a DO block is one transaction, and it does nothing where the
// file is replayed into a database that has no such table.
func MoveBlock(spec MoveSpec) string {
	table := quoteIdent(spec.Measurement)
	var b strings.Builder
	b.WriteString("DO $ghchronicle_move$\nBEGIN\n")
	b.WriteString("IF to_regclass(" + sqlString(table) + ") IS NULL THEN RETURN; END IF;\n")
	for _, s := range moveStatements(table, spec, nil) {
		b.WriteString(s + ";\n")
	}
	b.WriteString("END\n$ghchronicle_move$;")
	return b.String()
}

// sqlTarget is every table a statement names after a keyword that takes one,
// and IS NOT DISTINCT FROM, whose FROM names a value, apart.
var sqlTarget = regexp.MustCompile(`(?i)\b(DISTINCT\s+)?(?:FROM|JOIN|INTO|UPDATE|TABLE|USING)\s+("(?:[^"]|"")*"|[A-Za-z_][A-Za-z0-9_.]*)`)

// PruneBlock is a prune of one measurement as one PostgreSQL statement, for
// the SQL file: a DO block is one transaction, and it does nothing where the
// file is replayed into a database that has no such table. The file is
// replayed into a store this process never saw, so it cannot be handed the
// rows to remove; each of deletes is the SQL form of one rule, a DELETE FROM
// the measurement unqualified, as the file's own rows name it. Each runs in a
// block of its own that a column the replayed table lacks ends alone
// (undefined_column), since such a table holds no row the rule names. A
// statement that names any other table, or more than one statement, is
// refused.
func PruneBlock(measurement string, deletes []string) (string, error) {
	if err := clearable(measurement); err != nil {
		return "", err
	}
	table := quoteIdent(measurement)
	for _, d := range deletes {
		if !strings.HasPrefix(d, "DELETE FROM "+table+" ") || strings.Contains(d, ";") {
			return "", fmt.Errorf("a prune of %s is one DELETE FROM %s without a semicolon, not %.80q", measurement, table, d)
		}
		for _, m := range sqlTarget.FindAllStringSubmatch(d, -1) {
			if m[1] == "" && m[2] != table {
				return "", fmt.Errorf("a prune of %s names %s: %.80q", measurement, m[2], d)
			}
		}
	}
	if len(deletes) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("DO $ghchronicle_prune$\nBEGIN\n")
	b.WriteString("IF to_regclass(" + sqlString(table) + ") IS NULL THEN RETURN; END IF;\n")
	for _, d := range deletes {
		b.WriteString("BEGIN\n" + d + ";\nEXCEPTION WHEN undefined_column THEN NULL;\nEND;\n")
	}
	b.WriteString("END\n$ghchronicle_prune$;")
	return b.String(), nil
}
