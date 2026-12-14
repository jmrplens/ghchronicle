package teardown

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"
)

// Elasticsearch is asked with composite aggregations, which page through
// every bucket, and documents are read from a point in time, compared in Go.
// Every document a Finder hands back carries the _id it was read with, which
// is what a prune deletes it by.

// esTime is the date field the sink gives every document, which every
// question of a Finder ranges, sorts and aggregates on.
const esTime = "@timestamp"

// esBucketsPage is how many buckets one page of a composite aggregation of a
// Finder answers.
const esBucketsPage = 1000

// esBucket is one bucket of a composite aggregation, with the sub-aggregations
// a Finder asks for.
type esBucket struct {
	Key  map[string]any `json:"key"`
	Lo   esValue        `json:"lo"`
	Hi   esValue        `json:"hi"`
	Wait struct {
		Count int64 `json:"doc_count"`
	} `json:"waiting"`
}

// esValue is a min or a max of a date: milliseconds since the epoch.
type esValue struct {
	Value *float64 `json:"value"`
}

// at is the value as an instant.
func (v esValue) at() time.Time {
	if v.Value == nil {
		return time.Time{}
	}
	return time.UnixMilli(int64(*v.Value)).UTC()
}

// buckets walks a composite aggregation over the sources named, field by
// key, with the sub-aggregations given, until a page comes back without an
// after_key.
func (e *elastic) buckets(ctx context.Context, index string, query map[string]any, sources [][2]string,
	aggs map[string]any, each func(esBucket),
) error {
	src := make([]map[string]any, len(sources))
	for n, s := range sources {
		src[n] = map[string]any{s[0]: map[string]any{"terms": map[string]any{"field": s[1], "missing_bucket": true}}}
	}
	var after map[string]any
	for {
		composite := map[string]any{"size": esBucketsPage, "sources": src}
		if after != nil {
			composite["after"] = after
		}
		body := map[string]any{"size": 0, "aggs": map[string]any{"b": map[string]any{"composite": composite, "aggs": aggs}}}
		if query != nil {
			body["query"] = query
		}
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		res, err := e.read(ctx, index+"/_search", payload)
		if err != nil {
			return err
		}
		if res.status == http.StatusNotFound {
			return nil
		}
		var page struct {
			Aggs struct {
				B struct {
					After   map[string]any `json:"after_key"`
					Buckets []esBucket     `json:"buckets"`
				} `json:"b"`
			} `json:"aggregations"`
		}
		// Numbers kept as written, so that a key's id is read as the
		// integer it is and not through a float64.
		dec := json.NewDecoder(bytes.NewReader(res.body))
		dec.UseNumber()
		if err = dec.Decode(&page); err != nil {
			return fmt.Errorf("reading the aggregation: %w", err)
		}
		for _, b := range page.Aggs.B.Buckets {
			each(b)
		}
		if page.Aggs.B.After == nil || len(page.Aggs.B.Buckets) == 0 {
			return nil
		}
		after = page.Aggs.B.After
	}
}

// findable is an index's URL, its mapped types and the field each tag named
// is aggregated and filtered by, none of it when there is no such index.
func (e *elastic) findable(ctx context.Context, measurement string, tags []string) (index string, types,
	fields map[string]string, err error,
) {
	if clearErr := clearable(measurement); clearErr != nil {
		return "", nil, nil, clearErr
	}
	url := e.indexURL(measurement)
	_, status, err := e.call(ctx, http.MethodPost, url+"/_refresh", map[int]bool{http.StatusNotFound: true})
	if err != nil || status == http.StatusNotFound {
		return "", nil, nil, err
	}
	if types, err = e.mappedTypes(ctx, url); err != nil {
		return "", nil, nil, err
	}
	if fields, err = e.keywordFields(ctx, url, tags); err != nil {
		return "", nil, nil, err
	}
	return url, types, fields, nil
}

// rowsOf reads every document a query matches, each with its _id.
func (e *elastic) rowsOf(ctx context.Context, measurement string, types map[string]string,
	query map[string]any,
) ([]Row, error) {
	var out []Row
	err := e.walk(ctx, e.index(measurement), query, "the documents of "+measurement, func(hits []esHit) error {
		for _, h := range hits {
			row, err := esRow(h.Source, types)
			if err != nil {
				return fmt.Errorf("reading document %s: %w", h.ID, err)
			}
			row.ID = h.ID
			out = append(out, row)
		}
		return nil
	})
	return out, err
}

// Superseded walks every attempt of every run with its first and last
// instant and how many of its documents wait for approval, and then reads
// every document of the runs that names. The date field keeps milliseconds,
// so the seconds are compared in Go.
func (e *elastic) Superseded(ctx context.Context, measurement string) ([]Row, error) {
	if err := unsupported(measurement); err != nil {
		return nil, err
	}
	index, types, fields, err := e.findable(ctx, measurement, []string{"conclusion"})
	if err != nil || index == "" || types["run_id"] == "" || types["attempt"] == "" {
		return nil, err
	}
	aggs := map[string]any{
		"lo": map[string]any{"min": map[string]string{"field": esTime}},
		"hi": map[string]any{"max": map[string]string{"field": esTime}},
	}
	if field, ok := fields["conclusion"]; ok {
		aggs["waiting"] = map[string]any{"filter": map[string]any{"term": map[string]string{field: waitingForApproval}}}
	}
	candidates := map[int64]bool{}
	err = e.buckets(ctx, index, map[string]any{"exists": map[string]string{"field": "run_id"}},
		[][2]string{{"run", "run_id"}, {"attempt", "attempt"}}, aggs, func(b esBucket) {
			run, ok := numberOf(b.Key["run"])
			if !ok {
				return
			}
			if b.Wait.Count > 0 || !b.Lo.at().Truncate(time.Second).Equal(b.Hi.at().Truncate(time.Second)) {
				candidates[run] = true
			}
		})
	if err != nil {
		return nil, fmt.Errorf("reading the attempts of %s: %w", measurement, err)
	}
	var out []Row
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(candidates)), esMovePage) {
		rows, readErr := e.rowsOf(ctx, measurement, types, map[string]any{"terms": map[string]any{"run_id": chunk}})
		if readErr != nil {
			return nil, readErr
		}
		out = append(out, rows...)
	}
	return out, nil
}

// Waiter is a Finder that can also name the candidate rows of a start's
// question alone: the runs with a row waiting for approval, read by a query
// on that conclusion and then on those runs, without walking every attempt
// of the measurement. A run stored at two ends with no row waiting is found
// only by Superseded.
type Waiter interface {
	// Waiting is every row of each run of the measurement with a row
	// waiting for approval, and no row of any other run.
	Waiting(ctx context.Context, measurement string) ([]Row, error)
}

var _ Waiter = (*elastic)(nil)

// esStartWindow is the most documents one question of a start reads, which
// is Elasticsearch's own default index.max_result_window: past it a search
// needs a point in time, which a start does not open.
const esStartWindow = 10000

// Waiting reads every document of each run with a document waiting for
// approval, and nothing of any other run: what a start asks Elasticsearch.
// It sends questions alone, a count and a search each, and neither a refresh
// nor a point in time, which a start sends no store; a document written in
// the last second may be missed, and the next start or -migrate finds it.
func (e *elastic) Waiting(ctx context.Context, measurement string) ([]Row, error) {
	if err := unsupported(measurement); err != nil {
		return nil, err
	}
	index := e.indexURL(measurement)
	// The sink's documents are mapped dynamically, a string as text with a
	// keyword sub-field; an index created under an explicit mapping may hold
	// it as a keyword. The standard analyzer keeps action_required one
	// token, so either field matches it as a term.
	waiting, err := e.asked(ctx, index, measurement, map[string]any{"bool": map[string]any{
		"should": []any{
			map[string]any{"term": map[string]string{"conclusion.keyword": waitingForApproval}},
			map[string]any{"term": map[string]string{"conclusion": waitingForApproval}},
		},
		"minimum_should_match": 1,
	}})
	if err != nil || len(waiting) == 0 {
		return nil, err
	}
	runs := map[int64]bool{}
	for _, r := range waiting {
		if id, found := numberOf(r.Columns["run_id"]); found {
			runs[id] = true
		}
	}
	var out []Row
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(runs)), esMovePage) {
		rows, readErr := e.asked(ctx, index, measurement, map[string]any{"terms": map[string]any{"run_id": chunk}})
		if readErr != nil {
			return nil, readErr
		}
		out = append(out, rows...)
	}
	return out, nil
}

// asked is every document a query matches, each with its _id, read by GET
// alone: none of an index that is not there, and an error for more than a
// start reads.
func (e *elastic) asked(ctx context.Context, index, measurement string, query map[string]any) ([]Row, error) {
	n, found, err := e.count(ctx, index, query)
	if err != nil || !found || n == 0 {
		return nil, err
	}
	if n > esStartWindow {
		return nil, fmt.Errorf("%s: %d documents answer a start's question, more than the %d it reads; "+
			"-migrate reads them all", measurement, n, esStartWindow)
	}
	payload, err := json.Marshal(map[string]any{
		"size": n, "query": query, "sort": []any{map[string]string{esTime: "asc"}},
	})
	if err != nil {
		return nil, err
	}
	res, err := e.read(ctx, index+"/_search", payload)
	if err != nil || res.status == http.StatusNotFound {
		return nil, err
	}
	var read struct {
		Hits struct {
			Hits []esHit `json:"hits"`
		} `json:"hits"`
	}
	if err = json.Unmarshal(res.body, &read); err != nil {
		return nil, fmt.Errorf("reading the documents of %s: %w", measurement, err)
	}
	out := make([]Row, 0, len(read.Hits.Hits))
	for _, h := range read.Hits.Hits {
		row, rowErr := esRow(h.Source, nil)
		if rowErr != nil {
			return nil, fmt.Errorf("reading document %s: %w", h.ID, rowErr)
		}
		row.ID = h.ID
		out = append(out, row)
	}
	return out, nil
}

// Doubled reads every document under to, then the documents under from
// dated at one of their instants, and compares them in Go; from's documents
// are counted, not read.
func (e *elastic) Doubled(ctx context.Context, measurement string, tags []string, n Naming) (fromRows, toRows []Row,
	held int, err error,
) {
	from, to := n.From, n.To
	index, types, fields, err := e.findable(ctx, measurement, []string{n.Tag})
	if err != nil || index == "" {
		return nil, nil, 0, err
	}
	name, ok := fields[n.Tag]
	if !ok {
		return nil, nil, 0, fmt.Errorf("%s: %s is mapped as neither a keyword nor text with a keyword "+
			"sub-field", measurement, n.Tag)
	}
	under, _, err := e.count(ctx, index, map[string]any{"term": map[string]string{name: from}})
	if err != nil {
		return nil, nil, 0, err
	}
	toAll, err := e.rowsOf(ctx, measurement, types, map[string]any{"term": map[string]string{name: to}})
	if err != nil {
		return nil, nil, 0, err
	}
	instants := map[string]bool{}
	for _, r := range toAll {
		instants[r.Time.Format(time.RFC3339Nano)] = true
	}
	var fromAll []Row
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(instants)), esMovePage) {
		rows, readErr := e.rowsOf(ctx, measurement, types, map[string]any{"bool": map[string]any{"filter": []any{
			map[string]any{"term": map[string]string{name: from}},
			map[string]any{"terms": map[string]any{esTime: chunk}},
		}}})
		if readErr != nil {
			return nil, nil, 0, readErr
		}
		fromAll = append(fromAll, rows...)
	}
	fromRows, toRows = doubled(fromAll, toAll, tags, n)
	return fromRows, toRows, int(under), nil
}

// Renamed walks, in each index that holds a repository's id beside its name,
// every pair of the two with their first and last instants.
func (e *elastic) Renamed(ctx context.Context, since time.Time) ([]RenamedID, error) {
	found := newRenamedIDs()
	for _, m := range renameSources {
		index, types, fields, err := e.findable(ctx, m, []string{"full_name"})
		if err != nil {
			return nil, err
		}
		name, ok := fields["full_name"]
		if index == "" || types["repo_id"] == "" || !ok {
			continue
		}
		filter := []any{map[string]any{"exists": map[string]string{"field": "repo_id"}}}
		if !since.IsZero() {
			filter = append(filter, map[string]any{"range": map[string]any{esTime: map[string]string{
				"gte": since.UTC().Format(time.RFC3339Nano),
			}}})
		}
		err = e.buckets(ctx, index, map[string]any{"bool": map[string]any{"filter": filter}},
			[][2]string{{"id", "repo_id"}, {"name", name}}, map[string]any{
				"lo": map[string]any{"min": map[string]string{"field": esTime}},
				"hi": map[string]any{"max": map[string]string{"field": esTime}},
			}, func(b esBucket) {
				id, _ := numberOf(b.Key["id"])
				full, _ := b.Key["name"].(string)
				found.add(m, id, full, b.Lo.at(), b.Hi.at())
			})
		if err != nil {
			return nil, fmt.Errorf("reading the names of %s: %w", m, err)
		}
	}
	return found.result(), nil
}

// Glancer is a Finder that can also answer a start's question about renames
// by reads alone, without the refresh and the mapping Renamed sends first,
// which a start sends no store.
type Glancer interface {
	// RenamedLately is Renamed from rows dated since then, which a start
	// bounds to its last days.
	RenamedLately(ctx context.Context, since time.Time) ([]RenamedID, error)
}

var _ Glancer = (*elastic)(nil)

// RenamedLately walks, in each index that holds a repository's id beside its
// name, every pair of the two dated since then, by GET alone. The sink maps a
// string as text with a keyword sub-field, which is what is aggregated; an
// index created under an explicit mapping may hold the name as a keyword
// itself, which the sub-field then lacks so that every bucket names nobody,
// and it is walked again by the field. A document written in the last second
// may be missed, and the next start or -migrate finds it.
func (e *elastic) RenamedLately(ctx context.Context, since time.Time) ([]RenamedID, error) {
	found := newRenamedIDs()
	for _, m := range renameSources {
		filter := []any{map[string]any{"exists": map[string]string{"field": "repo_id"}}}
		if !since.IsZero() {
			filter = append(filter, map[string]any{"range": map[string]any{esTime: map[string]string{
				"gte": since.UTC().Format(time.RFC3339Nano),
			}}})
		}
		for _, field := range []string{"full_name.keyword", "full_name"} {
			named, nameless := 0, 0
			err := e.buckets(ctx, e.indexURL(m), map[string]any{"bool": map[string]any{"filter": filter}},
				[][2]string{{"id", "repo_id"}, {"name", field}}, map[string]any{
					"lo": map[string]any{"min": map[string]string{"field": esTime}},
					"hi": map[string]any{"max": map[string]string{"field": esTime}},
				}, func(b esBucket) {
					full, _ := b.Key["name"].(string)
					if full == "" {
						nameless++
						return
					}
					named++
					id, _ := numberOf(b.Key["id"])
					found.add(m, id, full, b.Lo.at(), b.Hi.at())
				})
			if err != nil {
				return nil, fmt.Errorf("reading the names of %s: %w", m, err)
			}
			if named > 0 || nameless == 0 {
				break
			}
		}
	}
	return found.result(), nil
}
