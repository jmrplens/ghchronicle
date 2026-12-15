package sink

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Settled is a store's sink behind Settle.
type Settled struct {
	inner Sink
	moved atomic.Pointer[func(measurement string) bool]
	// old is, by measurement, each tag a reshape made a field and the field
	// it became, for a store that still holds the measurement in its old
	// shape: the tag is put back from the field. None for a store that holds
	// every measurement in the shape this release writes.
	old atomic.Pointer[map[string]map[string]string]

	// mu guards the hold: the measurements kept back from the store until
	// ask says whether it was moved, and when it may be asked again.
	mu      sync.Mutex
	held    []string
	ask     func(ctx context.Context) (Decision, error)
	every   time.Duration
	next    time.Time
	refused error
}

// HeldError is the items a store was not handed because nobody knows yet
// whether it holds them at their second or at their own instants.
type HeldError struct {
	Measurements []string
	Points       int
	Err          error
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("%d points of %s held back until the store says whether it holds them on the second "+
		"or in the shape an earlier release wrote: %v", e.Points, strings.Join(e.Measurements, " and "), e.Err)
}

// Decision is what a store held back answers once it is asked again: for each
// measurement whether it has been moved, as Move takes it, and the tags of the
// old shape it still holds, as Shape takes them.
type Decision struct {
	Moved func(measurement string) bool
	Old   map[string]map[string]string
}

func (e *HeldError) Unwrap() error { return e.Err }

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
// It also hands a store that still holds a measurement in the shape an
// earlier release wrote, before a reshape made some of its tags fields, each
// such tag back from its field (see Shape), so that an item read again is the
// row the store holds and not a second one beside it.
//
// It sits outside the write ledger, so the ledger digests the time the store
// receives, the tags it is handed and the folded values. A nil moved is
// Unmoved, until Move says otherwise, and every measurement is in the shape
// this release writes until Shape says otherwise.
func Settle(inner Sink, moved func(measurement string) bool) Sink {
	s := &Settled{inner: inner}
	s.Move(moved)
	s.Shape(nil)
	return s
}

// Shape says, by measurement, which tags of an old shape the store still
// holds and the field each became: every point of such a measurement is
// handed with the tag put back from the field, the field kept too. Decided
// once a process, once the migration plan has asked each store, and before
// the first sweep writes; nil is every measurement in this release's shape.
func (s *Settled) Shape(old map[string]map[string]string) {
	cloned := make(map[string]map[string]string, len(old))
	for m, carry := range old {
		if len(carry) > 0 {
			cloned[m] = maps.Clone(carry)
		}
	}
	s.old.Store(&cloned)
}

// OldShape is, by measurement, the tags the store is handed back from their
// fields.
func (s *Settled) OldShape() map[string]map[string]string {
	out := map[string]map[string]string{}
	for m, carry := range *s.old.Load() {
		out[m] = maps.Clone(carry)
	}
	return out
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

// Hold keeps the items of measurements back from the store until ask, which
// says for each measurement whether the store has been moved and which old
// shape it holds, answers: for a store that did not say at the start, and
// that no record settles. Handed either instant, or either shape, such a
// store may double every item read again, beside the row it holds in the
// other; held back, the items are refused, so the family is not marked and
// they are read again once the store has answered. ask is tried at the first
// write and then at most once every interval, and the refusal in between
// names its last error. Its answer moves and shapes the store as Move and
// Shape do, and ends the hold.
func (s *Settled) Hold(measurements []string, ask func(ctx context.Context) (Decision, error),
	every time.Duration, why error,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(measurements) == 0 || ask == nil {
		s.held, s.ask = nil, nil
		return
	}
	s.held, s.ask, s.every, s.next, s.refused = slices.Clone(measurements), ask, every, time.Time{}, why
}

// Holds is the measurements the store is not handed yet.
func (s *Settled) Holds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.held)
}

// holding asks the store again when it may, and is the measurements still
// held back and why.
func (s *Settled) holding(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) == 0 {
		return nil, nil
	}
	if now := time.Now(); !now.Before(s.next) {
		answer, err := s.ask(ctx)
		if err == nil {
			s.Move(answer.Moved)
			s.Shape(answer.Old)
			s.held, s.ask = nil, nil
			return nil, nil
		}
		s.next, s.refused = now.Add(s.every), err
	}
	return s.held, s.refused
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
//
// Items of a measurement held back (see Hold) are not handed to the store,
// and the error says so, whatever the store took of the rest.
func (s *Settled) Write(ctx context.Context, points []Point) (int, error) {
	held, why := s.holding(ctx)
	if len(held) == 0 {
		return s.inner.Write(ctx, s.settle(points))
	}
	kept := make([]Point, 0, len(points))
	for _, p := range points {
		if !slices.Contains(held, p.Measurement) {
			kept = append(kept, p)
		}
	}
	var (
		n   int
		err error
	)
	if len(kept) > 0 {
		n, err = s.inner.Write(ctx, s.settle(kept))
	}
	if out := len(points) - len(kept); out > 0 {
		err = errors.Join(err, &HeldError{Measurements: held, Points: out, Err: why})
	}
	return n, err
}

// settle is the rows the store receives for one batch, in the order each
// first appeared.
//
// The old shape is put back before the fold: Fold groups by Identity, so a
// store that holds a measurement in its old shape gets two items of one
// second that differ in an old tag as two rows, as it did before the
// reshape, and only a store reshaped folds them into one. Folded first, the
// store would be handed one row under one item's tag, and the other item
// would be gone from it.
func (s *Settled) settle(points []Point) []Point {
	moved := *s.moved.Load()
	old := *s.old.Load()
	timed := make([]Point, len(points))
	for i, p := range points {
		if p.Own != 0 && moved(p.Measurement) {
			p.Time = Within(p.Time, p.Own)
		}
		if carry := old[p.Measurement]; len(carry) > 0 {
			p = shapedBack(p, carry)
		}
		timed[i] = p
	}
	return oneEach(Fold(timed))
}

// shapedBack is a point with each tag of an old shape put back from the field
// it became, the field kept. A field a collector writes as a boolean goes
// back as true or false, what the tag held; a field the point lacks, or holds
// empty, leaves the tag out, which is a row that lacked it.
func shapedBack(p Point, carry map[string]string) Point {
	tags := maps.Clone(p.Tags)
	if tags == nil {
		tags = map[string]string{}
	}
	for tag, field := range carry {
		if _, has := tags[tag]; has {
			continue
		}
		switch v := p.Fields[field].(type) {
		case string:
			if v != "" {
				tags[tag] = spelledBefore(p.Measurement, tag, v)
			}
		case bool:
			tags[tag] = strconv.FormatBool(v)
		}
	}
	p.Tags = tags
	return p
}

// ShapedBack is what a store that keeps an old shape is handed of p: each tag
// of carry put back from the field it became, as Settle hands it. Graphite
// keeps the old shape of every reshape for good, so its paths, and the
// containerised suite's reading of them, are the collector's points through
// this.
func ShapedBack(p Point, carry map[string]string) Point { return shapedBack(p, carry) }

// spelledBefore is a value as the release before its reshape spelled the
// tag, where the field spells it otherwise. 2.12.0 spells an app that wrote a
// discussion or a discussion comment with the [bot] REST gives it, as the pull
// request rows always did, and up to 2.11.0 the author tag of both held
// GraphQL's login, which leaves it off. Put back as the field spells it, a
// store that still holds the tag got every app's discussion and comment read
// again as a second row beside the first, and Graphite and InfluxDB 2, which
// keep the old shape for good, kept both. No person's login holds a bracket,
// so the suffix is only ever an app's.
func spelledBefore(measurement, tag, value string) string {
	if tag == "author" && (measurement == "gh_discussion" || measurement == "gh_discussion_comment") {
		return strings.TrimSuffix(value, "[bot]")
	}
	return value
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

// FoldCount is the field that counts the members of a folded measurement's
// row, and "" for a measurement that is not folded: what tells a reader of a
// store behind Settle a row that stands for several items from one that
// stands for one.
func FoldCount(measurement string) string { return foldRules[measurement].count }

// foldRule is how the members of one identity are folded into its row.
type foldRule struct {
	// count is the field that says how many members the row stands for.
	count string
	// summed are added up over the members, largest keeps the largest, and
	// anyTrue is true when any member's is. joined is every distinct value
	// the members carry, as JoinValues joins them. Every other field is the
	// newest member's, the newest being the largest id.
	summed, largest, anyTrue, joined []string
	// concat are every member's value, in the order of the members'
	// concatBy field and then of the value, each compared bytewise, the
	// empty ones left out and the rest joined with commas, duplicates kept:
	// a list each member keeps in GitHub's order, which a reshape of the
	// stored rows, one per member, folds the same way.
	concat   []string
	concatBy string
}

// folds says whether the rule folds anything beyond keeping the newest
// member.
func (r foldRule) folds() bool {
	return r.count != "" || len(r.summed)+len(r.largest)+len(r.anyTrue)+len(r.joined)+len(r.concat) > 0
}

// FoldRule is how a measurement's members are folded into one row, as a
// reshape folds two stored rows its new identity makes one: the same rule, so
// a row the reshape wrote and a row a sweep writes since agree.
type FoldRule struct {
	Count                            string
	Summed, Largest, AnyTrue, Joined []string
	Concat                           []string
	ConcatBy                         string
}

// FoldRuleOf is the measurement's fold, and whether it folds.
func FoldRuleOf(measurement string) (FoldRule, bool) {
	r, ok := foldRules[measurement]
	if !ok {
		return FoldRule{}, false
	}
	return FoldRule{
		Count: r.count, Summed: slices.Clone(r.summed), Largest: slices.Clone(r.largest),
		AnyTrue: slices.Clone(r.anyTrue), Joined: slices.Clone(r.joined),
		Concat: slices.Clone(r.concat), ConcatBy: r.concatBy,
	}, true
}

// noneValue is what a collector writes for a value it could not name, which a
// joined field keeps only when no member names one.
const noneValue = "(none)"

// JoinValues is the joined field of several members: every distinct value
// they carry, a value that is itself a list split at its commas, the empty
// one left out, and (none) left out beside any other, sorted bytewise and
// joined with commas. Sorted rather than in the order listed, because a
// stored row keeps no listing order for a reshape to replay, and a listing
// that came back reordered would otherwise be a new value for the write
// ledger. Empty when no member carries a value.
func JoinValues(values []string) string {
	seen := map[string]bool{}
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			if part != "" {
				seen[part] = true
			}
		}
	}
	if len(seen) > 1 {
		delete(seen, noneValue)
	}
	return strings.Join(slices.Sorted(maps.Keys(seen)), ",")
}

// foldRules is every measurement whose items can share an identity, have an
// id GitHub gives them, and are folded into one row that counts them.
//
// The alternative, an instant of each item's own as runs and jobs have, was
// weighed and not taken for these: their panels sum the count, which a fold
// keeps right, and no row of theirs is read as one item of a table. Stars and
// forks would rather have it, since "Recent stars" and the Forks table read a
// row as one item; they cannot, because a move reads each stored row's id
// and a star or fork row before 2.12.0 carries none, only the stargazer's or
// the fork's page by login. So two of one second are one row naming both.
//
// Every login field of a folded measurement is joined, so the second login
// of a second is kept: nothing a fold drops is a login.
var foldRules = map[string]foldRule{
	// Threads of one reason, repository and subject type that moved in one
	// second: 100 of the last 1,000 of the account's inbox on 2026-12-08, 46
	// of them CheckSuite threads of one burst of failing runs.
	"gh_notification": {count: "notifications", anyTrue: []string{"is_unread"}},
	// Two analyses of one tool, version, ref and category in one second.
	"gh_code_scanning_analysis": {count: "analyses", summed: []string{"results"}, largest: []string{"rules"}},
	// Two artifacts of one name created in one second, by two runs.
	"gh_artifact": {count: "artifacts", summed: []string{"size_bytes"}},
	// A push of several commits past a rule is a suite per commit, in one
	// second, and one bypass to whoever reads the row.
	"gh_rule_suite":   {count: "suites", joined: []string{"actor_login"}},
	"gh_rule_failure": {count: "failures", joined: []string{"actor_login"}},
	// Sponsorships a bulk sponsorship started in one second, whose other
	// party is a field and so no part of the identity: the amounts add up.
	"gh_sponsors_activity": {count: "activities", summed: []string{"amount_cents"}, joined: []string{"party"}},
	"gh_sponsorship":       {count: "sponsorship", summed: []string{"amount_cents"}, joined: []string{"party"}},
	// Stars given to one repository in one second, by the stargazer's id.
	"gh_star": {count: "starred", joined: []string{"stargazer"}},
	// Forks made of one repository in one second, by the fork's id. forks
	// is 1 for a fork GitHub counts, so its sum is GitHub's count whether or
	// not a row folded two; stars is the larger fork's, and listed is true
	// while either is listed.
	"gh_fork": {
		count: "forked", summed: []string{"forks"}, largest: []string{"stars"}, anyTrue: []string{"listed"},
		joined: []string{"forked_by"},
	},
	// Events of one type on one repository in one second, by the event's
	// node id: one comment mentioning or subscribing two accounts is two
	// events (182 such seconds here).
	"gh_issue_event": {
		count:  "events",
		joined: []string{"actor_login", "mentioned_login", "requested_reviewer_login", "review_requester_login"},
	},
	// The entries of one activity on one repository in one second, a member
	// per actor, each already counting its own entries in events and naming
	// their branches in ref_name: a push of a stack moves every branch in it
	// in the same second. Folded here and not by the collector, so that a
	// store still in the shape 2.11.0 wrote, which kept the actor as a tag,
	// is handed a row per actor as it holds them (the shape is put back
	// before the fold), and not a row naming both beside them. No count of
	// its own: events is the count, added up.
	"gh_repo_activity": {
		summed: []string{"events"}, joined: []string{"actor_login"},
		concat: []string{"ref_name"}, concatBy: "actor_login",
	},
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
	rule, ok := foldRules[members[order[0]].Measurement]
	if !ok {
		rule = foldRule{}
	}
	return foldWith(rule, members, order)
}

// foldWith is the one row its members stand for under a rule; a rule with no
// count field is the newest member alone.
func foldWith(rule foldRule, members map[string]Point, order []string) Point {
	newest := order[0]
	for _, m := range order[1:] {
		if a, b := memberOrder(m), memberOrder(newest); a > b || a == b && m > newest {
			newest = m
		}
	}
	row := members[newest]
	row.Member = ""
	if !rule.folds() {
		return row
	}
	row.Fields = maps.Clone(row.Fields)
	if rule.count != "" {
		row.Fields[rule.count] = len(order)
	}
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
		if set, found := anyTrueOf(members, f); found {
			row.Fields[f] = set
		}
	}
	for _, f := range rule.joined {
		if joined := joinedOf(members, f); joined != "" {
			row.Fields[f] = joined
		}
	}
	for _, f := range rule.concat {
		if all := concatOf(members, f, rule.concatBy); all != "" {
			row.Fields[f] = all
		}
	}
	return row
}

// concatOf is one field of every member, in the order of the members' by
// field and then of the value, the empty ones left out, joined with commas.
func concatOf(members map[string]Point, field, by string) string {
	type entry struct{ by, value string }
	var all []entry
	for _, p := range members {
		if v, isString := p.Fields[field].(string); isString && v != "" {
			key, _ := p.Fields[by].(string)
			all = append(all, entry{key, v})
		}
	}
	slices.SortFunc(all, func(a, b entry) int {
		if c := strings.Compare(a.by, b.by); c != 0 {
			return c
		}
		return strings.Compare(a.value, b.value)
	})
	values := make([]string, len(all))
	for i, e := range all {
		values[i] = e.value
	}
	return strings.Join(values, ",")
}

// anyTrueOf is whether any member's boolean field is true, and whether any
// member carries the field at all.
func anyTrueOf(members map[string]Point, field string) (set, found bool) {
	for _, p := range members {
		if b, isBool := p.Fields[field].(bool); isBool {
			set, found = set || b, true
		}
	}
	return set, found
}

// joinedOf is one field of every member, joined as JoinValues joins them.
func joinedOf(members map[string]Point, field string) string {
	var values []string
	for _, p := range members {
		if v, isString := p.Fields[field].(string); isString {
			values = append(values, v)
		}
	}
	return JoinValues(values)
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
