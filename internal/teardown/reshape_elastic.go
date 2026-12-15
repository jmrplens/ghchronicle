package teardown

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Reshape clones the index, kept and purged a day later like every clone a
// migration makes, and then reads every document from a point in time, in
// the order of their instants, and folds the documents of each new identity
// that holds one in the old shape into the one document of its new _id:
// written with create where no document holds that _id, which a 409 says a
// document took since, left as it is where the document already there is the
// one the fold keeps, and written over where the fold counts or joins what
// another document held. Only then is each old document deleted, by the _id
// it was read with. The index is then counted again, and no document may
// hold an old tag. A failure part way leaves every document either where it
// was or in the new shape, and the next run reshapes the rest; an index that
// holds no old tag is never cloned.
func (e *elastic) Reshape(ctx context.Context, spec ReshapeSpec, at time.Time) (Aside, error) {
	if err := clearable(spec.Measurement); err != nil {
		return Aside{}, untouched(err)
	}
	index := e.index(spec.Measurement)
	base := strings.TrimSuffix(e.sink.URL, "/") + "/"
	held, exists, err := e.count(ctx, base+url.PathEscape(index), e.oldShapeQuery(spec))
	if err != nil || !exists || held == 0 {
		return Aside{}, untouched(err)
	}
	aside, err := e.copyAside(ctx, spec.Measurement, at)
	if err != nil {
		return Aside{}, err
	}
	types, err := e.mappedTypes(ctx, base+url.PathEscape(index))
	if err != nil {
		return aside, fmt.Errorf("reading the mapping: %w", err)
	}
	r := &esReshape{e: e, spec: spec, index: index, types: types}
	err = e.walk(ctx, index, map[string]any{"match_all": map[string]any{}}, "the documents to reshape",
		func(hits []esHit) error { return r.page(ctx, hits) })
	if err == nil {
		err = r.flush(ctx, len(r.pending))
	}
	if err != nil {
		return aside, err
	}
	if _, _, err = e.call(ctx, http.MethodPost, base+url.PathEscape(index)+"/_refresh", nil); err != nil {
		return aside, err
	}
	if left, _, countErr := e.count(ctx, base+url.PathEscape(index), e.oldShapeQuery(spec)); countErr != nil {
		err = countErr
	} else if left > 0 {
		err = fmt.Errorf("%d documents of %s still hold %s after the reshape", left, spec.Measurement,
			strings.Join(spec.OldTags, " or "))
	}
	return aside, err
}

// oldShapeQuery is a document that holds any old tag. The sink writes no
// empty tag, so a document of the new shape has none of the fields.
func (e *elastic) oldShapeQuery(spec ReshapeSpec) map[string]any {
	var should []any
	for _, t := range spec.OldTags {
		should = append(should, map[string]any{"exists": map[string]string{"field": t}})
	}
	return map[string]any{"bool": map[string]any{"should": should, "minimum_should_match": 1}}
}

// esReshape is one reshape of an index under way: the documents read and not
// yet folded, which are those of the last millisecond a page ended in, since
// the next page may hold more of it.
type esReshape struct {
	e       *elastic
	spec    ReshapeSpec
	index   string
	types   map[string]string
	pending []Row
}

// page folds every document of the page whose millisecond is over.
func (r *esReshape) page(ctx context.Context, hits []esHit) error {
	for _, h := range hits {
		row, err := esRow(h.Source, r.types)
		if err != nil {
			return fmt.Errorf("reading document %s: %w", h.ID, err)
		}
		row.ID = h.ID
		r.pending = append(r.pending, row)
	}
	last := r.pending[len(r.pending)-1].Time.Truncate(time.Millisecond)
	done := len(r.pending)
	for done > 0 && r.pending[done-1].Time.Truncate(time.Millisecond).Equal(last) {
		done--
	}
	return r.flush(ctx, done)
}

// flush folds the first n documents held and writes what they become.
func (r *esReshape) flush(ctx context.Context, n int) error {
	if n == 0 {
		return nil
	}
	rows := r.pending[:n]
	r.pending = append([]Row(nil), r.pending[n:]...)
	groups := map[string][]Row{}
	var order []string
	for _, row := range rows {
		if err := r.spec.checkBools(row); err != nil {
			return err
		}
		k := reshapeKey(row, r.spec.Tags)
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], row)
	}
	var writes, deletes bytes.Buffer
	written := false
	for _, k := range order {
		members := groups[k]
		w, d, err := r.group(members)
		if err != nil {
			return err
		}
		written = written || len(w) > 0
		writes.Write(w)
		deletes.Write(d)
	}
	if written {
		if err := r.e.bulkOf(ctx, writes.Bytes(), map[string][]int{
			"create": {http.StatusCreated, http.StatusConflict}, "index": {http.StatusOK, http.StatusCreated},
		}); err != nil {
			return fmt.Errorf("writing the documents in the new shape: %w", err)
		}
	}
	if deletes.Len() > 0 {
		if err := r.e.bulk(ctx, deletes.Bytes(), "delete", http.StatusOK, http.StatusNotFound); err != nil {
			return fmt.Errorf("deleting the documents reshaped: %w", err)
		}
	}
	return nil
}

// group is the bulk lines that write the one document of a new identity, and
// those that delete every other document of it; none for an identity whose
// documents are all in the new shape already.
func (r *esReshape) group(members []Row) (writes, deletes []byte, err error) {
	old := false
	for _, m := range members {
		old = old || !r.spec.newShape(m)
	}
	if !old {
		return nil, nil, nil
	}
	folded := r.spec.foldGroup(members)
	id, doc := sink.ElasticsearchDocument(rowPoint(MoveSpec{Measurement: r.spec.Measurement, Tags: r.spec.Tags}, folded))
	if doc == nil {
		return nil, nil, fmt.Errorf("a document of %s at %s has no field to keep", r.spec.Measurement,
			folded.Time.Format(time.RFC3339Nano))
	}
	op := "create"
	for _, m := range members {
		if m.ID != id {
			continue
		}
		if reflect.DeepEqual(m.Columns, folded.Columns) {
			op = ""
		} else {
			op = "index"
		}
	}
	var out bytes.Buffer
	if op != "" {
		if lineErr := bulkLine(&out, op, r.index, id, doc); lineErr != nil {
			return nil, nil, lineErr
		}
	}
	var del bytes.Buffer
	for _, m := range members {
		if m.ID != id {
			if lineErr := bulkLine(&del, "delete", r.index, m.ID, nil); lineErr != nil {
				return nil, nil, lineErr
			}
		}
	}
	return out.Bytes(), del.Bytes(), nil
}

// bulkLine writes one action of a bulk request, and its document when it
// carries one.
func bulkLine(b *bytes.Buffer, op, index, id string, doc map[string]any) error {
	action, err := json.Marshal(map[string]map[string]string{op: {"_index": index, "_id": id}})
	if err != nil {
		return err
	}
	b.Write(action)
	b.WriteByte('\n')
	if doc == nil {
		return nil
	}
	source, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	b.Write(source)
	b.WriteByte('\n')
	return nil
}
