package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// instantsPath is the golden file of which measurements give each item an
// instant of its own, and the field the instant is taken from.
const instantsPath = "testdata/instants.json"

// ownSink keeps, for each measurement whose points carry Own, the fields
// whose value is Own on every one of them, and every point whose Own is not
// the id a move reads from its fields.
type ownSink struct {
	mu     sync.Mutex
	fields map[string]map[string]bool
	wrong  []string
}

func (s *ownSink) Name() string { return "own" }
func (s *ownSink) Close() error { return nil }

func (s *ownSink) Write(_ context.Context, points []sink.Point) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range points {
		if p.Own == 0 {
			continue
		}
		s.keepEqual(p)
		for _, m := range Registry {
			if m.Kind == Instant && m.Measurement == p.Measurement {
				s.check(m, p)
			}
		}
	}
	return len(points), nil
}

// keepEqual narrows the fields kept of p's measurement to those equal to its
// Own.
func (s *ownSink) keepEqual(p sink.Point) {
	equal := map[string]bool{}
	for k, v := range p.Fields {
		if n, ok := v.(int64); ok && n == p.Own {
			equal[k] = true
		}
	}
	held, seen := s.fields[p.Measurement]
	if !seen {
		s.fields[p.Measurement] = equal
		return
	}
	for k := range held {
		if !equal[k] {
			delete(held, k)
		}
	}
}

// check notes a point whose Own is not the id the move of m reads from it,
// or, for a row written before the id field existed, from its url.
func (s *ownSink) check(m Migration, p sink.Point) {
	if id, ok := teardown.IDOf(m.spec(nil), p.Fields); !ok || id != p.Own {
		s.wrong = append(s.wrong, fmt.Sprintf("%s at %s: Own %d, a move reads %d", p.Measurement, p.Time, p.Own, id))
	}
	if m.MovedFrom == "" {
		return
	}
	older := map[string]any{m.MovedFrom: p.Fields[m.MovedFrom]}
	if id, ok := teardown.IDOf(m.spec(nil), older); !ok || id != p.Own {
		s.wrong = append(s.wrong, fmt.Sprintf("%s at %s: Own %d, a move reads %d from its %s",
			p.Measurement, p.Time, p.Own, id, m.MovedFrom))
	}
}

// TestAnInstantIsTheItemsOwn pins the collector and the move to one id: a
// sweep of the fake GitHub writes Own on the measurements of an Instant entry
// alone, equal to the field the entry moves by, and to the id at the end of
// the url for a row older than that field. A measurement that starts or stops
// carrying Own, or takes it from another field, changes where its rows are
// dated in every moved store, and fails here until the registry says how its
// stored rows are moved.
func TestAnInstantIsTheItemsOwn(t *testing.T) {
	t.Parallel()
	kept := sweepInto(t, sweptFamilies(), &ownSink{fields: map[string]map[string]bool{}})
	for _, w := range kept.wrong {
		t.Error(w)
	}
	got := map[string]string{}
	for m, fields := range kept.fields {
		got[m] = strings.Join(slices.Sorted(maps.Keys(fields)), ",")
	}
	moved := map[string]string{}
	for _, m := range Registry {
		if m.Kind == Instant {
			moved[m.Measurement] = m.Moved
		}
	}
	for m, fields := range got {
		if moved[m] != fields {
			t.Errorf("%s carries Own equal to %s, and the registry moves it by %q", m, fields, moved[m])
		}
	}
	for m := range moved {
		if _, ok := got[m]; !ok {
			t.Errorf("the registry moves %s, and the sweep wrote none of its points with an instant of its own", m)
		}
	}
	if *updateIdentity {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(instantsPath, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	var want map[string]string
	b, err := os.ReadFile(instantsPath)
	if err != nil {
		t.Fatalf("%s: %v; run go test ./internal/migrate -run TestAnInstantIsTheItemsOwn -update", instantsPath, err)
	}
	if err = json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the measurements given an instant of their own are %v, and %s says %v", got, instantsPath, want)
	}
}
