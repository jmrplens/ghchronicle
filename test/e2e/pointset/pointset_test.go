package pointset

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "points.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, replace map[string]string, lines ...string) Set {
	t.Helper()
	set, err := Read(write(t, lines...), replace)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

const (
	secret = `{"time":"2026-12-08T15:07:13Z","measurement":"gh_secret","tags":{"repo":"o/r","secret":"TOKEN"},"fields":{"days_since_rotation":353,"url":"http://127.0.0.1:4001/o/r"}}`
	family = `{"time":"2026-12-08T15:07:13Z","measurement":"gh_collector_family","tags":{"family":"repo"},"fields":{"ok":true}}`
)

// TestARowWrittenTwiceAlikeIsOneRow: the fake answers several windows with
// one fixture, so a file holds some identities more than once, and a store
// keeps one row of each.
func TestARowWrittenTwiceAlikeIsOneRow(t *testing.T) {
	t.Parallel()
	set := read(t, nil, secret, family, secret)
	if len(set) != 2 {
		t.Errorf("%d rows, want 2: %v", len(set), set)
	}
	// One instant spelled two ways is one key.
	other := strings.Replace(family, "2026-12-08T15:07:13Z", "2026-12-08T16:07:13.000+01:00", 1)
	if d := Diff(set, read(t, nil, secret, other)); !d.Empty() {
		t.Errorf("one instant in two spellings: %s", d)
	}
}

// TestARowWrittenTwiceWithTwoValuesIsRefused: a store keeps whichever came
// last, and which that is is nothing to compare.
func TestARowWrittenTwiceWithTwoValuesIsRefused(t *testing.T) {
	t.Parallel()
	moved := strings.Replace(secret, "353", "354", 1)
	if _, err := Read(write(t, secret, moved), nil); err == nil || !strings.Contains(err.Error(), "written twice") {
		t.Errorf("Read = %v, want the row refused", err)
	}
}

// TestARowOnlyOneSideHoldsIsNamed: a row stamped by another clock is another
// identity, which is what a row stamped now looks like from two instants.
func TestARowOnlyOneSideHoldsIsNamed(t *testing.T) {
	t.Parallel()
	later := strings.Replace(family, "15:07:13Z", "15:07:15Z", 1)
	d := Diff(read(t, nil, secret, family), read(t, nil, secret, later))
	if d.OnlyFirst["gh_collector_family"] != 1 || d.OnlySecond["gh_collector_family"] != 1 || len(d.Fields) != 0 {
		t.Errorf("Diff = %+v, want the one family row on each side alone", d)
	}
	if s := d.String(); !strings.Contains(s, "only in the first gh_collector_family: 1, such as gh_collector_family{family=repo}@2026-12-08T15:07:13Z") {
		t.Errorf("the report does not name the row:\n%s", s)
	}
}

// TestAFieldThatDiffersIsNamed: the same row with another value, which is
// what a value computed from a clock that moved looks like; and an address
// each process's fake answers at, replaced, is not a difference.
func TestAFieldThatDiffersIsNamed(t *testing.T) {
	t.Parallel()
	elsewhere := strings.Replace(secret, "127.0.0.1:4001", "127.0.0.1:4002", 1)
	a := read(t, map[string]string{"127.0.0.1:4001": "FAKE"}, secret)
	if d := Diff(a, read(t, map[string]string{"127.0.0.1:4002": "FAKE"}, elsewhere)); !d.Empty() {
		t.Errorf("the same row from two fakes: %s", d)
	}
	moved := strings.Replace(secret, "353", "354", 1)
	d := Diff(a, read(t, map[string]string{"127.0.0.1:4001": "FAKE"}, moved))
	if d.Fields["gh_secret.days_since_rotation"] != 1 || len(d.Fields) != 1 || len(d.OnlyFirst)+len(d.OnlySecond) != 0 {
		t.Errorf("Diff = %+v, want days_since_rotation alone", d)
	}
	if s := d.String(); !strings.Contains(s, "353 against 354") {
		t.Errorf("the report does not show the two values:\n%s", s)
	}
}
