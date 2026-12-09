package migrate

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// blindStore answers what every store answers, its server and the shape and
// spread of a measurement, and nothing a rename is found by: a store this
// build has no Finder for.
type blindStore struct{ inner *fakeStore }

func (b blindStore) Name() string { return b.inner.name }

func (b blindStore) Describe(ctx context.Context) (string, error) { return b.inner.Describe(ctx) }

func (b blindStore) Shape(ctx context.Context, m string, old []string) (teardown.Shape, error) {
	return b.inner.Shape(ctx, m, old)
}

func (b blindStore) Spread(ctx context.Context, m string, q []teardown.Distinct) (teardown.Spread, error) {
	return b.inner.Spread(ctx, m, q)
}

// renamedFails is a store that answers every question but which repository
// ids it holds under two names.
type renamedFails struct {
	*fakeStore
	err error
}

func (r renamedFails) Renamed(context.Context, time.Time) ([]teardown.RenamedID, error) {
	return nil, r.err
}

// spreadFails is a store that answers every question but the distinct values
// of a tag.
type spreadFails struct{ *fakeStore }

func (spreadFails) Spread(context.Context, string, []teardown.Distinct) (teardown.Spread, error) {
	return teardown.Spread{}, errors.New("the aggregation timed out")
}

// glancingStore is a store that can be asked, by reads alone, for the
// renames of its last days, as Elasticsearch can at a start.
type glancingStore struct {
	*fakeStore
	lately []time.Time
}

func (g *glancingStore) RenamedLately(_ context.Context, since time.Time) ([]teardown.RenamedID, error) {
	g.lately = append(g.lately, since)
	return g.ids, nil
}

// deadlineStore keeps whether each question about a rename came with a
// deadline, and how far off it was when it was asked.
type deadlineStore struct {
	*fakeStore
	deadlines []time.Duration
}

func (d *deadlineStore) note(ctx context.Context) {
	if at, ok := ctx.Deadline(); ok {
		d.deadlines = append(d.deadlines, time.Until(at))
		return
	}
	d.deadlines = append(d.deadlines, -1)
}

func (d *deadlineStore) Renamed(ctx context.Context, since time.Time) ([]teardown.RenamedID, error) {
	d.note(ctx)
	return d.fakeStore.Renamed(ctx, since)
}

func (d *deadlineStore) Doubled(ctx context.Context, m string, tags []string, from, to string) (fromRows,
	toRows []teardown.Row, held int, err error,
) {
	d.note(ctx)
	return d.fakeStore.Doubled(ctx, m, tags, from, to)
}

// renameKeyOf is the record key of the rename every test here is about.
func renameKeyOf() string { return run.Rename{RepoID: renameID, From: oldName}.Key() }

// TestAStoreThatCannotSayWhatItHoldsUnderTwoNamesLeavesTheRenameUnsettled: a
// store this build cannot ask for its repository ids, and one that fails the
// question, are each unreachable for the rename, said with why, while every
// other store goes on counting it.
func TestAStoreThatCannotSayWhatItHoldsUnderTwoNamesLeavesTheRenameUnsettled(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.Inspectors[1] = blindStore{inner: stores["postgres"]}
	in.Inspectors[2] = renamedFails{fakeStore: stores["elasticsearch"], err: errors.New("search_phase_execution_exception")}
	p := Make(t.Context(), in)
	if ri := renameOf(t, p, "postgres"); ri.Status != Unreachable ||
		ri.Evidence != "this store cannot be asked which repository ids it holds under two names" {
		t.Errorf("a store with no Finder is %s: %s", ri.Status, ri.Evidence)
	}
	if ri := renameOf(t, p, "elasticsearch"); ri.Status != Unreachable ||
		ri.Evidence != "search_phase_execution_exception" {
		t.Errorf("a store that failed the question is %s: %s", ri.Status, ri.Evidence)
	}
	if len(stores["elasticsearch"].doubledAsked) != 0 {
		t.Errorf("a store that could not say which ids it holds was counted: %v", stores["elasticsearch"].doubledAsked)
	}
	if ri := renameOf(t, p, "influxdb"); ri.Status != Pending || ri.Total() != 3 {
		t.Errorf("the store that answered is %s with %v", ri.Status, ri.Doubled)
	}
	unreached := p.Unreached()
	for _, store := range []string{"postgres", "elasticsearch"} {
		if !slices.ContainsFunc(unreached, func(s string) bool {
			return strings.HasPrefix(s, store+": the rename "+oldName)
		}) {
			t.Errorf("%s is not among the unreached: %v", store, unreached)
		}
	}
	apply, _ := p.Pending(false)
	if slices.ContainsFunc(apply, func(c Chosen) bool {
		return c.Rename != nil && c.Store != "influxdb" &&
			c.Store != "sql" && c.Store != "telegraf"
	}) {
		t.Errorf("-migrate -yes would apply a rename no store settled: %v", chosenIDs(apply))
	}
}

// TestAStartGlancesAtTheLastDaysWhereTheStoreCan: a store that can be asked
// for its renames by reads alone is asked that way at a start, bounded to
// the last 30 days, and never asked to read every row; -migrate asks it for
// every row.
func TestAStartGlancesAtTheLastDaysWhereTheStoreCan(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.State.Renames = nil
	glancer := &glancingStore{fakeStore: stores["elasticsearch"]}
	glancer.ids = []teardown.RenamedID{{RepoID: renameID, Names: []teardown.StoredName{
		{FullName: oldName, Last: renamedAt}, {FullName: newName, Last: renamedAt.AddDate(0, 0, 2)},
	}}}
	in.Inspectors[2] = glancer
	in.TrustRecord, in.Resolve = true, nil
	p := Make(t.Context(), in)
	if len(glancer.lately) != 1 || !glancer.lately[0].Equal(in.Now.Add(-renameWindow)) {
		t.Errorf("a start glanced %v, want once since %v", glancer.lately, in.Now.Add(-renameWindow))
	}
	if len(glancer.renamedSince) != 0 {
		t.Errorf("a start read every row of the store: %v", glancer.renamedSince)
	}
	if ri := renameOf(t, p, "influxdb"); !slices.ContainsFunc(ri.Found, func(s string) bool {
		return strings.HasPrefix(s, "elasticsearch holds id 1475026730 under both names, "+oldName+" last on 2026-12-06")
	}) {
		t.Errorf("the rename the glance found is found by %q", ri.Found)
	}

	in.TrustRecord = false
	Make(t.Context(), in)
	if len(glancer.lately) != 1 || len(glancer.renamedSince) != 1 || !glancer.renamedSince[0].IsZero() {
		t.Errorf("-migrate glanced %v and read every row since %v, want every row once", glancer.lately,
			glancer.renamedSince)
	}
}

// TestWhatNamesNoRenameIsLeftOut: a record with no id, or that names one
// name twice or none, and an id a store holds under one name alone, are no
// rename, and the one rename there is stays alone in every store.
func TestWhatNamesNoRenameIsLeftOut(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.State.Renames = append(in.State.Renames,
		run.Rename{From: "octocat/a", To: "octocat/b", By: "listing"},
		run.Rename{RepoID: 7, From: "octocat/same", To: "octocat/same", By: "listing"},
		run.Rename{RepoID: 8, From: "", To: "octocat/c", By: "listing"},
		run.Rename{RepoID: 9, From: "octocat/d", By: "listing"},
	)
	stores["influxdb"].ids = []teardown.RenamedID{{RepoID: 10, Names: []teardown.StoredName{
		{FullName: "octocat/alone", Last: renamedAt},
	}}}
	for _, st := range Make(t.Context(), in).Stores {
		for _, ri := range st.Renames {
			if ri.Rename.RepoID != renameID {
				t.Errorf("%s: %s is a rename", st.Name, ri.Label())
			}
		}
	}
}

// TestARenameGitHubDidNotAnswerForIsUnsettled: GitHub's failure to answer is
// said once in the notes, and leaves every rename whose old name it did not
// answer unsettled in every store, never counted and never applied; a name
// it did not answer is not taken for one that leads nowhere.
func TestARenameGitHubDidNotAnswerForIsUnsettled(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["postgres"].rows = map[string][]map[string]string{"gh_star_given": {{"full_name": "octocat/elsewhere"}}}
	in.Resolve = func(context.Context, []string) (map[string]collect.Followed, error) {
		return map[string]collect.Followed{}, errors.New("You have exceeded a secondary rate limit")
	}
	p := Make(t.Context(), in)
	if len(p.Notes) != 1 || !strings.HasPrefix(p.Notes[0], "GitHub did not answer for every repository name") ||
		!strings.HasSuffix(p.Notes[0], ": You have exceeded a secondary rate limit") {
		t.Errorf("the notes say %q", p.Notes)
	}
	want := "GitHub did not answer for " + oldName + ", which is asked before anything is removed: You have " +
		"exceeded a secondary rate limit"
	for _, st := range p.Stores {
		for _, ri := range st.Renames {
			if ri.Status != Unreachable || ri.Evidence != want {
				t.Errorf("%s: the rename is %s: %s", st.Name, ri.Status, ri.Evidence)
			}
		}
	}
	if len(stores["influxdb"].doubledAsked) != 0 {
		t.Error("a rename GitHub did not answer for was counted")
	}
	if apply, _ := p.Pending(false); slices.ContainsFunc(apply, func(c Chosen) bool { return c.Rename != nil }) {
		t.Errorf("-migrate -yes would apply %v", chosenIDs(apply))
	}
}

// TestAStoreThatWillNotListItsNamesAddsNoneToAsk: the account-wide names are a
// search for renames of other people's repositories, so a store that fails
// the question adds none, and the others' names and the rename on record are
// asked about as before.
func TestAStoreThatWillNotListItsNamesAddsNoneToAsk(t *testing.T) {
	t.Parallel()
	in, stores, asked := renameInput(t, nil)
	stores["elasticsearch"].rows = map[string][]map[string]string{"gh_star_given": {{"full_name": "octocat/starred"}}}
	stores["postgres"].rows = map[string][]map[string]string{"gh_star_given": {{"full_name": "octocat/unread"}}}
	in.Inspectors[1] = spreadFails{fakeStore: stores["postgres"]}
	p := Make(t.Context(), in)
	if len(*asked) != 1 {
		t.Fatalf("GitHub was asked %d times", len(*asked))
	}
	if got := (*asked)[0]; !slices.Equal(got, []string{"octocat/starred", oldName}) {
		t.Errorf("GitHub was asked about %v", got)
	}
	if ri := renameOf(t, p, "elasticsearch"); ri.Status != Pending {
		t.Errorf("the rename on record is %s: %s", ri.Status, ri.Evidence)
	}
}

// TestTwoStoresTiedEachWayAreOneRename: two stores whose newest rows under
// the two names are at one instant may list them in either order, each a
// rename one way round. GitHub, answering both names with the one it serves,
// leaves one rename, from the other name to that one, found by both.
func TestTwoStoresTiedEachWayAreOneRename(t *testing.T) {
	t.Parallel()
	const (
		current = "aaa/discussions"
		former  = "zzz/discussions"
		id      = int64(204460263)
	)
	comment := renamedAt.AddDate(0, -3, 0)
	tie := func(first, second string) []teardown.RenamedID {
		return []teardown.RenamedID{{RepoID: id, In: []string{"gh_discussion_comment"}, Names: []teardown.StoredName{
			{FullName: first, Last: comment}, {FullName: second, Last: comment},
		}}}
	}
	in, stores, _ := renameInput(t, map[string]collect.Followed{
		oldName: {Name: newName, ID: renameID}, current: {Name: current, ID: id}, former: {Name: current, ID: id},
	})
	stores["influxdb"].ids = tie(former, current)
	stores["elasticsearch"].ids = tie(current, former)
	var got []RenameItem
	for _, ri := range Make(t.Context(), in).Stores[0].Renames {
		if ri.Rename.RepoID == id {
			got = append(got, ri)
		}
	}
	if len(got) != 1 || got[0].Rename.From != former || got[0].Rename.To != current || got[0].Undirected {
		t.Fatalf("the tie reads %+v, want one rename from %s to %s", got, former, current)
	}
	if len(got[0].Found) != 2 || !slices.ContainsFunc(got[0].Found, func(s string) bool {
		return strings.HasPrefix(s, "elasticsearch holds")
	}) || !slices.ContainsFunc(got[0].Found, func(s string) bool { return strings.HasPrefix(s, "influxdb holds") }) {
		t.Errorf("found by %q, want both stores", got[0].Found)
	}
	if got[0].Check != "GitHub answers "+former+" as "+current+" with the same id" {
		t.Errorf("checked: %s", got[0].Check)
	}
}

// TestATieGitHubSettlesTheWayItWasFound: a tie found already the right way
// round, which GitHub's answer for the old name confirms, is a rename like
// any other, with a direction.
func TestATieGitHubSettlesTheWayItWasFound(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.State.Renames = nil
	stores["influxdb"].ids = []teardown.RenamedID{{RepoID: renameID, Names: []teardown.StoredName{
		{FullName: oldName, Last: renamedAt}, {FullName: newName, Last: renamedAt},
	}}}
	in.Resolve = func(context.Context, []string) (map[string]collect.Followed, error) {
		return map[string]collect.Followed{
			oldName: {Name: newName, ID: renameID}, newName: {Name: newName, ID: renameID},
		}, nil
	}
	ri := renameOf(t, Make(t.Context(), in), "influxdb")
	if ri.Undirected || ri.Rename.To != newName || ri.Status != Pending {
		t.Errorf("the tie GitHub settled is %+v", ri)
	}
}

// TestADryRunWithoutATokenSaysWhatItDidNotCheck: -migrate with no way to ask
// GitHub counts what each store holds and says, of each rename, that GitHub
// was not asked, which -migrate -yes asks before removing anything; of a tie,
// that nothing says which name is the newer.
func TestADryRunWithoutATokenSaysWhatItDidNotCheck(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.Resolve = nil
	const was, now = "octocat/was", "octocat/now"
	stores["postgres"].ids = []teardown.RenamedID{{RepoID: 77, Names: []teardown.StoredName{
		{FullName: now, Last: renamedAt}, {FullName: was, Last: renamedAt},
	}}}
	p := Make(t.Context(), in)
	ri := renameOf(t, p, "influxdb")
	if want := "GitHub was not asked whether " + oldName + " still leads to id 1475026730, which -migrate -yes " +
		"asks before anything is removed"; ri.Check != want {
		t.Errorf("the check reads %q, want %q", ri.Check, want)
	}
	if ri.Status != Pending || ri.Total() != 3 {
		t.Errorf("the rename unchecked is %s with %v: a dry run still counts it", ri.Status, ri.Doubled)
	}
	var tied RenameItem
	for _, r := range p.Stores[0].Renames {
		if r.Rename.RepoID == 77 {
			tied = r
		}
	}
	if !tied.Undirected || !strings.HasPrefix(tied.Check, "the newest rows under "+now+" and "+was+" are at one "+
		"instant, so the store does not say which name is the newer") {
		t.Errorf("the tie unchecked is %+v", tied)
	}
	var out bytes.Buffer
	p.Print(&out)
	if !strings.Contains(out.String(), "; GitHub was not asked whether "+oldName) {
		t.Errorf("the plan does not say what it did not check:\n%s", out.String())
	}
}

// TestARenamedAgainNameIsConfirmedByItsNewest: GitHub answering the old name
// with a third name, the repository renamed again since, is the same id, and
// the rename is confirmed, said with the name GitHub answered.
func TestARenamedAgainNameIsConfirmedByItsNewest(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, map[string]collect.Followed{oldName: {Name: "jmrplens/safekeel-ng", ID: renameID}})
	ri := renameOf(t, Make(t.Context(), in), "influxdb")
	if ri.Check != "GitHub answers "+oldName+" as jmrplens/safekeel-ng with the same id" || ri.Status != Pending {
		t.Errorf("the rename renamed again is %s: %s", ri.Status, ri.Check)
	}
}

// TestARenameRecordOfAnotherDestinationSaysNothingHere: a start trusts the
// record of a rename only where it is the record of the store the sink points
// at now.
func TestARenameRecordOfAnotherDestinationSaysNothingHere(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	in.TrustRecord, in.Resolve = true, nil
	rec := in.State.Stores["influxdb"]
	rec.Renames = map[string]time.Time{renameKeyOf(): renamedAt}
	if ri := renameOf(t, Make(t.Context(), in), "influxdb"); ri.Status != Applied || !ri.Recorded {
		t.Fatalf("the record of this store is not trusted: %s %s", ri.Status, ri.Evidence)
	}
	rec.Destination = "http://elsewhere:8181/github"
	if ri := renameOf(t, Make(t.Context(), in), "influxdb"); ri.Status != Pending || ri.Recorded {
		t.Errorf("the record of another store says %s: %s", ri.Status, ri.Evidence)
	}
}

// TestAStoreThatCannotBeAskedFollowsItsRenameRecord: the SQL file and Telegraf
// are pending for a rename until their record says its removal was handed
// over, at -migrate as at a start.
func TestAStoreThatCannotBeAskedFollowsItsRenameRecord(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	in.State.Stores["sql"].Renames = map[string]time.Time{renameKeyOf(): renamedAt}
	p := Make(t.Context(), in)
	if ri := renameOf(t, p, "sql"); ri.Status != Applied || ri.Evidence != "applied on 2026-12-06" || ri.Recorded {
		t.Errorf("the SQL file, recorded, is %s: %s (recorded %v)", ri.Status, ri.Evidence, ri.Recorded)
	}
	ri := renameOf(t, p, "telegraf")
	if ri.Status != Pending || !strings.HasPrefix(ri.Action, "nothing is sent: in the store behind Telegraf, delete") {
		t.Errorf("Telegraf, unrecorded, is %s: %s", ri.Status, ri.Action)
	}
}

// TestInfluxDB2IsOnlyToldOfARename: InfluxDB 2 cannot delete only the rows
// another one holds, so it is never asked which ids it holds under two names
// or which rows both names hold, and the rename found elsewhere is a note
// there.
func TestInfluxDB2IsOnlyToldOfARename(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].server = "InfluxDB 2.7.12"
	stores["influxdb"].rows = map[string][]map[string]string{"gh_star_given": {{"full_name": "octocat/v2-only"}}}
	p := Make(t.Context(), in)
	ri := renameOf(t, p, "influxdb")
	if ri.Status != Noted || !strings.HasPrefix(ri.Evidence, "InfluxDB 2's delete takes a tag predicate") ||
		ri.Action != "nothing is changed: a panel over the days both names were written counts them twice" {
		t.Errorf("InfluxDB 2 is %s: %s / %s", ri.Status, ri.Evidence, ri.Action)
	}
	if len(stores["influxdb"].renamedSince)+len(stores["influxdb"].doubledAsked) != 0 {
		t.Errorf("InfluxDB 2 was asked for renames %v and rows %v", stores["influxdb"].renamedSince,
			stores["influxdb"].doubledAsked)
	}
	var out bytes.Buffer
	p.Print(&out)
	if !strings.Contains(out.String(), "InfluxDB 2's delete takes a tag predicate") ||
		!strings.Contains(out.String(), "nothing is changed: a panel over the days both names were written") {
		t.Errorf("the plan does not say what InfluxDB 2 keeps:\n%s", out.String())
	}
}

// TestEveryRenameQuestionIsBoundedByTheStoreTimeout: with a store timeout,
// both the search for renames and the count of their rows are asked under it.
func TestEveryRenameQuestionIsBoundedByTheStoreTimeout(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.StoreTimeout = time.Minute
	d := &deadlineStore{fakeStore: stores["influxdb"]}
	in.Inspectors[0] = d
	Make(t.Context(), in)
	if len(d.deadlines) != 1+len(Named()) {
		t.Fatalf("asked %d times, want once for renames and once per measurement with a full_name tag",
			len(d.deadlines))
	}
	for _, left := range d.deadlines {
		if left < 0 || left > time.Minute {
			t.Errorf("a question was asked with %s left, want under the store timeout", left)
		}
	}
}

// TestASpoolWhoseStateCannotBeReadLeavesItsTableUndecided: a rewrite's or a
// move's spool whose state file cannot be read may be the only copy of rows
// its table lacks, so nothing decided from that table stands: the rename,
// the change of its tags, the move and the prune are each unreachable there,
// with the file named, and the table is listed as unwritten.
func TestASpoolWhoseStateCannotBeReadLeavesItsTableUndecided(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].shapes = map[string]teardown.Shape{
		"gh_dependabot_alert_item": {Exists: true, Old: []string{"severity"}, Rows: 4},
	}
	for _, m := range []string{"gh_commit", "gh_dependabot_alert_item", "gh_workflow_run", "gh_workflow_job"} {
		if err := os.WriteFile(in.Config.RewriteFile(m)+".json", []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := Make(t.Context(), in)
	if ri := renameOf(t, p, "influxdb"); ri.Status != Unreachable || !strings.Contains(ri.Evidence, ".json") {
		t.Errorf("the rename is %s: %s", ri.Status, ri.Evidence)
	}
	for _, id := range []string{alerts, runsMoved, jobsMoved, runsPruned} {
		if it := itemOf(t, p, "influxdb", id); it.Status != Unreachable || !strings.Contains(it.Evidence, ".json") {
			t.Errorf("%s is %s: %s", id, it.Status, it.Evidence)
		}
	}
	var unwritten []string
	for _, u := range p.Stores[0].Unwritten {
		if strings.Contains(u.Evidence, ".json") {
			unwritten = append(unwritten, u.Measurement)
		}
	}
	slices.Sort(unwritten)
	if want := []string{"gh_commit", "gh_dependabot_alert_item", "gh_workflow_job", "gh_workflow_run"}; !slices.Equal(unwritten, want) {
		t.Errorf("unwritten with an unreadable state: %v, want %v", unwritten, want)
	}
	if it := itemOf(t, p, "postgres", alerts); it.Status == Unreachable {
		t.Errorf("a spool beside the state file left PostgreSQL undecided: %s", it.Evidence)
	}
}

// TestAMoveAppliedStaysAppliedWhileARewriteOfItsTableWaits: a move recorded
// applied is not undone by a prune's rewrite of the same table left
// unfinished; it is said applied, with what waits.
func TestAMoveAppliedStaysAppliedWhileARewriteOfItsTableWaits(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	in.State.Stores["influxdb"].MarkApplied(jobsMoved, renamedAt)
	unfinishedSpool(t, in.Config.RewriteFile("gh_workflow_job"), "gh_workflow_job")
	it := itemOf(t, Make(t.Context(), in), "influxdb", jobsMoved)
	if it.Status != Applied || !strings.HasPrefix(it.Evidence, "applied on 2026-12-06; a rewrite set gh_workflow_job aside") {
		t.Errorf("the move is %s: %s", it.Status, it.Evidence)
	}
}

// TestARenameBesideACarryCountsBoth: a store that holds rows under both names
// and owes, or has pending, a change that writes a copy with the old name
// back says both, the doubles first, and waits for the refill.
func TestARenameBesideACarryCountsBoth(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(Input, map[string]*fakeStore){
		"owed": func(in Input, _ map[string]*fakeStore) {
			in.State.Stores["influxdb"].OweRefill(alerts, "gh_dependabot_alert_item", []string{"security"}, time.Time{})
		},
		"pending": func(_ Input, stores map[string]*fakeStore) {
			stores["influxdb"].shapes = map[string]teardown.Shape{
				"gh_dependabot_alert_item": {Exists: true, Old: []string{"severity"}, Rows: 4},
			}
		},
	} {
		in, stores, _ := renameInput(t, nil)
		prepare(in, stores)
		ri := renameOf(t, Make(t.Context(), in), "influxdb")
		if ri.Status != Pending || !slices.Equal(ri.Carries, []string{alerts}) ||
			!strings.HasPrefix(ri.Evidence, "3 rows of "+oldName+" are also stored under "+newName) ||
			!strings.Contains(ri.Evidence, "; the refill of gh_dependabot_alert_item this store owes") {
			t.Errorf("%s: the rename is %s carrying %v: %s", name, ri.Status, ri.Carries, ri.Evidence)
		}
		if !strings.HasPrefix(ri.Action, "once the refill has written the copy back, count gh_dependabot_alert_item") {
			t.Errorf("%s: the action reads %q", name, ri.Action)
		}
	}
}

// TestDoublesBackAfterTheRemovalArePendingAgain: a store that holds rows
// under both names after the state file recorded them removed, which a sweep
// still reading the old name writes, is pending again, and says both.
func TestDoublesBackAfterTheRemovalArePendingAgain(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	in.State.Stores["influxdb"].Renames = map[string]time.Time{renameKeyOf(): renamedAt}
	ri := renameOf(t, Make(t.Context(), in), "influxdb")
	if ri.Status != Pending || !strings.HasSuffix(ri.Evidence, "; the state file records them removed on 2026-12-06, "+
		"and rows both names hold are there again") {
		t.Errorf("the rename is %s: %s", ri.Status, ri.Evidence)
	}
}

// TestPostgreSQLIsToldItsRenameInOneTransactionATable: the action for
// PostgreSQL names how many tables it goes through and what each keeps.
func TestPostgreSQLIsToldItsRenameInOneTransactionATable(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["postgres"].doubled = bothNames()
	ri := renameOf(t, Make(t.Context(), in), "postgres")
	if want := "remove the rows of " + oldName + " whose every other tag and instant " + newName + " also holds: " +
		"for each of the 2 tables, one transaction copies it, kept for 24 hours, and deletes each row by its time " +
		"and every column of its key"; ri.Action != want {
		t.Errorf("the action reads\n%q\nwant\n%q", ri.Action, want)
	}
	pg := store{name: "postgres"}
	if got := renameAction(pg, "PostgreSQL 18.6", ri.Rename, map[string]int{"gh_commit": 2}); !strings.Contains(got,
		": for the table, one transaction") {
		t.Errorf("one table reads %q", got)
	}
	if got := renameAction(store{name: "graphite"}, "", ri.Rename, nil); got != "" {
		t.Errorf("a store no rename is removed from is told %q", got)
	}
}

// TestSettlingARenameMakesTheRecordOfAStoreItHasNone: -migrate -yes records
// what it found of a rename in a store the state file keeps no record of, or
// one of another destination, as a record of the store the sink points at.
func TestSettlingARenameMakesTheRecordOfAStoreItHasNone(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	p := Make(t.Context(), in)
	delete(in.State.Stores, "postgres")
	in.State.Stores["graphite"].Destination = "elsewhere:2003"
	p.SettleRenames(in.State, in.Now)
	for _, name := range []string{"postgres", "graphite"} {
		rec := in.State.Stores[name]
		var destination string
		for _, st := range p.Stores {
			if st.Name == name {
				destination = st.Destination
			}
		}
		if rec == nil || rec.Destination != destination {
			t.Fatalf("%s: record %+v, want one for %s", name, rec, destination)
		}
	}
	if _, ok := in.State.Stores["postgres"].Renames[renameKeyOf()]; !ok {
		t.Errorf("postgres: %+v", in.State.Stores["postgres"])
	}
	if _, ok := in.State.Stores["graphite"].Noted[renameKeyOf()]; !ok {
		t.Errorf("graphite: %+v", in.State.Stores["graphite"])
	}
}

// TestThePlanPrintsWhatARenameLeavesAndWhy: a rename every row of whose old
// name the new one holds keeps nothing, and the plan says so; a note prints
// its evidence and what is done, which is nothing.
func TestThePlanPrintsWhatARenameLeavesAndWhy(t *testing.T) {
	t.Parallel()
	rn := run.Rename{RepoID: renameID, From: oldName, To: newName}
	var out bytes.Buffer
	printRename(&out, RenameItem{
		Rename: rn, Status: Pending, Found: []string{"the state file records it"}, Check: "GitHub answers it",
		Evidence: "2 rows of it are also stored", Doubled: map[string]int{"gh_commit": 2}, Counted: true,
		Action: "remove them",
	})
	printRename(&out, RenameItem{
		Rename: rn, Status: Noted, Found: []string{"influxdb holds it"}, Check: "GitHub answers it",
		Evidence: "whisper deletes no point", Action: "nothing is changed",
	})
	for _, want := range []string{
		"found: the state file records it; GitHub answers it\n",
		"2 rows of it are also stored\n",
		"kept: nothing: every row of " + oldName + " is one " + newName + " also holds\n",
		"would: remove them\n",
		"whisper deletes no point\n",
		"nothing is changed\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Count(out.String(), "needs your word: ") != 1 {
		t.Errorf("only the pending rename needs a word:\n%s", out.String())
	}
}

// TestARowAStoreMatchedLooselyIsNotRemoved: the rule removes an old name's row
// only where its own key finds the new name's, whatever the store answered:
// a row the store paired by a looser comparison stays, and so does a pair
// either row of which carries another repository's id, which the plan prints
// as what is left.
func TestARowAStoreMatchedLooselyIsNotRemoved(t *testing.T) {
	t.Parallel()
	rn := run.Rename{RepoID: renameID, From: oldName, To: newName}
	tags, _ := Tags("gh_commit")
	at := renamedAt.Add(-time.Hour)
	commit := func(name, sha string, id int64) teardown.Row {
		return namedRow(at, name, map[string]any{"sha": sha, "author": "jmrplens", "repo_id": id})
	}
	from := []teardown.Row{
		commit(oldName, "a1", renameID), commit(oldName, "A1", renameID), commit(oldName, "b2", 42),
	}
	to := []teardown.Row{commit(newName, "a1", renameID), commit(newName, "b2", 42)}
	drop, left := renameRule("gh_commit", tags, rn, from, to)
	if len(drop) != 1 || drop[0].Columns["sha"] != "a1" {
		t.Errorf("the rule removes %v, want the commit both names hold alone", drop)
	}
	want := "1 row of gh_commit under both names carries another repository's id, and is left"
	if len(left) != 1 || left[0] != want {
		t.Fatalf("left %q, want %q", left, want)
	}
	var out bytes.Buffer
	printRename(&out, RenameItem{
		Rename: rn, Status: Pending, Found: []string{"the state file records it"},
		Evidence: doubledSaid(rn, map[string]int{"gh_commit": len(drop)}), Doubled: map[string]int{"gh_commit": 1},
		Left: left, Counted: true, Kept: 2,
	})
	for _, line := range []string{"left: " + want + "\n", "kept: 2 other rows of " + oldName + " stay under that name"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("the plan lacks %q:\n%s", line, out.String())
		}
	}
}
