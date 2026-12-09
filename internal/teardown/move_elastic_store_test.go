package teardown

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// esOwnID is the _id the sink gives a run at its own instant, which is
// where a move writes it.
func esOwnID(p sink.Point, id int64) string {
	p.Time = sink.Within(p.Time, id)
	got, _ := sink.ElasticsearchDocument(p)
	return got
}

// esMoveRun is a run of the move's spec: its tags and its run_id, nothing a
// move does not write back.
func esMoveRun(at time.Time, id int64) sink.Point {
	return sink.Point{
		Measurement: "gh_workflow_run", Time: at, Tags: map[string]string{"full_name": "o/r", "workflow": "ci"},
		Fields: map[string]any{"run_id": id, "duration_seconds": int64(60)},
	}
}

// TestAnElasticsearchMoveWalksEveryPageOfItsPointInTime: more movable
// documents than one page are read from one point in time, each page sending
// the id the last one answered and the sort values of its last hit, and each
// page is written, at most a thousand creates a request, before the
// documents it came from are deleted. A run 2.10.0 already wrote at its own
// instant answers 409 and keeps its own values, and the one on the second
// still goes; a document with no id stays on its second. The point in time
// is closed under its last id.
func TestAnElasticsearchMoveWalksEveryPageOfItsPointInTime(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	c := newESCluster()
	const runs = 2*esMovePage + 300
	var points []sink.Point
	for n := range int64(runs) {
		points = append(points, esMoveRun(at.Add(time.Duration(n)*time.Second), 19400000000+n))
	}
	onSecond := c.put(t, esRuns, points...)
	newer := esMoveRun(at, 19400000000)
	newer.Time = sink.Within(at, 19400000000)
	newer.Fields["duration_seconds"] = int64(99)
	written := c.put(t, esRuns, newer)[0]
	noID := c.put(t, esRuns, sink.Point{
		Measurement: "gh_workflow_run", Time: at, Tags: map[string]string{"full_name": "o/r", "workflow": "old"},
		Fields: map[string]any{"duration_seconds": int64(5)},
	})[0]
	store := &elastic{sink: c.serve(t)}
	aside, err := store.Move(t.Context(), runsSpec, clearedAt)
	if err != nil || aside.Name != "ghchronicle-gh_workflow_run-20260929t101010" {
		t.Fatalf("Move = %+v, %v", aside, err)
	}
	index := c.docs(esRuns)
	for n, id := range onSecond {
		if index[id] != nil {
			t.Fatalf("document %s on its second is still there", id)
		}
		if own := esOwnID(points[n], 19400000000+int64(n)); index[own] == nil {
			t.Fatalf("run %d is not at its own instant under %s", n, own)
		}
	}
	if d := index[written]["duration_seconds"]; d == nil || d.(interface{ String() string }).String() != "99" {
		t.Errorf("the run 2.10.0 wrote at its own instant reads %v, want its own 99", index[written])
	}
	if index[noID] == nil || len(index) != runs+1 {
		t.Errorf("after the move the index holds %d documents, want every run and the one without an id", len(index))
	}
	if len(c.docs(aside.Name)) != runs+2 {
		t.Errorf("the copy holds %d documents, want the %d the index held", len(c.docs(aside.Name)), runs+2)
	}
	if !slices.Equal(c.pitUsed, []string{"pit-1", "pit-1+", "pit-1++", "pit-1+++"}) ||
		!slices.Equal(c.pitClosed, []string{"pit-1++++"}) {
		t.Errorf("the point in time was searched as %v and closed as %v", c.pitUsed, c.pitClosed)
	}
	checkCreatedBeforeDeleted(t, c, onSecond, points)
	if afters := searchesAfter(c); afters != 3 {
		t.Errorf("%d pages were asked for after the first, want 3", afters)
	}
}

// checkCreatedBeforeDeleted holds a move to at most a thousand creates a
// bulk request, one create and one delete for each document on its second,
// and no delete of a document before its run was written at its own instant.
func checkCreatedBeforeDeleted(t *testing.T, c *esCluster, onSecond []string, points []sink.Point) {
	t.Helper()
	for _, s := range c.q.changes() {
		if n := strings.Count(s, `{"create":`); strings.HasPrefix(s, "POST /_bulk ") && n > esMovePage {
			t.Errorf("one bulk request carried %d creates", n)
		}
	}
	created, deletes := map[string]bool{}, 0
	for _, line := range c.bulkLines() {
		if line[0] == "create" {
			created[line[1]] = true
			continue
		}
		deletes++
		n := slices.Index(onSecond, line[1])
		if n < 0 || !created[esOwnID(points[n], 19400000000+int64(n))] {
			t.Errorf("document %s was deleted before its run was written at its own instant", line[1])
		}
	}
	if len(created) != len(onSecond) || deletes != len(onSecond) {
		t.Errorf("the move sent %d creates and %d deletes, want %d of each", len(created), deletes, len(onSecond))
	}
}

// searchesAfter is how many pages of a point in time were asked for after a
// hit's sort values.
func searchesAfter(c *esCluster) int {
	n := 0
	for _, s := range c.q.seen {
		if strings.HasPrefix(s, "POST /_search ") && strings.Contains(s, `"search_after"`) {
			n++
		}
	}
	return n
}

// TestAnElasticsearchMoveCutShortByABulkItemResumes: a bulk answer with an
// error item fails the page before any delete is sent, so each document is
// where it was or at its own instant as well, never in neither, and the
// error names the document and the cluster's reason. The next move sets
// aside a second copy a second later, finds the run already written answer
// 409, and moves the rest.
func TestAnElasticsearchMoveCutShortByABulkItemResumes(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	c := newESCluster()
	first, second := esMoveRun(at, 19400000001), esMoveRun(at.Add(time.Minute), 19400000002)
	ids := c.put(t, esRuns, first, second)
	refused := esOwnID(second, 19400000002)
	c.item = func(op, id string) (int, string, string) {
		if op == "create" && id == refused {
			return http.StatusBadRequest, "document_parsing_exception",
				"[1:120] failed to parse field [duration_seconds] of type [long]"
		}
		return 0, "", ""
	}
	store := &elastic{sink: c.serve(t)}
	aside, err := store.Move(t.Context(), runsSpec, clearedAt)
	if err == nil || aside.Name == "" || !strings.Contains(err.Error(), "create "+refused+" answered 400: [1:120] failed to parse") {
		t.Fatalf("a move with a refused item = %+v, %v", aside, err)
	}
	for _, line := range c.bulkLines() {
		if line[0] == "delete" {
			t.Errorf("the move deleted %s after an item of its page was refused", line[1])
		}
	}
	index := c.docs(esRuns)
	if index[ids[0]] == nil || index[ids[1]] == nil || index[esOwnID(first, 19400000001)] == nil {
		t.Errorf("after a refused item the index holds %v, want both runs on their seconds and the first at "+
			"its own instant too", slices.Collect(maps.Keys(index)))
	}
	c.item = nil
	again, err := store.Move(t.Context(), runsSpec, clearedAt)
	if err != nil || again.Name != "ghchronicle-gh_workflow_run-20260929t101011" {
		t.Fatalf("the move again = %+v, %v, want a copy a second after the first", again, err)
	}
	index = c.docs(esRuns)
	if len(index) != 2 || index[esOwnID(first, 19400000001)] == nil || index[refused] == nil {
		t.Errorf("after the second move the index holds %v, want both runs at their own instants",
			slices.Collect(maps.Keys(index)))
	}
}

// TestAnElasticsearchMoveSaysWhichDeleteFailed: an item of the deletes that
// fails is an error naming it, after its run was written at its own instant.
func TestAnElasticsearchMoveSaysWhichDeleteFailed(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	c := newESCluster()
	run := esMoveRun(at, 19400000001)
	id := c.put(t, esRuns, run)[0]
	c.item = func(op, _ string) (int, string, string) {
		if op == "delete" {
			return http.StatusTooManyRequests, "es_rejected_execution_exception", "rejected execution of TimedRunnable"
		}
		return 0, "", ""
	}
	_, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), runsSpec, clearedAt)
	if err == nil || !strings.Contains(err.Error(), "deleting the documents moved: delete "+id+" answered 429: rejected") {
		t.Errorf("a refused delete = %v", err)
	}
	if index := c.docs(esRuns); index[id] == nil || index[esOwnID(run, 19400000001)] == nil {
		t.Errorf("after a refused delete the index holds %v", slices.Collect(maps.Keys(index)))
	}
}

// TestAnElasticsearchMoveRefusedBeforeItChangesAnything: a name no collector
// writes, an index that is not there and one holding nothing movable send no
// change; a cluster that runs no script cannot say what is movable, and a
// block or a clone it refuses leaves the index taking writes and no copy.
// Every one of them is ErrUntouched, or no error and no copy.
func TestAnElasticsearchMoveRefusedBeforeItChangesAnything(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	onSecond := []sink.Point{esMoveRun(at, 19400000001)}
	for _, tc := range []esRefusedMove{
		{name: "name", spec: MoveSpec{Measurement: "gh_Workflow_run", Moved: "run_id"}, points: onSecond, untouched: true},
		{name: "absent", spec: runsSpec},
		{name: "nothing movable", spec: runsSpec, points: []sink.Point{
			esMoveRun(sink.Within(at, 19400000001), 19400000001),
		}},
		{name: "script", spec: runsSpec, points: onSecond, refuse: func(_, p, b string) int {
			return status(strings.HasSuffix(p, "/_count") && strings.Contains(b, "script"), http.StatusBadRequest)
		}, untouched: true},
		{name: "block", spec: runsSpec, points: onSecond, refuse: func(m, p, _ string) int {
			return status(m == http.MethodPut && strings.HasSuffix(p, "/_block/write"), http.StatusForbidden)
		}, untouched: true},
		{name: "clone", spec: runsSpec, points: onSecond, refuse: func(_, p, _ string) int {
			return status(strings.Contains(p, "/_clone/"), http.StatusTooManyRequests)
		}, untouched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t)
		})
	}
}

// esRefusedMove is a move that has to stop before it changes anything.
type esRefusedMove struct {
	name      string
	spec      MoveSpec
	points    []sink.Point
	refuse    func(m, p, b string) int
	untouched bool
}

func (tc esRefusedMove) check(t *testing.T) {
	t.Helper()
	c := newESCluster()
	if len(tc.points) > 0 {
		c.put(t, esRuns, tc.points...)
	}
	before := c.docs(esRuns)
	c.refuse = tc.refuse
	aside, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), tc.spec, clearedAt)
	if aside.Name != "" || errors.Is(err, ErrUntouched) != tc.untouched || tc.untouched != (err != nil) {
		t.Errorf("Move = %+v, %v", aside, err)
	}
	if after := c.docs(esRuns); !maps.EqualFunc(before, after, func(a, b map[string]any) bool { return len(a) == len(b) }) {
		t.Errorf("the index changed from %v to %v", slices.Collect(maps.Keys(before)), slices.Collect(maps.Keys(after)))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx := c.indices[esRuns]; idx != nil && idx.blocked {
		t.Error("the index was left blocked")
	}
	noMoveStarted(t, c)
}

// noMoveStarted fails on a copy left beside the runs, or a point in time or
// a bulk request sent. The cluster is locked.
func noMoveStarted(t *testing.T, c *esCluster) {
	t.Helper()
	if len(c.indices) > 1 {
		t.Errorf("a copy was left: %v", slices.Collect(maps.Keys(c.indices)))
	}
	for _, s := range c.q.changes() {
		if strings.Contains(s, "_bulk") || strings.Contains(s, "_pit") {
			t.Errorf("the move went on to %.120s", s)
		}
	}
}

// TestAnElasticsearchMoveThatCannotReadKeepsItsCopy: once the copy is made, a
// mapping or a point in time the cluster refuses, or one it answers without
// an id, is an error that hands the copy back to be recorded, and every
// document stays where it was.
func TestAnElasticsearchMoveThatCannotReadKeepsItsCopy(t *testing.T) {
	t.Parallel()
	for _, tc := range []esUnreadMove{
		{name: "mapping", want: "reading the mapping", refuse: func(_, p, _ string) int {
			return status(strings.HasSuffix(p, "/_mapping"), http.StatusInternalServerError)
		}},
		{name: "point in time", want: "opening a point in time", refuse: func(m, p, _ string) int {
			return status(strings.HasSuffix(p, "/_pit") && m == http.MethodPost, http.StatusForbidden)
		}},
		{name: "no id", want: "reading the point in time", noPIT: true},
		{name: "page", want: "reading the documents to move", refuse: func(_, p, _ string) int {
			return status(p == "_search", http.StatusServiceUnavailable)
		}},
		{name: "refresh", want: "_refresh", refuse: secondRefreshRefused(), moved: true},
		// On its second with an id, and holding what the sink never writes:
		// another writer's document.
		{
			name: "document", want: "reading document odd",
			odd: `{"@timestamp":"2026-11-14T10:00:00Z","run_id":19400000002,"labels":["a"]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t)
		})
	}
}

// secondRefreshRefused lets the clone's refresh through and refuses the one
// after the documents were moved or deleted.
func secondRefreshRefused() func(m, p, b string) int {
	refreshes := 0
	return func(_, p, _ string) int {
		if !strings.HasSuffix(p, "/_refresh") {
			return 0
		}
		refreshes++
		return status(refreshes > 1, http.StatusForbidden)
	}
}

// esUnreadMove is a move that made its copy and could not read or finish.
type esUnreadMove struct {
	name, want string
	refuse     func(m, p, b string) int
	// noPIT answers a point in time with no id; odd is a document of
	// another writer's; moved says the move got as far as moving.
	noPIT bool
	odd   string
	moved bool
}

func (tc esUnreadMove) check(t *testing.T) {
	t.Helper()
	c := newESCluster()
	ids := c.put(t, esRuns, esMoveRun(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), 19400000001))
	if tc.odd != "" {
		c.putRaw(t, esRuns, "odd", tc.odd)
		ids = append(ids, "odd")
	}
	c.refuse, c.pitWithoutID = tc.refuse, tc.noPIT
	aside, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), runsSpec, clearedAt)
	if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ErrUntouched) ||
		aside.Name != "ghchronicle-gh_workflow_run-20260929t101010" {
		t.Errorf("Move = %+v, %v, want the copy and an error naming %q", aside, err, tc.want)
	}
	if tc.moved {
		return
	}
	index := c.docs(esRuns)
	for _, id := range ids {
		if index[id] == nil || len(index) != len(ids) {
			t.Errorf("the index holds %v, want %v on their seconds", slices.Collect(maps.Keys(index)), ids)
		}
	}
}

// TestAnElasticsearchMoveSaysWhatItLeftOnTheSecond: a job whose url names no
// job carries no id a move can read, so it stays on its second, and since the
// store still counts it among the movable the move says so rather than
// reporting itself done.
func TestAnElasticsearchMoveSaysWhatItLeftOnTheSecond(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	jobs := MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id", MovedFrom: "url", Tags: []string{"full_name", "job_name"}}
	c := newESCluster()
	index := "ghchronicle-gh_workflow_job"
	job := func(when time.Time, url string) sink.Point {
		return sink.Point{
			Measurement: "gh_workflow_job", Time: when, Tags: map[string]string{"full_name": "o/r", "job_name": "build"},
			Fields: map[string]any{"url": url, "duration_seconds": int64(30)},
		}
	}
	movable := job(at, "https://github.com/o/r/actions/runs/7/job/55001")
	ids := c.put(t, index, movable, job(at.Add(time.Minute), "https://github.com/o/r/actions/runs/7"))
	_, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), jobs, clearedAt)
	if err == nil || !strings.Contains(err.Error(), "still there after the move") {
		t.Errorf("a move that left a document with a url on its second = %v", err)
	}
	moved := movable
	moved.Fields = maps.Clone(movable.Fields)
	moved.Fields["job_id"] = int64(55001)
	moved.Time = sink.Within(at, 55001)
	own, _ := sink.ElasticsearchDocument(moved)
	docs := c.docs(index)
	if docs[ids[0]] != nil || docs[own] == nil || docs[ids[1]] == nil {
		t.Errorf("after the move the index holds %v, want the job at its own instant and the url without one "+
			"on its second", slices.Collect(maps.Keys(docs)))
	}
	if n, _ := numberOf(docs[own]["job_id"]); n != 55001 {
		t.Errorf("the job moved from its url carries job_id %v", docs[own]["job_id"])
	}
}

// TestAnElasticsearchMoveWithNothingItCanMoveWritesNothing: a page whose
// every document carries a url that names no job sends no bulk at all, and
// the move says those documents are still on their seconds.
func TestAnElasticsearchMoveWithNothingItCanMoveWritesNothing(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	jobs := MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id", MovedFrom: "url", Tags: []string{"full_name", "job_name"}}
	c := newESCluster()
	id := c.put(t, "ghchronicle-gh_workflow_job", sink.Point{
		Measurement: "gh_workflow_job", Time: at, Tags: map[string]string{"full_name": "o/r", "job_name": "build"},
		Fields: map[string]any{"url": "https://github.com/o/r/actions/runs/7", "duration_seconds": int64(30)},
	})[0]
	aside, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), jobs, clearedAt)
	if err == nil || !strings.Contains(err.Error(), "still there after the move") || aside.Name == "" {
		t.Errorf("a move with nothing it can move = %+v, %v", aside, err)
	}
	if lines := c.bulkLines(); len(lines) > 0 || c.docs("ghchronicle-gh_workflow_job")[id] == nil {
		t.Errorf("a move with nothing it can move sent %v", lines)
	}
}

// TestAnElasticsearchBulkTurnedAwayWholeDeletesNothing: a bulk request the
// cluster refuses before reading an item, as it does one past
// http.max_content_length, fails the move before any delete.
func TestAnElasticsearchBulkTurnedAwayWholeDeletesNothing(t *testing.T) {
	t.Parallel()
	c := newESCluster()
	id := c.put(t, esRuns, esMoveRun(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), 19400000001))[0]
	c.refuse = func(_, p, _ string) int { return status(p == "_bulk", http.StatusRequestEntityTooLarge) }
	aside, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), runsSpec, clearedAt)
	if err == nil || !strings.Contains(err.Error(), "writing the documents at their own instants: 413") || aside.Name == "" {
		t.Errorf("a move whose bulk was turned away = %+v, %v", aside, err)
	}
	if index := c.docs(esRuns); len(index) != 1 || index[id] == nil {
		t.Errorf("after a bulk turned away the index holds %v", slices.Collect(maps.Keys(index)))
	}
}

// TestACopyWhoseBlockStaysOnIsPurged: a clone made whole whose block the
// cluster will not take off the index again is purged, so that no copy is
// recorded of a move that never started, and the error says the block is
// still on.
func TestACopyWhoseBlockStaysOnIsPurged(t *testing.T) {
	t.Parallel()
	c := newESCluster()
	c.put(t, esRuns, esMoveRun(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), 19400000001))
	c.refuse = func(m, p, _ string) int {
		return status(m == http.MethodPut && strings.HasSuffix(p, "/_settings"), http.StatusForbidden)
	}
	aside, err := (&elastic{sink: c.serve(t)}).Move(t.Context(), runsSpec, clearedAt)
	if !errors.Is(err, ErrUntouched) || !strings.Contains(err.Error(), "_settings") || aside.Name != "" {
		t.Errorf("a move whose block stayed on = %+v, %v", aside, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.indices[esRuns] == nil {
		t.Error("the index went with the copy")
	}
	noMoveStarted(t, c)
}

// esDrop is the identity of a document a Finder read, with its _id.
func esDrop(id string, at time.Time) Identity {
	return Identity{ID: id, Time: at, Tags: map[string]string{"full_name": "o/r"}}
}

// TestAnElasticsearchPruneDeletesByTheThousand: more documents than one bulk
// carries are counted and deleted a thousand at a time, each _id once
// however often it is named, one already gone answers 404 and is no error,
// and every other document stays.
func TestAnElasticsearchPruneDeletesByTheThousand(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC)
	c := newESCluster()
	var points []sink.Point
	for n := range int64(esMovePage + 200) {
		points = append(points, esRun(at.Add(time.Duration(n)*time.Second+123*time.Millisecond), 100+n, 1, "action_required"))
	}
	ids := c.put(t, esRuns, points...)
	kept := c.put(t, esRuns, esRun(at.Add(-time.Hour), 99, 1, "success"))[0]
	var drop []Identity
	for _, id := range ids {
		drop = append(drop, esDrop(id, at))
	}
	drop = append(drop, drop[0], esDrop("gone-already", at))
	aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(),
		PruneSpec{Measurement: "gh_workflow_run", Tags: runTags, Drop: drop}, clearedAt)
	if err != nil || aside.Name != "ghchronicle-gh_workflow_run-20260929t101010" {
		t.Fatalf("Prune = %+v, %v", aside, err)
	}
	if index := c.docs(esRuns); len(index) != 1 || index[kept] == nil {
		t.Errorf("after the prune the index holds %d documents, want the one not named", len(index))
	}
	if n := len(c.docs(aside.Name)); n != len(ids)+1 {
		t.Errorf("the copy holds %d documents, want %d", n, len(ids)+1)
	}
	deletes, requests := map[string]int{}, 0
	for _, line := range c.bulkLines() {
		deletes[line[1]]++
	}
	for _, s := range c.q.changes() {
		if strings.HasPrefix(s, "POST /_bulk ") {
			requests++
		}
	}
	if len(deletes) != len(ids)+1 || deletes[ids[0]] != 1 || requests != 2 {
		t.Errorf("the prune deleted %d _ids in %d requests, %s %d times", len(deletes), requests, ids[0], deletes[ids[0]])
	}
}

// esPruneAt is the instant the documents a prune names are dated.
var esPruneAt = time.Date(2026, 10, 16, 9, 0, 0, 123_000_000, time.UTC)

// esPruneOf is a prune of the runs that names the documents given.
func esPruneOf(ids ...string) PruneSpec {
	s := PruneSpec{Measurement: "gh_workflow_run", Tags: runTags}
	for _, id := range ids {
		s.Drop = append(s.Drop, esDrop(id, esPruneAt))
	}
	return s
}

// TestAnElasticsearchPruneRefusedBeforeItDeletes: nothing named in the index
// is no copy and no change, and a name that is not one measurement's, a
// count or a block the cluster refuses leave it as it was.
func TestAnElasticsearchPruneRefusedBeforeItDeletes(t *testing.T) {
	t.Parallel()
	at := esPruneAt
	t.Run("nothing named", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		c.put(t, esRuns, esRun(at, 101, 1, "action_required"))
		aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), esPruneOf("not-here"), clearedAt)
		if err != nil || aside.Name != "" || len(c.q.changes()) > 0 {
			t.Errorf("a prune of nothing the index holds = %+v, %v after %v", aside, err, c.q.changes())
		}
	})
	t.Run("name", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		s := esPruneOf("a")
		s.Measurement = "gh_workflow_run,gh_repo"
		if _, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), s, clearedAt); !errors.Is(err, ErrUntouched) ||
			len(c.q.seen) > 0 {
			t.Errorf("a prune of two indices at once = %v after %v", err, c.q.seen)
		}
	})
	t.Run("count", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		id := c.put(t, esRuns, esRun(at, 101, 1, "action_required"))[0]
		c.refuse = func(_, p, _ string) int { return status(strings.HasSuffix(p, "/_count"), http.StatusForbidden) }
		if aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), esPruneOf(id), clearedAt); !errors.Is(err, ErrUntouched) ||
			aside.Name != "" || len(c.q.changes()) > 0 {
			t.Errorf("a prune whose count was refused = %+v, %v", aside, err)
		}
	})
	t.Run("block", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		id := c.put(t, esRuns, esRun(at, 101, 1, "action_required"))[0]
		c.refuse = func(m, p, _ string) int {
			return status(m == http.MethodPut && strings.HasSuffix(p, "/_block/write"), http.StatusForbidden)
		}
		aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), esPruneOf(id), clearedAt)
		if !errors.Is(err, ErrUntouched) || aside.Name != "" || c.docs(esRuns)[id] == nil || len(c.bulkLines()) > 0 {
			t.Errorf("a prune whose block was refused = %+v, %v", aside, err)
		}
	})
}

// TestAnElasticsearchPruneSaysWhatItCouldNotDelete: a delete item that
// fails, a refresh refused after the deletes, and a document written again by
// the sink before the count after them, are errors that hand the copy back.
func TestAnElasticsearchPruneSaysWhatItCouldNotDelete(t *testing.T) {
	t.Parallel()
	at := esPruneAt
	spec := esPruneOf
	t.Run("item", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		id := c.put(t, esRuns, esRun(at, 101, 1, "action_required"))[0]
		c.item = func(op, _ string) (int, string, string) {
			return http.StatusTooManyRequests, "es_rejected_execution_exception", "rejected execution"
		}
		aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), spec(id), clearedAt)
		if err == nil || aside.Name == "" || errors.Is(err, ErrUntouched) ||
			!strings.Contains(err.Error(), "deleting the documents named: delete "+id+" answered 429: rejected execution") {
			t.Errorf("a prune whose delete was refused = %+v, %v", aside, err)
		}
	})
	t.Run("refresh", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		id := c.put(t, esRuns, esRun(at, 101, 1, "action_required"))[0]
		c.refuse = secondRefreshRefused()
		aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), spec(id), clearedAt)
		if err == nil || errors.Is(err, ErrUntouched) || aside.Name == "" || !strings.Contains(err.Error(), "_refresh") {
			t.Errorf("a prune whose refresh was refused = %+v, %v", aside, err)
		}
	})
	t.Run("written again", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		run := esRun(at, 101, 1, "action_required")
		id := c.put(t, esRuns, run)[0]
		_, source := sink.ElasticsearchDocument(run)
		c.afterRefresh = func(index string, docs map[string]map[string]any) {
			if index == esRuns && docs[id] == nil {
				docs[id] = source
			}
		}
		aside, err := (&elastic{sink: c.serve(t)}).Prune(t.Context(), spec(id), clearedAt)
		if err == nil || aside.Name == "" || !strings.Contains(err.Error(), "1 of the documents of gh_workflow_run") {
			t.Errorf("a prune whose document came back = %+v, %v", aside, err)
		}
	})
}
