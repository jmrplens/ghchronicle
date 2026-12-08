package migrate

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// A Prune entry names its rule, written once in Go, which every store that
// can be asked applies to the rows its candidate read returns: what decides
// which rows go is the same whatever the store, and the store only answers
// questions. A store that cannot be asked, the SQL file and whatever is
// behind Telegraf, is handed the rule as one PostgreSQL DELETE instead, which
// names the same rows wherever it is run.

// pruneRule is how a Prune entry tells the rows a later row of the same item
// replaces.
type pruneRule struct {
	// decide is the rule over every row of every item the store's candidate
	// read named.
	decide func(rows []teardown.Row) pruneFindings
	// sql is the rule as one DELETE of the measurement, quoted as given, in
	// PostgreSQL: one statement, so that each row is judged against the
	// table as it was before any is removed, as decide judges it.
	sql func(table string) string
	// what is what the rule says of a row it removes, after "rows of" the
	// measurement, as the plan says it.
	what string
}

// pruneRules is every rule a Prune entry can name, by Migration.Rule.
var pruneRules = map[string]pruneRule{
	ruleSupersededRun: {
		decide: supersededRuns, sql: supersededRunSQL,
		what: "a later row of the same run replaces",
	},
}

// ruleSupersededRun is the rule of 2.11.0's prune of workflow runs.
const ruleSupersededRun = "superseded-run"

// waitingForApproval is the conclusion GitHub gives a run waiting for a
// person to approve it.
const waitingForApproval = "action_required"

// The parts of the superseded-run rule, each a reason a row goes.
const (
	// partClosed: a row waiting for approval, when a row of the same attempt
	// with another conclusion sits in a later second. Closing the pull
	// request concludes the same attempt, failure, dated at the close.
	partClosed = "closed"
	// partApproved: a row waiting for approval, when the run has a row of a
	// later attempt in a later second. Approving starts a new attempt, and
	// the request ran nothing (decision D1 of 2.11.0).
	partApproved = "approved"
	// partMoved: a row of an attempt and conclusion stored at an earlier
	// second too. GitHub moved the updated_at of finished runs months later
	// with nothing else changed, and 2.9.0 wrote them at both ends.
	partMoved = "moved"
)

// pruneParts is the order the parts are said in, and how.
var pruneParts = []struct{ part, said string }{
	{partClosed, "waited for approval and then ended in the same attempt"},
	{partApproved, "waited for an approval that started another attempt"},
	{partMoved, "ended again where GitHub later moved the end of an attempt already stored"},
}

// supersession is one row a rule removes, the row that replaces it, and the
// part of the rule that names it.
type supersession struct {
	Row, By teardown.Row
	Part    string
}

// pruneFindings is what a rule found among a store's candidate rows.
type pruneFindings struct {
	// Pruned is every row the rule removes.
	Pruned []supersession
	// Kept is the rows waiting for approval that nothing replaces, each the
	// only record of its run: they stay (decision D3 of 2.11.0).
	Kept []teardown.Row
	// Unknown is the items the rule leaves whole because it cannot tell
	// which row is the real one: two final conclusions of one attempt.
	Unknown []int64
}

// count is how many rows a part of the rule removes.
func (f pruneFindings) count(part string) int {
	n := 0
	for _, s := range f.Pruned {
		if s.Part == part {
			n++
		}
	}
	return n
}

// said is the plan's sentence of what the rule removes, by part.
func (f pruneFindings) said(measurement string) string {
	var parts []string
	for _, p := range pruneParts {
		if n := f.count(p.part); n > 0 {
			parts = append(parts, strconv.Itoa(n)+" "+p.said)
		}
	}
	return fmt.Sprintf("%s %s of %s %s replaced by a row of the same run the store holds: %s",
		thousands(int64(len(f.Pruned))), plural(len(f.Pruned), "row", "rows"), measurement,
		plural(len(f.Pruned), "is", "are"), strings.Join(parts, ", "))
}

// keptSaid is the rows waiting for approval the rule keeps, as the tail of a
// sentence.
func (f pruneFindings) keptSaid() string {
	if len(f.Kept) == 0 {
		return ""
	}
	return fmt.Sprintf("; %s %s that waited for approval with no later row %s, each the only record of its run",
		thousands(int64(len(f.Kept))), plural(len(f.Kept), "row", "rows"), plural(len(f.Kept), "stays", "stay"))
}

// unknownSaid is the runs the rule leaves whole, as the tail of a sentence:
// the plan names them whatever the store's status, since a store found to
// hold nothing to remove prints its evidence alone.
func (f pruneFindings) unknownSaid() string {
	if len(f.Unknown) == 0 {
		return ""
	}
	return "; " + f.leftWhole()
}

// leftWhole is the runs the rule leaves whole, and why.
func (f pruneFindings) leftWhole() string {
	ids := make([]string, len(f.Unknown))
	for i, id := range f.Unknown {
		ids[i] = strconv.FormatInt(id, 10)
	}
	return fmt.Sprintf("%d %s with two final conclusions in one attempt, which the rule cannot choose "+
		"between: %s", len(ids), plural(len(ids), "run", "runs"), sample(ids))
}

// examplesShown is how many rows of each part the plan shows.
const examplesShown = 5

// examples is up to examplesShown rows of each part, each with the row that
// replaces it, one line each.
func (f pruneFindings) examples() []string {
	var out []string
	for _, p := range pruneParts {
		shown := 0
		for _, s := range f.Pruned {
			if s.Part != p.part || shown == examplesShown {
				continue
			}
			shown++
			out = append(out, runExample(s))
		}
	}
	return out
}

// prunedLines is what the plan prints under a prune, each a label and its text:
// the examples, the rows kept and the runs left whole. None for an item that
// is not a prune's.
func prunedLines(f *pruneFindings) [][2]string {
	if f == nil {
		return nil
	}
	var out [][2]string
	for _, e := range f.examples() {
		out = append(out, [2]string{"e.g. ", e})
	}
	if len(f.Kept) > 0 {
		out = append(out, [2]string{"kept: ", fmt.Sprintf("%s %s that waited for approval with no later row; "+
			"each is the only record of its run", thousands(int64(len(f.Kept))), plural(len(f.Kept), "row", "rows"))})
	}
	if len(f.Unknown) > 0 {
		out = append(out, [2]string{"left whole: ", f.leftWhole()})
	}
	return out
}

// runExample is one row the superseded-run rule removes and the row that
// replaces it.
func runExample(s supersession) string {
	run, _ := wholeNumber(s.Row.Columns["run_id"])
	attempt, _ := wholeNumber(s.Row.Columns["attempt"])
	return fmt.Sprintf("run %d attempt %d in %s: %s, replaced by %s", run, attempt,
		firstOf(fullNameOf(s.Row), "(no full_name)"), runAt(s.Row, attempt), runAt(s.By, attempt))
}

// runAt is a run's row as an example says it: its conclusion, its instant,
// how long it lasted where the row says, and its attempt where it is not the
// one the example already named, as a later attempt's that replaced it.
func runAt(r teardown.Row, named int64) string {
	conclusion, _ := r.Columns["conclusion"].(string)
	out := firstOf(conclusion, "(no conclusion)") + " at " + r.Time.UTC().Format("2006-01-02T15:04:05.000Z")
	if d, ok := wholeNumber(r.Columns["duration_seconds"]); ok {
		out += " lasting " + thousands(d) + " s"
	}
	if a, ok := wholeNumber(r.Columns["attempt"]); ok && a != named {
		out += " in attempt " + strconv.FormatInt(a, 10)
	}
	return out
}

// thousands writes a count the way the plan does, a comma every three
// digits.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

// runRow is a candidate row with what the rule reads of it.
type runRow struct {
	row        teardown.Row
	run        int64
	attempt    int64
	conclusion string
	second     time.Time
}

// supersededRuns is the superseded-run rule over every row of each run the
// candidate read named. Seconds are compared, never instants: two rows in one
// second are never compared, which keeps a whole-second row beside its own
// instant in a store not moved yet, and the rows of one run stored under two
// names of a renamed repository, for the move and the rename to settle. A row
// alone in its run is never removed, and neither is any row of a run with two
// final conclusions in one attempt.
func supersededRuns(rows []teardown.Row) pruneFindings {
	byRun := map[int64][]runRow{}
	for _, r := range rows {
		run, ok := wholeNumber(r.Columns["run_id"])
		if !ok {
			continue
		}
		attempt, _ := wholeNumber(r.Columns["attempt"])
		conclusion, _ := r.Columns["conclusion"].(string)
		byRun[run] = append(byRun[run], runRow{
			row: r, run: run, attempt: attempt, conclusion: conclusion, second: r.Time.UTC().Truncate(time.Second),
		})
	}
	var out pruneFindings
	for _, run := range slices.Sorted(maps.Keys(byRun)) {
		rs := byRun[run]
		slices.SortStableFunc(rs, func(a, b runRow) int {
			return cmp.Or(a.row.Time.Compare(b.row.Time), cmp.Compare(fullNameOf(a.row), fullNameOf(b.row)))
		})
		if twoEnds(rs) {
			out.Unknown = append(out.Unknown, run)
			continue
		}
		for _, r := range rs {
			by, part, gone := supersededBy(r, rs)
			switch {
			case gone:
				out.Pruned = append(out.Pruned, supersession{Row: r.row, By: by.row, Part: part})
			case r.conclusion == waitingForApproval:
				out.Kept = append(out.Kept, r.row)
			}
		}
	}
	return out
}

// twoEnds says whether an attempt of the run holds two final conclusions,
// which no part of the rule can choose between.
func twoEnds(rs []runRow) bool {
	final := map[int64]string{}
	for _, r := range rs {
		if r.conclusion == waitingForApproval {
			continue
		}
		if c, seen := final[r.attempt]; seen && c != r.conclusion {
			return true
		}
		final[r.attempt] = r.conclusion
	}
	return false
}

// supersededBy is the row of the run that replaces r, the part of the rule
// that says so, and whether one does. rs is ordered by time, so the row named
// is the earliest that replaces it.
func supersededBy(r runRow, rs []runRow) (runRow, string, bool) {
	if r.conclusion == waitingForApproval {
		for _, o := range rs {
			if o.attempt == r.attempt && o.conclusion != waitingForApproval && o.second.After(r.second) {
				return o, partClosed, true
			}
		}
		for _, o := range rs {
			if o.attempt > r.attempt && o.second.After(r.second) {
				return o, partApproved, true
			}
		}
	}
	for _, o := range rs {
		if o.attempt == r.attempt && o.conclusion == r.conclusion && o.second.Before(r.second) {
			return o, partMoved, true
		}
	}
	return runRow{}, "", false
}

// supersededRunSQL is the superseded-run rule as one DELETE in PostgreSQL,
// the parts as supersededRuns has them: a missing attempt reads as 0 and a
// missing conclusion as the empty string, and a row with no run_id is never
// named. One statement, so every subquery reads the table as it was before
// the delete began, which is how the rule judges each row in Go.
func supersededRunSQL(table string) string {
	const (
		second     = `date_trunc('second', %s."time")`
		attempt    = `coalesce(%s.attempt, 0)`
		conclusion = `coalesce(%s.conclusion, '')`
	)
	of := func(f, alias string) string { return fmt.Sprintf(f, alias) }
	waiting := "'" + waitingForApproval + "'"
	sameRun := "n.run_id = o.run_id"
	later := of(second, "n") + " > " + of(second, "o")
	exists := func(cond ...string) string {
		return "EXISTS (SELECT 1 FROM " + table + " n WHERE " + strings.Join(append([]string{sameRun}, cond...), " AND ") + ")"
	}
	closed := of(conclusion, "o") + " = " + waiting + " AND " + exists(
		of(attempt, "n")+" = "+of(attempt, "o"), of(conclusion, "n")+" <> "+waiting, later,
	)
	approved := of(conclusion, "o") + " = " + waiting + " AND " + exists(
		of(attempt, "n")+" > "+of(attempt, "o"), later,
	)
	moved := exists(of(attempt, "n")+" = "+of(attempt, "o"), of(conclusion, "n")+" = "+of(conclusion, "o"),
		of(second, "n")+" < "+of(second, "o"))
	twoFinal := "EXISTS (SELECT 1 FROM " + table + " u WHERE u.run_id = o.run_id AND " + of(conclusion, "u") +
		" <> " + waiting + " GROUP BY " + of(attempt, "u") + " HAVING count(DISTINCT " + of(conclusion, "u") + ") > 1)"
	return "DELETE FROM " + table + " o WHERE ((" + closed + ") OR (" + approved + ") OR (" + moved + ")) AND NOT " +
		twoFinal
}

// fullNameOf is the repository a row names, for ordering two rows of one
// instant the same way every time.
func fullNameOf(r teardown.Row) string {
	s, _ := r.Columns["full_name"].(string)
	return s
}

// wholeNumber is a field read back from a store as an integer, whatever type
// the store answered it in, and whether it holds one.
func wholeNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), n == float64(int64(n))
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		f, err := n.Float64()
		return int64(f), err == nil && f == float64(int64(f))
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}
