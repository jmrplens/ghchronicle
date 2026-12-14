package migrate

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestTheRegistryHoldsTogether is every rule an entry has to keep that the
// code, rather than the fake GitHub, can check.
func TestTheRegistryHoldsTogether(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	previous := Migration{}
	for i, m := range Registry {
		if seen[m.ID] {
			t.Errorf("%s is registered twice; an ID in a state file has to mean one thing", m.ID)
		}
		seen[m.ID] = true
		if want := m.Release + "/" + m.Measurement + "/"; !strings.HasPrefix(m.ID, want) {
			t.Errorf("%s does not start with %s, the release and the measurement it is about", m.ID, want)
		}
		if _, ok := parseRelease(m.Release); !ok {
			t.Errorf("%s: release %q is not a release number", m.ID, m.Release)
		}
		if compareRelease(m.Release, ghchronicle.Version) > 0 {
			t.Errorf("%s: release %s is newer than this build's %s, so a store this build first wrote "+
				"would read as holding the old shape", m.ID, m.Release, ghchronicle.Version)
		}
		if i > 0 && (compareRelease(m.Release, previous.Release) < 0 ||
			compareRelease(m.Release, previous.Release) == 0 && m.ID < previous.ID) {
			t.Errorf("%s comes after %s; the registry is ordered by release, then by ID", m.ID, previous.ID)
		}
		previous = m
		checkEntry(t, m)
	}
}

// checkEntry is the rules that concern one entry alone.
func checkEntry(t *testing.T, m Migration) {
	t.Helper()
	if m.Why == "" || m.Account == "" || m.Kind == 0 || m.Reach == 0 {
		t.Errorf("%s leaves out its why, its account tag, its kind or its reach", m.ID)
	}
	if m.Kind == Identity && len(m.OldTags) == 0 {
		t.Errorf("%s changes identity and names no old tag, so no store can be asked for it", m.ID)
	}
	if m.Kind == Value && len(m.OldTags) > 0 {
		t.Errorf("%s changes a value and names old tags, which only an identity change has", m.ID)
	}
	checkFamilies(t, m)
	tags, written := Tags(m.Measurement)
	if !written {
		t.Errorf("%s is about %s, which a sweep of the fake does not write", m.ID, m.Measurement)
		return
	}
	for _, old := range m.OldTags {
		if slices.Contains(tags, old) {
			t.Errorf("%s says %s is a tag of the old shape only, yet this release still writes it", m.ID, old)
		}
	}
	if !slices.Contains(tags, m.Account) {
		t.Errorf("%s: account tag %q is not a tag of %s", m.ID, m.Account, m.Measurement)
	}
	checkAuthor(t, m, tags)
	if checkOtherKinds(t, m, tags) {
		return
	}
	if m.noteOnly() != (len(m.Item) == 0) {
		t.Errorf("%s: item %v; a change that is read back names the tags of one item, and only such a change",
			m.ID, m.Item)
	}
	for _, tag := range m.Item {
		if !slices.Contains(tags, tag) {
			t.Errorf("%s: item tag %q is not a tag of %s, so the table read back cannot be asked for it",
				m.ID, tag, m.Measurement)
		}
	}
	for _, problem := range carryProblems(m, tags) {
		t.Error(problem)
	}
}

// checkOtherKinds holds an entry to the rules of a move, a prune and a
// reshape, and reports whether it is one of them, which the rules of a change
// read back do not concern.
func checkOtherKinds(t *testing.T, m Migration, tags []string) bool {
	t.Helper()
	for _, problem := range reshapeProblems(m, tags) {
		t.Error(problem)
	}
	moves, prunes := checkMove(t, m), checkPrune(t, m)
	return moves || prunes || m.Kind == Reshape
}

// checkFamilies holds an entry's families to being families, and sorted.
func checkFamilies(t *testing.T, m Migration) {
	t.Helper()
	if len(m.Families) == 0 {
		t.Errorf("%s names no family, so nothing could read it again", m.ID)
	}
	for _, f := range m.Families {
		if !slices.Contains(config.Families(), f) {
			t.Errorf("%s names %q, which is not a family", m.ID, f)
		}
	}
	if !slices.IsSorted(m.Families) {
		t.Errorf("%s: families %v are not sorted, which the refill's checkpoint compares", m.ID, m.Families)
	}
}

// checkMove holds an entry to the rules of a move, and reports whether it is
// one: what it reads the id from, and nothing a change of tags has. A move
// reads nothing back, so it names no item, and it carries nothing.
func checkMove(t *testing.T, m Migration) bool {
	t.Helper()
	if m.Kind != Instant {
		if m.Moved != "" || m.MovedFrom != "" {
			t.Errorf("%s names a field to move by, which only a move does", m.ID)
		}
		return false
	}
	if m.Moved == "" {
		t.Errorf("%s is a move and names no field its rows carry their id in", m.ID)
	}
	if len(m.OldTags) > 0 || len(m.Item) > 0 || len(m.Carry) > 0 || m.Author != "" {
		t.Errorf("%s is a move and names old tags, an item, a carry or an author, which only a change of tags has",
			m.ID)
	}
	if m.noteOnly() {
		t.Errorf("%s is a move that nothing can apply", m.ID)
	}
	return true
}

// checkPrune holds an entry to the rules of a prune, and reports whether it
// is one: a rule this build knows, and nothing a change of tags or a move
// has. A prune reads nothing back and is about rows GitHub no longer serves,
// so its reach is Current, and it is never a note.
func checkPrune(t *testing.T, m Migration) bool {
	t.Helper()
	if m.Kind != Prune {
		if m.Rule != "" {
			t.Errorf("%s names a prune rule, which only a prune does", m.ID)
		}
		return false
	}
	if _, known := pruneRules[m.Rule]; !known {
		t.Errorf("%s names the rule %q, which this build does not have", m.ID, m.Rule)
	}
	if m.Reach != Current {
		t.Errorf("%s is a prune that says GitHub serves the whole history, which nothing it does reads", m.ID)
	}
	if len(m.OldTags) > 0 || len(m.Item) > 0 || len(m.Carry) > 0 || m.CarryAll || m.Unserved != "" ||
		m.Moved != "" || m.MovedFrom != "" || m.Author != "" {
		t.Errorf("%s is a prune and names old tags, an item, a carry, a field to move by or an author", m.ID)
	}
	if m.noteOnly() {
		t.Errorf("%s is a prune that nothing can apply", m.ID)
	}
	return true
}

// carryProblems holds an entry's Carry to its old tags: each named once, as a
// field this release does not write as a tag, and only for a change whose
// items are read back from a copy, or a reshape, which writes each old tag
// into its field where the row is.
func carryProblems(m Migration, tags []string) []string {
	var out []string
	if len(m.Carry) == 0 {
		if m.CarryAll || m.Unserved != "" {
			out = append(out, m.ID+" carries the whole copy or names what is not served, and carries no tag over")
		}
		return out
	}
	if m.Kind != Reshape && (m.Kind != Identity || m.Reach != Whole || len(m.Item) == 0) {
		out = append(out, m.ID+" carries rows over, which only an identity change whose items are read back, "+
			"or a reshape, does")
	}
	if got := slices.Sorted(maps.Keys(m.Carry)); !slices.Equal(got, slices.Sorted(slices.Values(m.OldTags))) {
		out = append(out, fmt.Sprintf("%s carries %v, want every old tag %v", m.ID, got, m.OldTags))
	}
	seen := map[string]bool{}
	for _, old := range slices.Sorted(maps.Keys(m.Carry)) {
		field := m.Carry[old]
		if field == "" || slices.Contains(tags, field) || slices.Contains(m.OldTags, field) || seen[field] {
			out = append(out, fmt.Sprintf("%s carries %s as %q, which is no field of its own", m.ID, old, field))
		}
		seen[field] = true
	}
	return out
}

// orderValue is what a value an Order lists may be: it becomes a literal of
// the SQL the reshape writes.
var orderValue = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// reshapeProblems holds an entry to the rules of a reshape, and every other
// entry to naming none of what only a reshape names. A reshape changes tags
// into fields and reads nothing back, so its reach is Current, it carries
// every old tag, and it keeps two items apart in exactly one way: the tags
// of its new identity that name one item, the measurement's fold, which
// counts what one row stands for, or the move whose instants keep them apart.
// One that did none would fold distinct items into one row with nothing to
// count them.
func reshapeProblems(m Migration, tags []string) []string {
	var out []string
	if m.Kind != Reshape {
		if len(m.CarryBool) > 0 || len(m.Order) > 0 || m.After != "" || m.Fold.declared() || m.Fold.ConcatBy != "" {
			out = append(out, m.ID+" names a boolean carry, an order, a fold or a move to wait for, which only a "+
				"reshape does")
		}
		return out
	}
	if len(m.OldTags) == 0 {
		out = append(out, m.ID+" is a reshape and names no old tag")
	}
	if m.Reach != Current {
		out = append(out, m.ID+" is a reshape that says GitHub serves the whole history, which nothing it does reads")
	}
	if m.Moved != "" || m.MovedFrom != "" || m.Rule != "" || m.CarryAll || m.Unserved != "" {
		out = append(out, m.ID+" is a reshape and names a field to move by, a prune rule, a whole copy to carry "+
			"or what is not served")
	}
	if m.noteOnly() {
		out = append(out, m.ID+" is a reshape that nothing can apply")
	}
	if len(m.Carry) == 0 {
		out = append(out, m.ID+" is a reshape and carries no old tag into a field")
	}
	out = append(out, carryProblems(m, tags)...)
	for _, field := range m.CarryBool {
		if !slices.Contains(slices.Collect(maps.Values(m.Carry)), field) {
			out = append(out, fmt.Sprintf("%s says %s is written as a boolean, which is no field it carries", m.ID, field))
		}
	}
	out = append(out, waysProblems(m, tags)...)
	out = append(out, foldProblems(m)...)
	return append(out, orderProblems(m)...)
}

// foldProblems holds a fold an entry declares of its own to a measurement
// Settle does not fold, whose rule would otherwise disagree with it, and its
// concatenated fields to an order to concatenate them in.
func foldProblems(m Migration) []string {
	var out []string
	if _, settled := sink.FoldRuleOf(m.Measurement); settled && m.Fold.declared() {
		out = append(out, m.ID+" declares a fold of its own for a measurement Settle folds by its rule")
	}
	if (len(m.Fold.Concat) > 0) != (m.Fold.ConcatBy != "") {
		out = append(out, m.ID+" concatenates a field without the field to order the rows by, or names that "+
			"field and concatenates nothing")
	}
	return out
}

// waysProblems holds a reshape to keeping two items apart in exactly one
// way: the tags of its new identity that name one item, the measurement's
// fold, or the move whose instants keep them apart.
func waysProblems(m Migration, tags []string) []string {
	var out []string
	ways := 0
	if len(m.Item) > 0 {
		ways++
		for _, tag := range m.Item {
			if !slices.Contains(tags, tag) {
				out = append(out, fmt.Sprintf("%s: item tag %q is not a tag of the new identity of %s", m.ID, tag,
					m.Measurement))
			}
		}
	}
	if m.folds() {
		ways++
	}
	if m.After != "" {
		ways++
		if !slices.ContainsFunc(Registry, func(o Migration) bool {
			return o.ID == m.After && o.Kind == Instant && o.Measurement == m.Measurement
		}) {
			out = append(out, fmt.Sprintf("%s waits for %s, which is no move of %s", m.ID, m.After, m.Measurement))
		}
	}
	if ways != 1 {
		out = append(out, fmt.Sprintf("%s keeps two items apart in %d ways; a reshape names the tags of one item, "+
			"folds the rows it makes one, or waits for the move whose instants keep them apart, and exactly one", m.ID,
			ways))
	}
	return out
}

// orderProblems holds a reshape's Order to its old tags and to values a SQL
// literal can hold as they are, two or more of each, each once.
func orderProblems(m Migration) []string {
	var out []string
	for _, tag := range slices.Sorted(maps.Keys(m.Order)) {
		values := m.Order[tag]
		if !slices.Contains(m.OldTags, tag) {
			out = append(out, fmt.Sprintf("%s orders %s, which is no old tag of it", m.ID, tag))
		}
		distinct := slices.Compact(slices.Sorted(slices.Values(values)))
		if len(values) < 2 || len(distinct) != len(values) {
			out = append(out, fmt.Sprintf("%s orders %s by %v, which is not two values or more, each once", m.ID, tag,
				values))
		}
		for _, v := range values {
			if !orderValue.MatchString(v) {
				out = append(out, fmt.Sprintf("%s orders %s by %q, which is no value an order may name", m.ID, tag, v))
			}
		}
	}
	return out
}

// checkAuthor holds an entry's Author to its families: named exactly when an
// account-wide family writes the measurement beside a per-repository one, and
// a tag of the measurement.
func checkAuthor(t *testing.T, m Migration, tags []string) {
	t.Helper()
	for _, problem := range authorProblems(m, tags) {
		t.Error(problem)
	}
}

// authorProblems is checkAuthor's rule. The author is a tag of the
// measurement, or one a reshape of a later release made a field: a pinned
// entry names the tags of its own release and is never edited, and the plan
// asks a store the reshape is settled in for that field instead (askedAs).
func authorProblems(m Migration, tags []string) []string {
	var out []string
	mixed := slices.ContainsFunc(m.Families, run.PerRepository) &&
		slices.ContainsFunc(m.Families, func(f string) bool { return !run.PerRepository(f) })
	// A reshape reads nothing back and is never asked whose its rows are,
	// and the tag that named the writer may be the one it makes a field, so
	// it names none.
	if mixed != (m.Author != "") && (m.Kind != Reshape || m.Author != "") {
		out = append(out, fmt.Sprintf("%s: author %q; a measurement an account-wide family writes beside a "+
			"per-repository one names the tag that says who wrote a row, and only such a measurement", m.ID, m.Author))
	}
	if m.Author != "" && !slices.Contains(tags, m.Author) && !reshapedLater(m, m.Author) {
		out = append(out, fmt.Sprintf("%s: author tag %q is not a tag of %s, nor one a later reshape of it made "+
			"a field", m.ID, m.Author, m.Measurement))
	}
	return out
}

// reshapedLater says a Reshape entry of a later release than m's made the tag
// of m's measurement a field.
func reshapedLater(m Migration, tag string) bool {
	return slices.ContainsFunc(Registry, func(r Migration) bool {
		return r.Kind == Reshape && r.Measurement == m.Measurement && compareRelease(r.Release, m.Release) > 0 &&
			slices.Contains(r.OldTags, tag)
	})
}

func TestReleasesCompareAsNumbers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want int
	}{
		{"2.6.1", "2.6.1", 0},
		{"2.6.10", "2.6.9", 1},
		{"v2.6.2", "2.6.1", 1},
		{"2.6.2-rc.1", "2.6.2", 0},
		{"1.0.0", "2.6.1", -1},
		{"", "1.0.0", -1},
		{"dev", "1.0.0", -1},
		{"2.6", "2.6.0", -1},
	}
	for _, c := range cases {
		if got := compareRelease(c.a, c.b); got != c.want {
			t.Errorf("compareRelease(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
