package dashboards

import "testing"

// TestEverySQLQueryClosesWhatItOpens: a quote or a parenthesis left open is a
// statement the server refuses whole, and no Go test reaches the server. A
// stray double quote at the end of issuesRead made "Open issues the longest"
// answer InfluxDB 3.12.3's TokenizerError("Expected close delimiter '\"'
// before EOF") while every test passed; only the containerised suite would have
// seen it. So every SQL query of both SQL stores is read as the server's
// tokenizer reads it: a string literal, a quoted identifier, and the
// parentheses outside both, each closed.
func TestEverySQLQueryClosesWhatItOpens(t *testing.T) {
	t.Parallel()
	read := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for title, p := range rendered(t, store) {
			targets, _ := p["targets"].([]any)
			for _, raw := range targets {
				target, _ := raw.(map[string]any)
				sql, _ := target["rawSql"].(string)
				if sql == "" {
					continue
				}
				read++
				if why := unclosed(sql); why != "" {
					t.Errorf("%s: %q %s:\n%s", store, title, why, sql)
				}
			}
		}
	}
	if read == 0 {
		t.Fatal("no SQL query was read: the rendered panels have moved")
	}
}

// TestUnclosedFindsWhatIsLeftOpen holds the reader above to the cases it is
// there for, the first of them the one that reached a dashboard.
func TestUnclosedFindsWhatIsLeftOpen(t *testing.T) {
	t.Parallel()
	for sql, open := range map[string]bool{
		`SELECT * FROM (SELECT 1 AS "a" WHERE false)" AS x`: true,
		`SELECT 'it''s' AS "a ""b"" c" FROM (x)`:            false,
		`SELECT ')' FROM x`:                                  false,
		`SELECT "(" FROM x`:                                  false,
		`SELECT (1 FROM x`:                                   true,
		`SELECT 1) FROM x`:                                   true,
		`SELECT 'open FROM x`:                                true,
	} {
		if got := unclosed(sql) != ""; got != open {
			t.Errorf("unclosed(%s) = %v, want %v", sql, got, open)
		}
	}
}

// unclosed says what a statement leaves open, or "" when it closes all of it.
// A quote inside a literal of the same kind is doubled, which reads as a
// literal closed and opened again, so it needs no case of its own.
func unclosed(sql string) string {
	var quote rune
	depth := 0
	for _, r := range sql {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '(':
			depth++
		case r == ')':
			depth--
			if depth < 0 {
				return "closes a parenthesis it never opened"
			}
		}
	}
	switch {
	case quote == '"':
		return "leaves a double quote open"
	case quote != 0:
		return "leaves a string literal open"
	case depth > 0:
		return "leaves a parenthesis open"
	}
	return ""
}
