package teardown

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

const (
	esRuns     = "ghchronicle-gh_workflow_run"
	esArtifact = "ghchronicle-gh_artifact"
	esTotals   = "ghchronicle-gh_repo_total"
)

// esRun is a run as the sink writes it, with the tags and fields the
// containerised suite's fixture gives one.
func esRun(at time.Time, id, attempt int64, conclusion string) sink.Point {
	return sink.Point{
		Measurement: "gh_workflow_run", Time: at,
		Tags: map[string]string{
			"owner": "o", "repo": "r", "full_name": "o/r", "workflow": "ci", "event": "pull_request",
			"conclusion": conclusion, "actor": "o",
		},
		Fields: map[string]any{"run_id": id, "attempt": attempt, "duration_seconds": int64(60)},
	}
}

// esKeywordRuns is the mapping an index template that maps every string as a
// keyword gives the runs: no keyword sub-field anywhere.
var esKeywordRuns = map[string]esMapped{
	esTime: {Type: "date"}, "measurement": {Type: "keyword"}, "owner": {Type: "keyword"}, "repo": {Type: "keyword"},
	"full_name": {Type: "keyword"}, "workflow": {Type: "keyword"}, "event": {Type: "keyword"},
	"conclusion": {Type: "keyword"}, "actor": {Type: "keyword"}, "run_id": {Type: "long"},
	"attempt": {Type: "long"}, "duration_seconds": {Type: "long"},
}

// noStoreChange fails on any request a Finder sent that changes what the
// store holds: a refresh, a point in time and a search of one are what it
// may send besides reads.
func noStoreChange(t *testing.T, c *esCluster) {
	t.Helper()
	for _, s := range c.q.changes() {
		method, rest, _ := strings.Cut(s, " ")
		path, _, _ := strings.Cut(rest, " ")
		switch {
		case method == "POST" && strings.HasSuffix(path, "/_refresh"),
			method == "POST" && strings.Contains(path, "/_pit?"),
			method == "POST" && path == "/_search",
			method == "DELETE" && path == "/_pit":
		default:
			t.Errorf("a Finder sent %.160s", s)
		}
	}
}

// TestElasticsearchSupersededNamesEveryRowOfACandidateRun: the attempts are
// walked by a composite aggregation, page after page, and a run is a
// candidate when one of its attempts waits for approval or is stored at two
// seconds; every document of a candidate run is then read from a point in
// time, each with the _id a prune deletes it by. Two documents of one attempt
// inside one second, two attempts at their own seconds, a run that only
// succeeded and a document with no run_id name nothing. It reads the same
// whether the conclusion is mapped dynamically or as a keyword alone.
func TestElasticsearchSupersededNamesEveryRowOfACandidateRun(t *testing.T) {
	t.Parallel()
	for name, mapping := range map[string]map[string]esMapped{"dynamic": nil, "keyword": esKeywordRuns} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkCandidates(t, mapping)
		})
	}
}

// checkCandidates asks Superseded of the runs candidateRuns writes, into an
// index mapped as given or, with none, dynamically.
func checkCandidates(t *testing.T, mapping map[string]esMapped) {
	t.Helper()
	c := newESCluster()
	if mapping != nil {
		c.mapped(esRuns, mapping)
	}
	want := candidateRuns(t, c)
	rows, err := (&elastic{sink: c.serve(t)}).Superseded(t.Context(), "gh_workflow_run")
	if err != nil {
		t.Fatalf("Superseded = %v", err)
	}
	for _, r := range rows {
		if id, _ := r.Columns["run_id"].(int64); id != 101 && id != 105 || r.Time.IsZero() {
			t.Errorf("document %s read as %+v", r.ID, r)
		}
		if _, kept := r.Columns["measurement"]; kept {
			t.Errorf("document %s kept its measurement as a column", r.ID)
		}
	}
	if got := esIDs(rows); !slices.Equal(got, want) {
		t.Errorf("Superseded read %v, want every document of runs 101 and 105: %v", got, want)
	}
	if pages, after := compositePages(c); pages < 2 || after != pages-1 {
		t.Errorf("the attempts were asked in %d pages, %d of them after a key", pages, after)
	}
	if !slices.Equal(c.pitUsed, []string{"pit-1", "pit-1+"}) || !slices.Equal(c.pitClosed, []string{"pit-1++"}) {
		t.Errorf("the point in time was searched as %v and closed as %v, want each page to send the id the "+
			"last one answered and the last closed", c.pitUsed, c.pitClosed)
	}
	noStoreChange(t, c)
}

// candidateRuns writes the runs of a candidate read, and is the _ids of the
// documents of the two candidate runs, sorted: run 101 waited and then failed
// an hour later, and 105 waits. 103 is one attempt stored twice inside one
// second, 104 two attempts at their own seconds, 102 and more runs than one
// page of buckets holds only succeeded, and one document carries no run_id.
func candidateRuns(t *testing.T, c *esCluster) []string {
	t.Helper()
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	want := c.put(t, esRuns,
		esRun(base.Add(123*time.Millisecond), 101, 1, "action_required"),
		esRun(base.Add(time.Hour+123*time.Millisecond), 101, 1, "failure"),
		esRun(base.Add(2*time.Hour), 105, 1, "action_required"),
	)
	c.put(t, esRuns,
		esRun(base.Add(3*time.Hour), 102, 1, "success"),
		esRun(base.Add(4*time.Hour), 103, 1, "success"),
		esRun(sink.Within(base.Add(4*time.Hour), 103), 103, 1, "failure"),
		esRun(base.Add(5*time.Hour), 104, 1, "failure"),
		esRun(base.Add(5*time.Hour+10*time.Minute), 104, 2, "success"),
	)
	c.putRaw(t, esRuns, "no-run-id", `{"@timestamp":"2026-12-06T06:00:00Z","measurement":"gh_workflow_run",`+
		`"conclusion":"action_required","workflow":"ci"}`)
	for n := range int64(esBucketsPage + 200) {
		c.put(t, esRuns, esRun(base.Add(-time.Duration(n+1)*time.Minute), 1000+n, 1, "success"))
	}
	slices.Sort(want)
	return want
}

// esIDs is the _id of every row, sorted.
func esIDs(rows []Row) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	slices.Sort(out)
	return out
}

// compositePages is how many pages of a composite aggregation were asked
// for, and how many of them after a key.
func compositePages(c *esCluster) (pages, after int) {
	for _, s := range c.q.seen {
		if strings.Contains(s, `"composite"`) {
			pages++
			if strings.Contains(s, `"after"`) {
				after++
			}
		}
	}
	return pages, after
}

// TestElasticsearchSupersededWithoutTheFieldsItReads: an index that is not
// there, and one written before runs carried an attempt, name no candidate
// and are no error; a measurement with no candidate read is refused before
// anything is sent, and a refused or unreadable answer is an error that says
// what it was reading, never an empty list.
func TestElasticsearchSupersededWithoutTheFieldsItReads(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	t.Run("measurement", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		if _, err := (&elastic{sink: c.serve(t)}).Superseded(t.Context(), "gh_workflow_job"); err == nil ||
			len(c.q.seen) > 0 {
			t.Errorf("Superseded of jobs = %v after %d requests", err, len(c.q.seen))
		}
	})
	t.Run("absent", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		rows, err := (&elastic{sink: c.serve(t)}).Superseded(t.Context(), "gh_workflow_run")
		if err != nil || rows != nil || len(c.q.seen) != 1 {
			t.Errorf("an index that is not there = %v, %v after %v", rows, err, c.q.seen)
		}
	})
	t.Run("no attempt", func(t *testing.T) {
		t.Parallel()
		c := newESCluster()
		p := esRun(at, 101, 1, "action_required")
		delete(p.Fields, "attempt")
		c.put(t, esRuns, p)
		rows, err := (&elastic{sink: c.serve(t)}).Superseded(t.Context(), "gh_workflow_run")
		if err != nil || rows != nil {
			t.Errorf("an index whose runs carry no attempt = %v, %v", rows, err)
		}
	})
	refusals := []struct {
		name, want string
		refuse     func(method, path, body string) int
		source     string
	}{
		{"refresh", "_refresh", func(m, p, _ string) int { return status(m == "POST" && strings.HasSuffix(p, "_refresh"), 403) }, ""},
		{"mapping", "_mapping", func(m, p, _ string) int { return status(strings.HasSuffix(p, "/_mapping"), 500) }, ""},
		{"field mapping", "_mapping/field", func(m, p, _ string) int { return status(strings.Contains(p, "/field/"), 403) }, ""},
		{"aggregation", "reading the attempts of gh_workflow_run", func(m, p, b string) int {
			return status(strings.Contains(b, "composite"), 503)
		}, ""},
		{"point in time", "opening a point in time", func(m, p, _ string) int { return status(strings.HasSuffix(p, "/_pit"), 403) }, ""},
		{"page", "reading the documents of gh_workflow_run", func(m, p, _ string) int { return status(p == "_search", 429) }, ""},
		{"document", "reading document odd", nil, `{"@timestamp":"2026-12-06T09:00:00.123Z","run_id":101,"attempt":1,` +
			`"conclusion":"action_required","labels":["a","b"]}`},
	}
	for _, r := range refusals {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			c := newESCluster()
			c.put(t, esRuns, esRun(at.Add(123*time.Millisecond), 101, 1, "action_required"))
			if r.source != "" {
				c.putRaw(t, esRuns, "odd", r.source)
			}
			c.refuse = r.refuse
			rows, err := (&elastic{sink: c.serve(t)}).Superseded(t.Context(), "gh_workflow_run")
			if err == nil || !strings.Contains(err.Error(), r.want) || rows != nil {
				t.Errorf("Superseded = %v, %v, want an error naming %q", rows, err, r.want)
			}
			noStoreChange(t, c)
		})
	}
}

// status is code when refused is true, and 0, serve it, otherwise.
func status(refused bool, code int) int {
	if refused {
		return code
	}
	return 0
}

// esArtifactOf is an artifact as the sink writes it under a repository's
// full name.
func esArtifactOf(at time.Time, repo, name string) sink.Point {
	return sink.Point{
		Measurement: "gh_artifact", Time: at,
		Tags:   map[string]string{"owner": "o", "repo": repo, "full_name": "o/" + repo, "artifact": name},
		Fields: map[string]any{"size_bytes": int64(10)},
	}
}

// TestElasticsearchDoubledComparesTheRowsAtTheNewNamesInstants: every
// document under the new name is read, the old name's are read only at
// those instants, a chunk of a thousand at a time and to the millisecond,
// and a row is doubled when the other name holds its time and every tag but
// the ones that follow the name. held counts every row under the old name,
// doubled or not. A name mapped as a keyword alone reads the same, and one
// mapped as text alone, which no term matches whole, is refused.
func TestElasticsearchDoubledComparesTheRowsAtTheNewNamesInstants(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 9, 0, 0, 123_000_000, time.UTC)
	tags := []string{"artifact", "full_name", "owner", "repo"}
	for _, keyword := range []bool{false, true} {
		c := newESCluster()
		if keyword {
			c.mapped(esArtifact, map[string]esMapped{
				esTime: {Type: "date"}, "measurement": {Type: "keyword"}, "owner": {Type: "keyword"},
				"repo": {Type: "keyword"}, "full_name": {Type: "keyword"}, "artifact": {Type: "keyword"},
				"size_bytes": {Type: "long"},
			})
		}
		last := at.Add(time.Duration(esMovePage+50) * time.Minute)
		fromIDs := c.put(t, esArtifact, esArtifactOf(at, "r", "a"), esArtifactOf(last, "r", "z"))
		c.put(t, esArtifact, esArtifactOf(at.Add(time.Second), "r", "b"), esArtifactOf(at, "r", "other"))
		toIDs := c.put(t, esArtifact, esArtifactOf(at, "s", "a"), esArtifactOf(last, "s", "z"))
		// More instants under the new name than one terms query carries.
		for n := range esMovePage + 40 {
			c.put(t, esArtifact, esArtifactOf(at.Add(time.Duration(n+1)*time.Minute), "s", "c"))
		}
		from, to, held, err := (&elastic{sink: c.serve(t)}).Doubled(t.Context(), "gh_artifact", tags, RepoNaming("o/r", "o/s"))
		if err != nil {
			t.Fatalf("keyword %v: Doubled = %v", keyword, err)
		}
		ids := func(rows []Row) []string {
			var out []string
			for _, r := range rows {
				out = append(out, r.ID)
			}
			slices.Sort(out)
			return out
		}
		slices.Sort(fromIDs)
		slices.Sort(toIDs)
		if !slices.Equal(ids(from), fromIDs) || !slices.Equal(ids(to), toIDs) || held != 4 {
			t.Errorf("keyword %v: Doubled = %v, %v, %d, want %v, %v and the 4 rows under o/r", keyword, ids(from),
				ids(to), held, fromIDs, toIDs)
		}
		chunks := 0
		for _, s := range c.q.seen {
			// Each walk's first page, the one sent without search_after.
			if strings.Contains(s, `"terms":{"@timestamp"`) && !strings.Contains(s, "search_after") {
				chunks++
			}
		}
		if chunks != 2 {
			t.Errorf("keyword %v: the old name was read at the new name's instants in %d searches, want 2", keyword, chunks)
		}
		noStoreChange(t, c)
	}
}

// TestElasticsearchDoubledRefusesWhatItCannotCompare: an index that is not
// there doubles nothing; a name no term can match whole, and a store that
// refuses the count or the reads, are errors.
func TestElasticsearchDoubledRefusesWhatItCannotCompare(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	tags := []string{"artifact", "full_name", "owner", "repo"}
	c := newESCluster()
	if from, to, held, err := (&elastic{sink: c.serve(t)}).Doubled(t.Context(), "gh_artifact", tags, RepoNaming("o/r", "o/s")); err != nil ||
		from != nil || to != nil || held != 0 {
		t.Errorf("an index that is not there = %v, %v, %d, %v", from, to, held, err)
	}
	if _, _, _, err := (&elastic{sink: c.serve(t)}).Doubled(t.Context(), "gh_artifact,gh_repo", tags, RepoNaming("o/r", "o/s")); err == nil ||
		len(c.q.seen) > 1 {
		t.Errorf("Doubled of two indices at once = %v after %v", err, c.q.seen)
	}
	text := newESCluster()
	text.mapped(esArtifact, map[string]esMapped{esTime: {Type: "date"}, "full_name": {Type: "text"}, "artifact": {Type: "keyword"}})
	text.put(t, esArtifact, esArtifactOf(at, "r", "a"))
	if _, _, _, err := (&elastic{sink: text.serve(t)}).Doubled(t.Context(), "gh_artifact", tags, RepoNaming("o/r", "o/s")); err == nil ||
		!strings.Contains(err.Error(), "neither a keyword nor text with a keyword sub-field") {
		t.Errorf("a name mapped as text alone = %v", err)
	}
	for name, refuse := range map[string]func(m, p, b string) int{
		"count": func(_, p, _ string) int { return status(strings.HasSuffix(p, "/_count"), 403) },
		"to":    func(_, p, _ string) int { return status(strings.HasSuffix(p, "/_pit"), 403) },
		"from": func(_, p, b string) int {
			return status(p == "_search" && strings.Contains(b, `"terms":{"@timestamp"`), 503)
		},
	} {
		refused := newESCluster()
		refused.put(t, esArtifact, esArtifactOf(at, "r", "a"), esArtifactOf(at, "s", "a"))
		refused.refuse = refuse
		if _, _, _, err := (&elastic{sink: refused.serve(t)}).Doubled(t.Context(), "gh_artifact", tags, RepoNaming("o/r", "o/s")); err == nil {
			t.Errorf("Doubled answered when the %s was refused", name)
		}
	}
}

// esTotal is a repository's total as the sink writes it, with the id 2.11.0
// stores beside its name, none when id is 0.
func esTotal(at time.Time, id int64, fullName string) sink.Point {
	owner, repo, _ := strings.Cut(fullName, "/")
	p := sink.Point{
		Measurement: "gh_repo_total", Time: at,
		Tags:   map[string]string{"owner": owner, "repo": repo, "full_name": fullName},
		Fields: map[string]any{"stars": int64(3)},
	}
	if id > 0 {
		p.Fields["repo_id"] = id
	}
	return p
}

// TestElasticsearchRenamedReadsEveryNameAnIDWasStoredUnder: each index that
// holds a repository's id beside its name is walked by id and name, its
// first and last instants read as dates; an id under two names is a rename,
// under one is not, and a row older than the bound given is left out. An
// index whose names are mapped as keyword alone is read through the field
// itself, and one written before the id was stored is passed over.
func TestElasticsearchRenamedReadsEveryNameAnIDWasStoredUnder(t *testing.T) {
	t.Parallel()
	c := newESCluster()
	storedNames(t, c)
	store := &elastic{sink: c.serve(t)}
	renamed, err := store.Renamed(t.Context(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(renamed) != 2 || renamed[0].RepoID != 7 || renamed[1].RepoID != 9 {
		t.Fatalf("Renamed = %+v, want ids 7 and 9", renamed)
	}
	if !namedAs(renamed[0], "gh_repo_total", StoredName{"o/old", esDay(1), esDay(6)},
		StoredName{"o/new", esDay(6).Add(time.Hour), esDay(8)}) {
		t.Errorf("id 7 = %+v", renamed[0])
	}
	if !namedAs(renamed[1], "gh_star_given", StoredName{"x/a", esDay(-15), esDay(-15)}, StoredName{"x/b", esDay(5), esDay(5)}) {
		t.Errorf("id 9, under a name mapped as keyword alone = %+v", renamed[1])
	}
	noStoreChange(t, c)
	lately, err := store.Renamed(t.Context(), esDay(4))
	if err != nil || len(lately) != 1 || !namedAs(lately[0], "gh_repo_total", StoredName{"o/old", esDay(5), esDay(6)},
		StoredName{"o/new", esDay(6).Add(time.Hour), esDay(8)}) {
		t.Errorf("Renamed since the 4th = %+v, %v, want id 7 alone, o/old first read on the 5th", lately, err)
	}
	for _, s := range c.q.seen {
		if strings.Contains(s, `"range"`) && !strings.Contains(s, `"gte":"2026-12-04T09:00:00Z"`) {
			t.Errorf("the names were read since %.200s", s)
		}
	}
}

// esDay is 09:00 UTC on a day of December 2026, of November for a day not
// past 0.
func esDay(d int) time.Time { return time.Date(2026, 12, d, 9, 0, 0, 0, time.UTC) }

// storedNames writes repository 7 under o/old and then o/new and 8 under
// one name in the totals, 9 under two names and 7 under its old one in an
// index that maps names as keyword alone, a total with no id, and an index
// written before ids were stored.
func storedNames(t *testing.T, c *esCluster) {
	t.Helper()
	c.put(t, esTotals,
		esTotal(esDay(1), 7, "o/old"), esTotal(esDay(6), 7, "o/old"), esTotal(esDay(6).Add(time.Hour), 7, "o/new"),
		esTotal(esDay(8), 7, "o/new"), esTotal(esDay(2), 8, "o/other"), esTotal(esDay(8), 8, "o/other"),
		esTotal(esDay(3), 0, "o/unknown"),
	)
	stars := "ghchronicle-gh_star_given"
	c.mapped(stars, map[string]esMapped{esTime: {Type: "date"}, "full_name": {Type: "keyword"}, "repo_id": {Type: "long"}})
	c.putRaw(t, stars, "s1", `{"@timestamp":"2026-11-15T09:00:00Z","full_name":"x/a","repo_id":9}`)
	c.putRaw(t, stars, "s2", `{"@timestamp":"2026-12-05T09:00:00Z","full_name":"x/b","repo_id":9}`)
	c.putRaw(t, stars, "s3", `{"@timestamp":"2026-12-05T09:00:00Z","full_name":"o/old","repo_id":7}`)
	c.putRaw(t, "ghchronicle-gh_external_contribution", "e1", `{"@timestamp":"2026-12-05T09:00:00Z","full_name":"x/b","stars":4}`)
}

// namedAs says whether a rename holds exactly the names given, in order,
// with their first and last instants, and is held under two names in the
// one measurement given.
func namedAs(r RenamedID, in string, names ...StoredName) bool {
	return slices.EqualFunc(r.Names, names, func(a, b StoredName) bool {
		return a.FullName == b.FullName && a.First.Equal(b.First) && a.Last.Equal(b.Last)
	}) && slices.Equal(r.In, []string{in})
}

// TestElasticsearchRenamedSaysWhatItCouldNotRead: a store that refuses the
// refresh, the mapping or the aggregation of an index is an error naming
// what was being read, never a store with no rename.
func TestElasticsearchRenamedSaysWhatItCouldNotRead(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	for name, refuse := range map[string]func(m, p, b string) int{
		"_refresh":                           func(m, p, _ string) int { return status(strings.HasSuffix(p, "/_refresh"), 403) },
		"_mapping":                           func(_, p, _ string) int { return status(strings.Contains(p, "/_mapping"), 500) },
		"reading the names of gh_repo_total": func(_, _, b string) int { return status(strings.Contains(b, "composite"), 503) },
	} {
		c := newESCluster()
		c.put(t, esTotals, esTotal(at, 7, "o/old"), esTotal(at.Add(time.Hour), 7, "o/new"))
		c.refuse = refuse
		renamed, err := (&elastic{sink: c.serve(t)}).Renamed(t.Context(), time.Time{})
		if err == nil || !strings.Contains(err.Error(), name) || renamed != nil {
			t.Errorf("Renamed = %+v, %v, want an error naming %s", renamed, err, name)
		}
	}
	lately := newESCluster()
	lately.put(t, esTotals, esTotal(at, 7, "o/old"), esTotal(at.Add(time.Hour), 7, "o/new"))
	lately.refuse = func(_, _, b string) int { return status(strings.Contains(b, "composite"), 503) }
	if _, err := (&elastic{sink: lately.serve(t)}).RenamedLately(t.Context(), time.Time{}); err == nil ||
		!strings.Contains(err.Error(), "reading the names of gh_repo_total") {
		t.Errorf("RenamedLately of a refused aggregation = %v", err)
	}
}

// TestAStartsQuestionReadsNoMoreThanAStartReads: past the default result
// window a start's question is refused before the search is sent, since a
// start opens no point in time, and the error says -migrate reads them all;
// a count or a search the store refuses, and a document the sink never
// writes, are errors too.
func TestAStartsQuestionReadsNoMoreThanAStartReads(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	c := newESCluster()
	for n := range int64(esStartWindow + 1) {
		c.put(t, esRuns, esRun(at.Add(time.Duration(n)*time.Second), n+1, 1, "action_required"))
	}
	rows, err := (&elastic{sink: c.serve(t)}).Waiting(t.Context(), "gh_workflow_run")
	if err == nil || !strings.Contains(err.Error(), "-migrate reads them all") || rows != nil {
		t.Errorf("Waiting over %d documents = %d rows, %v", esStartWindow+1, len(rows), err)
	}
	for _, s := range c.q.seen {
		if strings.Contains(s, "/_search") {
			t.Errorf("a start searched past its window: %.120s", s)
		}
	}
	for name, setup := range map[string]func(c *esCluster){
		"count": func(c *esCluster) {
			c.refuse = func(_, p, _ string) int { return status(strings.HasSuffix(p, "/_count"), 403) }
		},
		"search": func(c *esCluster) {
			c.refuse = func(_, p, _ string) int { return status(strings.HasSuffix(p, "/_search"), 503) }
		},
		"runs": func(c *esCluster) {
			c.refuse = func(_, p, b string) int { return status(strings.Contains(b, `"terms":{"run_id"`), 503) }
		},
		"document": func(c *esCluster) {
			c.putRaw(t, esRuns, "odd", `{"@timestamp":"2026-12-06T09:00:00Z","run_id":1,"conclusion":"action_required",`+
				`"labels":{"a":1}}`)
		},
	} {
		failing := newESCluster()
		failing.put(t, esRuns, esRun(at, 1, 1, "action_required"), esRun(at.Add(time.Hour), 1, 1, "failure"))
		setup(failing)
		if read, readErr := (&elastic{sink: failing.serve(t)}).Waiting(t.Context(), "gh_workflow_run"); readErr == nil || read != nil {
			t.Errorf("Waiting when the %s failed = %d rows, %v", name, len(read), readErr)
		}
	}
}

// TestElasticsearchSupersededReadsRunsByTheThousand: more candidate runs
// than one terms query names are read in as many walks as it takes, and
// every document of each comes back once.
func TestElasticsearchSupersededReadsRunsByTheThousand(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	c := newESCluster()
	var want []string
	for n := range int64(esMovePage + 5) {
		want = append(want, c.put(t, esRuns, esRun(at.Add(time.Duration(n)*time.Second), 5000+n, 1, "action_required"))...)
	}
	rows, err := (&elastic{sink: c.serve(t)}).Superseded(t.Context(), "gh_workflow_run")
	if err != nil {
		t.Fatal(err)
	}
	got := esIDs(rows)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Superseded read %d documents, want the %d of every run", len(got), len(want))
	}
	if opened := strings.Count(strings.Join(c.q.seen, "\n"), "/_pit?keep_alive="); opened != 2 {
		t.Errorf("the runs were read in %d walks, want 2", opened)
	}
}
