package teardown

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// esMovePage is how many documents one search of a move reads and one bulk
// request writes.
const esMovePage = 1000

// esKeepAlive is how long a point in time is kept between two pages.
const esKeepAlive = "5m"

// Move clones the index, kept and purged a day later like every clone a
// migration makes, and then reads every movable document from a point in
// time, writes it at its own instant and only then deletes the one it came
// from. A document is written with create: one an instant of its own already
// holds was written by a release that gave it one, and is newer. A failure
// part way leaves every document either where it was or at its own instant,
// never in neither, and the next run moves the rest.
func (e *elastic) Move(ctx context.Context, spec MoveSpec, at time.Time) (Aside, error) {
	if err := clearable(spec.Measurement); err != nil {
		return Aside{}, untouched(err)
	}
	w, err := e.Whole(ctx, spec)
	if err != nil || !w.Exists || !w.Movable {
		return Aside{}, untouched(err)
	}
	index := e.index(spec.Measurement)
	base := strings.TrimSuffix(e.sink.URL, "/") + "/"
	aside := Aside{
		Name: index + "-" + strings.ToLower(at.UTC().Format(stampLayout)), Measurement: spec.Measurement,
		At: at.UTC().Truncate(time.Second),
	}
	if _, _, err = e.call(ctx, http.MethodPut, base+url.PathEscape(index)+"/_block/write", nil); err != nil {
		return Aside{}, untouched(errors.Join(err, e.unblock(ctx, index)))
	}
	cloneErr := e.cloneAside(ctx, index, aside.Name)
	if unblockErr := e.unblock(ctx, index); cloneErr != nil || unblockErr != nil {
		if cloneErr == nil {
			// The index takes no writes and the clone is whole: it goes,
			// since nothing was moved and the store is as it was.
			unblockErr = errors.Join(unblockErr, e.Purge(ctx, aside.Name))
		}
		return Aside{}, untouched(errors.Join(cloneErr, unblockErr))
	}
	if moveErr := e.moveDocuments(ctx, spec, index); moveErr != nil {
		return aside, moveErr
	}
	if _, _, err = e.call(ctx, http.MethodPost, base+url.PathEscape(index)+"/_refresh", nil); err != nil {
		return aside, err
	}
	if w, err = e.Whole(ctx, spec); err == nil && w.Movable {
		err = fmt.Errorf("documents of %s dated on a whole second that carry an id are still there after the move",
			spec.Measurement)
	}
	return aside, err
}

// esHit is one document a search of a move read.
type esHit struct {
	ID     string            `json:"_id"`
	Source json.RawMessage   `json:"_source"`
	Sort   []json.RawMessage `json:"sort"`
}

// moveDocuments walks the movable documents of one index from a point in
// time, a page at a time.
func (e *elastic) moveDocuments(ctx context.Context, spec MoveSpec, index string) error {
	base := strings.TrimSuffix(e.sink.URL, "/") + "/"
	// What the clone held each field as, which a whole number is written
	// back as: see esNumber.
	types, err := e.mappedTypes(ctx, base+url.PathEscape(index))
	if err != nil {
		return fmt.Errorf("reading the mapping: %w", err)
	}
	opened, err := e.post(ctx, base+url.PathEscape(index)+"/_pit?keep_alive="+esKeepAlive, nil)
	if err != nil {
		return fmt.Errorf("opening a point in time: %w", err)
	}
	var pit struct {
		ID string `json:"id"`
	}
	if err = json.Unmarshal(opened, &pit); err != nil || pit.ID == "" {
		return fmt.Errorf("reading the point in time: %w", errors.Join(err, errors.New("no id")))
	}
	defer func() {
		closing, marshalErr := json.Marshal(map[string]string{"id": pit.ID})
		if marshalErr != nil {
			return
		}
		_, _ = exchange(context.WithoutCancel(ctx), request{
			method: http.MethodDelete, endpoint: base + "_pit", payload: closing, prepare: e.jsonRequest,
		}, map[int]bool{http.StatusNotFound: true})
	}()
	var after []json.RawMessage
	for {
		search := map[string]any{
			"size": esMovePage, "query": e.movableQuery(spec),
			"pit":  map[string]string{"id": pit.ID, "keep_alive": esKeepAlive},
			"sort": []any{map[string]string{"@timestamp": "asc"}, map[string]string{"_shard_doc": "asc"}},
		}
		if after != nil {
			search["search_after"] = after
		}
		body, marshalErr := json.Marshal(search)
		if marshalErr != nil {
			return marshalErr
		}
		answered, postErr := e.post(ctx, base+"_search", body)
		if postErr != nil {
			return fmt.Errorf("reading the documents to move: %w", postErr)
		}
		var page struct {
			PitID string `json:"pit_id"`
			Hits  struct {
				Hits []esHit `json:"hits"`
			} `json:"hits"`
		}
		if decodeErr := json.Unmarshal(answered, &page); decodeErr != nil {
			return fmt.Errorf("reading the documents to move: %w", decodeErr)
		}
		if page.PitID != "" {
			pit.ID = page.PitID
		}
		hits := page.Hits.Hits
		if len(hits) == 0 {
			return nil
		}
		if pageErr := e.movePage(ctx, spec, index, types, hits); pageErr != nil {
			return pageErr
		}
		after = hits[len(hits)-1].Sort
	}
}

// movableQuery is a document dated on a whole second that carries an id.
func (e *elastic) movableQuery(spec MoveSpec) map[string]any {
	ids := []any{map[string]any{"exists": map[string]string{"field": spec.Moved}}}
	if spec.MovedFrom != "" {
		ids = append(ids, map[string]any{"exists": map[string]string{"field": spec.MovedFrom}})
	}
	return map[string]any{"bool": map[string]any{
		"filter": []any{map[string]any{"script": map[string]any{"script": map[string]any{"source": wholeSecondScript}}}},
		"should": ids, "minimum_should_match": 1,
	}}
}

// movePage writes each document of a page at its own instant, and deletes
// the ones it came from once their new documents are there.
func (e *elastic) movePage(ctx context.Context, spec MoveSpec, index string, types map[string]string, hits []esHit) error {
	var creates bytes.Buffer
	var moved []string
	for _, h := range hits {
		row, err := esRow(h.Source, types)
		if err != nil {
			return fmt.Errorf("reading document %s: %w", h.ID, err)
		}
		to, ok := moveRow(spec, row)
		if !ok {
			// A url that names no job: it stays where it is.
			continue
		}
		id, doc := sink.ElasticsearchDocument(rowPoint(spec, to))
		if doc == nil {
			continue
		}
		action, err := json.Marshal(map[string]map[string]string{"create": {"_index": index, "_id": id}})
		if err != nil {
			return err
		}
		source, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		creates.Write(action)
		creates.WriteByte('\n')
		creates.Write(source)
		creates.WriteByte('\n')
		moved = append(moved, h.ID)
	}
	if len(moved) == 0 {
		return nil
	}
	if err := e.bulk(ctx, creates.Bytes(), "create", http.StatusCreated, http.StatusConflict); err != nil {
		return fmt.Errorf("writing the documents at their own instants: %w", err)
	}
	var deletes bytes.Buffer
	for _, id := range moved {
		action, err := json.Marshal(map[string]map[string]string{"delete": {"_index": index, "_id": id}})
		if err != nil {
			return err
		}
		deletes.Write(action)
		deletes.WriteByte('\n')
	}
	if err := e.bulk(ctx, deletes.Bytes(), "delete", http.StatusOK, http.StatusNotFound); err != nil {
		return fmt.Errorf("deleting the documents moved: %w", err)
	}
	return nil
}

// bulk sends one bulk request and fails on any item that did not end in one
// of the statuses named.
func (e *elastic) bulk(ctx context.Context, body []byte, op string, ok ...int) error {
	res, err := exchange(ctx, request{
		method: http.MethodPost, endpoint: strings.TrimSuffix(e.sink.URL, "/") + "/_bulk", payload: body,
		prepare: func(r *http.Request) {
			r.Header.Set("Content-Type", "application/x-ndjson")
			e.authorize(r)
		},
	}, nil)
	if err != nil {
		return err
	}
	var answer struct {
		Items []map[string]struct {
			ID     string `json:"_id"`
			Status int    `json:"status"`
			Error  *struct {
				Reason string `json:"reason"`
			} `json:"error"`
		} `json:"items"`
	}
	if decodeErr := json.Unmarshal(res.body, &answer); decodeErr != nil {
		return decodeErr
	}
	for _, item := range answer.Items {
		got := item[op]
		if !slices.Contains(ok, got.Status) {
			reason := ""
			if got.Error != nil {
				reason = ": " + got.Error.Reason
			}
			return fmt.Errorf("%s %s answered %d%s", op, got.ID, got.Status, reason)
		}
	}
	return nil
}

// post sends a JSON body with POST and reads the answer.
func (e *elastic) post(ctx context.Context, endpoint string, payload []byte) ([]byte, error) {
	res, err := exchange(ctx, request{
		method: http.MethodPost, endpoint: endpoint, payload: payload,
		prepare: e.jsonRequest,
	}, nil)
	return res.body, err
}

// jsonRequest is the credential and the header a JSON body needs.
func (e *elastic) jsonRequest(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	e.authorize(r)
}

// rowPoint is a row as the point the sink would have been handed: the tags
// this release writes on the measurement as tags, everything else a field.
func rowPoint(spec MoveSpec, r Row) sink.Point {
	p := sink.Point{Measurement: spec.Measurement, Time: r.Time, Tags: map[string]string{}, Fields: map[string]any{}}
	for k, v := range r.Columns {
		if slices.Contains(spec.Tags, k) {
			if s, ok := v.(string); ok {
				p.Tags[k] = s
			}
			continue
		}
		p.Fields[k] = v
	}
	return p
}
