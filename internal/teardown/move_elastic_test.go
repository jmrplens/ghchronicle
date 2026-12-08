package teardown

import (
	"bufio"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// elasticDocs is an Elasticsearch that holds documents: enough of 9.5 for a
// move to count, clone, read from a point in time and write in bulk.
type elasticDocs struct {
	mu      sync.Mutex
	indices map[string]map[string]map[string]any
	blocked map[string]bool
	q       requests
	// refuseCreate fails every create of a bulk.
	refuseCreate bool
}

func (e *elasticDocs) serve(t *testing.T) *config.ElasticsearchSink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := e.q.note(r)
		e.mu.Lock()
		defer e.mu.Unlock()
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case parts[0] == "_bulk":
			e.bulk(w, body)
		case parts[0] == "_search":
			e.search(w, body)
		case parts[0] == "_pit":
		case e.indices[parts[0]] == nil:
			w.WriteHeader(http.StatusNotFound)
		case len(parts) == 1:
			w.WriteHeader(http.StatusBadRequest)
		case parts[1] == "_count":
			_ = json.NewEncoder(w).Encode(map[string]int{"count": e.count(parts[0], body)})
		case parts[1] == "_block":
			e.blocked[parts[0]] = true
		case parts[1] == "_settings" && strings.Contains(body, `"write":false`):
			delete(e.blocked, parts[0])
		case parts[1] == "_refresh":
		case parts[1] == "_clone" && e.blocked[parts[0]]:
			e.indices[parts[2]] = maps.Clone(e.indices[parts[0]])
		case parts[1] == "_mapping":
			// The index the move asks about, whatever it is called.
			_, _ = io.WriteString(w, `{"ghchronicle-gh_workflow_run":{"mappings":{"properties":{"run_id":{"type":"long"}}}}}`)
		case parts[1] == "_pit":
			_, _ = io.WriteString(w, `{"id":"pit-1"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return &config.ElasticsearchSink{URL: srv.URL, Prefix: "ghchronicle"}
}

// movable is what the script and the exists clauses of a move select.
func movable(doc map[string]any, withID bool) bool {
	at, _ := time.Parse(time.RFC3339Nano, doc["@timestamp"].(string))
	if at.Truncate(time.Millisecond) != at.Truncate(time.Second) {
		return false
	}
	_, has := doc["run_id"]
	return has == withID
}

func (e *elasticDocs) count(index, body string) int {
	if body == "" {
		return len(e.indices[index])
	}
	n := 0
	var byID struct {
		Query struct {
			IDs *struct {
				Values []string `json:"values"`
			} `json:"ids"`
		} `json:"query"`
	}
	if json.Unmarshal([]byte(body), &byID) == nil && byID.Query.IDs != nil {
		for _, id := range byID.Query.IDs.Values {
			if _, held := e.indices[index][id]; held {
				n++
			}
		}
		return n
	}
	for _, doc := range e.indices[index] {
		if movable(doc, !strings.Contains(body, `"must_not"`)) {
			n++
		}
	}
	return n
}

// search answers a page from the point in time, all of it at once.
func (e *elasticDocs) search(w http.ResponseWriter, body string) {
	var asked struct {
		SearchAfter []any `json:"search_after"`
	}
	_ = json.Unmarshal([]byte(body), &asked)
	type hit struct {
		ID     string         `json:"_id"`
		Source map[string]any `json:"_source"`
		Sort   []any          `json:"sort"`
	}
	var hits []hit
	if asked.SearchAfter == nil {
		index := e.indices["ghchronicle-gh_workflow_run"]
		for _, id := range slices.Sorted(maps.Keys(index)) {
			if movable(index[id], true) {
				hits = append(hits, hit{ID: id, Source: index[id], Sort: []any{id}})
			}
		}
	}
	type page struct {
		PitID string `json:"pit_id"`
		Hits  struct {
			Hits []hit `json:"hits"`
		} `json:"hits"`
	}
	answer := page{PitID: "pit-1"}
	answer.Hits.Hits = hits
	if err := json.NewEncoder(w).Encode(answer); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// bulkItem is the answer to one action of a bulk request.
type bulkItem struct {
	ID     string `json:"_id"`
	Status int    `json:"status"`
}

func (e *elasticDocs) bulk(w http.ResponseWriter, body string) {
	var items []map[string]bulkItem
	lines := bufio.NewScanner(strings.NewReader(body))
	for lines.Scan() {
		var action map[string]map[string]string
		_ = json.Unmarshal(lines.Bytes(), &action)
		for op, meta := range action {
			index, id := meta["_index"], meta["_id"]
			status := 200
			switch op {
			case "create":
				lines.Scan()
				var doc map[string]any
				_ = json.Unmarshal(lines.Bytes(), &doc)
				_, exists := e.indices[index][id]
				switch {
				case e.refuseCreate:
					status = 429
				case exists:
					status = 409
				default:
					e.indices[index][id], status = doc, 201
				}
			case "delete":
				if _, exists := e.indices[index][id]; !exists {
					status = 404
				}
				delete(e.indices[index], id)
			}
			items = append(items, map[string]bulkItem{op: {ID: id, Status: status}})
		}
	}
	if err := json.NewEncoder(w).Encode(map[string][]map[string]bulkItem{"items": items}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// TestElasticsearchMovesEachDocumentAfterWritingIt: the index is cloned
// first, each movable document is written at its own instant under the id
// the sink gives it, and only then is the one it came from deleted; a
// document with no id, and every other index, are left as they were.
func TestElasticsearchMovesEachDocumentAfterWritingIt(t *testing.T) {
	t.Parallel()
	es := &elasticDocs{blocked: map[string]bool{}, indices: map[string]map[string]map[string]any{
		"ghchronicle-gh_workflow_run": {
			"a": {"@timestamp": "2026-11-14T10:00:00Z", "measurement": "gh_workflow_run", "workflow": "ci", "run_id": json.Number("19400000001")},
			"b": {"@timestamp": "2026-11-14T10:00:00Z", "measurement": "gh_workflow_run", "workflow": "ci"},
		},
		"ghchronicle-gh_repo": {"c": {"@timestamp": "2026-11-14T10:00:00Z", "stars": json.Number("3")}},
	}}
	store := &elastic{sink: es.serve(t)}
	aside, err := store.Move(t.Context(), runsSpec, clearedAt)
	if err != nil || aside.Name != "ghchronicle-gh_workflow_run-20260929t101010" || aside.ByServer {
		t.Fatalf("Move = %+v, %v", aside, err)
	}
	moved := sink.Within(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), 19400000001)
	id, _ := sink.ElasticsearchDocument(sink.Point{
		Measurement: "gh_workflow_run", Time: moved, Tags: map[string]string{"workflow": "ci"},
		Fields: map[string]any{"run_id": int64(19400000001)},
	})
	index := es.indices["ghchronicle-gh_workflow_run"]
	if _, ok := index[id]; !ok || len(index) != 2 || index["b"] == nil || index["a"] != nil {
		t.Errorf("after the move the index holds %v, want b and the run at its own instant under %s", slices.Collect(maps.Keys(index)), id)
	}
	if len(es.indices[aside.Name]) != 2 || len(es.indices["ghchronicle-gh_repo"]) != 1 {
		t.Errorf("the copy holds %d documents and the other index %d", len(es.indices[aside.Name]), len(es.indices["ghchronicle-gh_repo"]))
	}
	var order []string
	for _, c := range es.q.changes() {
		switch {
		case strings.Contains(c, `"create"`):
			order = append(order, "create")
		case strings.Contains(c, `"delete"`):
			order = append(order, "delete")
		case strings.Contains(c, "_clone/"):
			order = append(order, "clone")
		}
		if strings.Contains(c, "gh_repo") {
			t.Errorf("the move reached another index: %.160s", c)
		}
	}
	if !slices.Equal(order, []string{"clone", "create", "delete"}) {
		t.Errorf("the move cloned, wrote and deleted in the order %v", order)
	}
}

// TestAnElasticsearchMoveThatCannotWriteDeletesNothing: a refused write
// leaves every document where it was, and the copy recorded.
func TestAnElasticsearchMoveThatCannotWriteDeletesNothing(t *testing.T) {
	t.Parallel()
	es := &elasticDocs{blocked: map[string]bool{}, refuseCreate: true, indices: map[string]map[string]map[string]any{
		"ghchronicle-gh_workflow_run": {
			"a": {"@timestamp": "2026-11-14T10:00:00Z", "workflow": "ci", "run_id": json.Number("19400000001")},
		},
	}}
	store := &elastic{sink: es.serve(t)}
	aside, err := store.Move(t.Context(), runsSpec, clearedAt)
	if err == nil || aside.Name == "" {
		t.Fatalf("a move whose writes were refused = %+v, %v", aside, err)
	}
	if es.indices["ghchronicle-gh_workflow_run"]["a"] == nil {
		t.Errorf("a document whose new one was refused was deleted")
	}
	for _, c := range es.q.changes() {
		if strings.Contains(c, `"delete"`) {
			t.Errorf("the move sent a delete after a refused write: %.160s", c)
		}
	}
}
