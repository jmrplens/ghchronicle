package dashboards

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestEventsByTypeDrawsEachTypeAsASliceOfItsOwn is "Events by type" in the
// 2.6.1 review: every slice the same green in all five stores, and every
// slice named "Events" in Graphite and Elasticsearch. The query answers a row
// per type, and a pie of rows is one field, which the palette colors once,
// and names each row by the field's display name wherever a rename gave it
// one. So in every store the last transformation makes each row a field of
// its own, named by the type and valued by the count, out of the two columns
// the store's query or renames call Type and Events.
func TestEventsByTypeDrawsEachTypeAsASliceOfItsOwn(t *testing.T) {
	t.Parallel()
	for _, store := range AllStores() {
		p := mustPanel(t, rendered(t, store.Name), "Events by type")
		tfs, _ := p["transformations"].([]any)
		if len(tfs) == 0 {
			t.Errorf("%s: Events by type has no transformation, so its rows are one field", store.Name)
			continue
		}
		last, _ := tfs[len(tfs)-1].(map[string]any)
		options, _ := last["options"].(map[string]any)
		mappings, _ := options["mappings"].([]any)
		roles := map[string]string{}
		for _, raw := range mappings {
			m, _ := raw.(map[string]any)
			name, _ := m["fieldName"].(string)
			handler, _ := m["handlerKey"].(string)
			roles[handler] = name
		}
		if last["id"] != "rowsToFields" || roles["field.name"] != "Type" || roles["field.value"] != "Events" {
			t.Errorf("%s: Events by type ends with %v, want each row made a field named by "+
				"Type and valued by Events", store.Name, last)
			continue
		}
		names := drawnNames(p)
		for _, column := range []string{"Type", "Events"} {
			if !names[column] {
				t.Errorf("%s: the slices are made of a %s column the query does not draw: it draws %v",
					store.Name, column, slices.Sorted(keysOf(names)))
			}
		}
	}
}

// TestEventsByTypeFoldsTheRestIntoOtherWhereAStoreCan holds "Events by type"
// to its description, which says the eight busiest types are named and the
// rest are one slice called other. The SQL stores folded and the other three
// drew every type there was: the 2.6.2 review found Graphite and
// Elasticsearch listing each, and Prometheus did the same. Graphite and
// Prometheus now fold as the SQL does, and Elasticsearch, which cannot, says
// so in its own description.
func TestEventsByTypeFoldsTheRestIntoOtherWhereAStoreCan(t *testing.T) {
	t.Parallel()
	for _, store := range AllStores() {
		p := mustPanel(t, rendered(t, store.Name), "Events by type")
		text := queriesOf(p)
		var want []string
		switch store.Name {
		case "influxdb", "postgres":
			want = []string{fmt.Sprintf("WHEN rn <= %d THEN", topSeriesKept), "'other'"}
		case "prometheus":
			want = []string{fmt.Sprintf("topk(%d, (sum by (type)", topSeriesKept), `"type", "other"`}
		case "graphite":
			want = []string{fmt.Sprintf("limit(sortByTotal(sortByName(groupByNode(%s, -2, \"sum\"))), %d)",
				gp("gh_event", "events"), topSeriesKept), `"other")`}
		case "elasticsearch":
			if desc, _ := p["description"].(string); !strings.Contains(desc, esNoOther) {
				t.Errorf("elasticsearch draws every type and its description does not say so: %q", desc)
			}
			continue
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: Events by type lacks %s, so it does not fold the types past the "+
					"busiest %d into other as its description says:\n%s", store.Name, w, topSeriesKept, text)
			}
		}
	}
}

// TestEventsByTypeWritesASmallShareAsOne: the legend writes each share with
// the field's decimals, none unless set, and production's `other` of 22 events
// in 7,329 over thirty days read "other 0%" on 2026-12-09, a slice that is
// not empty. Every store's pie carries one decimal, so it reads 0.3%.
func TestEventsByTypeWritesASmallShareAsOne(t *testing.T) {
	t.Parallel()
	for _, store := range AllStores() {
		p := mustPanel(t, rendered(t, store.Name), "Events by type")
		if got := defaultsOf(t, p)["decimals"]; got != 1 {
			t.Errorf("%s: the pie's shares are written with %v decimals, so a share under half a "+
				"per cent reads 0%%", store.Name, got)
		}
	}
}
