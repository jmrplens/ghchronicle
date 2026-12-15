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
)

// tablesPath is the file the sinks embed, relative to this package.
const tablesPath = "../sink/tables.json"

// columnSink keeps, for each measurement, the tag keys and each field's kind
// its points carried, the way the stores take them: a field named as a tag of
// its point is the tag's, and a value no sink writes is not a column.
type columnSink struct {
	mu     sync.Mutex
	tables map[string]*sink.Table
	// twice is every field a measurement carried as two kinds, which no
	// declaration can type: the first row would fix one and refuse the other.
	twice map[string]bool
}

func (s *columnSink) Name() string { return "columns" }
func (s *columnSink) Close() error { return nil }

func (s *columnSink) Write(_ context.Context, points []sink.Point) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range points {
		t := s.tables[p.Measurement]
		if t == nil {
			t = &sink.Table{Fields: map[string]string{}}
			s.tables[p.Measurement] = t
		}
		for k := range p.Tags {
			if !slices.Contains(t.Tags, k) {
				t.Tags = append(t.Tags, k)
			}
		}
		for k, v := range p.Fields {
			if _, tag := p.Tags[k]; tag {
				continue
			}
			kind := sink.FieldKind(v)
			if kind == "" {
				continue
			}
			if was, ok := t.Fields[k]; ok && was != kind {
				s.twice[p.Measurement+"."+k] = true
				continue
			}
			t.Fields[k] = kind
		}
	}
	return len(points), nil
}

// unswept is every field a panel of the SQL dashboards reads that the sweep
// of the fake GitHub never writes, since no item of its account is in the
// state the collector writes it in: no key of it was never used or expires,
// no run's head commit carries a message, no code scanning alert of it was
// resolved. A table declared without such a column refuses the panel as the
// missing table did, so each is declared with the kind its collector writes
// (internal/dashboards' TestEveryConditionalColumnIsDeclared holds the
// conditional columns to this file).
var unswept = map[string]map[string]string{
	"gh_key":                      {"days_to_expiry": "int", "never_used": "int"},
	"gh_workflow_run":             {"headline": "string"},
	"gh_code_scanning_alert_item": {"seconds_to_resolve": "int"},
}

// TestEveryTableAStoreIsToldOfIsWhatTheSweepWrites holds tables.json, the
// tables the InfluxDB 3 and PostgreSQL sinks create at start for the
// measurements a store holds no row of yet, to what one sweep of the fake
// GitHub writes through Settle, the folds' counts included, and the fields of
// unswept: a field the file lacks is added by the first row carrying it, but
// one the file types otherwise than the rows would refuse every row of it in
// InfluxDB 3. -update rewrites it.
func TestEveryTableAStoreIsToldOfIsWhatTheSweepWrites(t *testing.T) {
	t.Parallel()
	kept := &columnSink{tables: map[string]*sink.Table{}, twice: map[string]bool{}}
	sweepInto(t, sweptFamilies(), sink.Settle(kept, sink.Moved))
	for _, f := range slices.Sorted(maps.Keys(kept.twice)) {
		t.Errorf("%s is written as two kinds of value, which a store types one way for good", f)
	}
	got := map[string]sink.Table{}
	for m, table := range kept.tables {
		slices.Sort(table.Tags)
		got[m] = *table
	}
	for m, fields := range unswept {
		for f, kind := range fields {
			if _, ok := got[m].Fields[f]; ok {
				t.Errorf("the sweep writes %s.%s now: take it off unswept", m, f)
				continue
			}
			got[m].Fields[f] = kind
		}
	}
	if want := identity(); !reflect.DeepEqual(tagsOf(got), want) {
		t.Errorf("the sweep's tags are not identity.json's: %d measurements against %d", len(got), len(want))
	}
	if *updateIdentity {
		writeTables(t, got)
		return
	}
	declared := sink.Tables()
	for _, m := range slices.Sorted(maps.Keys(got)) {
		if !reflect.DeepEqual(declared[m], got[m]) {
			t.Errorf("%s: tables.json holds %+v, the sweep wrote %+v; run go test ./internal/migrate "+
				"-run TestEveryTableAStoreIsToldOfIsWhatTheSweepWrites -update", m, declared[m], got[m])
		}
	}
	for m := range declared {
		if _, ok := got[m]; !ok {
			t.Errorf("tables.json declares %s, which the sweep did not write", m)
		}
	}
}

// tagsOf is each table's tags, as identity.json spells them.
func tagsOf(tables map[string]sink.Table) map[string][]string {
	out := make(map[string][]string, len(tables))
	for m, t := range tables {
		out[m] = t.Tags
	}
	return out
}

// writeTables writes one measurement a line, as identity.json is written.
func writeTables(t *testing.T, tables map[string]sink.Table) {
	t.Helper()
	var b strings.Builder
	b.WriteString("{\n")
	for i, m := range slices.Sorted(maps.Keys(tables)) {
		name, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		table, err := json.Marshal(tables[m])
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "  %s: %s", name, table)
		if i < len(tables)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	if err := os.WriteFile(tablesPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("tables.json rewritten: %d measurements", len(tables))
}
