package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLokiSendsOnlyEvents(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_star", Tags: map[string]string{"full_name": "o/r"},
			Fields: map[string]any{"stargazer": "someone", "starred": 1}, Time: now,
		},
		// A gauge, not an event. Sending it would make the log a slow copy of
		// the metrics.
		{
			Measurement: "gh_repo", Tags: map[string]string{"full_name": "o/r"},
			Fields: map[string]any{"stars": 3}, Time: now,
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(got.Streams) != 1 {
		t.Fatalf("streams = %d, want 1", len(got.Streams))
	}
	if got.Streams[0].Stream["kind"] != "star" {
		t.Errorf("kind = %q", got.Streams[0].Stream["kind"])
	}
	line := got.Streams[0].Values[0][1]
	if !strings.HasPrefix(line, "someone starred o/r") {
		t.Errorf("line does not read as a sentence: %q", line)
	}
	if !strings.Contains(line, `stargazer="someone"`) {
		t.Errorf("line carries no structured pairs: %q", line)
	}
}

func TestLokiOrdersEntriesInEachStream(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	// Deliberately out of order: Loki rejects a stream whose entries descend.
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{Measurement: "gh_star", Tags: map[string]string{}, Fields: map[string]any{"stargazer": "b", "starred": 1}, Time: now},
		{Measurement: "gh_star", Tags: map[string]string{}, Fields: map[string]any{"stargazer": "a", "starred": 1}, Time: now.Add(-time.Minute)},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	v := got.Streams[0].Values
	if len(v) != 2 || v[0][0] >= v[1][0] {
		t.Errorf("entries are not ascending: %v", v)
	}
}

// TestLokiPushesAPointAtItsEvent: a point with an Event is sent at it rather
// than at its row's instant, and the entries of one instant keep the order
// they were handed in, which is the order a job printed the lines without a
// timestamp that share its completed_at.
func TestLokiPushesAPointAtItsEvent(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	completed := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	var points []Point
	var want []string
	// Enough lines, between stamped ones handed newest first, that a sort
	// that is not stable reorders them.
	for i := range 200 {
		line := fmt.Sprintf("line %03d", i)
		points = append(points, Point{
			Measurement: "gh_job_log", Tags: map[string]string{"run": "1"},
			Fields: map[string]any{"line": line},
			Time:   completed.Add(-time.Duration(200-i) * time.Microsecond), Event: completed,
		}, Point{
			Measurement: "gh_job_log", Tags: map[string]string{"run": "1"},
			Fields: map[string]any{"line": "stamped"}, Time: completed.Add(-time.Duration(i+1) * time.Second),
		})
		want = append(want, line)
	}
	if _, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), points); err != nil {
		t.Fatalf("write: %v", err)
	}
	v := got.Streams[0].Values
	if len(v) != len(points) {
		t.Fatalf("pushed %d entries, want %d", len(v), len(points))
	}
	for i, e := range v[:200] {
		if want := strconv.FormatInt(completed.Add(-time.Duration(200-i)*time.Second).UnixNano(), 10); e[0] != want ||
			!strings.HasPrefix(e[1], "stamped") {
			t.Fatalf("entry %d is %s %q, want a point without an Event at its own instant, %s", i, e[0], e[1], want)
		}
	}
	at := strconv.FormatInt(completed.UnixNano(), 10)
	var order []string
	for _, e := range v[200:] {
		if e[0] != at {
			t.Fatalf("an entry is at %s, want its Event %s", e[0], at)
		}
		order = append(order, strings.SplitN(e[1], " run=", 2)[0])
	}
	if !slices.Equal(order, want) {
		t.Errorf("the entries of one instant are pushed in another order than they were handed in")
	}
}

func TestLokiDropsEntriesLokiWouldReject(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	// A star from years ago is normal here: the collector recovers the whole
	// history. Loki refuses the entire push for one such line, so the sink has
	// to leave it out rather than lose the batch.
	_, err := NewLoki(srv.URL, "", nil, 0, 24*time.Hour, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_star", Tags: map[string]string{},
			Fields: map[string]any{"stargazer": "old", "starred": 1}, Time: now.AddDate(-3, 0, 0),
		},
		{
			Measurement: "gh_star", Tags: map[string]string{},
			Fields: map[string]any{"stargazer": "new", "starred": 1}, Time: now,
		},
	})
	var dropped *DroppedError
	if !errors.As(err, &dropped) || dropped.N != 1 {
		t.Fatalf("err = %v, want a DroppedError reporting one entry", err)
	}
	if len(got.Streams) != 1 || len(got.Streams[0].Values) != 1 {
		t.Errorf("the recent entry must still be sent, got %+v", got.Streams)
	}
}

func TestLokiReportsWhenEverythingWasTooOld(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	_, err := NewLoki(srv.URL, "", nil, 0, time.Hour, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_star", Tags: map[string]string{},
			Fields: map[string]any{"stargazer": "old", "starred": 1}, Time: time.Now().AddDate(-1, 0, 0),
		},
	})
	if _, ok := errors.AsType[*DroppedError](err); !ok {
		t.Fatalf("err = %v, want a DroppedError", err)
	}
	if called {
		t.Error("an empty push must not be sent at all")
	}
}

func TestLokiRefusesToFallBehindItsOwnStream(t *testing.T) {
	var pushes []lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p lokiPush
		_ = json.Unmarshal(raw, &p)
		pushes = append(pushes, p)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	l := NewLoki(srv.URL, "", nil, 0, 30*time.Minute, 0)

	// A recent entry establishes the stream's high-water mark.
	if _, err := l.Write(context.Background(), []Point{
		{
			Measurement: "gh_star", Tags: map[string]string{},
			Fields: map[string]any{"stargazer": "new", "starred": 1}, Time: now,
		},
	}); err != nil {
		t.Fatalf("first push: %v", err)
	}

	// Loki refuses an entry more than its out-of-order window behind the
	// newest one already in that stream, even when the entry is well inside
	// reject_old_samples_max_age. Measured against a real Loki 3: a stream
	// holding 19:14 rejected 00:35 of the same day.
	_, err := l.Write(context.Background(), []Point{
		{
			Measurement: "gh_star", Tags: map[string]string{},
			Fields: map[string]any{"stargazer": "behind", "starred": 1}, Time: now.Add(-45 * time.Minute),
		},
	})
	var dropped *DroppedError
	if !errors.As(err, &dropped) || dropped.N != 1 {
		t.Fatalf("err = %v, want a DroppedError reporting one entry behind the watermark", err)
	}
	if len(pushes) != 1 {
		t.Errorf("the second push had nothing to send, got %d pushes", len(pushes))
	}
}

// TestLokiSendsABatchWiderThanTheWindowOldestFirst holds admit to what Loki
// does with one push, which is not what this sink used to assume. It judged
// every entry of a batch against the batch's own newest and dropped what was
// more than MaxAge behind it; Loki judges each entry against the newest one
// before it, and push sends a stream oldest first. Measured against Loki
// 3.7.7 with its default limits: a push of entries from 23 hours, 12 hours and
// a minute ago into an empty stream was taken whole. Only a lookback can make
// a batch wider than MaxAge, and there the old rule lost the older of two
// releases one pass carried.
func TestLokiSendsABatchWiderThanTheWindowOldestFirst(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	l := NewLoki(url, "", nil, 0, time.Hour, 0)
	l.Lookback = map[string]time.Duration{"release": 7 * time.Hour}
	fresh, missed := now.Add(-10*time.Minute), now.Add(-5*time.Hour-50*time.Minute)
	if _, err := l.Write(context.Background(), []Point{
		releaseAt("v2.0.0", fresh), releaseAt("v1.9.0", missed),
	}); err != nil {
		t.Fatalf("Write = %v, want both releases sent", err)
	}
	if len(rec.pushes) != 1 || len(rec.pushes[0].Streams) != 1 {
		t.Fatalf("pushes = %+v, want one stream", rec.pushes)
	}
	values := rec.pushes[0].Streams[0].Values
	if len(values) != 2 || values[0][0] != strconv.FormatInt(missed.UnixNano(), 10) ||
		values[1][0] != strconv.FormatInt(fresh.UnixNano(), 10) {
		t.Errorf("the release stream carries %v, want the two releases oldest first", values)
	}
}

func TestLokiNamesTheWorkflowByItsPath(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	// A dynamic run, where the two candidates disagree the most: the path
	// identifies CodeQL and the name is whatever the pull request is called.
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_workflow_run",
			Tags: map[string]string{
				"workflow":  "dynamic/github-code-scanning/codeql",
				"full_name": "o/r", "conclusion": "failure",
			},
			Fields: map[string]any{"duration_seconds": 42, "name": "PR #495"},
			Time:   time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	line := got.Streams[0].Values[0][1]
	if !strings.HasPrefix(line, "dynamic/github-code-scanning/codeql on o/r: failure after 42s") {
		t.Errorf("the sentence must lead with the workflow's stable identity: %q", line)
	}
	if !strings.Contains(line, `name="PR #495"`) {
		t.Errorf("the human name still travels in the structured half: %q", line)
	}
}

// TestLokiSaysNoDurationOfARunWithoutOne: a run GitHub moved whose timing it no
// longer serves is written without duration_seconds, and its sentence ends at
// the conclusion rather than at "after s".
func TestLokiSaysNoDurationOfARunWithoutOne(t *testing.T) {
	msg := lokiEvents["gh_workflow_run"].message(Point{
		Measurement: "gh_workflow_run",
		Tags:        map[string]string{"workflow": "ci.yml", "full_name": "o/r", "conclusion": "success"},
		Fields:      map[string]any{"run_id": 1},
	})
	if msg != "ci.yml on o/r: success" {
		t.Errorf("message = %q, want it to end at the conclusion", msg)
	}
}

// TestLokiSaysARunNobodyApprovedRanNothing: GitHub concludes failure a run
// that waited 30 days for approval, and it ran nothing. The sentence says so
// in place of a duration, and a skipped run that listed no job says only
// what it always said.
func TestLokiSaysARunNobodyApprovedRanNothing(t *testing.T) {
	say := func(conclusion string) string {
		return lokiEvents["gh_workflow_run"].message(Point{
			Measurement: "gh_workflow_run",
			Tags:        map[string]string{"workflow": "ci.yml", "full_name": "o/r", "conclusion": conclusion},
			Fields:      map[string]any{"run_id": 1, "jobless": true},
		})
	}
	if msg := say("failure"); msg != "ci.yml on o/r: failure without running a job" {
		t.Errorf("message = %q", msg)
	}
	if msg := say("skipped"); msg != "ci.yml on o/r: skipped" {
		t.Errorf("message = %q", msg)
	}
}

// TestLokiSendsARunReadAgainAsTheLineAnEarlierReleaseSent: 2.11.0 writes
// jobless on every run, and Loki keeps a line of another text at the same
// instant beside the one it holds, so a run 2.10.0 sent and the first pass
// after the upgrade reads again would be two lines. While false the field is
// not said; true, the line says it twice, in the sentence and in the field.
func TestLokiSendsARunReadAgainAsTheLineAnEarlierReleaseSent(t *testing.T) {
	at := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	run := func(fields map[string]any) Point {
		return Point{
			Measurement: "gh_workflow_run",
			Tags:        map[string]string{"workflow": "ci.yml", "full_name": "o/r", "conclusion": "failure"},
			Fields:      fields,
			Time:        at,
		}
	}
	before := run(map[string]any{"run_id": 1, "duration_seconds": 42})
	after := run(map[string]any{"run_id": 1, "duration_seconds": 42, "jobless": false})
	l := NewLoki("http://loki.invalid", "", nil, 0, 0, 0)
	lines, _ := l.eventsByStream([]Point{before, after})
	got := lines["workflow_run"]
	if len(got) != 2 || got[0].line != got[1].line {
		t.Fatalf("lines = %+v, want one text twice", got)
	}
	if _, ok := after.Fields["jobless"]; !ok {
		t.Error("the point handed to Loki lost its field: said must work on a copy")
	}
	lines, _ = l.eventsByStream([]Point{run(map[string]any{"run_id": 2, "jobless": true})})
	if line := lines["workflow_run"][0].line; !strings.Contains(line, "without running a job") ||
		!strings.Contains(line, "jobless=true") {
		t.Errorf("line = %q, want a run that ran nothing to say so", line)
	}
}

// TestEveryDatedItemIsRenderedOrRefused is the forcing function for the event
// table.
//
// eventsByStream drops what it has no rule for without a word, which is right
// for a gauge and wrong for an event: gh_deployment and gh_review_thread were
// dated events with no rendering for months, and the fourth table in this
// repository to mirror the collectors and go stale unannounced. The reduction
// already decides which measurements are dated items, one per fact, so that
// list is the domain here and a new one cannot be added without answering the
// question.
func TestEveryDatedItemIsRenderedOrRefused(t *testing.T) {
	for _, m := range datedItems() {
		_, rendered := lokiEvents[m]
		why, refused := lokiNotEvents[m]
		switch {
		case rendered && refused:
			t.Errorf("%s is both rendered and refused: %q", m, why)
		case !rendered && !refused:
			t.Errorf("%s is a dated item (promRules counts it) and Loki does nothing with it. "+
				"eventsByStream drops it silently, so the log simply lacks it and nothing says so. "+
				"Give it a rendering in lokiEvents, or a reason in lokiNotEvents. "+
				"A reason is a decision; absence is an accident.", m)
		}
	}
}

// TestNoRefusalOutlivesItsMeasurement is the other direction. A refusal for a
// measurement that no longer exists, or one that has since been rendered, is a
// reason nobody will read and a decision that is no longer being made.
func TestNoRefusalOutlivesItsMeasurement(t *testing.T) {
	dated := map[string]bool{}
	for _, m := range datedItems() {
		dated[m] = true
	}
	for _, m := range sortedKeys2(lokiNotEvents) {
		why := lokiNotEvents[m]
		if !dated[m] {
			t.Errorf("lokiNotEvents refuses %s, which promRules does not count as a dated item", m)
		}
		if _, rendered := lokiEvents[m]; rendered {
			t.Errorf("lokiNotEvents refuses %s and lokiEvents renders it", m)
		}
		if strings.TrimSpace(why) == "" {
			t.Errorf("%s is refused with no reason, which is the silence this table replaces", m)
		}
		if strings.Contains(why, "—") {
			t.Errorf("%s: no em dash characters anywhere in this repository", m)
		}
	}
}

// TestEveryRenderingHasACollector catches the third way this table rots: a
// rendering for a measurement nothing writes any more, which is a stream that
// can never appear and a line of code nobody can test.
func TestEveryRenderingHasACollector(t *testing.T) {
	written := measurementsInCollectors(t)
	rendered := make([]string, 0, len(lokiEvents))
	for m := range lokiEvents {
		rendered = append(rendered, m)
	}
	sort.Strings(rendered)
	for _, m := range rendered {
		if _, ok := written[m]; !ok {
			t.Errorf("lokiEvents renders %s, which no collector writes any more", m)
		}
	}
}

// datedItems is every measurement the reduction counts, which is its own
// definition of a point per fact dated when the fact happened.
func datedItems() []string {
	var out []string
	for m, r := range promRules {
		if r.mode == count {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// TestLokiRendersTheTwoDatedEventsThatHadNoLine checks the sentences, not only
// that a stream appeared: a rendering that reads the wrong tag produces a
// perfectly valid line saying nothing, which is how the workflow name got into
// these lines and had to come out again.
func TestLokiRendersTheTwoDatedEventsThatHadNoLine(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_deployment",
			Tags: map[string]string{
				"full_name": "o/r", "environment": "production", "deployment": "1234",
			},
			Fields: map[string]any{"deployments": 1, "creator": "octocat", "run_id": int64(9001), "outcome": "success"},
			Time:   now,
		},
		{
			Measurement: "gh_review_thread",
			Tags: map[string]string{
				"full_name": "o/r", "number": "494", "bot": "false",
			},
			Fields: map[string]any{"author_login": "reviewer", "path": "internal/sink/loki.go", "comments": 3, "resolved": 0},
			Time:   now,
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	lines := map[string]string{}
	for _, s := range got.Streams {
		if len(s.Values) != 1 {
			t.Fatalf("stream %q carries %d entries, want 1", s.Stream["kind"], len(s.Values))
		}
		lines[s.Stream["kind"]] = s.Values[0][1]
	}
	for kind, want := range map[string][]string{
		"deployment": {
			"octocat deployed o/r to production: success",
			`environment="production"`, "run_id=9001",
		},
		"review_thread": {
			"reviewer opened a thread on o/r#494 (internal/sink/loki.go), 3 comments",
			`bot="false"`, "resolved=0",
		},
	} {
		line, ok := lines[kind]
		if !ok {
			t.Errorf("no stream named %q; got %v", kind, lines)
			continue
		}
		for _, w := range want {
			if !strings.Contains(line, w) {
				t.Errorf("the %s line does not carry %q:\n%s", kind, w, line)
			}
		}
	}
}

// TestLokiRendersACodeScanningAnalysis pins the sentence of the one rendering
// whose verb was spelled the British way. A LogQL line filter is an exact
// substring match, so the spelling is part of what a reader greps for, and it
// is the same US spelling the rest of the repository uses.
func TestLokiRendersACodeScanningAnalysis(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_code_scanning_analysis",
			Tags: map[string]string{
				"full_name": "o/r", "tool": "CodeQL", "version": "2.20.0",
				"ref": "main", "category": "/language:go",
			},
			Fields: map[string]any{"analyses": 1, "results": 3, "rules": 40, "commit": "abc123"},
			Time:   time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(got.Streams) != 1 || len(got.Streams[0].Values) != 1 {
		t.Fatalf("expected one code_scanning entry, got %+v", got.Streams)
	}
	if kind := got.Streams[0].Stream["kind"]; kind != "code_scanning" {
		t.Errorf("kind = %q, want code_scanning", kind)
	}
	line := got.Streams[0].Values[0][1]
	if !strings.HasPrefix(line, "CodeQL analyzed o/r (main): 3 results") {
		t.Errorf("the code scanning line does not read as its sentence: %q", line)
	}
}

// TestLokiRendersARulesetVersion pins the sentence of the one dated event that
// is a change to a protection rather than to code: the line names the ruleset
// and the repository, and the actor the way GitHub names it, by type and id.
func TestLokiRendersARulesetVersion(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_ruleset_version",
			Tags: map[string]string{
				"full_name": "o/r", "ruleset": "Protect main", "target": "branch",
				"actor_type": "user",
			},
			Fields: map[string]any{
				"versions": 1, "version_id": int64(48940500), "ruleset_id": int64(21),
				"actor_id": int64(583231),
			},
			Time: time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(got.Streams) != 1 || len(got.Streams[0].Values) != 1 {
		t.Fatalf("expected one ruleset entry, got %+v", got.Streams)
	}
	if kind := got.Streams[0].Stream["kind"]; kind != "ruleset" {
		t.Errorf("kind = %q, want ruleset", kind)
	}
	line := got.Streams[0].Values[0][1]
	if !strings.HasPrefix(line, "ruleset Protect main of o/r saved by user 583231") {
		t.Errorf("the ruleset line does not read as its sentence: %q", line)
	}
	if !strings.Contains(line, "version_id=48940500") {
		t.Errorf("the ruleset line does not carry the version in its tail: %q", line)
	}
}

// TestLokiRendersAPushPastTheRules pins the sentence of a bypass and of a
// blocked push: who, which rules, which ref, which repository. The rules are
// the suite row's own field, so the one line says what the per-rule rows say.
func TestLokiRendersAPushPastTheRules(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_rule_suite",
			Tags:        map[string]string{"full_name": "o/r", "result": "bypass", "ref_type": "branch"},
			Fields: map[string]any{
				"suites": 1, "suite_id": int64(5462078537), "ref": "refs/heads/main", "actor_login": "octocat",
				"failed_rules": "pull_request,required_status_checks",
			},
			Time: now.Add(-time.Minute),
		},
		{
			Measurement: "gh_rule_suite",
			Tags:        map[string]string{"full_name": "o/r", "result": "fail", "ref_type": "branch"},
			Fields: map[string]any{
				"suites": 1, "ref": "refs/heads/main", "failed_rules": "non_fast_forward", "actor_login": "hubot",
			},
			Time: now,
		},
		{
			Measurement: "gh_rule_failure",
			Tags:        map[string]string{"full_name": "o/r", "result": "fail", "rule_type": "non_fast_forward"},
			Fields:      map[string]any{"failures": 1},
			Time:        now,
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(got.Streams) != 1 || len(got.Streams[0].Values) != 2 {
		t.Fatalf("expected the two pushes in one stream and no line per rule, got %+v", got.Streams)
	}
	if kind := got.Streams[0].Stream["kind"]; kind != "rule_suite" {
		t.Errorf("kind = %q, want rule_suite", kind)
	}
	lines := []string{got.Streams[0].Values[0][1], got.Streams[0].Values[1][1]}
	for _, want := range []string{
		"octocat bypassed pull_request, required_status_checks pushing refs/heads/main of o/r",
		"hubot was blocked by non_fast_forward pushing refs/heads/main of o/r",
	} {
		if !strings.HasPrefix(lines[0], want) && !strings.HasPrefix(lines[1], want) {
			t.Errorf("no line reads %q: %q", want, lines)
		}
	}
}

// TestLokiReadsTheDemotedStatesFromFields pins the sentences whose state
// moved from a tag to a field: an alert's state, whether a discussion has its
// answer, the branch a repository activity touched, and a review's state.
// Each was read with tagOf, which answers the empty string for a field, so the
// line would have said "state " and "answered " with nothing after them.
func TestLokiReadsTheDemotedStatesFromFields(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	now := time.Now()
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_dependabot_alert_item",
			Tags:        map[string]string{"package": "vite", "full_name": "o/r", "ecosystem": "npm"},
			Fields:      map[string]any{"alerts": 1, "alert_state": "fixed", "alert_severity": "high"},
			Time:        now,
		},
		{
			Measurement: "gh_discussion",
			Tags:        map[string]string{"full_name": "o/r", "category": "Q&A"},
			Fields:      map[string]any{"comments": 1, "has_answer": true},
			Time:        now.Add(time.Second),
		},
		{
			Measurement: "gh_repo_activity",
			Tags:        map[string]string{"activity": "force_push", "full_name": "o/r"},
			Fields:      map[string]any{"events": 1, "ref_name": "feature/x", "actor_login": "octocat"},
			Time:        now.Add(2 * time.Second),
		},
		{
			Measurement: "gh_pull_request_review",
			Tags:        map[string]string{"full_name": "o/r", "number": "42"},
			Fields:      map[string]any{"reviews": 1, "review_state": "DISMISSED", "reviewer_login": "bob"},
			Time:        now.Add(3 * time.Second),
		},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	var lines []string
	for _, s := range got.Streams {
		for _, v := range s.Values {
			lines = append(lines, v[1])
		}
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"high alert on vite in o/r (npm), state fixed",
		"discussion in o/r (Q&A), answered true",
		"force_push feature/x on o/r by octocat",
		"bob reviewed o/r#42: dismissed",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("no line reads %q in:\n%s", want, joined)
		}
	}
}

// TestLokiNamesAStarredRepositorysLanguageByItsField: the language moved from
// a tag to the field repo_language in 2.10.0, so the line's tail says it under
// that name, and the sentence, which never named it, is unchanged.
func TestLokiNamesAStarredRepositorysLanguageByItsField(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{{
		Measurement: "gh_star_given",
		Tags:        map[string]string{"user": "octocat", "full_name": "golang/go", "owner": "golang", "repo": "go"},
		Fields:      map[string]any{"stars": 1, "repo_stars": 125000, "repo_language": "Go"},
		Time:        time.Now(),
	}})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(got.Streams) != 1 || len(got.Streams[0].Values) != 1 {
		t.Fatalf("pushed %+v, want one line", got.Streams)
	}
	line := got.Streams[0].Values[0][1]
	if !strings.HasPrefix(line, "octocat starred golang/go") || !strings.Contains(line, `repo_language="Go"`) ||
		strings.Contains(line, " language=") {
		t.Errorf("the line reads %q", line)
	}
}

// TestLokiNamesACommitsAuthorByItsField: the author is the field
// commit_author since 2.12.0, and a point handed to Loki carries no author
// tag, so the sentence reads the field.
func TestLokiNamesACommitsAuthorByItsField(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{{
		Measurement: "gh_commit",
		Tags:        map[string]string{"owner": "o", "repo": "r", "full_name": "o/r", "sha": "3fa2df962b9d", "signature": "VALID"},
		Fields: map[string]any{
			"commit_author": "zgy", "default_branch": "main", "headline": "fix: a thing", "additions": 3, "deletions": 1,
		},
		Time: time.Now(),
	}})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(got.Streams) != 1 || len(got.Streams[0].Values) != 1 {
		t.Fatalf("pushed %+v, want one line", got.Streams)
	}
	if line := got.Streams[0].Values[0][1]; !strings.HasPrefix(line, "3fa2df962b9d zgy: fix: a thing (+3 -1)") {
		t.Errorf("the line reads %q", line)
	}
}

// TestLokiSaysWhatHappenedToAnExternalContribution walks every kind, state and
// merged flag an outbound item can carry, through Write, since what matters is
// the line Loki is sent or that none is. Every line used to read "USER merged
// REPO#N", open issues included, when who merged a pull request in someone
// else's repository is not in the row and is seldom its author. The three
// closings the searches produce and a discussion's closing each get their own
// sentence, and a closed row
// that contradicts itself, an issue merged or a pull request whose state and
// merged flag disagree, gets the neutral one, as does a closing of a kind
// nobody wrote. A row whose state is not a closing sends nothing: an open
// item's row is stamped at the start of every day it is seen open, which is a
// reading and not something that happened.
func TestLokiSaysWhatHappenedToAnExternalContribution(t *testing.T) {
	const neutral = "octocat's contribution o/r#%d"
	cases := []struct {
		kind, state string
		merged      any
		want        string // "" is no line at all
	}{
		{"pull_request", "open", nil, ""},
		{"pull_request", "merged", 1, "octocat's pull request o/r#%d was merged"},
		{"pull_request", "closed", nil, "octocat's pull request o/r#%d was closed without merging"},
		{"issue", "open", nil, ""},
		{"issue", "closed", nil, "octocat's issue o/r#%d was closed"},
		{"discussion", "open", nil, ""},
		{"discussion", "closed", nil, "octocat's discussion o/r#%d was closed"},

		{"pull_request", "open", 1, ""},
		{"pull_request", "merged", nil, neutral},
		{"pull_request", "closed", 1, neutral},
		{"issue", "open", 1, ""},
		{"issue", "closed", 1, neutral},
		{"issue", "merged", nil, neutral},
		{"issue", "merged", 1, neutral},

		{"discussion", "closed", 1, neutral},
		{"discussion", "merged", nil, neutral},
		{"pull_request", "draft", nil, ""},
		{"", "", nil, ""},
	}
	now := time.Now()
	points := make([]Point, 0, len(cases))
	for i, c := range cases {
		fields := map[string]any{"contributions": 1}
		if c.merged != nil {
			fields["merged"] = c.merged
		}
		points = append(points, Point{
			Measurement: "gh_external_contribution",
			Tags: map[string]string{
				"user": "octocat", "full_name": "o/r", "owner": "o", "repo": "r",
				"number": strconv.Itoa(i + 1), "kind": c.kind, "state": c.state,
			},
			Fields: fields, Time: now.Add(-time.Duration(i) * time.Second),
		})
	}
	rec, url := newLokiRecorder(t, 0)
	if _, err := NewLoki(url, "", nil, 0, 0, 0).Write(context.Background(), points); err != nil {
		t.Fatalf("Write = %v, want every line sent and nothing counted as dropped", err)
	}
	sent := map[string]string{}
	for _, push := range rec.pushes {
		for _, s := range push.Streams {
			for _, v := range s.Values {
				_, tail, _ := strings.Cut(v[1], ` number="`)
				number, _, _ := strings.Cut(tail, `"`)
				sent[number] = v[1]
			}
		}
	}
	for i, c := range cases {
		line, ok := sent[strconv.Itoa(i+1)]
		switch {
		case c.want == "" && ok:
			t.Errorf("kind %q, state %q, merged %v: sent %q, want no line", c.kind, c.state, c.merged, line)
		case c.want == "":
		case !ok:
			t.Errorf("kind %q, state %q, merged %v: no line, want %q", c.kind, c.state, c.merged, fmt.Sprintf(c.want, i+1))
		case !strings.HasPrefix(line, fmt.Sprintf(c.want, i+1)+" "):
			t.Errorf("kind %q, state %q, merged %v: line = %q, want it to read %q",
				c.kind, c.state, c.merged, line, fmt.Sprintf(c.want, i+1))
		}
	}
}

// TestLokiSendsNothingForAnOpenContribution holds the daily row of an item
// still open to what it is, a reading and not an event: nothing is sent for
// it, and nothing is counted as dropped either, since it was never going to be
// sent. Its row is stamped at 00:00 UTC every day the item is seen open, so
// its line reached Loki only when an outbound pass fell in the first hour of
// the UTC day: measured in production on 2026-09-28, the pass before midnight
// ran at 23:59 UTC and the next at 01:01, and the stream held no line that day.
// Opening the item is already a line of the account's event feed.
func TestLokiSendsNothingForAnOpenContribution(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	open := func(number string, at time.Time) Point {
		return Point{
			Measurement: "gh_external_contribution",
			Tags: map[string]string{
				"user": "octocat", "full_name": "o/r", "owner": "o", "repo": "r",
				"number": number, "kind": "pull_request", "state": "open",
			},
			Fields: map[string]any{"contributions": 1}, Time: at,
		}
	}
	written, err := NewLoki(url, "", nil, 0, time.Hour, 0).Write(context.Background(), []Point{
		open("7", now.Add(-10*time.Minute)), open("8", now.Add(-3*time.Hour)),
	})
	if err != nil {
		t.Errorf("Write = %v, want no error: an open row is not an entry the horizon left out", err)
	}
	if written != 0 || len(rec.pushes) != 0 {
		t.Errorf("wrote %d lines in %d pushes for two open items, want none: %+v", written, len(rec.pushes), rec.pushes)
	}
}

// TestLokiSendsAFixOnlyOnceItIsSettled: an open fix in an advisory's private
// fork is a daily snapshot rewritten every pass, and a line for each would say
// every hour for the whole embargo that nothing happened.
func TestLokiSendsAFixOnlyOnceItIsSettled(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	fix := func(number, state string) Point {
		return Point{
			Measurement: "gh_advisory_fix",
			Tags: map[string]string{
				"user": "octocat", "full_name": "o/r", "owner": "o", "repo": "r",
				"ghsa": "GHSA-aaaa-bbbb-cccc", "number": number,
			},
			Fields: map[string]any{"fix_state": state, "merged": 0}, Time: now.Add(-time.Minute),
		}
	}
	written, err := NewLoki(url, "", nil, 0, time.Hour, 0).Write(context.Background(), []Point{
		fix("1", "open"), fix("2", "merged"), fix("3", "unknown"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, p := range rec.pushes {
		for _, s := range p.Streams {
			for _, v := range s.Values {
				lines = append(lines, v[1])
			}
		}
	}
	if written != 2 || len(lines) != 2 || strings.Contains(strings.Join(lines, "\n"), "#1 ") {
		t.Errorf("wrote %d lines %q, want the merged and the unknown fix and not the open one", written, lines)
	}
}

// lokiRecorder is a push endpoint that keeps every push and answers each with
// status, or 204 when status is zero.
type lokiRecorder struct {
	pushes  []lokiPush
	tenants []string
	status  int
}

func newLokiRecorder(t *testing.T, status int) (*lokiRecorder, string) {
	t.Helper()
	rec := &lokiRecorder{status: status}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p lokiPush
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Errorf("body: %v", err)
		}
		rec.pushes = append(rec.pushes, p)
		rec.tenants = append(rec.tenants, r.Header.Get("X-Scope-OrgID"))
		if rec.status != 0 {
			w.WriteHeader(rec.status)
			_, _ = io.WriteString(w, " too many streams ")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return rec, srv.URL
}

// starAt is one star event by user at the given time.
func starAt(user string, at time.Time) Point {
	return Point{
		Measurement: "gh_star", Tags: map[string]string{"full_name": "o/r"},
		Fields: map[string]any{"stargazer": user, "starred": 1}, Time: at,
	}
}

// TestNewLokiFillsInOnlyWhatWasLeftOut gives a zero batch, horizon and timeout
// their documented values, adds the job label only when none was given, and
// keeps everything that was set.
func TestNewLokiFillsInOnlyWhatWasLeftOut(t *testing.T) {
	l := NewLoki("http://loki.test/loki/api/v1/push", "", nil, 0, 0, 0)
	if l.Batch != 1000 || l.MaxAge != time.Hour || l.client.Timeout != 30*time.Second || l.Labels["job"] != "ghchronicle" {
		t.Errorf("defaults = batch %d, max age %v, timeout %v, labels %v", l.Batch, l.MaxAge, l.client.Timeout, l.Labels)
	}
	if l.Name() != "loki" || l.Close() != nil {
		t.Errorf("Name = %q, want loki, and a Close with nothing to close", l.Name())
	}
	l = NewLoki("http://loki.test/loki/api/v1/push", "", map[string]string{"job": "github", "env": "prod"}, 5, time.Minute, time.Second)
	if l.Batch != 5 || l.MaxAge != time.Minute || l.client.Timeout != time.Second || l.Labels["job"] != "github" || l.Labels["env"] != "prod" {
		t.Errorf("given = batch %d, max age %v, timeout %v, labels %v, want all of them kept", l.Batch, l.MaxAge, l.client.Timeout, l.Labels)
	}
}

// TestLokiRendersAnAbsentFieldAsNothing leaves the gap a missing field makes
// visible in the sentence rather than printing Go's <nil>.
func TestLokiRendersAnAbsentFieldAsNothing(t *testing.T) {
	p := Point{Measurement: "gh_code_scanning_analysis", Tags: map[string]string{
		"tool": "CodeQL", "full_name": "o/r", "ref": "refs/heads/main",
	}}
	if got := lokiEvents["gh_code_scanning_analysis"].message(p); got != "CodeQL analyzed o/r (refs/heads/main):  results" {
		t.Errorf("message = %q", got)
	}
}

// TestLokiNamesThePackagesOwner is the Loki half of an organization's
// packages: one package name under the account and under an organization is
// two packages, and a line that named the package alone said the same of both.
// A version is one line with every tag it carries, and a version written again
// with tag_count 0, its tags gone or the version deleted, is no line at all.
func TestLokiNamesThePackagesOwner(t *testing.T) {
	t.Parallel()
	for owner, want := range map[string]string{
		"octocat":  "published octocat/ghchronicle:1.2.0, latest",
		"octo-org": "published octo-org/ghchronicle:1.2.0, latest",
	} {
		p := Point{
			Measurement: "gh_package_version",
			Tags:        map[string]string{"user": owner, "package": "ghchronicle", "type": "container"},
			Fields:      map[string]any{"published": 1, "version_tags": "1.2.0,latest", "tag_count": 2},
		}
		if got := lokiEvents["gh_package_version"].message(p); got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
		if !lokiEvents["gh_package_version"].only(p) {
			t.Error("a tagged version is no line")
		}
	}
	untagged := Point{
		Measurement: "gh_package_version",
		Tags:        map[string]string{"user": "octocat", "package": "ghchronicle", "type": "container"},
		Fields:      map[string]any{"tag_count": 0, "package_visibility": "public"},
	}
	if lokiEvents["gh_package_version"].only(untagged) {
		t.Error("a version whose tags all left it is a line")
	}
}

// TestLokiNamesATagWhereItWasSet: a tag's line names the commit it was set
// on, abbreviated as git does, so the two lines of a moved tag say where each
// one was.
func TestLokiNamesATagWhereItWasSet(t *testing.T) {
	t.Parallel()
	p := Point{
		Measurement: "gh_tag",
		Tags:        map[string]string{"owner": "jmrplens", "repo": "ghchronicle", "full_name": "jmrplens/ghchronicle", "tag": "v2.6.2"},
		Fields:      map[string]any{"tags": 1, "annotated": true, "commit": "3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a"},
	}
	e := lokiEvents["gh_tag"]
	if e.kind != "tag" || e.family != "branches" {
		t.Errorf("stream = %s from %s, want tag from branches", e.kind, e.family)
	}
	if got, want := e.message(p), "tag v2.6.2 in jmrplens/ghchronicle at 3f2a1b0"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

// TestLokiRendersAReleaseOnceAtItsPublication is the Loki half of issue #80.
// The release line used to be rendered from gh_release, which is stamped at
// the sweep because its download count moves, so every repository pass pushed
// every release again: 160 lines an hour on the account that measured it, a
// third of all the sink sent in a day, each saying what the hour before had
// said. The publication is the event, and it has a date of its own.
func TestLokiRendersAReleaseOnceAtItsPublication(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	stable, candidate := now.Add(-20*time.Minute), now.Add(-10*time.Minute)
	_, err := NewLoki(url, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		{
			Measurement: "gh_release",
			Tags:        map[string]string{"tag": "v1.2.0", "full_name": "o/r", "draft": "false", "prerelease": "false"},
			Fields:      map[string]any{"downloads": 16, "assets": 2}, Time: now,
		},
		{
			Measurement: "gh_release_published",
			Tags:        map[string]string{"tag": "v1.2.0", "full_name": "o/r"},
			Fields:      map[string]any{"published": 1, "prerelease": false}, Time: stable,
		},
		{
			Measurement: "gh_release_published",
			Tags:        map[string]string{"tag": "v1.3.0-rc1", "full_name": "o/r"},
			Fields:      map[string]any{"published": 1, "prerelease": true}, Time: candidate,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.pushes) != 1 || len(rec.pushes[0].Streams) != 1 {
		t.Fatalf("pushes = %+v, want one stream", rec.pushes)
	}
	stream := rec.pushes[0].Streams[0]
	if stream.Stream["kind"] != "release" {
		t.Errorf("kind = %q, want release, the label a query written before this change filters on", stream.Stream["kind"])
	}
	want := []struct {
		at       time.Time
		sentence string
	}{
		{stable, "published release v1.2.0 of o/r "},
		{candidate, "published prerelease v1.3.0-rc1 of o/r "},
	}
	if len(stream.Values) != len(want) {
		t.Fatalf("the release stream holds %d lines, want one per publication and none for the sweep's row: %v",
			len(stream.Values), stream.Values)
	}
	for i, w := range want {
		if got := stream.Values[i][0]; got != strconv.FormatInt(w.at.UnixNano(), 10) {
			t.Errorf("line %d stamped %s, want the publication %d", i, got, w.at.UnixNano())
		}
		if line := stream.Values[i][1]; !strings.HasPrefix(line, w.sentence) {
			t.Errorf("line %d = %q, want it to read %q", i, line, w.sentence)
		}
	}
}

// TestLokiLooksBackOneCadenceForARelease is what issue #80 asked for once the
// release line moved to the publication. The first repo pass to see a release
// is the one after it was published, so with repo and max_age both at the
// hour a release published just after a pass read its repository was more
// than an hour old when the next pass wrote, and the wall clock left it out,
// on every pass after that as well. The lookback buildSinks gives the stream
// is the repo cadence plus max_age: a release published a cadence minus a
// minute before the write arrives, and so does one published just after the
// previous pass read the repository, when this pass runs a quarter of an hour
// late, the tick it can lose.
func TestLokiLooksBackOneCadenceForARelease(t *testing.T) {
	now := time.Now()
	points := []Point{
		releaseAt("v1.0.0", now.Add(-59*time.Minute)),
		releaseAt("v1.1.0", now.Add(-75*time.Minute)),
		// Older than the lookback, so gone whatever the cadence: it was
		// either sent by an earlier pass or published before max_age allows.
		releaseAt("v0.9.0", now.Add(-2*time.Hour-time.Minute)),
		// Other streams keep MaxAge.
		starAt("late", now.Add(-75*time.Minute)),
	}
	sent := func(l *Loki) (tags []string, dropped int) {
		rec, url := newLokiRecorder(t, 0)
		l.URL = url
		_, err := l.Write(context.Background(), points)
		if d, ok := errors.AsType[*DroppedError](err); ok {
			dropped = d.N
		} else if err != nil {
			t.Fatal(err)
		}
		for _, push := range rec.pushes {
			for _, s := range push.Streams {
				for _, v := range s.Values {
					tags = append(tags, strings.Fields(v[1])[2])
				}
			}
		}
		return tags, dropped
	}

	l := NewLoki("", "", nil, 0, time.Hour, 0)
	l.Lookback = map[string]time.Duration{"release": time.Hour + time.Hour}
	if got, dropped := sent(l); !slices.Equal(got, []string{"v1.1.0", "v1.0.0"}) || dropped != 2 {
		t.Errorf("with the lookback, sent %v and dropped %d, want both releases inside it and the rest dropped", got, dropped)
	}
	// The same points with no lookback, which is what the stream had before.
	if got, dropped := sent(NewLoki("", "", nil, 0, time.Hour, 0)); !slices.Equal(got, []string{"v1.0.0"}) || dropped != 3 {
		t.Errorf("without a lookback, sent %v and dropped %d, want only the release inside max_age", got, dropped)
	}
}

// TestALookbackStopsShortOfTheWeekLokiRefuses caps a lookback however long the
// cadence behind it, because Loki answers a whole push with a 400 when one
// entry is older than reject_old_samples_max_age, a week by default, and a
// max_age set longer is still the operator's own.
func TestALookbackStopsShortOfTheWeekLokiRefuses(t *testing.T) {
	l := NewLoki("", "", nil, 0, time.Hour, 0)
	l.Lookback = map[string]time.Duration{"release": 30 * 24 * time.Hour}
	if got := l.horizon("release"); got != lokiOldest {
		t.Errorf("a month of lookback reaches back %v, want the cap %v", got, lokiOldest)
	}
	if got := l.horizon("star"); got != time.Hour {
		t.Errorf("a stream with no lookback reaches back %v, want max_age", got)
	}
	l.MaxAge = 10 * 24 * time.Hour
	if got := l.horizon("release"); got != l.MaxAge {
		t.Errorf("with max_age past the cap the release reaches back %v, want max_age", got)
	}
}

// releaseAt is one publication, rendered on the release stream.
func releaseAt(tag string, at time.Time) Point {
	return Point{
		Measurement: "gh_release_published",
		Tags:        map[string]string{"tag": tag, "full_name": "o/r"},
		Fields:      map[string]any{"published": 1, "prerelease": false}, Time: at,
	}
}

// TestLokiSendsTheTenantOnlyWhenOneIsSet puts X-Scope-OrgID on a push for a
// multi-tenant Loki and leaves it off otherwise, since a single-tenant Loki
// given one files the data under a tenant nobody queries.
func TestLokiSendsTheTenantOnlyWhenOneIsSet(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	if _, err := NewLoki(url, "team-a", nil, 0, 0, 0).Write(context.Background(), []Point{starAt("a", now)}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLoki(url, "", nil, 0, 0, 0).Write(context.Background(), []Point{starAt("a", now)}); err != nil {
		t.Fatal(err)
	}
	if len(rec.tenants) != 2 || rec.tenants[0] != "team-a" || rec.tenants[1] != "" {
		t.Errorf("tenants = %q, want team-a and then none", rec.tenants)
	}
}

// TestLokiReportsAFailedPush returns the status and the trimmed body, for 300
// as for any other status that is not a success, and reports a Loki that is
// not there.
func TestLokiReportsAFailedPush(t *testing.T) {
	now := time.Now()
	for _, status := range []int{http.StatusMultipleChoices, http.StatusTooManyRequests} {
		_, url := newLokiRecorder(t, status)
		_, err := NewLoki(url, "", nil, 0, 0, 0).Write(context.Background(), []Point{starAt("a", now)})
		want := fmt.Sprintf("loki push: %d %s: too many streams", status, http.StatusText(status))
		if err == nil || err.Error() != want {
			t.Errorf("Write = %v, want %q", err, want)
		}
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if _, err := NewLoki(closed.URL, "", nil, 0, 0, 0).Write(context.Background(), []Point{starAt("a", now)}); err == nil {
		t.Error("Write reported success to a Loki that is not there")
	}
}

// TestLokiFlushesAStreamThatFillsTheBatch sends a push as soon as the streams
// in hand reach the batch size, and stops at the first push that fails.
func TestLokiFlushesAStreamThatFillsTheBatch(t *testing.T) {
	now := time.Now()
	fork := func(by string, at time.Time) Point {
		return Point{Measurement: "gh_fork", Tags: map[string]string{"by": by, "full_name": "o/r"}, Fields: map[string]any{"forks": 1}, Time: at}
	}
	// Streams go in name order, so the two forks fill a batch of two on their
	// own and the star follows in a push of its own.
	points := []Point{starAt("a", now), fork("b", now), fork("c", now.Add(time.Second))}
	rec, url := newLokiRecorder(t, 0)
	if _, err := NewLoki(url, "", nil, 2, 0, 0).Write(context.Background(), points); err != nil {
		t.Fatal(err)
	}
	if len(rec.pushes) != 2 || len(rec.pushes[0].Streams) != 1 || rec.pushes[0].Streams[0].Stream["kind"] != "fork" ||
		len(rec.pushes[1].Streams) != 1 || rec.pushes[1].Streams[0].Stream["kind"] != "star" {
		t.Errorf("pushes = %+v, want the two forks and then the star", rec.pushes)
	}

	// A batch of one flushes every stream as it comes, so the push after the
	// loop has nothing left and must not be sent as an empty one.
	rec, url = newLokiRecorder(t, 0)
	if _, err := NewLoki(url, "", nil, 1, 0, 0).Write(context.Background(), points); err != nil {
		t.Fatal(err)
	}
	if len(rec.pushes) != 2 || len(rec.pushes[0].Streams) != 1 || len(rec.pushes[1].Streams) != 1 {
		t.Errorf("pushes = %+v, want one push per stream and no empty one", rec.pushes)
	}

	rec, url = newLokiRecorder(t, http.StatusInternalServerError)
	if _, err := NewLoki(url, "", nil, 1, 0, 0).Write(context.Background(), points); err == nil || len(rec.pushes) != 1 {
		t.Errorf("Write = %v after %d pushes, want the first failure and nothing after it", err, len(rec.pushes))
	}
}

// TestLokiSortsEachStreamWhateverOrderItArrivedIn keeps an ascending stream
// ascending as well as putting a descending one right.
func TestLokiSortsEachStreamWhateverOrderItArrivedIn(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	_, err := NewLoki(url, "", nil, 0, 0, 0).Write(context.Background(), []Point{
		starAt("a", now.Add(-2*time.Second)), starAt("b", now.Add(-time.Second)), starAt("c", now),
		starAt("d", now.Add(-3*time.Second)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var users []string
	for _, v := range rec.pushes[0].Streams[0].Values {
		users = append(users, strings.Fields(v[1])[0])
	}
	if want := []string{"d", "a", "b", "c"}; !slices.Equal(users, want) {
		t.Errorf("stream order = %v, want %v", users, want)
	}
}

// TestLokiJudgesAPushByTheNewestEntryAlreadySent drops an entry that is inside
// the wall-clock horizon but more than MaxAge behind what an earlier push
// already put in the stream, which is the rule Loki's out-of-order window
// applies. The earlier entry is dated ahead of this machine's clock, the way a
// collector on a clock running fast would date it.
func TestLokiJudgesAPushByTheNewestEntryAlreadySent(t *testing.T) {
	rec, url := newLokiRecorder(t, 0)
	now := time.Now()
	l := NewLoki(url, "", nil, 0, time.Hour, 0)
	if _, err := l.Write(context.Background(), []Point{starAt("ahead", now.Add(30*time.Minute))}); err != nil {
		t.Fatal(err)
	}
	_, err := l.Write(context.Background(), []Point{starAt("behind", now.Add(-45*time.Minute)), starAt("close", now.Add(-10*time.Minute))})
	var dropped *DroppedError
	if !errors.As(err, &dropped) || dropped.N != 1 {
		t.Fatalf("Write = %v, want one entry dropped behind the watermark", err)
	}
	if len(rec.pushes) != 2 || len(rec.pushes[1].Streams[0].Values) != 1 ||
		!strings.HasPrefix(rec.pushes[1].Streams[0].Values[0][1], "close starred") {
		t.Errorf("pushes = %+v, want the second to carry only the close entry", rec.pushes)
	}
}

// TestLokiCountsBothKindsOfDroppedEntryTogether adds the entries past the wall
// clock to the ones behind their stream, so the warning names every entry
// that was not sent.
func TestLokiCountsBothKindsOfDroppedEntryTogether(t *testing.T) {
	_, url := newLokiRecorder(t, 0)
	now := time.Now()
	l := NewLoki(url, "", nil, 0, time.Hour, 0)
	if _, err := l.Write(context.Background(), []Point{starAt("ahead", now.Add(20*time.Minute))}); err != nil {
		t.Fatal(err)
	}
	_, err := l.Write(context.Background(), []Point{
		starAt("behind", now.Add(-50*time.Minute)),
		starAt("old", now.AddDate(0, 0, -2)),
	})
	var dropped *DroppedError
	if !errors.As(err, &dropped) || dropped.N != 2 || dropped.Older != time.Hour {
		t.Errorf("Write = %v, want two entries dropped older than an hour", err)
	}
}

// TestTheDroppedMessageSaysHowManyAndHowOld.
//
// Loki refuses a whole push when one entry predates its
// reject_old_samples_max_age, so this sink drops what is too old and reports
// it rather than losing the push. The sentence is the only place a reader
// learns that anything was dropped at all, and nothing exercised it.
func TestTheDroppedMessageSaysHowManyAndHowOld(t *testing.T) {
	t.Parallel()
	got := (&DroppedError{N: 7, Older: time.Hour}).Error()
	for _, want := range []string{"7", "1h"} {
		if !strings.Contains(got, want) {
			t.Errorf("the message %q does not carry %q, so a reader cannot tell what was lost", got, want)
		}
	}
}

// TestAPushLokiTookButForEntriesBehindIsWritten: Loki keeps every entry of a
// push but the ones behind their stream's newest, and answers the whole push
// with a 400. The body is production's, from the first pass after a restart
// on 2026-12-08. Read as a failure, it held the family unmarked and sent the
// pass again; read as written, the one ignored is a drop. A 400 for any other
// reason, or one naming none, is still a failure.
func TestAPushLokiTookButForEntriesBehindIsWritten(t *testing.T) {
	behind := "entry with timestamp 2026-12-08 13:13:46 +0000 UTC ignored, reason: 'entry too far behind, " +
		"entry timestamp is: 2026-12-08T13:13:46Z, oldest acceptable timestamp is: 2026-12-08T13:16:27Z',\n" +
		"user 'fake', total ignored: 1 out of 26 for stream: {instance=\"nginx-server\", job=\"ghchronicle\", kind=\"workflow_run\"}"
	for _, tc := range []struct {
		name, body string
		written    int
		dropped    int
		fails      bool
	}{
		{"behind", behind, 1, 1, false},
		{"another reason", strings.Replace(behind, "entry too far behind", "line too long", 1), 0, 0, true},
		{"no reason", "rate limited", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, tc.body, http.StatusBadRequest)
			}))
			defer srv.Close()
			l := NewLoki(srv.URL, "", nil, 0, 0, time.Second)
			now := time.Now()
			written, err := l.Write(t.Context(), []Point{
				{Measurement: "gh_star", Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stargazer": "a", "stars": 1}, Time: now.Add(-time.Minute)},
				{Measurement: "gh_star", Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stargazer": "b", "stars": 1}, Time: now},
			})
			d, dropped := errors.AsType[*DroppedError](err)
			switch {
			case tc.fails && (err == nil || dropped):
				t.Errorf("Write = %d, %v, want a failure", written, err)
			case !tc.fails && (!dropped || d.N != tc.dropped || written != tc.written):
				t.Errorf("Write = %d, %v, want %d written and %d dropped", written, err, tc.written, tc.dropped)
			}
		})
	}
}

// TestLokiWritesEveryThreadOfOneSecond: two inbox threads of one reason,
// repository and subject type that moved in one second are one row in a
// store, which counts them, and two lines in Loki, each with its own title,
// as up to 2.9.0: Loki is handed the items as the collector wrote them, never
// folded.
func TestLokiWritesEveryThreadOfOneSecond(t *testing.T) {
	var got lokiPush
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	at := time.Now().Truncate(time.Second)
	thread := func(id, title string, unread bool) Point {
		return Point{
			Measurement: "gh_notification", Member: id, Time: at,
			Tags:   map[string]string{"full_name": "o/r", "reason": "ci_activity", "subject_type": "CheckSuite"},
			Fields: map[string]any{"notifications": 1, "is_unread": unread, "title": title},
		}
	}
	n, err := NewLoki(srv.URL, "", nil, 0, 0, 0).Write(t.Context(), []Point{
		thread("101", "CI failed on main", true), thread("102", "CI passed on dev", false),
	})
	if err != nil || n != 2 {
		t.Fatalf("write = %d, %v", n, err)
	}
	var lines []string
	for _, s := range got.Streams {
		for _, v := range s.Values {
			// The sentence, before the fields that follow it.
			sentence, _, _ := strings.Cut(v[1], " full_name=")
			lines = append(lines, sentence)
		}
	}
	slices.Sort(lines)
	want := []string{"o/r: CI failed on main (ci_activity)", "o/r: CI passed on dev (ci_activity)"}
	if !slices.Equal(lines, want) {
		t.Errorf("the two threads of one second are the lines %q, want %q", lines, want)
	}
}

// TestLokiSaysWhichAppAnOrganizationInstalled: the installation is the event,
// named by the app's slug, which is a field, since the row is keyed by the
// installation's id.
func TestLokiSaysWhichAppAnOrganizationInstalled(t *testing.T) {
	ev, ok := lokiEvents["gh_org_installation"]
	if !ok || ev.kind != "app_installed" || ev.family != "orgs" {
		t.Fatalf("gh_org_installation renders as %+v", ev)
	}
	msg := ev.message(Point{
		Measurement: "gh_org_installation",
		Tags:        map[string]string{"org": "kleidos-dev", "installation": "184747537"},
		Fields:      map[string]any{"installed": 1, "app": "greptile-apps", "app_id": 867647},
	})
	if msg != "kleidos-dev installed the GitHub App greptile-apps" {
		t.Errorf("message = %q", msg)
	}
}

// TestARenamedAppGivesLokiASecondLineOnlyInsideItsLookback: an installation's
// line is dated when the app was installed, so a rename read by a pass inside
// the stream's lookback writes a second line at that instant, and one read
// days later writes nothing, the old line keeping the name the app had.
func TestARenamedAppGivesLokiASecondLineOnlyInsideItsLookback(t *testing.T) {
	l := NewLoki("", "", nil, 0, time.Hour, 0)
	l.Lookback = map[string]time.Duration{"app_installed": time.Hour + time.Hour}
	installed := func(app string, ago time.Duration) Point {
		return Point{
			Measurement: "gh_org_installation",
			Tags:        map[string]string{"org": "acme", "installation": "184747537"},
			Fields:      map[string]any{"installed": 1, "app": app, "app_id": 867647},
			Time:        time.Now().Add(-ago),
		}
	}
	lines, dropped := l.eventsByStream([]Point{installed("greptile-apps", 90*time.Minute)})
	if len(lines["app_installed"]) != 1 || dropped != 0 {
		t.Errorf("a rename inside the lookback gave %v, dropped %d, want a line", lines, dropped)
	}
	lines, dropped = l.eventsByStream([]Point{installed("greptile-apps", 3*24*time.Hour)})
	if len(lines["app_installed"]) != 0 || dropped != 1 {
		t.Errorf("a rename three days after the installation gave %v, dropped %d, want no line", lines, dropped)
	}
}

// TestAForkGitHubDoesNotCountIsMarkedAndAGoneForkIsNoEvent: a fork of an
// account GitHub hides keeps its line, a fork made, and its series in the
// exporter carries hidden="true" so a panel can leave it out, while a counted
// fork's series gains no label at all. A row that says a fork is gone is no
// fork made: Loki sends nothing for it, and the exporter does not count it,
// or a process that never saw the fork listed, after a restart or in a -once,
// would count its deletion as a fork gained.
func TestAForkGitHubDoesNotCountIsMarkedAndAGoneForkIsNoEvent(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	fork := func(by string, fields map[string]any) Point {
		return Point{
			Measurement: "gh_fork",
			Tags:        map[string]string{"by": by, "full_name": "o/r", "owner": "o", "repo": "r"},
			Fields:      fields, Time: at,
		}
	}
	counted := fork("alice", map[string]any{"forks": 1, "listed": true, "hidden": false})
	hidden := fork("mallory", map[string]any{"forks": 0, "listed": true, "hidden": true})
	gone := fork("erin", map[string]any{"forks": 0, "listed": false, "hidden": false})

	gauges, _ := NewReducer().Reduce([]Point{counted, hidden})
	labels := map[string]bool{}
	for _, g := range gauges {
		labels[g.Tags["hidden"]] = true
	}
	if len(gauges) != 2 || !labels[""] || !labels["true"] {
		t.Errorf("a counted and a hidden fork reduced to %v, want one series unmarked and one hidden=\"true\"", gauges)
	}
	gauges, taken := NewReducer().Reduce([]Point{gone})
	if len(gauges) != 0 || taken != 0 {
		t.Errorf("a gone fork alone reduced to %v, taken %d, want nothing counted", gauges, taken)
	}
	gauges, _ = NewReducer().Reduce([]Point{counted, gone})
	if len(gauges) != 1 || fmt.Sprint(gauges[0].Fields["count"]) != "1" || fmt.Sprint(gauges[0].Fields["total"]) != "1" {
		t.Errorf("a counted and a gone fork reduced to %v, want the one counted", gauges)
	}

	rec, url := newLokiRecorder(t, 0)
	written, err := NewLoki(url, "", nil, 0, 0, 0).Write(context.Background(), []Point{counted, hidden, gone})
	if err != nil {
		t.Fatal(err)
	}
	if written != 2 {
		t.Errorf("wrote %d lines for a counted, a hidden and a gone fork, want the two forks made", written)
	}
	for _, push := range rec.pushes {
		for _, s := range push.Streams {
			for _, v := range s.Values {
				if strings.Contains(v[1], "erin") {
					t.Errorf("a gone fork was sent as a fork made: %s", v[1])
				}
			}
		}
	}
}
