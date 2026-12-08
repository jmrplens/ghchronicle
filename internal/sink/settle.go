package sink

import (
	"context"
	"maps"
	"strings"
	"sync/atomic"
)

// Settled is a store's sink behind Settle.
type Settled struct {
	inner Sink
	moved atomic.Pointer[func(measurement string) bool]
}

// Moved is the answer of a store that keeps nothing an instant could double,
// or that keeps only the second: a dump, a terminal, Graphite.
func Moved(string) bool { return true }

// Unmoved is the answer of a store that still holds, or may hold, rows dated
// on the whole second, which is every store until its record says otherwise.
func Unmoved(string) bool { return false }

// Settle hands a store the rows it should hold: the items of one identity
// folded into the row of that identity (see foldRules), and each item that has
// an instant of its own (Point.Own) at that instant wherever moved says the
// store has been moved, and at its second otherwise.
//
// Per store and not in the collector, for two reasons. A store that still
// holds rows dated on the whole second has to keep receiving the whole second,
// or every item read again would be a second row beside the one it holds: so
// the instant is the store's to decide, and migrate.Instants decides it. And
// Loki, which renders a line per point and keys a line by its text, keeps
// every item of a second already: folded upstream it lost the titles of the
// items it held, so it is not wrapped at all. Neither are the exporters, whose
// Reducer counts every item by Key.
//
// It sits outside the write ledger, so the ledger digests the time the store
// receives and the folded values. A nil moved is Unmoved, until Move says
// otherwise.
func Settle(inner Sink, moved func(measurement string) bool) Sink {
	s := &Settled{inner: inner}
	s.Move(moved)
	return s
}

// Move says, for each measurement, whether the store has been moved. Decided
// once a process, once the migration plan has asked each store, and before the
// first sweep writes; nil is Unmoved.
func (s *Settled) Move(moved func(measurement string) bool) {
	if moved == nil {
		moved = Unmoved
	}
	s.moved.Store(&moved)
}

// Moves says whether the store receives a measurement's items at their own
// instants.
func (s *Settled) Moves(measurement string) bool { return (*s.moved.Load())(measurement) }

// Name is the store's.
func (s *Settled) Name() string { return s.inner.Name() }

// Close closes the store's sink.
func (s *Settled) Close() error { return s.inner.Close() }

// Unwrap is the sink behind, for Inner and Filtered.
func (s *Settled) Unwrap() Sink { return s.inner }

// Write settles the batch and reports what the store took, in rows: a point
// folded into another's row is not written, and the log line that says what a
// store holds says the rows it holds, which is what a receiver counts. Whether
// a family was delivered is decided by the error alone (Runner.taken), so a
// fold that took several points into one row costs no family its mark.
func (s *Settled) Write(ctx context.Context, points []Point) (int, error) {
	return s.inner.Write(ctx, s.settle(points))
}

// settle is the rows the store receives for one batch, in the order each
// first appeared.
func (s *Settled) settle(points []Point) []Point {
	moved := *s.moved.Load()
	timed := make([]Point, len(points))
	for i, p := range points {
		if p.Own != 0 && moved(p.Measurement) {
			p.Time = Within(p.Time, p.Own)
		}
		timed[i] = p
	}
	return oneEach(Fold(timed))
}

// oneEach keeps one point of each identity, so the store is never handed a row
// twice in one batch. Two items of one identity are left at this point only in
// a store that has not been moved, where two runs of one second are one row as
// they were up to 2.9.0: the one with the larger id is kept, whatever order
// the listing gave them in, so the row a second holds is the same at every
// sweep. Handed both, the store kept whichever came last, and the service's
// write ledger let them through one sweep in two, so the row alternated.
func oneEach(points []Point) []Point {
	at := make(map[string]int, len(points))
	out := make([]Point, 0, len(points))
	for _, p := range points {
		id := Identity(p)
		i, seen := at[id]
		switch {
		case !seen:
			at[id] = len(out)
			out = append(out, p)
		case p.Own >= out[i].Own:
			out[i] = p
		}
	}
	return out
}

// foldRule is how the members of one identity are folded into its row.
type foldRule struct {
	// count is the field that says how many members the row stands for.
	count string
	// summed are added up over the members, largest keeps the largest, and
	// anyTrue is true when any member's is. Every other field is the newest
	// member's, the newest being the largest id.
	summed, largest, anyTrue []string
}

// foldRules is every measurement whose items can share an identity, have an
// id GitHub gives them, and are folded into one row that counts them.
//
// The alternative, an instant of each item's own as runs and jobs have, was
// weighed and not taken for these: their panels sum the count, which a fold
// keeps right, and no row of theirs is read as one item of a table.
var foldRules = map[string]foldRule{
	// Threads of one reason, repository and subject type that moved in one
	// second: 100 of the last 1,000 of the account's inbox on 2026-12-08, 46
	// of them CheckSuite threads of one burst of failing runs.
	"gh_notification": {count: "notifications", anyTrue: []string{"is_unread"}},
	// Two analyses of one tool, version, ref and category in one second.
	"gh_code_scanning_analysis": {count: "analyses", summed: []string{"results"}, largest: []string{"rules"}},
	// Two artifacts of one name created in one second, by two runs.
	"gh_artifact": {count: "artifacts", summed: []string{"size_bytes"}, anyTrue: []string{"live"}},
	// A push of several commits past a rule is a suite per commit, in one
	// second, and one bypass to whoever reads the row.
	"gh_rule_suite":   {count: "suites"},
	"gh_rule_failure": {count: "failures"},
}

// Fold folds the members of each identity into one row by foldRules, and
// clears Member on what it returns. A member listed twice, a thread that moved
// between two pages, counts once, with what the later listing said.
func Fold(points []Point) []Point {
	type group struct {
		at      int
		members map[string]Point
		order   []string
	}
	groups := map[string]*group{}
	out := make([]Point, 0, len(points))
	for _, p := range points {
		if p.Member == "" {
			out = append(out, p)
			continue
		}
		id := Identity(p)
		g := groups[id]
		if g == nil {
			g = &group{at: len(out), members: map[string]Point{}}
			groups[id] = g
			out = append(out, p)
		}
		if _, again := g.members[p.Member]; !again {
			g.order = append(g.order, p.Member)
		}
		g.members[p.Member] = p
	}
	for _, g := range groups {
		out[g.at] = foldGroup(g.members, g.order)
	}
	return out
}

// foldGroup is the one row its members stand for.
func foldGroup(members map[string]Point, order []string) Point {
	newest := order[0]
	for _, m := range order[1:] {
		if a, b := memberOrder(m), memberOrder(newest); a > b || a == b && strings.Compare(m, newest) > 0 {
			newest = m
		}
	}
	row := members[newest]
	row.Member = ""
	rule, ok := foldRules[row.Measurement]
	if !ok {
		return row
	}
	row.Fields = maps.Clone(row.Fields)
	row.Fields[rule.count] = len(order)
	for _, f := range rule.summed {
		if total, found := sumOf(members, f); found {
			row.Fields[f] = total
		}
	}
	for _, f := range rule.largest {
		if most, found := largestOf(members, f); found {
			row.Fields[f] = most
		}
	}
	for _, f := range rule.anyTrue {
		set := false
		for _, p := range members {
			if b, isBool := p.Fields[f].(bool); isBool {
				set = set || b
				row.Fields[f] = set
			}
		}
	}
	return row
}

// sumOf adds one field up over the members, as an integer when every member
// carries an integer, which is what every summed field is.
func sumOf(members map[string]Point, field string) (any, bool) {
	var whole int64
	var float float64
	integers, found := true, false
	for _, p := range members {
		switch v := p.Fields[field].(type) {
		case int:
			whole, float, found = whole+int64(v), float+float64(v), true
		case int64:
			whole, float, found = whole+v, float+float64(v), true
		case float64:
			float, integers, found = float+v, false, true
		}
	}
	if integers {
		return whole, found
	}
	return float, found
}

// largestOf is the largest of one integer field over the members.
func largestOf(members map[string]Point, field string) (any, bool) {
	var most int64
	found := false
	for _, p := range members {
		if n, ok := Int64Field(p.Fields[field]); ok && (!found || n > most) {
			most, found = n, true
		}
	}
	return most, found
}
