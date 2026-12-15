package sink

import (
	"context"
	"errors"
	"testing"
	"time"
)

// second is an instant on a whole second, which is all GitHub gives.
var second = time.Date(2026, 11, 14, 14, 41, 7, 0, time.UTC)

func TestWithinIsTheItemsOwnInstantInsideItsSecond(t *testing.T) {
	t.Parallel()
	for _, id := range []int64{1, 999, 998999, 999000, 999001, 27159651385, 1 << 62} {
		got := Within(second.Add(300*time.Millisecond), id)
		off := got.Sub(second)
		if off < time.Millisecond || off >= time.Second {
			t.Errorf("Within(%d) is %s into its second, want 1 ms to under a second", id, off)
		}
		if off%time.Microsecond != 0 {
			t.Errorf("Within(%d) is %s into its second, not a whole microsecond PostgreSQL can keep", id, off)
		}
		if again := Within(got, id); !again.Equal(got) {
			t.Errorf("Within(%d) moved a row already moved, from %s to %s", id, got, again)
		}
	}
	if got := Within(second.Add(5*time.Millisecond), 0); !got.Equal(second) {
		t.Errorf("an item with no id is at %s, want its second", got)
	}
	if Within(second, 11).Equal(Within(second, 12)) {
		t.Error("two neighboring ids share an instant")
	}
}

// run is a workflow run as the collector writes it, at its second with its id
// as Own.
func run(id int64, conclusion string) Point {
	return Point{
		Measurement: "gh_workflow_run",
		Tags:        map[string]string{"full_name": "o/r", "workflow": "ci.yml", "conclusion": conclusion},
		Fields:      map[string]any{"run_id": id, "duration_seconds": 3},
		Time:        second,
		Own:         id,
	}
}

func TestASettledStoreGetsTheSecondUntilItIsMoved(t *testing.T) {
	t.Parallel()
	for _, moved := range []bool{false, true} {
		inner := &recorder{name: "influxdb"}
		s := Settle(inner, func(m string) bool { return moved && m == "gh_workflow_run" })
		batch := []Point{run(12, "success"), run(11, "success")}
		accepted, err := s.Write(context.Background(), batch)
		if want := map[bool]int{false: 1, true: 2}[moved]; err != nil || accepted != want {
			t.Fatalf("moved %v: accepted %d, err %v; want the %d rows the store took", moved, accepted, err, want)
		}
		got := inner.writes[0]
		if !moved {
			// One row, as 2.9.0 kept it, and always the larger id's, so the
			// row a second holds does not alternate between sweeps.
			if len(got) != 1 || !got[0].Time.Equal(second) || got[0].Fields["run_id"] != int64(12) {
				t.Errorf("an unmoved store got %v, want the run with the larger id alone, at its second", got)
			}
			continue
		}
		if len(got) != 2 || !got[0].Time.Equal(Within(second, 12)) || !got[1].Time.Equal(Within(second, 11)) {
			t.Errorf("a moved store got %v, want each run at its own instant", got)
		}
	}
}

// TestAHeldStoreIsHandedNeitherInstantUntilItAnswers: a store nobody knows
// to be moved or not is handed no run, whatever else the batch carries, and
// says so in the error, so the family is read again; it is asked again only
// once the interval is past, and its answer moves it and ends the hold.
func TestAHeldStoreIsHandedNeitherInstantUntilItAnswers(t *testing.T) {
	t.Parallel()
	inner := &recorder{name: "postgres"}
	s := Settle(inner, nil).(*Settled)
	asked := 0
	answer := errors.New("context deadline exceeded")
	s.Hold([]string{"gh_workflow_run"}, func(context.Context) (Decision, error) {
		asked++
		if answer != nil {
			return Decision{}, answer
		}
		return Decision{Moved: func(m string) bool { return m == "gh_workflow_run" }}, nil
	}, time.Hour, errors.New("no answer at the start"))
	star := Point{
		Measurement: "gh_star", Tags: map[string]string{"user": "u"}, Fields: map[string]any{"n": 1},
		Time: second,
	}
	batch := []Point{run(12, "success"), star, run(11, "failure")}
	for range 2 {
		n, err := s.Write(context.Background(), batch)
		var held *HeldError
		if !errors.As(err, &held) || held.Points != 2 || !errors.Is(err, answer) {
			t.Fatalf("a held store's write ended %v, want the two runs held back and why", err)
		}
		if n != 1 {
			t.Errorf("a held store took %d rows, want the star alone", n)
		}
	}
	if asked != 1 {
		t.Errorf("the store was asked %d times inside one interval, want once", asked)
	}
	for _, w := range inner.writes {
		for _, p := range w {
			if p.Measurement == "gh_workflow_run" {
				t.Errorf("a held store was handed %v", p)
			}
		}
	}

	answer = nil
	s.mu.Lock()
	s.next = time.Time{}
	s.mu.Unlock()
	inner.writes = nil
	if _, err := s.Write(context.Background(), batch); err != nil {
		t.Fatalf("a store that answered still refuses: %v", err)
	}
	if got := inner.writes[0]; len(got) != 3 || !got[0].Time.Equal(Within(second, 12)) {
		t.Errorf("a store that answered moved got %v, want every point and each run at its own instant", got)
	}
	if len(s.Holds()) > 0 || asked != 2 {
		t.Errorf("after the answer the store holds back %v, asked %d times", s.Holds(), asked)
	}
}

func TestTheLedgerBeneathSettleSeesTheTimeTheStoreGets(t *testing.T) {
	t.Parallel()
	inner := &recorder{name: "influxdb"}
	ledger := LoadLedger("", 0, 0)
	moved := false
	s := Settle(OnlyChanged(inner, ledger), func(string) bool { return moved })
	ctx := context.Background()
	if _, err := s.Write(ctx, []Point{run(11, "success")}); err != nil {
		t.Fatal(err)
	}
	// Once the store is moved, the row at the item's own instant is a row the
	// ledger has never written, so it is written, and only once.
	moved = true
	for range 2 {
		if _, err := s.Write(ctx, []Point{run(11, "success")}); err != nil {
			t.Fatal(err)
		}
	}
	if len(inner.writes) != 2 || !inner.writes[1][0].Time.Equal(Within(second, 11)) {
		t.Errorf("writes %v, want the second and then the own instant, once each", inner.writes)
	}
}

// thread is an inbox thread as the collector writes it.
func thread(id, title string, unread bool) Point {
	return Point{
		Measurement: "gh_notification",
		Tags:        map[string]string{"full_name": "o/r", "reason": "ci_activity", "subject_type": "CheckSuite"},
		Fields:      map[string]any{"notifications": 1, "title": title, "is_unread": unread},
		Time:        second,
		Member:      id,
	}
}

func TestTheItemsOfOneIdentityAreFoldedIntoOneRow(t *testing.T) {
	t.Parallel()
	inner := &recorder{name: "influxdb"}
	s := Settle(inner, nil)
	batch := []Point{
		thread("900", "newest", false),
		thread("12", "oldest", true),
		// Listed again on the next page after it moved: one thread, as the
		// later listing says.
		thread("900", "newest", false),
	}
	accepted, err := s.Write(context.Background(), batch)
	if err != nil || accepted != 1 {
		t.Fatalf("accepted %d, err %v; want the one row the store took", accepted, err)
	}
	got := inner.writes[0]
	if len(got) != 1 {
		t.Fatalf("the store got %v, want one row", got)
	}
	row := got[0]
	if row.Fields["notifications"] != 2 || row.Fields["title"] != "newest" || row.Fields["is_unread"] != true ||
		row.Member != "" {
		t.Errorf("folded row %v, want two threads, the newest one's title, unread since one of them is, no member",
			row)
	}
	if batch[0].Fields["notifications"] != 1 {
		t.Error("the fold changed the points it was handed, which every other sink is handed too")
	}
}

func TestEveryFoldRuleSumsAndKeepsWhatItSays(t *testing.T) {
	t.Parallel()
	analysis := func(id string, results, rules int, commit string) Point {
		return Point{
			Measurement: "gh_code_scanning_analysis", Tags: map[string]string{"tool": "CodeQL"}, Time: second,
			Fields: map[string]any{"analyses": 1, "results": results, "rules": rules, "commit": commit}, Member: id,
		}
	}
	artifact := func(id string, size, run int64) Point {
		return Point{
			Measurement: "gh_artifact", Tags: map[string]string{"artifact": "dist"}, Time: second,
			Fields: map[string]any{"artifacts": 1, "size_bytes": size, "run_id": run}, Member: id,
		}
	}
	got := Fold([]Point{
		analysis("7", 3, 40, "aaa"), analysis("8", 2, 41, "bbb"),
		artifact("100", 10, 1), artifact("99", 5, 2),
	})
	if len(got) != 2 {
		t.Fatalf("folded into %v, want a row of each", got)
	}
	a, b := got[0].Fields, got[1].Fields
	if a["analyses"] != 2 || a["results"] != int64(5) || a["rules"] != int64(41) || a["commit"] != "bbb" {
		t.Errorf("analyses folded into %v, want 2, results summed, the most rules and the newest commit", a)
	}
	if b["artifacts"] != 2 || b["size_bytes"] != int64(15) || b["run_id"] != int64(1) {
		t.Errorf("artifacts folded into %v, want 2, sizes summed and the newest one's run", b)
	}
}

func TestAPointWithoutAMemberIsNotFolded(t *testing.T) {
	t.Parallel()
	a := thread("", "one", true)
	got := Fold([]Point{a, a})
	if len(got) != 2 {
		t.Errorf("Fold took %v; a point with no member is not its to fold", got)
	}
}

func TestTheReducerCountsEveryMemberOnce(t *testing.T) {
	t.Parallel()
	rd := NewReducer()
	total := func(points ...Point) int {
		gauges, _ := rd.Reduce(points)
		for _, g := range gauges {
			if g.Measurement == "gh_notifications" {
				n, _ := IntField(g.Fields["total"])
				return n
			}
		}
		return -1
	}
	if got := total(thread("1", "a", true), thread("2", "b", true)); got != 2 {
		t.Errorf("total %d after two threads of one second, want 2", got)
	}
	if got := total(thread("2", "b", false)); got != 2 {
		t.Errorf("total %d after a thread offered again, want 2", got)
	}
	// The second read again with one member fewer, a thread that moved on:
	// the total never falls, which increase() would read as a reset.
	if got := total(thread("1", "a", false)); got != 2 {
		t.Errorf("total %d after a folded row offered with fewer members, want 2", got)
	}
	runs := NewReducer()
	gauges, _ := runs.Reduce([]Point{run(11, "success"), run(12, "success")})
	if len(gauges) != 1 || gauges[0].Fields["total"] != 2 {
		t.Errorf("runs of one second reduced to %v, want one series counting 2", gauges)
	}
}

func TestDistinctKeepsTwoItemsOfOneSecondApart(t *testing.T) {
	t.Parallel()
	got := Distinct([]Point{run(11, "success"), run(12, "success"), run(11, "success")})
	if len(got) != 2 {
		t.Errorf("Distinct kept %d of two runs of one second, one of them listed twice", len(got))
	}
	got = Distinct([]Point{thread("1", "a", true), thread("2", "b", true)})
	if len(got) != 2 {
		t.Errorf("Distinct kept %d of two threads of one second", len(got))
	}
}

// inboxThread is an inbox thread of one second, written as a collector would once
// a login it names is a field: the login gone from the tags, and the thread
// a member of its second.
func inboxThread(login string, id int64) Point {
	return Point{
		Measurement: "gh_notification", Time: second, Member: login,
		Tags:   map[string]string{"full_name": "o/r", "reason": "mention"},
		Fields: map[string]any{"login": login, "is_unread": true, "id": id},
	}
}

// TestTheShapeIsPutBackBeforeTheFold: a store that holds the measurement in
// its old shape gets each member back under the tag the reshape made a field,
// one row each as before, and the field beside it; a store reshaped folds the
// two into one row that counts them and joins nothing it was not told to.
func TestTheShapeIsPutBackBeforeTheFold(t *testing.T) {
	t.Parallel()
	batch := []Point{inboxThread("AntFi03", 1), inboxThread("antonfm-itx", 2)}
	old := &recorder{name: "influxdb"}
	s := Settle(old, nil).(*Settled)
	s.Shape(map[string]map[string]string{"gh_notification": {"author": "login"}})
	if _, err := s.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	got := old.writes[0]
	if len(got) != 2 {
		t.Fatalf("a store in the old shape got %d rows, want one per member as before the reshape: %v", len(got), got)
	}
	for _, p := range got {
		if p.Tags["author"] == "" || p.Tags["author"] != p.Fields["login"] {
			t.Errorf("a row of the old shape is %v, want the tag put back from the field and the field kept", p)
		}
		if p.Fields["notifications"] != 1 {
			t.Errorf("a row of the old shape counts %v, want 1", p.Fields["notifications"])
		}
	}
	if len(batch[0].Tags) != 2 {
		t.Errorf("putting the tag back changed the collector's point: %v", batch[0].Tags)
	}

	reshaped := &recorder{name: "postgres"}
	if _, err := Settle(reshaped, nil).Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if folded := reshaped.writes[0]; len(folded) != 1 || folded[0].Fields["notifications"] != 2 ||
		folded[0].Tags["author"] != "" {
		t.Errorf("a reshaped store got %v, want one row counting both members and no old tag", folded)
	}
}

// TestABooleanFieldGoesBackAsTheWordTheTagHeld: a field a collector writes as
// a boolean is put back as true or false, and a field the point lacks leaves
// the tag out.
func TestABooleanFieldGoesBackAsTheWordTheTagHeld(t *testing.T) {
	t.Parallel()
	inner := &recorder{name: "influxdb"}
	s := Settle(inner, nil).(*Settled)
	s.Shape(map[string]map[string]string{"gh_x": {"private": "repo_private", "kind": "repo_kind"}})
	p := Point{
		Measurement: "gh_x", Time: second, Tags: map[string]string{"full_name": "o/r"},
		Fields: map[string]any{"repo_private": false, "n": 1},
	}
	if _, err := s.Write(context.Background(), []Point{p}); err != nil {
		t.Fatal(err)
	}
	got := inner.writes[0][0]
	if got.Tags["private"] != "false" || got.Fields["repo_private"] != false {
		t.Errorf("a boolean field went back as %v, want the tag false and the field kept", got)
	}
	if _, has := got.Tags["kind"]; has {
		t.Errorf("a field the point lacks put a tag back: %v", got.Tags)
	}
	if shaped := s.OldShape(); len(shaped["gh_x"]) != 2 {
		t.Errorf("the store says it holds %v of the old shape", shaped)
	}
}

func TestJoinedValuesAreDistinctSortedAndNameNoneOnlyAlone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"b", "a", "b"}, "a,b"},
		{[]string{"(none)", "zgy"}, "zgy"},
		{[]string{"(none)", "(none)"}, "(none)"},
		{[]string{"a,c", "b", ""}, "a,b,c"},
		{[]string{"antonfm-itx", "AntFi03"}, "AntFi03,antonfm-itx"},
		{nil, ""},
	} {
		if got := JoinValues(c.in); got != c.want {
			t.Errorf("JoinValues(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAJoinedFieldOfAFoldIsEveryMembersValue(t *testing.T) {
	t.Parallel()
	rule := foldRule{count: "n", joined: []string{"logins"}}
	members := map[string]Point{
		"1": {Measurement: "gh_test_joined", Fields: map[string]any{"logins": "zgy"}},
		"2": {Measurement: "gh_test_joined", Fields: map[string]any{"logins": "(none)"}},
		"3": {Measurement: "gh_test_joined", Fields: map[string]any{"logins": "bfs2021"}},
	}
	row := foldWith(rule, members, []string{"1", "2", "3"})
	if row.Fields["logins"] != "bfs2021,zgy" || row.Fields["n"] != 3 {
		t.Errorf("a joined fold is %v, want every login but (none), sorted, and the count", row.Fields)
	}
}

// TestAMilestoneGoesToAStoreNotYetReshapedWithItsStateTag: a store that
// still holds gh_milestone keyed by its state is handed each milestone with
// the tag put back from milestone_state and the field kept, so the day's row
// a 2.12.0 sweep rewrites is the row 2.11.0 wrote there, not a second one
// beside it; a store reshaped is handed the four tags alone.
func TestAMilestoneGoesToAStoreNotYetReshapedWithItsStateTag(t *testing.T) {
	t.Parallel()
	milestone := Point{
		Measurement: "gh_milestone", Time: time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
		Tags: map[string]string{
			"owner": "jmrplens", "repo": "gitlab-mcp-server", "full_name": "jmrplens/gitlab-mcp-server",
			"milestone": "3.5.0",
		},
		Fields: map[string]any{"milestone_state": "CLOSED", "progress": 100.0, "issues": 49},
	}
	old, reshaped := &recorder{name: "influxdb"}, &recorder{name: "postgres"}
	held := Settle(old, nil).(*Settled)
	held.Shape(map[string]map[string]string{"gh_milestone": {"state": "milestone_state"}})
	for _, s := range []Sink{held, Settle(reshaped, nil)} {
		if _, err := s.Write(context.Background(), []Point{milestone}); err != nil {
			t.Fatal(err)
		}
	}
	if got := old.writes[0][0]; got.Tags["state"] != "CLOSED" || got.Fields["milestone_state"] != "CLOSED" {
		t.Errorf("the store not reshaped got %v %v, want the state tag back and the field kept", got.Tags, got.Fields)
	}
	if got := reshaped.writes[0][0]; len(got.Tags) != 4 || got.Fields["milestone_state"] != "CLOSED" {
		t.Errorf("the store reshaped got %v %v, want the four tags and the field", got.Tags, got.Fields)
	}
	if milestone.Tags["state"] != "" {
		t.Error("putting the tag back changed the point the other sinks are handed")
	}
}

// TestAStoreNotYetReshapedStillDoublesAMilestoneClosedInTheDay: the tag put
// back makes a 2.12.0 row the row 2.11.0 wrote, and so it makes the day a
// milestone closes after the day's first pass two rows there, open and
// closed, as 2.11.0 did, until -migrate -yes folds them; a store reshaped
// rewrites one. The upgrading page says so, and this is what it rests on.
func TestAStoreNotYetReshapedStillDoublesAMilestoneClosedInTheDay(t *testing.T) {
	t.Parallel()
	pass := func(state string) Point {
		return Point{
			Measurement: "gh_milestone", Time: time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
			Tags: map[string]string{
				"owner": "jmrplens", "repo": "gitlab-mcp-server", "full_name": "jmrplens/gitlab-mcp-server",
				"milestone": "3.5.0",
			},
			Fields: map[string]any{"milestone_state": state},
		}
	}
	old, reshaped := &recorder{name: "influxdb"}, &recorder{name: "postgres"}
	held := Settle(old, nil).(*Settled)
	held.Shape(map[string]map[string]string{"gh_milestone": {"state": "milestone_state"}})
	for _, s := range []Sink{held, Settle(reshaped, nil)} {
		for _, state := range []string{"OPEN", "CLOSED"} {
			if _, err := s.Write(context.Background(), []Point{pass(state)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	identities := func(r *recorder) map[string]bool {
		out := map[string]bool{}
		for _, batch := range r.writes {
			for _, p := range batch {
				out[Key(p)] = true
			}
		}
		return out
	}
	if got := identities(old); len(got) != 2 {
		t.Errorf("the store not reshaped got %d identities for the day, want 2, open and closed: %v", len(got), got)
	}
	if got := identities(reshaped); len(got) != 1 {
		t.Errorf("the store reshaped got %d identities for the day, want 1: %v", len(got), got)
	}
}

// TestAnAppsDiscussionGoesBackAsTheOldShapeSpelledIt: 2.12.0 spells an app
// that wrote a discussion or a comment with [bot], and up to 2.11.0 the author
// tag held GraphQL's login without it, so a store in the old shape is handed
// the tag as it holds it, or the item read again is a second row beside the
// first. The field keeps the new spelling, and no other measurement's tag is
// respelled: the pull request rows always carried [bot].
func TestAnAppsDiscussionGoesBackAsTheOldShapeSpelledIt(t *testing.T) {
	t.Parallel()
	inner := &recorder{name: "graphite"}
	s := Settle(inner, nil).(*Settled)
	carry := map[string]string{"author": "author_login"}
	s.Shape(map[string]map[string]string{
		"gh_discussion": carry, "gh_discussion_comment": carry, "gh_pull_request": carry,
	})
	point := func(measurement, number, login string) Point {
		return Point{
			Measurement: measurement, Time: second,
			Tags:   map[string]string{"full_name": "o/r", "number": number},
			Fields: map[string]any{"author_login": login},
		}
	}
	batch := []Point{
		point("gh_discussion", "1", "github-actions[bot]"),
		point("gh_discussion_comment", "2", "github-actions[bot]"),
		point("gh_discussion_comment", "3", "carol"),
		point("gh_discussion_comment", "4", "(ghost)"),
		point("gh_pull_request", "5", "dependabot[bot]"),
	}
	if _, err := s.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"1": {"github-actions", "github-actions[bot]"},
		"2": {"github-actions", "github-actions[bot]"},
		"3": {"carol", "carol"},
		"4": {"(ghost)", "(ghost)"},
		"5": {"dependabot[bot]", "dependabot[bot]"},
	}
	for _, p := range inner.writes[0] {
		w := want[p.Tags["number"]]
		if p.Tags["author"] != w[0] || p.Fields["author_login"] != w[1] {
			t.Errorf("%s #%s went back as author=%q with author_login %v, want %q and %q",
				p.Measurement, p.Tags["number"], p.Tags["author"], p.Fields["author_login"], w[0], w[1])
		}
	}
}

// ShapedBack is what Graphite, which keeps the old shape of every reshape, is
// handed: the tag put back from its field as the release before spelled it,
// a boolean as true or false, the field kept, and nothing for a field the
// point lacks.
func TestShapedBackIsTheOldShapeSettleHands(t *testing.T) {
	t.Parallel()
	p := ShapedBack(Point{
		Measurement: "gh_discussion",
		Tags:        map[string]string{"repo": "r"},
		Fields:      map[string]any{"author_login": "renovate[bot]", "private": true},
	}, map[string]string{"author": "author_login", "visibility": "private", "state": "milestone_state"})
	if p.Tags["author"] != "renovate" || p.Tags["visibility"] != "true" || p.Fields["author_login"] != "renovate[bot]" {
		t.Errorf("handed %v %v", p.Tags, p.Fields)
	}
	if _, has := p.Tags["state"]; has {
		t.Errorf("a field the point lacks put a tag back: %v", p.Tags)
	}
}
