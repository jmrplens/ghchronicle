// Package pointset reads what a collector's file sink wrote as the rows a
// store keeps, and says where two such files disagree, for both end to end
// suites.
//
// A store keys a row by its measurement, its tags and its time, and keeps one
// row per key. So two sweeps that a store could not tell apart write the same
// keys with the same fields, and the comparison is over exactly that: every
// identity, and every field value of each. The containerised suite holds the
// three processes that load its stores to it, and test/e2e holds one binary
// run at two instants to it, which is how a value computed from a clock that
// moved shows up without starting a single store.
package pointset

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

// Identity is what a store keys a row by.
type Identity struct {
	Measurement string
	// Tags are the row's tags, sorted by key and joined, so that an identity
	// can be a map key.
	Tags string
	// Time is the row's instant in UTC, as RFC 3339 with nanoseconds, so
	// that two spellings of one instant are one row.
	Time string
}

func (id Identity) String() string {
	return id.Measurement + "{" + id.Tags + "}@" + id.Time
}

// Set is every row a file holds, with its fields as their JSON text.
type Set map[Identity]map[string]string

// Read indexes the JSON lines of a file sink by identity, after replacing
// each key of replace in every line with its value: a fake's address is in
// some urls, and every process starts a fake of its own.
//
// One identity written twice with the same fields is one row, which is how a
// store keeps it and how the fake answers several windows with one fixture.
// Written twice with different fields is an error: a store would keep
// whichever came last, and which that is is not something to compare.
func Read(path string, replace map[string]string) (Set, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	keys := slices.Sorted(maps.Keys(replace))
	set := Set{}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 0, 1<<16), 1<<26)
	for n := 1; scan.Scan(); n++ {
		line := scan.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		for _, k := range keys {
			line = strings.ReplaceAll(line, k, replace[k])
		}
		id, fields, parseErr := parse(line)
		if parseErr != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, parseErr)
		}
		if seen, twice := set[id]; twice && !maps.Equal(seen, fields) {
			return nil, fmt.Errorf("%s:%d: %s is written twice with different fields, %v and %v",
				path, n, id, seen, fields)
		}
		set[id] = fields
	}
	if err = scan.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return set, nil
}

func parse(line string) (Identity, map[string]string, error) {
	var p struct {
		Measurement string                     `json:"measurement"`
		Tags        map[string]string          `json:"tags"`
		Fields      map[string]json.RawMessage `json:"fields"`
		Time        string                     `json:"time"`
	}
	dec := json.NewDecoder(strings.NewReader(line))
	if err := dec.Decode(&p); err != nil {
		return Identity{}, nil, err
	}
	if p.Measurement == "" {
		return Identity{}, nil, fmt.Errorf("a line with no measurement: %.200s", line)
	}
	at, err := time.Parse(time.RFC3339Nano, p.Time)
	if err != nil {
		return Identity{}, nil, fmt.Errorf("%s has no time a store could key it by: %w", p.Measurement, err)
	}
	tags := make([]string, 0, len(p.Tags))
	for _, k := range slices.Sorted(maps.Keys(p.Tags)) {
		tags = append(tags, k+"="+p.Tags[k])
	}
	fields := make(map[string]string, len(p.Fields))
	for k, v := range p.Fields {
		var compact bytes.Buffer
		if compactErr := json.Compact(&compact, v); compactErr != nil {
			return Identity{}, nil, compactErr
		}
		fields[k] = compact.String()
	}
	return Identity{
		Measurement: p.Measurement,
		Tags:        strings.Join(tags, ","),
		Time:        at.UTC().Format(time.RFC3339Nano),
	}, fields, nil
}

// Measurements is every measurement the set holds a row of.
func (s Set) Measurements() map[string]bool {
	out := map[string]bool{}
	for id := range s {
		out[id.Measurement] = true
	}
	return out
}

// Report is where two sets disagree, each kind of difference counted by what
// it is about, with one example of each.
type Report struct {
	// OnlyFirst and OnlySecond count, per measurement, the identities only
	// one of the two sets holds.
	OnlyFirst, OnlySecond map[string]int
	// Fields counts, per measurement.field, the identities both sets hold
	// whose value of that field differs, a field one of them lacks included.
	Fields map[string]int
	// Example is one instance of each key above, under the key prefixed
	// with "first ", "second " or "field ", for a failure to show.
	Example map[string]string
}

// Empty says the two sets hold the same rows with the same values.
func (r Report) Empty() bool {
	return len(r.OnlyFirst) == 0 && len(r.OnlySecond) == 0 && len(r.Fields) == 0
}

// Diff is where a and b disagree.
func Diff(a, b Set) Report {
	r := Report{OnlyFirst: map[string]int{}, OnlySecond: map[string]int{}, Fields: map[string]int{}, Example: map[string]string{}}
	note := func(counts map[string]int, kind, key, example string) {
		if counts[key] == 0 {
			r.Example[kind+" "+key] = example
		}
		counts[key]++
	}
	for id, fa := range a {
		fb, both := b[id]
		if !both {
			note(r.OnlyFirst, "first", id.Measurement, id.String())
			continue
		}
		for _, k := range slices.Sorted(maps.Keys(union(fa, fb))) {
			va, inA := fa[k]
			vb, inB := fb[k]
			if inA != inB || va != vb {
				note(r.Fields, "field", id.Measurement+"."+k, fmt.Sprintf("%s: %s against %s", id, shown(va, inA), shown(vb, inB)))
			}
		}
	}
	for id := range b {
		if _, both := a[id]; !both {
			note(r.OnlySecond, "second", id.Measurement, id.String())
		}
	}
	return r
}

func union(a, b map[string]string) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func shown(v string, present bool) string {
	if !present {
		return "(absent)"
	}
	return v
}

// String is the report as a failure prints it: one line per kind of
// difference, with its count and an example.
func (r Report) String() string {
	var out []string
	add := func(what, kind string, counts map[string]int) {
		for _, k := range slices.Sorted(maps.Keys(counts)) {
			out = append(out, fmt.Sprintf("%s %s: %d, such as %s", what, k, counts[k], r.Example[kind+" "+k]))
		}
	}
	add("only in the first", "first", r.OnlyFirst)
	add("only in the second", "second", r.OnlySecond)
	add("a different value of", "field", r.Fields)
	return strings.Join(out, "\n")
}
