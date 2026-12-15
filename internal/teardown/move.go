package teardown

import (
	"errors"
	"fmt"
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
	if pattern := idGroupInURL(spec.Measurement); spec.MovedFrom != "" && cols[spec.MovedFrom] && pattern != "" {
		out = append(out, "UPDATE "+movingTable+" SET "+id+" = substring("+quoteIdent(spec.MovedFrom)+
			" from '"+pattern+"')::bigint WHERE "+id+" IS NULL")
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

// sqlToken is one token of a statement: a word, a quoted name with its
// quotes, a string literal with its quotes, or one character of punctuation.
type sqlToken struct {
	text string
	kind byte // 'w' word, 'n' quoted name, 's' string literal, 'p' punctuation
}

// sqlTokens splits a statement a prune of the SQL file holds. It refuses
// whatever could hide a name from the tokens or end the block early: a
// comment, which PostgreSQL reads as white space between a keyword and a
// name; a semicolon; a dollar sign, which would end the DO block's own
// quoting or open another, wherever it is; a backslash and an ampersand,
// the escapes of the E and U& forms of a literal or a name; and a quote left
// open. A comment marker inside a literal is the literal's: a repository may
// be named a--b.
func sqlTokens(stmt string) ([]sqlToken, error) {
	if i := strings.IndexAny(stmt, ";$\\&"); i >= 0 {
		return nil, fmt.Errorf("it holds %q", stmt[i])
	}
	var out []sqlToken
	for i := 0; i < len(stmt); {
		c := stmt[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
		case c == '"' || c == '\'':
			end := quotedEnd(stmt, i)
			if end < 0 {
				return nil, errors.New("it leaves a quote open")
			}
			kind := byte('n')
			if c == '\'' {
				kind = 's'
			}
			out = append(out, sqlToken{stmt[i:end], kind})
			i = end
		case wordByte(c):
			j := i + 1
			for j < len(stmt) && wordByte(stmt[j]) {
				j++
			}
			out = append(out, sqlToken{stmt[i:j], 'w'})
			i = j
		case strings.HasPrefix(stmt[i:], "--"), strings.HasPrefix(stmt[i:], "/*"):
			return nil, errors.New("it holds a comment")
		default:
			out = append(out, sqlToken{string(c), 'p'})
			i++
		}
	}
	return out, nil
}

// quotedEnd is where the literal or quoted name that opens at i ends, just
// past its closing quote, a doubled quote being one inside it; -1 when it
// never closes.
func quotedEnd(stmt string, i int) int {
	q := stmt[i]
	for j := i + 1; j < len(stmt); j++ {
		if stmt[j] != q {
			continue
		}
		if j+1 < len(stmt) && stmt[j+1] == q {
			j++
			continue
		}
		return j + 1
	}
	return -1
}

// wordByte says whether c is part of an unquoted word or number.
func wordByte(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// sqlTableKeywords is every keyword a table name follows.
var sqlTableKeywords = map[string]bool{"FROM": true, "JOIN": true, "INTO": true, "UPDATE": true, "TABLE": true, "USING": true}

// onlyTable says why a statement names a table other than the one quoted,
// nil when it names no other. Every keyword a table follows must be followed
// by the table itself, under its quoted name and not schema qualified, and
// a FROM or a USING must list nothing beside it. The FROM of IS [NOT] DISTINCT FROM names a value; the
// FROM of SELECT DISTINCT FROM, an empty list, names a table. A subquery or a
// function after a keyword is refused, as anything else would be, and so is
// a join's USING list of columns: a rule joins with ON.
func onlyTable(stmt, table string) error {
	toks, err := sqlTokens(stmt)
	if err != nil {
		return err
	}
	for i, t := range toks {
		kw := strings.ToUpper(t.text)
		if t.kind != 'w' || !sqlTableKeywords[kw] {
			continue
		}
		if kw == "FROM" && i > 1 && strings.EqualFold(toks[i-1].text, "DISTINCT") &&
			(strings.EqualFold(toks[i-2].text, "IS") || strings.EqualFold(toks[i-2].text, "NOT")) {
			continue
		}
		at := func(j int) sqlToken {
			if j < len(toks) {
				return toks[j]
			}
			return sqlToken{}
		}
		if name := at(i + 1); name.kind != 'n' || name.text != table || at(i+2).text == "." {
			return fmt.Errorf("it names %s after %s", name.text, kw)
		}
		if (kw == "FROM" || kw == "USING") && listsAnother(toks[i+2:]) {
			return fmt.Errorf("it lists a second table after %s %s", kw, table)
		}
	}
	return nil
}

// sqlListEnds is every keyword that ends the list of a FROM or a USING: a
// clause after it, or a join, whose table onlyTable holds on its own.
var sqlListEnds = map[string]bool{
	"WHERE": true, "GROUP": true, "HAVING": true, "ORDER": true, "LIMIT": true, "OFFSET": true, "FETCH": true,
	"UNION": true, "INTERSECT": true, "EXCEPT": true, "WINDOW": true, "RETURNING": true, "FOR": true, "ON": true,
	"JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true, "NATURAL": true,
}

// listsAnother says whether what follows the first table of a FROM or a
// USING lists a second one: a comma at the list's own depth before the list
// ends, whatever stands between, an alias, its columns or a TABLESAMPLE.
func listsAnother(toks []sqlToken) bool {
	depth := 0
	for _, t := range toks {
		switch {
		case t.text == "(":
			depth++
		case t.text == ")":
			if depth == 0 {
				return false
			}
			depth--
		case depth > 0:
		case t.text == ",":
			return true
		case t.kind == 'w' && sqlListEnds[strings.ToUpper(t.text)]:
			return false
		}
	}
	return false
}

// PruneBlock is a prune of one measurement as one PostgreSQL statement, for
// the SQL file: a DO block is one transaction, and it does nothing where the
// file is replayed into a database that has no such table. The file is
// replayed into a store this process never saw, so it cannot be handed the
// rows to remove; each of deletes is the SQL form of one rule, a DELETE FROM
// the measurement unqualified, as the file's own rows name it. Each runs in a
// block of its own that a column the replayed table lacks ends alone
// (undefined_column), since such a table holds no row the rule names. A
// statement that names any other table, or more than one statement, is
// refused, by onlyTable: these statements are this release's own, and the
// check is against its own mistakes, the one thing that holds the file's
// prune to one measurement.
func PruneBlock(measurement string, deletes []string) (string, error) {
	if err := clearable(measurement); err != nil {
		return "", err
	}
	table := quoteIdent(measurement)
	for _, d := range deletes {
		if !strings.HasPrefix(d, "DELETE FROM "+table+" ") || strings.Contains(d, ";") {
			return "", fmt.Errorf("a prune of %s is one DELETE FROM %s without a semicolon, not %.80q", measurement, table, d)
		}
		if err := onlyTable(d, table); err != nil {
			return "", fmt.Errorf("a prune of %s names only %s, and %w: %.80q", measurement, table, err, d)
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
