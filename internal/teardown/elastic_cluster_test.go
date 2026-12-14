package teardown

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// esCluster is an Elasticsearch 9.5 held in memory, answering what the
// Finder and the Pruner of Elasticsearch send as the cluster of the
// containerised suite answers it: documents mapped dynamically (a string as
// text with a keyword sub-field, a whole number as long, @timestamp as a date
// kept to the millisecond) unless an index is given a mapping of its own, the
// query clauses those requests are made of, composite aggregations paged by
// after_key, plain searches up to the result window, points in time that keep
// what the index held when they were opened and are paged by search_after,
// bulk requests answered item by item, write blocks and clones. What it does
// not understand it answers 400, so that a request this package starts to
// send unread here fails a test rather than passing as an empty answer.
type esCluster struct {
	mu      sync.Mutex
	indices map[string]*esIndex
	pits    map[string]esPit
	pitN    int
	q       requests
	// refuse answers a request with a status of its own, 0 to serve it, as
	// a role without the privilege, or a cluster that allows no script,
	// answers it.
	refuse func(method, path, body string) int
	// item answers one action of a bulk with a status, an error type and a
	// reason of its own, 0 to carry it out.
	item func(op, id string) (status int, kind, reason string)
	// afterRefresh runs after an index is refreshed, as a sink writing
	// beside a migration would.
	afterRefresh func(index string, docs map[string]map[string]any)
	// pitWithoutID answers a point in time with no id, as a proxy that
	// keeps the status and drops the body would.
	pitWithoutID bool
	// pitUsed is the id of every point in time a search named, in order,
	// and pitClosed every one closed.
	pitUsed, pitClosed []string
}

// esIndex is one index: its documents by _id, the mapping of each top-level
// field, and whether a write block is on.
type esIndex struct {
	docs    map[string]map[string]any
	mapping map[string]esMapped
	blocked bool
}

// esMapped is one field's mapping.
type esMapped struct {
	Type string
	// Keyword is a keyword sub-field, which dynamic mapping gives a string.
	Keyword bool
}

// esPit is what a point in time sees: the index's documents when it was
// opened.
type esPit struct {
	index string
	docs  map[string]map[string]any
}

func newESCluster() *esCluster {
	return &esCluster{indices: map[string]*esIndex{}, pits: map[string]esPit{}}
}

// serve starts the cluster and is the sink configuration that names it.
func (c *esCluster) serve(t *testing.T) *config.ElasticsearchSink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(c.handle))
	t.Cleanup(srv.Close)
	return &config.ElasticsearchSink{URL: srv.URL, Prefix: "ghchronicle"}
}

// put writes points as the sink does: the document and the _id
// sink.ElasticsearchDocument gives each, read back the way Elasticsearch
// keeps a source, numbers as written. A field a document brings is mapped
// dynamically unless the index already maps it.
func (c *esCluster) put(t *testing.T, index string, points ...sink.Point) []string {
	t.Helper()
	ids := make([]string, 0, len(points))
	for _, p := range points {
		id, doc := sink.ElasticsearchDocument(p)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		c.putRaw(t, index, id, string(raw))
		ids = append(ids, id)
	}
	return ids
}

// putRaw writes one document's source as given, under the _id given.
func (c *esCluster) putRaw(t *testing.T, index, id, source string) {
	t.Helper()
	doc, err := esDecode([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(index, id, doc)
}

// mapped gives an index a mapping of its own before any document, as an
// index template does.
func (c *esCluster) mapped(index string, fields map[string]esMapped) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.indices[index] = &esIndex{docs: map[string]map[string]any{}, mapping: maps.Clone(fields)}
}

// docs is a copy of what an index holds, nil when there is no such index.
func (c *esCluster) docs(index string) map[string]map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.indices[index] == nil {
		return nil
	}
	return maps.Clone(c.indices[index].docs)
}

func (c *esCluster) store(index, id string, doc map[string]any) {
	idx := c.indices[index]
	if idx == nil {
		idx = &esIndex{docs: map[string]map[string]any{}, mapping: map[string]esMapped{}}
		c.indices[index] = idx
	}
	for name, v := range doc {
		if _, known := idx.mapping[name]; known || v == nil {
			continue
		}
		switch typed := v.(type) {
		case json.Number:
			if strings.ContainsAny(typed.String(), ".eE") {
				idx.mapping[name] = esMapped{Type: "float"}
			} else {
				idx.mapping[name] = esMapped{Type: "long"}
			}
		case bool:
			idx.mapping[name] = esMapped{Type: "boolean"}
		case string:
			if name == esTime {
				idx.mapping[name] = esMapped{Type: "date"}
			} else {
				idx.mapping[name] = esMapped{Type: "text", Keyword: true}
			}
		}
	}
	idx.docs[id] = doc
}

func esDecode(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	return out, dec.Decode(&out)
}

// esFail answers an error the way Elasticsearch does.
func esFail(w http.ResponseWriter, status int, kind, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"error":  map[string]any{"root_cause": []any{map[string]string{"type": kind, "reason": reason}}, "type": kind, "reason": reason},
		"status": status,
	}); err != nil {
		panic(err)
	}
}

func esAnswer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *esCluster) handle(w http.ResponseWriter, r *http.Request) {
	body := c.q.note(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	path := strings.Trim(r.URL.Path, "/")
	if c.refuse != nil {
		if status := c.refuse(r.Method, path, body); status != 0 {
			esFail(w, status, "security_exception", "action ["+path+"] is unauthorized for user [ghchronicle]")
			return
		}
	}
	switch r.Method + " " + path {
	case "POST _bulk":
		c.bulk(w, body)
		return
	case "POST _search":
		c.pitSearch(w, body)
		return
	case "DELETE _pit":
		var closing struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(body), &closing)
		c.pitClosed = append(c.pitClosed, closing.ID)
		esAnswer(w, map[string]any{"succeeded": true, "num_freed": 1})
		return
	}
	parts := strings.Split(path, "/")
	idx := c.indices[parts[0]]
	if idx == nil {
		esFail(w, http.StatusNotFound, "index_not_found_exception", "no such index ["+parts[0]+"]")
		return
	}
	c.indexed(w, r, parts, idx, body)
}

// indexed answers a request to one index that is there.
func (c *esCluster) indexed(w http.ResponseWriter, r *http.Request, parts []string, idx *esIndex, body string) {
	op := ""
	if len(parts) > 1 {
		op = parts[1]
	}
	switch r.Method + " " + op {
	case "DELETE ":
		delete(c.indices, parts[0])
		esAnswer(w, map[string]bool{"acknowledged": true})
	case "POST _refresh":
		if c.afterRefresh != nil {
			c.afterRefresh(parts[0], idx.docs)
		}
		esAnswer(w, map[string]any{"_shards": map[string]int{"total": 1, "successful": 1, "failed": 0}})
	case "GET _count":
		c.count(w, idx, body)
	case "GET _search":
		c.search(w, parts[0], idx, body)
	case "GET _mapping":
		esMappingOf(w, parts, idx)
	case "POST _pit":
		c.openPIT(w, r, parts[0], idx)
	case "PUT _block":
		idx.blocked = true
		esAnswer(w, map[string]any{"acknowledged": true, "shards_acknowledged": true})
	case "PUT _settings":
		if strings.Contains(body, `"write":false`) {
			idx.blocked = false
		}
		esAnswer(w, map[string]bool{"acknowledged": true})
	case "POST _clone":
		c.clone(w, parts, idx)
	default:
		esFail(w, http.StatusBadRequest, "illegal_argument_exception", "unread here: "+r.Method+" "+strings.Join(parts, "/"))
	}
}

// esMappingOf answers _mapping, and _mapping/field/<names> with the names
// the index maps.
func esMappingOf(w http.ResponseWriter, parts []string, idx *esIndex) {
	props := esProperties(idx.mapping)
	if len(parts) == 2 {
		esAnswer(w, map[string]any{parts[0]: map[string]any{"mappings": map[string]any{"properties": props}}})
		return
	}
	fields := map[string]any{}
	for name := range strings.SplitSeq(parts[len(parts)-1], ",") {
		if p, ok := props[name]; ok {
			fields[name] = map[string]any{"full_name": name, "mapping": map[string]any{name: p}}
		}
	}
	esAnswer(w, map[string]any{parts[0]: map[string]any{"mappings": fields}})
}

// openPIT opens a point in time on what the index holds now.
func (c *esCluster) openPIT(w http.ResponseWriter, r *http.Request, index string, idx *esIndex) {
	if r.URL.Query().Get("keep_alive") == "" {
		esFail(w, http.StatusBadRequest, "action_request_validation_exception", "[keep_alive] is required")
		return
	}
	if c.pitWithoutID {
		esAnswer(w, map[string]string{})
		return
	}
	c.pitN++
	id := "pit-" + strconv.Itoa(c.pitN)
	c.pits[id] = esPit{index: index, docs: maps.Clone(idx.docs)}
	esAnswer(w, map[string]string{"id": id})
}

// clone copies a write blocked index under a name no index has, block and
// all, as 9.5.3 does.
func (c *esCluster) clone(w http.ResponseWriter, parts []string, idx *esIndex) {
	target := parts[len(parts)-1]
	switch {
	case !idx.blocked:
		esFail(w, http.StatusBadRequest, "illegal_state_exception",
			"index "+parts[0]+" must block write operations to resize index. use \"index.blocks.write=true\"")
	case c.indices[target] != nil:
		esFail(w, http.StatusBadRequest, "resource_already_exists_exception", "index ["+target+"] already exists")
	default:
		c.indices[target] = &esIndex{docs: maps.Clone(idx.docs), mapping: maps.Clone(idx.mapping), blocked: true}
		esAnswer(w, map[string]any{"acknowledged": true, "shards_acknowledged": true, "index": target})
	}
}

// esProperties is a mapping as _mapping answers it.
func esProperties(mapping map[string]esMapped) map[string]any {
	out := map[string]any{}
	for name, m := range mapping {
		p := map[string]any{"type": m.Type}
		if m.Keyword {
			p["fields"] = map[string]any{"keyword": map[string]any{"type": "keyword", "ignore_above": 256}}
		}
		out[name] = p
	}
	return out
}

// esQueryError is a query the cluster refuses, with the status it answers.
type esQueryError struct {
	status       int
	kind, reason string
}

func (e *esQueryError) Error() string { return e.reason }

func (c *esCluster) count(w http.ResponseWriter, idx *esIndex, body string) {
	var asked struct {
		Query map[string]any `json:"query"`
	}
	if body != "" {
		dec := json.NewDecoder(strings.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&asked); err != nil {
			esFail(w, http.StatusBadRequest, "parsing_exception", err.Error())
			return
		}
	}
	ids, err := matchAll(idx.mapping, idx.docs, asked.Query)
	if err != nil {
		esRefuse(w, err)
		return
	}
	esAnswer(w, map[string]any{"count": len(ids), "_shards": map[string]int{"total": 1, "successful": 1}})
}

func esRefuse(w http.ResponseWriter, err error) {
	if q, ok := errors.AsType[*esQueryError](err); ok {
		esFail(w, q.status, q.kind, q.reason)
		return
	}
	esFail(w, http.StatusBadRequest, "parsing_exception", err.Error())
}

// esMaxWindow is index.max_result_window's default.
const esMaxWindow = 10000

// esSearch is the part of a search body the cluster reads.
type esSearch struct {
	Size        *int                 `json:"size"`
	Query       map[string]any       `json:"query"`
	Sort        []map[string]any     `json:"sort"`
	SearchAfter []json.Number        `json:"search_after"`
	PIT         *struct{ ID string } `json:"pit"`
	Aggs        map[string]struct {
		Composite *struct {
			Size    int                                    `json:"size"`
			Sources []map[string]map[string]map[string]any `json:"sources"`
			After   map[string]any                         `json:"after"`
		} `json:"composite"`
		Aggs map[string]map[string]any `json:"aggs"`
	} `json:"aggs"`
}

func decodeSearch(body string) (esSearch, error) {
	var s esSearch
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	return s, dec.Decode(&s)
}

// search answers a search of one index: a composite aggregation, or the
// documents a query matches sorted by @timestamp, up to the result window.
func (c *esCluster) search(w http.ResponseWriter, index string, idx *esIndex, body string) {
	s, err := decodeSearch(body)
	if err != nil {
		esFail(w, http.StatusBadRequest, "parsing_exception", err.Error())
		return
	}
	if b, ok := s.Aggs["b"]; ok && b.Composite != nil {
		c.composite(w, idx, s)
		return
	}
	if len(s.Aggs) > 0 {
		esFail(w, http.StatusBadRequest, "illegal_argument_exception", "unread aggregation")
		return
	}
	size := 10
	if s.Size != nil {
		size = *s.Size
	}
	if size > esMaxWindow {
		esFail(w, http.StatusBadRequest, "illegal_argument_exception",
			"Result window is too large, from + size must be less than or equal to: [10000]")
		return
	}
	ids, err := matchAll(idx.mapping, idx.docs, s.Query)
	if err != nil {
		esRefuse(w, err)
		return
	}
	ids = sortedByTime(idx.docs, ids)
	hits := []any{}
	for _, id := range ids[:min(size, len(ids))] {
		hits = append(hits, map[string]any{
			"_index": index, "_id": id, "_score": nil, "_source": idx.docs[id],
			"sort": []any{esMillis(idx.docs[id][esTime])},
		})
	}
	esAnswer(w, map[string]any{"hits": map[string]any{
		"total": map[string]any{"value": len(ids), "relation": "eq"}, "hits": hits,
	}})
}

// pitSearch answers a page of a point in time, sorted by @timestamp and then
// by _shard_doc, the document's place in what the point in time holds, after
// the sort values search_after names. Each answer names the point in time by
// an id of its own, which the next page has to send.
func (c *esCluster) pitSearch(w http.ResponseWriter, body string) {
	s, err := decodeSearch(body)
	if err != nil {
		esFail(w, http.StatusBadRequest, "parsing_exception", err.Error())
		return
	}
	if s.PIT == nil {
		esFail(w, http.StatusBadRequest, "illegal_argument_exception", "a search of no index needs a point in time")
		return
	}
	c.pitUsed = append(c.pitUsed, s.PIT.ID)
	pit, ok := c.pits[s.PIT.ID]
	if !ok {
		esFail(w, http.StatusNotFound, "search_context_missing_exception", "No search context found for id ["+s.PIT.ID+"]")
		return
	}
	idx := c.indices[pit.index]
	if idx == nil {
		esFail(w, http.StatusNotFound, "index_not_found_exception", "no such index ["+pit.index+"]")
		return
	}
	ids, err := matchAll(idx.mapping, pit.docs, s.Query)
	if err != nil {
		esRefuse(w, err)
		return
	}
	shard := slices.Sorted(maps.Keys(pit.docs))
	place := func(id string) int64 { n, _ := slices.BinarySearch(shard, id); return int64(n) }
	ids = sortedByTime(pit.docs, ids)
	if len(s.SearchAfter) == 2 {
		at, _ := s.SearchAfter[0].Int64()
		doc, _ := s.SearchAfter[1].Int64()
		ids = slices.DeleteFunc(ids, func(id string) bool {
			ms := esMillis(pit.docs[id][esTime])
			return ms < at || ms == at && place(id) <= doc
		})
	}
	size := 10
	if s.Size != nil {
		size = *s.Size
	}
	hits := []any{}
	for _, id := range ids[:min(size, len(ids))] {
		hits = append(hits, map[string]any{
			"_index": pit.index, "_id": id, "_score": nil, "_source": pit.docs[id],
			"sort": []any{esMillis(pit.docs[id][esTime]), place(id)},
		})
	}
	next := s.PIT.ID + "+"
	c.pits[next] = pit
	esAnswer(w, map[string]any{"pit_id": next, "hits": map[string]any{"hits": hits}})
}

// sortedByTime orders ids by @timestamp, then by _id.
func sortedByTime(docs map[string]map[string]any, ids []string) []string {
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(esMillis(docs[a][esTime]), esMillis(docs[b][esTime])), strings.Compare(a, b))
	})
	return ids
}

// esMillis is a date as the date field keeps it: milliseconds since the
// epoch, anything finer dropped.
func esMillis(v any) int64 {
	switch d := v.(type) {
	case string:
		at, err := time.Parse(time.RFC3339Nano, d)
		if err != nil {
			return 0
		}
		return at.UnixMilli()
	case json.Number:
		n, _ := d.Int64()
		return n
	}
	return 0
}

// esSource is one source of a composite aggregation: the key's name and the
// field it is read from.
type esSource struct{ name, field string }

// compositeSources reads the sources of a composite aggregation, refusing a
// text field as Elasticsearch does, which keeps no field data for one.
func compositeSources(idx *esIndex, asked []map[string]map[string]map[string]any) ([]esSource, error) {
	var out []esSource
	for _, src := range asked {
		for name, kind := range src {
			terms, ok := kind["terms"]
			if !ok || terms["missing_bucket"] != true {
				return nil, &esQueryError{
					http.StatusBadRequest, "illegal_argument_exception",
					"every source here is a terms source that keeps a missing bucket",
				}
			}
			field, _ := terms["field"].(string)
			if idx.mapping[field].Type == "text" {
				return nil, &esQueryError{
					http.StatusBadRequest, "illegal_argument_exception",
					"Fielddata is disabled on [" + field + "] in [index]. Text fields are not supported for " +
						"operations that require per-document field data like aggregations and sorting",
				}
			}
			out = append(out, esSource{name, field})
		}
	}
	return out, nil
}

// esGroups is the documents of a composite aggregation by key, and each key
// in ascending order.
type esGroups struct {
	ids   map[string][]string
	keys  map[string][]any
	order []string
}

// groupBy groups documents by the values of the sources, a missing value as
// null, and orders the keys after the key named, if one is.
func groupBy(idx *esIndex, ids []string, sources []esSource, after map[string]any) (esGroups, error) {
	g := esGroups{ids: map[string][]string{}, keys: map[string][]any{}}
	for _, id := range ids {
		key := make([]any, len(sources))
		for n, src := range sources {
			key[n], _ = fieldValue(idx.mapping, idx.docs[id], src.field)
		}
		named, err := json.Marshal(key)
		if err != nil {
			return g, err
		}
		g.ids[string(named)] = append(g.ids[string(named)], id)
		g.keys[string(named)] = key
	}
	compare := func(a, b []any) int {
		for n := range a {
			if c := compareKey(a[n], b[n]); c != 0 {
				return c
			}
		}
		return 0
	}
	g.order = slices.SortedFunc(maps.Keys(g.keys), func(a, b string) int { return compare(g.keys[a], g.keys[b]) })
	if after != nil {
		from := make([]any, len(sources))
		for n, src := range sources {
			from[n] = after[src.name]
		}
		g.order = slices.DeleteFunc(g.order, func(k string) bool { return compare(g.keys[k], from) <= 0 })
	}
	return g, nil
}

// composite answers one page of a composite aggregation named b, with the
// min, max and filter sub-aggregations a Finder asks for, and the page's last
// key as after_key when it holds any bucket.
func (c *esCluster) composite(w http.ResponseWriter, idx *esIndex, s esSearch) {
	b := s.Aggs["b"]
	ids, err := matchAll(idx.mapping, idx.docs, s.Query)
	if err != nil {
		esRefuse(w, err)
		return
	}
	sources, err := compositeSources(idx, b.Composite.Sources)
	if err != nil {
		esRefuse(w, err)
		return
	}
	g, err := groupBy(idx, ids, sources, b.Composite.After)
	if err != nil {
		esRefuse(w, err)
		return
	}
	buckets := []any{}
	var last map[string]any
	for _, k := range g.order[:min(b.Composite.Size, len(g.order))] {
		key := map[string]any{}
		for n, src := range sources {
			key[src.name] = g.keys[k][n]
		}
		bucket := map[string]any{"key": key, "doc_count": len(g.ids[k])}
		for name, sub := range b.Aggs {
			if bucket[name], err = subAggregation(idx, g.ids[k], sub); err != nil {
				esRefuse(w, err)
				return
			}
		}
		buckets = append(buckets, bucket)
		last = key
	}
	agg := map[string]any{"buckets": buckets}
	if last != nil {
		agg["after_key"] = last
	}
	esAnswer(w, map[string]any{"aggregations": map[string]any{"b": agg}})
}

func subAggregation(idx *esIndex, ids []string, sub map[string]any) (any, error) {
	for kind, spec := range sub {
		asked, _ := spec.(map[string]any)
		switch kind {
		case "min", "max":
			field, _ := asked["field"].(string)
			return extreme(idx, ids, field, kind == "min"), nil
		case "filter":
			n := 0
			for _, id := range ids {
				held, err := matches(idx.mapping, idx.docs[id], id, asked)
				if err != nil {
					return nil, err
				}
				if held {
					n++
				}
			}
			return map[string]any{"doc_count": n}, nil
		}
	}
	return nil, &esQueryError{http.StatusBadRequest, "illegal_argument_exception", "unread sub-aggregation"}
}

// extreme is a min or a max aggregation of a date as Elasticsearch answers
// one: the milliseconds as a double, and the date written out.
func extreme(idx *esIndex, ids []string, field string, lowest bool) map[string]any {
	var out *int64
	for _, id := range ids {
		ms := esMillis(idx.docs[id][field])
		if out == nil || (ms < *out) == lowest && ms != *out {
			out = &ms
		}
	}
	if out == nil {
		return map[string]any{"value": nil}
	}
	return map[string]any{
		"value": float64(*out), "value_as_string": time.UnixMilli(*out).UTC().Format("2006-01-02T15:04:05.000Z"),
	}
}

// compareKey orders two values of a composite key as Elasticsearch does in
// ascending order: a missing value first, then numbers or strings.
func compareKey(a, b any) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	if x, ok := numberOf(a); ok {
		if y, isNumber := numberOf(b); isNumber {
			return cmp.Compare(x, y)
		}
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

// fieldValue is what a field holds as a term query, an aggregation or exists
// reads it: through the keyword sub-field when the name ends in .keyword and
// the mapping has one, and not at all when it does not.
func fieldValue(mapping map[string]esMapped, doc map[string]any, field string) (any, bool) {
	if base, sub := strings.CutSuffix(field, ".keyword"); sub {
		if !mapping[base].Keyword {
			return nil, false
		}
		field = base
	}
	v, ok := doc[field]
	return v, ok && v != nil
}

func matchAll(mapping map[string]esMapped, docs map[string]map[string]any, query map[string]any) ([]string, error) {
	var out []string
	for id, doc := range docs {
		held, err := matches(mapping, doc, id, query)
		if err != nil {
			return nil, err
		}
		if held {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// esClause evaluates one kind of query clause against one document.
type esClause func(e esEval, spec map[string]any) (bool, error)

// esEval is a document as a query reads it.
type esEval struct {
	mapping map[string]esMapped
	doc     map[string]any
	id      string
}

// esClauses is every query clause this package sends.
var esClauses map[string]esClause

func init() {
	esClauses = map[string]esClause{
		"match_all": func(esEval, map[string]any) (bool, error) { return true, nil },
		"exists": func(e esEval, spec map[string]any) (bool, error) {
			field, _ := spec["field"].(string)
			_, ok := fieldValue(e.mapping, e.doc, field)
			return ok, nil
		},
		"ids": func(e esEval, spec map[string]any) (bool, error) {
			values, _ := spec["values"].([]any)
			return slices.Contains(values, any(e.id)), nil
		},
		"term": func(e esEval, spec map[string]any) (bool, error) {
			for field, want := range spec {
				return termHolds(e.mapping, e.doc, field, want), nil
			}
			return false, nil
		},
		"terms": func(e esEval, spec map[string]any) (bool, error) {
			for field, list := range spec {
				values, _ := list.([]any)
				return slices.ContainsFunc(values, func(v any) bool { return termHolds(e.mapping, e.doc, field, v) }), nil
			}
			return false, nil
		},
		"range": func(e esEval, spec map[string]any) (bool, error) {
			for field, bounds := range spec {
				v, ok := fieldValue(e.mapping, e.doc, field)
				limits, _ := bounds.(map[string]any)
				return ok && inRange(esMillis(v), limits), nil
			}
			return false, nil
		},
		"script": func(e esEval, spec map[string]any) (bool, error) {
			script, _ := spec["script"].(map[string]any)
			if source, _ := script["source"].(string); source != wholeSecondScript {
				return false, &esQueryError{http.StatusBadRequest, "script_exception", "compile error"}
			}
			return esMillis(e.doc[esTime])%1000 == 0, nil
		},
		"bool": func(e esEval, spec map[string]any) (bool, error) { return boolHolds(e.mapping, e.doc, e.id, spec) },
	}
}

// inRange says whether a date is inside the bounds of a range clause.
func inRange(ms int64, bounds map[string]any) bool {
	for op, bound := range bounds {
		b := esMillis(bound)
		switch op {
		case "gte":
			if ms < b {
				return false
			}
		case "gt":
			if ms <= b {
				return false
			}
		case "lte":
			if ms > b {
				return false
			}
		case "lt":
			if ms >= b {
				return false
			}
		}
	}
	return true
}

// matches evaluates the query clauses this package sends, and refuses any
// other as Elasticsearch refuses a clause it does not know.
func matches(mapping map[string]esMapped, doc map[string]any, id string, query map[string]any) (bool, error) {
	for kind, raw := range query {
		clause, ok := esClauses[kind]
		if !ok {
			return false, &esQueryError{http.StatusBadRequest, "parsing_exception", "unknown query [" + kind + "]"}
		}
		spec, _ := raw.(map[string]any)
		return clause(esEval{mapping: mapping, doc: doc, id: id}, spec)
	}
	return true, nil
}

func boolHolds(mapping map[string]esMapped, doc map[string]any, id string, spec map[string]any) (bool, error) {
	clauses := func(name string) []map[string]any {
		var out []map[string]any
		switch v := spec[name].(type) {
		case []any:
			for _, c := range v {
				out = append(out, c.(map[string]any))
			}
		case map[string]any:
			out = append(out, v)
		}
		return out
	}
	for _, name := range []string{"filter", "must"} {
		for _, q := range clauses(name) {
			if held, err := matches(mapping, doc, id, q); err != nil || !held {
				return false, err
			}
		}
	}
	for _, q := range clauses("must_not") {
		if held, err := matches(mapping, doc, id, q); err != nil || held {
			return false, err
		}
	}
	should := clauses("should")
	least := int64(0)
	if len(clauses("filter"))+len(clauses("must")) == 0 && len(should) > 0 {
		least = 1
	}
	if n, ok := numberOf(spec["minimum_should_match"]); ok {
		least = n
	}
	var held int64
	for _, q := range should {
		ok, err := matches(mapping, doc, id, q)
		if err != nil {
			return false, err
		}
		if ok {
			held++
		}
	}
	return held >= least, nil
}

// termHolds compares a term with what a field holds: a text field by its
// tokens, as the standard analyzer cuts them, a date by its millisecond, a
// number by its value, anything else exactly.
func termHolds(mapping map[string]esMapped, doc map[string]any, field string, want any) bool {
	if m, ok := want.(map[string]any); ok {
		want = m["value"]
	}
	v, ok := fieldValue(mapping, doc, field)
	if !ok {
		return false
	}
	switch mapping[field].Type {
	case "text":
		s, _ := v.(string)
		return slices.Contains(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		}), fmt.Sprint(want))
	case "date":
		return esMillis(v) == esMillis(want)
	}
	if x, isNumber := numberOf(v); isNumber && mapping[field].Type == "long" {
		y, wantNumber := numberOf(want)
		return wantNumber && x == y
	}
	return fmt.Sprint(v) == fmt.Sprint(want)
}

// bulkLines is the actions of a bulk request a test sent, each as op and _id.
func (c *esCluster) bulkLines() [][2]string {
	var out [][2]string
	for _, s := range c.q.changes() {
		if !strings.HasPrefix(s, "POST /_bulk ") {
			continue
		}
		lines := bufio.NewScanner(strings.NewReader(strings.TrimPrefix(s, "POST /_bulk ")))
		for lines.Scan() {
			var action map[string]map[string]any
			if json.Unmarshal(lines.Bytes(), &action) != nil {
				continue
			}
			for op, meta := range action {
				if op == "create" || op == "delete" {
					id, _ := meta["_id"].(string)
					out = append(out, [2]string{op, id})
				}
			}
		}
	}
	return out
}

// bulk carries out each action of a bulk request and answers each, as
// Elasticsearch does: a create of an _id the index holds is a 409, a delete
// of one it does not hold a 404, a write to a blocked index a 403, and errors
// says whether any item failed.
func (c *esCluster) bulk(w http.ResponseWriter, body string) {
	var items []any
	failed := false
	lines := bufio.NewScanner(strings.NewReader(body))
	lines.Buffer(make([]byte, 0, 1<<20), 1<<24)
	for lines.Scan() {
		var action map[string]map[string]string
		if err := json.Unmarshal(lines.Bytes(), &action); err != nil {
			esFail(w, http.StatusBadRequest, "illegal_argument_exception", "Malformed action/metadata line")
			return
		}
		for op, meta := range action {
			index, id := meta["_index"], meta["_id"]
			var source []byte
			if op == "create" || op == "index" {
				lines.Scan()
				source = slices.Clone(lines.Bytes())
			}
			status, kind, reason := c.apply(op, index, id, source)
			item := map[string]any{"_index": index, "_id": id, "status": status}
			if kind != "" {
				failed = true
				item["error"] = map[string]any{"type": kind, "reason": reason}
			}
			items = append(items, map[string]any{op: item})
		}
	}
	esAnswer(w, map[string]any{"took": 3, "errors": failed, "items": items})
}

// apply carries out one action of a bulk, and is its status and, for one
// that failed, the error's type and reason.
func (c *esCluster) apply(op, index, id string, source []byte) (status int, kind, reason string) {
	if c.item != nil {
		if s, k, why := c.item(op, id); s != 0 {
			return s, k, why
		}
	}
	idx := c.indices[index]
	if idx != nil && idx.blocked {
		return http.StatusForbidden, "cluster_block_exception",
			"index [" + index + "] blocked by: [FORBIDDEN/8/index write (api)];"
	}
	switch op {
	case "create":
		if idx != nil && idx.docs[id] != nil {
			return http.StatusConflict, "version_conflict_engine_exception",
				"[" + id + "]: version conflict, document already exists (current version [1])"
		}
		doc, err := esDecode(source)
		if err != nil {
			return http.StatusBadRequest, "document_parsing_exception", err.Error()
		}
		c.store(index, id, doc)
		return http.StatusCreated, "", ""
	case "index":
		doc, err := esDecode(source)
		if err != nil {
			return http.StatusBadRequest, "document_parsing_exception", err.Error()
		}
		answer := http.StatusCreated
		if idx != nil && idx.docs[id] != nil {
			answer = http.StatusOK
		}
		c.store(index, id, doc)
		return answer, "", ""
	case "delete":
		if idx == nil || idx.docs[id] == nil {
			return http.StatusNotFound, "", ""
		}
		delete(idx.docs, id)
		return http.StatusOK, "", ""
	}
	return http.StatusBadRequest, "illegal_argument_exception", "unread action " + op
}
