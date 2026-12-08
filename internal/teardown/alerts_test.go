package teardown

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// The migration of 2.9.0 clears gh_dependabot_alert_item, whose name begins
// with another measurement's, gh_dependabot_alert, the open counts written
// beside it every sweep. Every way a store is cleared names the one
// measurement, and a copy of one is never read as a copy of the other.

const (
	alertItems  = "gh_dependabot_alert_item"
	alertCounts = "gh_dependabot_alert"
)

// TestClearingTheAlertsLeavesTheirCountsInInfluxDB3: the one table is
// deleted, which InfluxDB renames aside, and the counts' table and the code
// scanning alerts are as they were.
func TestClearingTheAlertsLeavesTheirCountsInInfluxDB3(t *testing.T) {
	t.Parallel()
	q := &requests{}
	tables := []string{alertCounts, alertItems, "gh_code_scanning_alert_item", alertItems + "_x"}
	store := &influx{sink: influx3Tables(t, q, tables...)}
	aside, held, err := store.Clear(t.Context(), alertItems, clearedAt)
	if err != nil || !held || aside.Name != alertItems+"-20260929T101012" || aside.Measurement != alertItems {
		t.Fatalf("Clear = %+v, %v, %v", aside, held, err)
	}
	if got := q.changes(); !slices.Equal(got, []string{"DELETE /api/v3/configure/table?db=github&table=" + alertItems}) {
		t.Errorf("it sent %v, want the one delete", got)
	}
}

// TestClearingTheAlertsLeavesTheirCountsInInfluxDB2: the predicate is the one
// measurement, which a delete in InfluxDB 2 matches exactly.
func TestClearingTheAlertsLeavesTheirCountsInInfluxDB2(t *testing.T) {
	t.Parallel()
	q := &requests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q.note(r)
		switch r.URL.Path {
		case "/ping":
			w.Header().Set("X-Influxdb-Version", "v2.7.12")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	store := &influx{sink: &config.InfluxSink{URL: srv.URL, Token: "tok", Org: "o", Bucket: "github"}}
	if _, held, err := store.Clear(t.Context(), alertItems, clearedAt); err != nil || !held {
		t.Fatalf("Clear = %v, %v", held, err)
	}
	want := `POST /api/v2/delete?bucket=github&org=o {"start":"1677-09-21T00:12:43.145224194Z",` +
		`"stop":"2262-04-11T23:47:16.854775806Z","predicate":"_measurement=\"` + alertItems + `\""}`
	if got := q.changes(); !slices.Equal(got, []string{want}) {
		t.Errorf("it sent %v, want %s", got, want)
	}
}

// TestClearingTheAlertsLeavesTheirCountsInElasticsearch: the one index is
// blocked, cloned and deleted, by name, and the counts' index, the code
// scanning alerts and another prefix's alerts hold what they held.
func TestClearingTheAlertsLeavesTheirCountsInElasticsearch(t *testing.T) {
	t.Parallel()
	q := &requests{}
	es := &elasticIndices{docs: map[string]int{
		"ghchronicle-" + alertItems: 462, "ghchronicle-" + alertCounts: 30,
		"ghchronicle-gh_code_scanning_alert_item": 1639, "other-" + alertItems: 5,
	}, blocked: map[string]bool{}}
	store := &elastic{sink: es.serve(t, q)}
	aside, held, err := store.Clear(t.Context(), alertItems, clearedAt)
	if err != nil || !held {
		t.Fatalf("Clear = %+v, %v, %v", aside, held, err)
	}
	clone := "ghchronicle-" + alertItems + "-20260929t101010"
	want := []string{
		"PUT /ghchronicle-" + alertItems + "/_block/write",
		"POST /ghchronicle-" + alertItems + "/_refresh",
		"POST /ghchronicle-" + alertItems + "/_clone/" + clone,
		"DELETE /ghchronicle-" + alertItems,
	}
	if got := q.changes(); !slices.Equal(got, want) {
		t.Errorf("it sent %v, want %v", got, want)
	}
	if es.docs[clone] != 462 || es.docs["ghchronicle-"+alertCounts] != 30 ||
		es.docs["ghchronicle-gh_code_scanning_alert_item"] != 1639 || es.docs["other-"+alertItems] != 5 || len(es.docs) != 4 {
		t.Errorf("indices after = %v", es.docs)
	}
	asides, err := store.Asides(t.Context(), []string{alertCounts})
	if err != nil || len(asides) != 0 {
		t.Errorf("the alerts' clone is read as the counts' own: %+v, %v", asides, err)
	}
}

// TestACopyOfTheAlertsIsNotACopyOfTheirCounts, by name alone, which is how
// the purge finds what it may delete.
func TestACopyOfTheAlertsIsNotACopyOfTheirCounts(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		alertItems + "-20260929T101010":  alertItems,
		alertCounts + "-20260929T101010": alertCounts,
		alertItems + "-20260929t101010":  alertItems,
	} {
		a, ok := asideOf(name, []string{alertCounts, alertItems})
		if !ok || a.Measurement != want {
			t.Errorf("%s read as %+v, %v, want a copy of %s", name, a, ok, want)
		}
	}
	if _, ok := asideOf(alertItems+"-20260929T101010", []string{alertCounts}); ok {
		t.Error("a copy of the alerts is read as one of the counts")
	}
}
