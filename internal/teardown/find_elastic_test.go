package teardown

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// waitingES is an Elasticsearch holding one index of runs that answers a
// count and a search by GET, its conclusion mapped as text with a keyword
// sub-field as the sink's dynamic mapping makes it, and refuses any
// aggregation, refresh or point in time: a start's question has to be
// answered without one.
func waitingES(t *testing.T, docs map[string]map[string]any) (*config.ElasticsearchSink, *requests) {
	t.Helper()
	q := &requests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := q.note(r)
		path := strings.Trim(r.URL.Path, "/")
		switch {
		case r.Method != http.MethodGet || strings.Contains(body, `"aggs"`):
			w.WriteHeader(http.StatusBadRequest)
		case path == "ghchronicle-gh_workflow_run/_count":
			_, _ = io.WriteString(w, `{"count":`+jsonText(len(matching(docs, body)))+`}`)
		case path == "ghchronicle-gh_workflow_run/_search":
			_ = json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"hits": matching(docs, body)}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"type":"index_not_found_exception"},"status":404}`)
		}
	}))
	t.Cleanup(srv.Close)
	return &config.ElasticsearchSink{URL: srv.URL, Prefix: "ghchronicle"}, q
}

// matching is the documents a query of Waiting matches: a term on the
// conclusion's keyword sub-field, which the text field holds as one token, or
// a terms on run_id.
func matching(docs map[string]map[string]any, body string) []map[string]any {
	type term map[string]string
	var asked struct {
		Query struct {
			Bool struct {
				Should []struct {
					Term term `json:"term"`
				} `json:"should"`
			} `json:"bool"`
			Terms map[string][]any `json:"terms"`
		} `json:"query"`
	}
	_ = json.Unmarshal([]byte(body), &asked)
	hits := []map[string]any{}
	for _, id := range slices.Sorted(maps.Keys(docs)) {
		doc, held := docs[id], false
		for _, s := range asked.Query.Bool.Should {
			for field, v := range s.Term {
				held = held || strings.TrimSuffix(field, ".keyword") == "conclusion" && doc["conclusion"] == v
			}
		}
		for field, vs := range asked.Query.Terms {
			held = slices.ContainsFunc(vs, func(v any) bool { return json.Number(jsonText(v)) == doc[field] })
		}
		if held {
			hits = append(hits, map[string]any{"_id": id, "_source": doc})
		}
	}
	return hits
}

// jsonText is a number as its JSON text: the queries decode as float64.
func jsonText(v any) string { return fmt.Sprint(v) }

// TestAStartsQuestionToElasticsearchWalksNoAttempt: Waiting reads the
// documents waiting for approval, then every document of their runs and of
// no other, and sends nothing but GET: no aggregation, which would walk the
// whole index, no refresh and no point in time. An index that is not there
// is no candidate and no error.
func TestAStartsQuestionToElasticsearchWalksNoAttempt(t *testing.T) {
	t.Parallel()
	es, q := waitingES(t, map[string]map[string]any{
		"wait": {
			"@timestamp": "2026-10-16T09:00:00Z", "run_id": json.Number("101"), "attempt": json.Number("1"),
			"conclusion": "action_required",
		},
		"fail": {
			"@timestamp": "2026-10-17T09:00:00Z", "run_id": json.Number("101"), "attempt": json.Number("1"),
			"conclusion": "failure",
		},
		"other": {
			"@timestamp": "2026-10-17T09:00:00Z", "run_id": json.Number("202"), "attempt": json.Number("1"),
			"conclusion": "success",
		},
	})
	rows, err := (&elastic{sink: es}).Waiting(t.Context(), "gh_workflow_run")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
		if r.Columns["run_id"] != int64(101) {
			t.Errorf("document %s reads run_id %#v", r.ID, r.Columns["run_id"])
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"fail", "wait"}) {
		t.Errorf("Waiting read %v, want both documents of run 101 and none of 202", ids)
	}
	if changed := q.changes(); len(changed) > 0 {
		t.Errorf("a start's question sent %v", changed)
	}
	for _, s := range q.seen {
		if strings.Contains(s, `"aggs"`) || strings.Contains(s, "composite") {
			t.Errorf("a start's question asked for an aggregation: %.160s", s)
		}
	}
	if _, err = (&elastic{sink: es}).Waiting(t.Context(), "gh_workflow_job"); err == nil {
		t.Error("Waiting answered about a measurement no candidate read is written for")
	}
	none, _ := waitingES(t, nil)
	none.Prefix = "elsewhere"
	if rows, err = (&elastic{sink: none}).Waiting(t.Context(), "gh_workflow_run"); err != nil || len(rows) > 0 {
		t.Errorf("an index that is not there = %v, %v", rows, err)
	}
}
