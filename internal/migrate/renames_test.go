package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// The rename every test here is about: jmrplens/cxxward, renamed
// jmrplens/safekeel on 2026-12-06, read on under both names.
const (
	oldName  = "jmrplens/cxxward"
	newName  = "jmrplens/safekeel"
	renameID = int64(1475026730)
)

var renamedAt = time.Date(2026, 12, 6, 22, 46, 53, 170639000, time.UTC)

// namedRow is a row of a measurement under a full name, its owner and repo
// following, with the other tags and fields given.
func namedRow(at time.Time, fullName string, columns map[string]any) teardown.Row {
	owner, repo, _ := strings.Cut(fullName, "/")
	out := map[string]any{"full_name": fullName, "owner": owner, "repo": repo}
	maps.Copy(out, columns)
	return teardown.Row{Time: at, Columns: out}
}

// bothNames is what a store holds of the rename: in gh_commit, two commits
// under both names and one only under the old; in gh_traffic, a day under
// both names and a day under the new name alone.
func bothNames() map[string]map[string][]teardown.Row {
	day := renamedAt.Truncate(24 * time.Hour)
	commit := func(name, sha string, at time.Time) teardown.Row {
		return namedRow(at, name, map[string]any{"sha": sha, "author": "jmrplens", "branch": "main", "signature": "none"})
	}
	traffic := func(name string, at time.Time) teardown.Row {
		return namedRow(at, name, map[string]any{"kind": "views", "count": int64(4)})
	}
	return map[string]map[string][]teardown.Row{
		"gh_commit": {
			oldName: {
				commit(oldName, "a1", day.Add(-time.Hour)), commit(oldName, "b2", day.Add(-2*time.Hour)),
				commit(oldName, "old", day.AddDate(0, -2, 0)),
			},
			newName: {commit(newName, "a1", day.Add(-time.Hour)), commit(newName, "b2", day.Add(-2*time.Hour))},
		},
		"gh_traffic": {
			oldName: {traffic(oldName, day.AddDate(0, 0, -3))},
			newName: {traffic(newName, day.AddDate(0, 0, -3)), traffic(newName, day)},
		},
	}
}

// renameInput is a -migrate over every kind of store after the rename, the
// listing having recorded it in the state file, and GitHub answering the old
// name as the new one with the same id unless answers says otherwise.
func renameInput(t *testing.T, answers map[string]collect.Followed) (Input, map[string]*fakeStore, *[][]string) {
	t.Helper()
	dir := t.TempDir()
	cfg := planConfig(t, dir, func(c *config.Config) { c.StateFile = filepath.Join(dir, "state.json") })
	if err := os.WriteFile(cfg.Sinks.SQL.Path, []byte("-- 2.10.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := olderState(t, dir)
	Stamp(state, cfg, "2.11.0")
	state.RecordRename(run.Rename{RepoID: renameID, From: oldName, To: newName, Found: renamedAt, By: "listing"})
	stores := map[string]*fakeStore{
		"influxdb":      {name: "influxdb", server: "InfluxDB 3 Core 3.12.3", doubled: bothNames()},
		"postgres":      {name: "postgres", server: "PostgreSQL 18.6"},
		"elasticsearch": {name: "elasticsearch", server: "Elasticsearch 9.5.3", doubled: bothNames()},
	}
	if answers == nil {
		answers = map[string]collect.Followed{oldName: {Name: newName, ID: renameID}}
	}
	var asked [][]string
	return Input{
		Config: cfg, State: state, Release: "2.11.0", Now: time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC),
		Inspectors: []teardown.Inspector{stores["influxdb"], stores["postgres"], stores["elasticsearch"]},
		Repos:      []string{newName}, ReposKnown: true,
		Resolve: func(_ context.Context, names []string) (map[string]collect.Followed, error) {
			asked = append(asked, slices.Clone(names))
			return answers, nil
		},
	}, stores, &asked
}

// renameOf is the rename's item in one store of a plan.
func renameOf(t *testing.T, p Plan, storeName string) RenameItem {
	t.Helper()
	for _, st := range p.Stores {
		if st.Name != storeName {
			continue
		}
		for _, ri := range st.Renames {
			if ri.Rename.From == oldName {
				return ri
			}
		}
	}
	t.Fatalf("the plan has no rename of %s in %s", oldName, storeName)
	return RenameItem{}
}

// TestTheRenameDropsOnlyIdentitiesUnderBothNames: of the old name's rows,
// only those whose instant and every other tag the new name also holds are
// removed; a row the old name alone holds stays, and nothing of the new name
// is ever named.
func TestTheRenameDropsOnlyIdentitiesUnderBothNames(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	p := Make(t.Context(), in)
	ri := renameOf(t, p, "influxdb")
	if ri.Status != Pending || !maps.Equal(ri.Doubled, map[string]int{"gh_commit": 2, "gh_traffic": 1}) {
		t.Fatalf("the rename in influxdb is %s with %v (%s)", ri.Status, ri.Doubled, ri.Evidence)
	}
	if want := "3 rows of " + oldName + " are also stored under " + newName + ", in 2 measurements: gh_commit 2, " +
		"gh_traffic 1"; ri.Evidence != want {
		t.Errorf("the evidence reads %q, want %q", ri.Evidence, want)
	}
	// Of the old name's four rows, the commit it alone holds stays.
	if !ri.Counted || ri.Kept != 1 {
		t.Errorf("the rename in influxdb keeps %d rows of the old name (counted %v), want 1", ri.Kept, ri.Counted)
	}
	if got := renameOf(t, p, "postgres"); got.Status != NotNeeded {
		t.Errorf("a store holding no row under both names is %s: %s", got.Status, got.Evidence)
	}
	if len(stores["influxdb"].doubledAsked) != len(Named()) {
		t.Errorf("-migrate asked %d measurements, want every one with a full_name tag (%d)",
			len(stores["influxdb"].doubledAsked), len(Named()))
	}
	d, err := doubledIn(t.Context(), stores["influxdb"], ri.Rename, []string{"gh_commit"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range d.drop["gh_commit"] {
		if r.Columns["full_name"] != oldName || r.Columns["sha"] == "old" {
			t.Errorf("the rule removes %v", r.Columns)
		}
	}
}

// TestARenameIsFoundFromTheStore: a store that holds one id under two names
// is a rename from every older name to the newest, even with nothing in the
// state file, and -migrate reads every row for it while a start reads the
// last days only.
func TestARenameIsFoundFromTheStore(t *testing.T) {
	t.Parallel()
	in, stores, asked := renameInput(t, nil)
	in.State.Renames = nil
	stores["influxdb"].ids = []teardown.RenamedID{{RepoID: renameID, In: []string{"gh_repo_total"}, Names: []teardown.StoredName{
		{FullName: oldName, First: renamedAt.AddDate(0, 0, -9), Last: renamedAt},
		{FullName: newName, First: renamedAt.Add(time.Hour), Last: renamedAt.AddDate(0, 0, 2)},
	}}}
	ri := renameOf(t, Make(t.Context(), in), "postgres")
	if len(ri.Found) != 1 || !strings.Contains(ri.Found[0], "influxdb holds id 1475026730 under both names in gh_repo_total") {
		t.Errorf("found by %q", ri.Found)
	}
	if !slices.Contains((*asked)[0], oldName) {
		t.Errorf("GitHub was not asked about the old name: %v", *asked)
	}
	if since := stores["influxdb"].renamedSince; len(since) != 1 || !since[0].IsZero() {
		t.Errorf("-migrate asked for renames since %v, want every row", since)
	}
	in.TrustRecord, in.Resolve = true, nil
	Make(t.Context(), in)
	if since := stores["influxdb"].renamedSince; len(since) != 2 || !since[1].Equal(in.Now.Add(-renameWindow)) {
		t.Errorf("a start asked for renames since %v, want the last 30 days", since)
	}
}

// TestARenameIsFoundOnGitHub: a name the account-wide measurements hold, and
// the configuration does not collect, that GitHub answers with another name
// is a rename of somebody else's repository, by the id GitHub answers; one
// GitHub answers nothing for is said and left.
func TestARenameIsFoundOnGitHub(t *testing.T) {
	t.Parallel()
	in, stores, asked := renameInput(t, map[string]collect.Followed{
		oldName:                       {Name: newName, ID: renameID},
		"MadsLorentzen/ai-job-search": {Name: "ai-job-search-dev/ai-job-search", ID: 1185389803},
		"octocat/same":                {Name: "octocat/same", ID: 3},
	})
	stores["postgres"].rows = map[string][]map[string]string{"gh_star_given": {
		{"full_name": "MadsLorentzen/ai-job-search"},
		{"full_name": "octocat/same"},
		{"full_name": "octocat/gone"},
		{"full_name": newName},
	}}
	p := Make(t.Context(), in)
	var found *RenameItem
	for _, ri := range p.Stores[0].Renames {
		if ri.Rename.From == "MadsLorentzen/ai-job-search" {
			found = &ri
		}
	}
	if found == nil || found.Rename.To != "ai-job-search-dev/ai-job-search" || found.Rename.RepoID != 1185389803 ||
		found.Rename.By != "github" {
		t.Fatalf("the transfer was not found: %+v", p.Stores[0].Renames)
	}
	if len(p.Stores[0].Renames) != 2 {
		t.Errorf("a name GitHub answers as itself is a rename: %+v", p.Stores[0].Renames)
	}
	if slices.Contains((*asked)[0], newName) {
		t.Errorf("GitHub was asked about a repository the configuration collects: %v", (*asked)[0])
	}
	if len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "octocat/gone") {
		t.Errorf("a name that leads nowhere is not said: %v", p.Notes)
	}
}

// TestARenameIsFoundInEveryAccountWideMeasurement: a repository only a
// contribution day names, which the list of 2.11.0's builds left out, is
// asked about like a star's; a row about no repository, a billing line of the
// account's own, holds the sentinel of an empty tag in full_name, which is no
// name to ask about and leads nowhere only because it is not one (measured in
// production on 2026-12-09: gh_billing_usage holds it); and a pinned gist is
// the login and the gist's hash, which no repository answers to.
func TestARenameIsFoundInEveryAccountWideMeasurement(t *testing.T) {
	t.Parallel()
	in, stores, asked := renameInput(t, map[string]collect.Followed{
		oldName:            {Name: newName, ID: renameID},
		"octocat/old-name": {Name: "octocat/new-name", ID: 7},
		"octocat/pinned":   {Name: "octocat/pinned", ID: 8},
	})
	const gist = "octocat/aa5a315d61ae9438b18d"
	stores["postgres"].rows = map[string][]map[string]string{
		"gh_contribution_day_repo": {{"full_name": "octocat/old-name"}},
		"gh_billing_usage":         {{"full_name": "(none)"}, {"full_name": newName}},
		"gh_pinned_item": {
			{"full_name": "octocat/pinned", "kind": "repository"}, {"full_name": gist, "kind": "gist"},
		},
	}
	p := Make(t.Context(), in)
	if !slices.ContainsFunc(p.Stores[0].Renames, func(ri RenameItem) bool {
		return ri.Rename.From == "octocat/old-name" && ri.Rename.To == "octocat/new-name" && ri.Rename.RepoID == 7
	}) {
		t.Errorf("a rename only a contribution day names was not found: %+v", p.Stores[0].Renames)
	}
	if slices.Contains((*asked)[0], "(none)") {
		t.Errorf("the resolver was handed the empty tag's sentinel: %v", (*asked)[0])
	}
	if slices.Contains((*asked)[0], gist) || !slices.Contains((*asked)[0], "octocat/pinned") {
		t.Errorf("the resolver was handed %v, want the pinned repository and not the pinned gist", (*asked)[0])
	}
	if len(p.Notes) != 0 {
		t.Errorf("a row about no repository, or a pinned gist, is said to lead nowhere: %v", p.Notes)
	}
}

// TestARenameIsRefusedOnceTheOldNameIsAnotherRepository: an old name GitHub
// now answers with another id is another repository's, and nothing is
// removed under it in any store; one GitHub knows nothing at, or still serves
// the repository at, is left too. A
// row under the old name that carries another id is never removed, and said.
func TestARenameIsRefusedOnceTheOldNameIsAnotherRepository(t *testing.T) {
	t.Parallel()
	for name, answers := range map[string]map[string]collect.Followed{
		"taken": {oldName: {Name: oldName, ID: 42}},
		"gone":  {},
		// The old name is still the name: a row written late under it made a
		// store take it for the newer one.
		"current": {oldName: {Name: oldName, ID: renameID}},
	} {
		in, stores, _ := renameInput(t, answers)
		p := Make(t.Context(), in)
		for _, st := range p.Stores {
			for _, ri := range st.Renames {
				if ri.Status != Noted {
					t.Errorf("%s: %s is %s in %s", name, ri.Label(), ri.Status, st.Name)
				}
			}
		}
		if len(stores["influxdb"].doubledAsked) != 0 {
			t.Errorf("%s: a refused rename was counted", name)
		}
		if apply, _ := p.Pending(false); slices.ContainsFunc(apply, func(c Chosen) bool { return c.Rename != nil }) {
			t.Errorf("%s: a refused rename is applied", name)
		}
	}
	tags, _ := Tags("gh_traffic")
	at := renamedAt.Truncate(24 * time.Hour)
	other := namedRow(at, oldName, map[string]any{"kind": "views", "repo_id": int64(42)})
	same := namedRow(at, newName, map[string]any{"kind": "views", "repo_id": renameID})
	drop, left := renameRule("gh_traffic", tags, run.Rename{RepoID: renameID, From: oldName, To: newName},
		[]teardown.Row{other}, []teardown.Row{same})
	if len(drop) != 0 || len(left) != 1 || !strings.Contains(left[0], "another repository's id") {
		t.Errorf("a row of another id: drop %v, left %v", drop, left)
	}
}

// TestARenameOfTheCaseAloneIsARename: GitHub answers a name in any case with
// the one it serves, so the old name of a rename that changed only its case
// is answered with the new one, which is a confirmation and not the old name
// still being served; the stores keep both spellings apart, and the doubles
// go like any other rename's.
func TestARenameOfTheCaseAloneIsARename(t *testing.T) {
	t.Parallel()
	const upper = "jmrplens/SafeKeel"
	in, _, _ := renameInput(t, map[string]collect.Followed{upper: {Name: newName, ID: renameID}})
	in.State.Renames = nil
	in.State.RecordRename(run.Rename{RepoID: renameID, From: upper, To: newName, Found: renamedAt, By: "listing"})
	p := Make(t.Context(), in)
	for _, st := range p.Stores {
		for _, ri := range st.Renames {
			// Graphite is noted for every rename: whisper deletes no point.
			if ri.Rename.From != upper || st.Name == "graphite" {
				continue
			}
			if ri.Status == Noted || strings.Contains(ri.Check, "still serves") {
				t.Errorf("%s: the rename of the case alone is %s: %s", st.Name, ri.Status, ri.Check)
			}
			if want := "GitHub answers " + upper + " as " + newName + " with the same id"; ri.Check != want {
				t.Errorf("%s: the check reads %q, want %q", st.Name, ri.Check, want)
			}
		}
	}
	p.SettleRenames(in.State, in.Now)
	key := run.Rename{RepoID: renameID, From: upper}.Key()
	for name, rec := range in.State.Stores {
		if _, noted := rec.Noted[key]; noted && name != "graphite" {
			t.Errorf("-migrate -yes would record the rename of the case alone as noted in %s", name)
		}
	}
}

// TestARenameIsCheckedAgainAtApply: -migrate -yes makes its plan again, with
// GitHub asked again, so an old name taken by another repository since the
// dry run removes nothing.
func TestARenameIsCheckedAgainAtApply(t *testing.T) {
	t.Parallel()
	in, _, asked := renameInput(t, nil)
	if apply, _ := Make(t.Context(), in).Pending(false); !slices.ContainsFunc(apply, func(c Chosen) bool {
		return c.Rename != nil && c.Store == "influxdb"
	}) {
		t.Fatal("the dry run has no rename to apply")
	}
	in.Resolve = func(_ context.Context, names []string) (map[string]collect.Followed, error) {
		*asked = append(*asked, names)
		return map[string]collect.Followed{oldName: {Name: oldName, ID: 99}}, nil
	}
	if apply, _ := Make(t.Context(), in).Pending(false); slices.ContainsFunc(apply, func(c Chosen) bool { return c.Rename != nil }) {
		t.Error("a rename refused at apply is applied")
	}
	if len(*asked) != 2 {
		t.Errorf("GitHub was asked %d times, want once per plan", len(*asked))
	}
}

// TestAFoldedCountIsNotReplacedByASmallerOne: of a folded measurement, a pair
// whose old row counts more items than the new one is left and said, since a
// fold of part of a second must not replace a whole one; a row with no count
// stands for one item.
func TestAFoldedCountIsNotReplacedByASmallerOne(t *testing.T) {
	t.Parallel()
	tags, _ := Tags("gh_artifact")
	at := renamedAt.Add(-time.Hour)
	art := func(name string, sec int, count any) teardown.Row {
		cols := map[string]any{"artifact": "dist"}
		if count != nil {
			cols["artifacts"] = count
		}
		return namedRow(at.Add(time.Duration(sec)*time.Second), name, cols)
	}
	from := []teardown.Row{art(oldName, 0, int64(3)), art(oldName, 1, int64(2)), art(oldName, 2, nil)}
	to := []teardown.Row{art(newName, 0, int64(2)), art(newName, 1, int64(2)), art(newName, 2, float64(2))}
	drop, left := renameRule("gh_artifact", tags, run.Rename{RepoID: renameID, From: oldName, To: newName}, from, to)
	if len(drop) != 2 || drop[0].Time.Equal(from[0].Time) {
		t.Errorf("the rule removes %v, want the equal count and the row with none", drop)
	}
	if len(left) != 1 || !strings.Contains(left[0], "1 row of gh_artifact under "+oldName+" counts more items") {
		t.Errorf("the pair left is said %q", left)
	}
}

// TestARenameChainCollapses: A renamed B and then C is a rename from each
// older name to the newest, whether the state file or a store found it, and
// never from A to B.
func TestARenameChainCollapses(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, map[string]collect.Followed{
		"o/a": {Name: "o/c", ID: 5}, "o/b": {Name: "o/c", ID: 5}, oldName: {Name: newName, ID: renameID},
	})
	in.State.RecordRename(run.Rename{RepoID: 5, From: "o/a", To: "o/b", Found: renamedAt, By: "listing"})
	in.State.RecordRename(run.Rename{RepoID: 5, From: "o/b", To: "o/c", Found: renamedAt, By: "listing"})
	stores["influxdb"].ids = []teardown.RenamedID{{RepoID: 5, Names: []teardown.StoredName{
		{FullName: "o/a", Last: renamedAt.AddDate(0, 0, -2)},
		{FullName: "o/b", Last: renamedAt.AddDate(0, 0, -1)},
		{FullName: "o/c", Last: renamedAt},
	}}}
	var got []string
	for _, ri := range Make(t.Context(), in).Stores[0].Renames {
		if ri.Rename.RepoID == 5 {
			got = append(got, ri.Rename.From+">"+ri.Rename.To)
		}
	}
	if !slices.Equal(got, []string{"o/a>o/c", "o/b>o/c"}) {
		t.Errorf("the chain reads %v", got)
	}
}

// TestATieInTheStoreIsPutTheRightWayRound: a star or a comment read again
// under a transferred repository's new name is written at the instant it was
// under the old one, so the store's newest rows under the two names tie, and
// the names' order, which put the new name first here, says nothing. -migrate
// takes the direction from GitHub, whether the names are among those it asks
// about anyway or not, and lists no rename the wrong way round; a start, which
// asks GitHub nothing, warns of both names without calling either the old.
func TestATieInTheStoreIsPutTheRightWayRound(t *testing.T) {
	t.Parallel()
	const (
		was = "echavet/MitsubishiCN105ESPHome"
		now = "MitsubishiCN105ESPHome/MitsubishiCN105ESPHome"
		id  = int64(204460263)
	)
	comment := renamedAt.AddDate(0, -3, 0)
	tied := []teardown.RenamedID{{RepoID: id, In: []string{"gh_discussion_comment"}, Names: []teardown.StoredName{
		{FullName: now, First: comment, Last: comment},
		{FullName: was, First: comment, Last: comment},
	}}}
	answers := map[string]collect.Followed{
		oldName: {Name: newName, ID: renameID}, was: {Name: now, ID: id}, now: {Name: now, ID: id},
	}
	for _, held := range []bool{false, true} {
		in, stores, asked := renameInput(t, answers)
		stores["influxdb"].ids = tied
		if held {
			stores["postgres"].rows = map[string][]map[string]string{"gh_discussion_comment": {
				{"full_name": was}, {"full_name": now},
			}}
		}
		var got []string
		for _, ri := range Make(t.Context(), in).Stores[0].Renames {
			if ri.Rename.RepoID == id {
				got = append(got, fmt.Sprintf("%s>%s %s undirected=%v", ri.Rename.From, ri.Rename.To, ri.Status,
					ri.Undirected))
			}
		}
		if want := []string{was + ">" + now + " not needed undirected=false"}; !slices.Equal(got, want) {
			t.Errorf("held=%v: the tie reads %q, want %q", held, got, want)
		}
		if !slices.Contains((*asked)[0], now) || !slices.Contains((*asked)[0], was) {
			t.Errorf("held=%v: GitHub was not asked about both names: %v", held, (*asked)[0])
		}
	}

	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].ids = tied
	in.TrustRecord, in.Resolve = true, nil
	var log bytes.Buffer
	Start{
		Plan: Make(t.Context(), in), Auto: true, State: in.State, Now: in.Now,
		DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes",
		Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}.Decide(t.Context())
	if got := linesOf(log.String(), "level=WARN", "sink=influxdb ", "id=204460263",
		`names="`+now+" and "+was+`"`, `newer="not known until -migrate asks GitHub"`); len(got) != 1 {
		t.Errorf("a start does not warn of both names without a direction:\n%s", log.String())
	}
	if strings.Contains(log.String(), "from="+now) {
		t.Errorf("a start calls the current name the old one:\n%s", log.String())
	}
}

// TestARenameRecordFollowsItsStore: what a store's record says of a rename
// goes with the record when the sink points elsewhere, and comes back with
// it, as every record does.
func TestARenameRecordFollowsItsStore(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	in.State.Stores["influxdb"].Renames = map[string]time.Time{key: renamedAt}
	in.State.Stores["influxdb"].SetAside = []run.Aside{{Name: "gh_commit-x", Measurement: "gh_commit", At: renamedAt}}
	moved := *in.Config
	influx := *moved.Sinks.Influx
	influx.URL = "http://elsewhere:8181"
	moved.Sinks.Influx = &influx
	Stamp(in.State, &moved, "2.11.0")
	if _, kept := in.State.Stores["influxdb"].Renames[key]; kept {
		t.Error("the record of another store says the rename was removed here")
	}
	Stamp(in.State, in.Config, "2.11.0")
	if !in.State.Stores["influxdb"].Renames[key].Equal(renamedAt) {
		t.Errorf("the record pointed back lost the rename: %+v", in.State.Stores["influxdb"])
	}
}

// TestAStartNeverAppliesARename: a start counts nothing and asks GitHub
// nothing; it warns once per rename and store until the record says the
// doubles were removed, and applies nothing.
func TestAStartNeverAppliesARename(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.TrustRecord, in.Resolve = true, nil
	var log bytes.Buffer
	start := Start{
		Plan: Make(t.Context(), in), Auto: true, State: in.State, Now: in.Now,
		DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes",
		Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if chosen := start.Decide(t.Context()); slices.ContainsFunc(chosen, func(c Chosen) bool { return c.Rename != nil }) {
		t.Errorf("a start applies %v", chosenIDs(chosen))
	}
	if len(stores["influxdb"].doubledAsked) != 0 {
		t.Error("a start counted the rows both names hold")
	}
	for _, store := range []string{"influxdb", "postgres", "elasticsearch", "sql", "telegraf"} {
		if got := linesOf(log.String(), "level=WARN", `msg="repository renamed: rows of the old name are doubled"`,
			"sink="+store+" ", "id=1475026730", "from="+oldName, "to="+newName,
			`plan="ghchronicle -migrate" apply="ghchronicle -migrate -yes"`); len(got) != 1 {
			t.Errorf("the start does not warn of the rename in %s once:\n%s", store, log.String())
		}
	}
	if got := linesOf(log.String(), "level=INFO", "sink=graphite", `msg="repository renamed: nothing is changed"`); len(got) != 1 {
		t.Errorf("the start does not say once that Graphite keeps both:\n%s", log.String())
	}
	in.State.Stores["influxdb"].MarkRenamed(run.Rename{RepoID: renameID, From: oldName}.Key(), Named(), in.Now)
	log.Reset()
	start.Plan = Make(t.Context(), in)
	start.Decide(t.Context())
	if got := linesOf(log.String(), "level=WARN", "sink=influxdb "); len(got) != 0 {
		t.Errorf("a rename recorded removed is warned of again:\n%s", log.String())
	}
	if got := linesOf(log.String(), "level=INFO", "sink=graphite", "repository renamed"); len(got) != 0 {
		t.Errorf("the note about Graphite is said at Info twice:\n%s", log.String())
	}
}

// renameStore is a store that is asked and prunes, failing the measurement
// named in failOn.
type renameStore struct {
	*fakeStore
	fakeClearer
	specs  []teardown.PruneSpec
	failOn string
	// resumeOn is a measurement whose pass finishes a rewrite an earlier
	// run left set aside, and says so with a ResumedError.
	resumeOn string
}

func (r *renameStore) Name() string { return r.fakeStore.name }

func (r *renameStore) Prune(_ context.Context, spec teardown.PruneSpec, at time.Time) (teardown.Aside, error) {
	r.specs = append(r.specs, spec)
	if spec.Measurement == r.failOn {
		return teardown.Aside{}, fmt.Errorf("busy: %w", teardown.ErrUntouched)
	}
	if spec.Measurement == r.resumeOn {
		return teardown.Aside{}, &teardown.ResumedError{Measurement: spec.Measurement}
	}
	return teardown.Aside{
		Name:        spec.Measurement + "-" + at.UTC().Format("20060102T150405"),
		Measurement: spec.Measurement, At: at, ByServer: true,
	}, nil
}

// applyingRename is -migrate -yes over InfluxDB with the rename pending.
func applyingRename(t *testing.T, failOn string) (Applying, []Chosen, *renameStore, *bytes.Buffer) {
	t.Helper()
	in, stores, _ := renameInput(t, nil)
	store := &renameStore{fakeStore: stores["influxdb"], failOn: failOn}
	in.Inspectors[0] = store
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	var log bytes.Buffer
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool { return c.Store != "influxdb" || c.Rename == nil })
	if len(chosen) != 1 {
		t.Fatalf("chosen %v", chosen)
	}
	return a, chosen, store, &log
}

// TestARenameIsRecordedOnceEveryTableIsDone: each measurement of a rename is
// its own pass, read again from the store and handed by the identity of each
// row; the rename is recorded removed only once every pass was, and a store
// that refused one leaves it unrecorded and failed.
func TestARenameIsRecordedOnceEveryTableIsDone(t *testing.T) {
	t.Parallel()
	a, chosen, store, _ := applyingRename(t, "")
	done, err := a.Apply(t.Context(), chosen)
	if err != nil || len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	var got []string
	for _, s := range store.specs {
		got = append(got, fmt.Sprintf("%s %d %v", s.Measurement, len(s.Drop), s.Steps))
		for _, id := range s.Drop {
			if id.Tags["full_name"] != oldName {
				t.Errorf("%s: a row of %s is named", s.Measurement, id.Tags["full_name"])
			}
		}
	}
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	if want := []string{"gh_commit 2 [" + key + "]", "gh_traffic 1 [" + key + "]"}; !slices.Equal(got, want) {
		t.Errorf("the store was handed %v, want %v", got, want)
	}
	if !a.State.Stores["influxdb"].Renames[key].Equal(a.now().UTC()) {
		t.Errorf("the rename is not recorded: %+v", a.State.Stores["influxdb"])
	}
	if did := done.Results[0].Outcome.Did; !strings.HasPrefix(did, "removed the 3 rows of "+oldName+" that "+newName+
		" also holds, in 2 measurements: gh_commit 2, gh_traffic 1") {
		t.Errorf("the report says %q", did)
	}

	a, chosen, _, log := applyingRename(t, "gh_traffic")
	done, _ = a.Apply(t.Context(), chosen)
	if len(done.Results) != 1 || done.Results[0].Err == nil || !a.State.Stores["influxdb"].Renames[key].IsZero() {
		t.Errorf("a rename one table of which was refused: %+v, record %+v", done.Results, a.State.Stores["influxdb"])
	}
	if said := linesOf(log.String(), "level=ERROR", `msg="rename failed"`, "gh_traffic"); len(said) != 1 {
		t.Errorf("the failure is not said:\n%s", log.String())
	}
}

// TestTheSQLFileAndTelegrafAreHandedTheRenameAsSQL: a store that cannot be
// asked is handed, for every measurement with a full_name tag, one DELETE
// that names the measurement alone, in a block the SQL file takes, and the
// rename is recorded in both.
func TestTheSQLFileAndTelegrafAreHandedTheRenameAsSQL(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	d := &dropRecorder{}
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"sql": Dropping{Sink: d, Path: "points.sql"}, "telegraf": Instructions{}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool {
		return c.Rename == nil || c.Store != "sql" && c.Store != "telegraf"
	})
	done, err := a.Apply(t.Context(), chosen)
	if err != nil || len(done.Results) != 2 {
		t.Fatalf("applied %+v, %v", done.Results, err)
	}
	if len(d.statements) != len(Named()) {
		t.Errorf("the file was written %d blocks, want one per measurement with a full_name tag (%d)",
			len(d.statements), len(Named()))
	}
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	for _, r := range done.Results {
		if r.Err != nil || !in.State.Stores[r.Store].Renames[key].Equal(when) {
			t.Errorf("%s: %+v, record %+v", r.Store, r, in.State.Stores[r.Store])
		}
		if r.Store != "telegraf" {
			continue
		}
		// The blocks the file takes: a bare DELETE fails against each table
		// the store behind Telegraf never made.
		if !slices.Equal(r.Outcome.Commands, d.statements) {
			t.Errorf("Telegraf's operator is told %d commands, not the file's %d blocks",
				len(r.Outcome.Commands), len(d.statements))
		}
		for _, c := range r.Outcome.Commands {
			if !strings.Contains(c, "IF to_regclass(") {
				t.Errorf("Telegraf's operator is told a statement no absent table is guarded from:\n%s", c)
				break
			}
		}
	}
}

// TestTheRenameIsOneDeleteTheSQLFileTakes: the SQL form of a rename is one
// DELETE of the measurement alone, which PruneBlock accepts, with the guards
// of the rule in Go: the instant and every other tag, the same id on either
// row, and a folded count no larger.
func TestTheRenameIsOneDeleteTheSQLFileTakes(t *testing.T) {
	t.Parallel()
	rn := run.Rename{RepoID: renameID, From: oldName, To: newName}
	for _, m := range Named() {
		stmt := renameSQL(m, rn)
		if _, err := teardown.PruneBlock(m, []string{stmt}); err != nil {
			t.Errorf("%s: PruneBlock refused the rename: %v\n%s", m, err, stmt)
		}
	}
	stmt := renameSQL("gh_artifact", rn)
	for _, want := range []string{
		`DELETE FROM "gh_artifact" o WHERE o.full_name = 'jmrplens/cxxward'`,
		`n.full_name = 'jmrplens/safekeel'`, `n."time" = o."time"`,
		`coalesce((to_jsonb(n) ->> 'artifact'), '') = coalesce((to_jsonb(o) ->> 'artifact'), '')`,
		`coalesce((to_jsonb(o) ->> 'repo_id')::numeric, 1475026730) = 1475026730`,
		`coalesce((to_jsonb(o) ->> 'artifacts')::numeric, 1) <= coalesce((to_jsonb(n) ->> 'artifacts')::numeric, 1)`,
	} {
		if !strings.Contains(stmt, want) {
			t.Errorf("the rename lacks %s:\n%s", want, stmt)
		}
	}
	if strings.Contains(stmt, `'owner'`) || strings.Contains(stmt, `'repo'`) {
		t.Errorf("owner and repo follow the name, and are compared:\n%s", stmt)
	}
	// A tag column the table lacks, one a later release added to a table an
	// earlier one made, is read and never named: named, it would end the
	// DELETE with undefined_column, which the block swallows.
	tags, _ := Tags("gh_artifact")
	for _, tag := range tags {
		if !slices.Contains(followTheName, tag) && strings.Contains(stmt, `"`+tag+`"`) {
			t.Errorf("the rename names the column %s, which a table may lack:\n%s", tag, stmt)
		}
	}
}

// TestMigrateYesRecordsWhatItNeedNotRemove: a store found to hold no row under
// both names, and a rename only spoken about, are recorded by -migrate -yes
// so that a start stops warning of them.
func TestMigrateYesRecordsWhatItNeedNotRemove(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	p := Make(t.Context(), in)
	p.SettleRenames(in.State, in.Now)
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	if _, ok := in.State.Stores["postgres"].Renames[key]; !ok {
		t.Errorf("postgres held nothing under both names and is not recorded: %+v", in.State.Stores["postgres"])
	}
	if _, ok := in.State.Stores["graphite"].Noted[key]; !ok {
		t.Errorf("Graphite's note is not recorded: %+v", in.State.Stores["graphite"])
	}
	if _, ok := in.State.Stores["influxdb"].Renames[key]; ok {
		t.Error("a store still holding the doubles is recorded as done")
	}
}

// TestAStoreThatDoesNotAnswerLeavesItsRenameUnsettled: a store that fails the
// count is unreachable for the rename, said by -migrate -yes as not asked.
func TestAStoreThatDoesNotAnswerLeavesItsRenameUnsettled(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].doubledErr = errors.New("query refused")
	p := Make(t.Context(), in)
	if ri := renameOf(t, p, "influxdb"); ri.Status != Unreachable || !strings.Contains(ri.Evidence, "query refused") {
		t.Errorf("a store that did not answer is %s: %s", ri.Status, ri.Evidence)
	}
	if u := p.Unreached(); !slices.ContainsFunc(u, func(s string) bool { return strings.Contains(s, "rename "+oldName) }) {
		t.Errorf("the unreached say %v", u)
	}
}

// unfinishedSpool writes a rewrite's spool of the measurement as a run left it
// once it had asked for the table to be set aside.
func unfinishedSpool(t *testing.T, spool, measurement string) {
	t.Helper()
	if err := os.WriteFile(spool, []byte("gzip of the rows kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := `{"measurement":"` + measurement + `","rows":91,"clear_sent":"2026-12-09T08:30:00Z"}`
	if err := os.WriteFile(spool+".json", []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestARewriteStoppedPartwayKeepsTheRenamePending: a rename's rewrite of a
// table stopped after InfluxDB 3 set it aside leaves the table without the
// days its spool has not written back, the old name's doubles among them, so
// the count finds none there. The rename stays pending rather than recorded
// done, and -migrate -yes hands that table a pass whatever it was found to
// hold, which writes the spool back and fails the rename until it is counted
// again from the whole table.
func TestARewriteStoppedPartwayKeepsTheRenamePending(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].doubled = map[string]map[string][]teardown.Row{"gh_commit": bothNames()["gh_commit"]}
	spool := in.Config.RewriteFile("gh_artifact")
	unfinishedSpool(t, spool, "gh_artifact")
	p := Make(t.Context(), in)
	ri := renameOf(t, p, "influxdb")
	if ri.Status != Pending || !slices.Equal(ri.Waiting, []string{"gh_artifact"}) ||
		!strings.Contains(ri.Evidence, "has not written all of "+spool+" back yet") ||
		!strings.HasPrefix(ri.Evidence, "2 rows of "+oldName) {
		t.Errorf("a rename with a table set aside is %s, waiting on %v: %s", ri.Status, ri.Waiting, ri.Evidence)
	}
	if got := renameOf(t, p, "postgres"); got.Status != NotNeeded || len(got.Waiting) > 0 {
		t.Errorf("PostgreSQL, which spools nothing, is %s waiting on %v", got.Status, got.Waiting)
	}
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	p.SettleRenames(in.State, in.Now)
	if _, ok := in.State.Stores["influxdb"].Renames[key]; ok {
		t.Error("-migrate -yes recorded done a rename whose table is set aside")
	}

	// Nothing doubled anywhere the table answers: still pending.
	stores["influxdb"].doubled = nil
	if ri = renameOf(t, Make(t.Context(), in), "influxdb"); ri.Status != Pending || ri.Total() != 0 {
		t.Errorf("a rename with a table set aside and nothing counted is %s: %s", ri.Status, ri.Evidence)
	}

	store := &renameStore{fakeStore: stores["influxdb"], resumeOn: "gh_artifact"}
	in.Inspectors[0] = store
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	var log bytes.Buffer
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	chosen, _ := Make(t.Context(), in).Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool { return c.Store != "influxdb" || c.Rename == nil })
	done, _ := a.Apply(t.Context(), chosen)
	if len(store.specs) != 1 || store.specs[0].Measurement != "gh_artifact" || len(store.specs[0].Drop) != 0 ||
		!slices.Equal(store.specs[0].Steps, []string{key}) || store.specs[0].Spool != spool {
		t.Errorf("the table set aside was handed %+v, want its own pass with nothing named", store.specs)
	}
	var resumed *teardown.ResumedError
	if len(done.Results) != 1 || !errors.As(done.Results[0].Err, &resumed) {
		t.Errorf("the rename that resumed a rewrite ended %+v", done.Results)
	}
	if _, ok := in.State.Stores["influxdb"].Renames[key]; ok {
		t.Error("a rename that resumed a rewrite is recorded done")
	}
}

// owingACarry is a rename applied in InfluxDB while it owes the refill of a
// change that carries its copy back, the refill ending with refillErr: how
// many passes ran before the refill, the tables handed, whether the rename was
// recorded, its result, and the log. The refill writes the alert under the
// new name and the carry its copy's row under the old.
type owingACarry struct {
	passesAtRefill int
	tables         []string
	recorded       bool
	result         Result
	log            string
}

func applyOwingACarry(t *testing.T, refillErr error, copies bool) owingACarry {
	t.Helper()
	const alerts = "gh_dependabot_alert_item"
	alert := func(name string) teardown.Row {
		return namedRow(renamedAt.Add(-48*time.Hour), name, map[string]any{"number": "7", "severity": "high"})
	}
	a, chosen, store, log := applyingRename(t, "")
	a.State.Stores["influxdb"].OweRefill("2.9.0/gh_dependabot_alert_item/severity_relationship_scope", alerts,
		[]string{"security"}, time.Time{})
	if copies {
		a.Rows = map[string]teardown.RowReader{"influxdb": &fakeRows{name: "influxdb"}}
	}
	out := owingACarry{passesAtRefill: -1}
	a.Refill = func(context.Context, RefillWalk) error {
		out.passesAtRefill = len(store.specs)
		store.doubled[alerts] = map[string][]teardown.Row{oldName: {alert(oldName)}, newName: {alert(newName)}}
		return refillErr
	}
	done, _ := a.Apply(t.Context(), chosen)
	_, out.recorded = a.State.Stores["influxdb"].Renames[run.Rename{RepoID: renameID, From: oldName}.Key()]
	for _, res := range done.Results {
		if res.Rename != nil {
			out.result = res
		}
	}
	for _, s := range store.specs {
		out.tables = append(out.tables, s.Measurement)
	}
	out.log = log.String()
	return out
}

// TestARenameInAStoreOwingACarryFollowsTheRefill: a change that carries its
// copy back writes the old name's rows of it with the rest, beside the new
// name's. So in a store owing such a refill the rename's rows are removed
// after it, the carried table read as well, and recorded; while the refill is
// still owed the rename removes nothing, since the run that pays it writes
// them back. A store no copy is read back from removes them first, as before.
func TestARenameInAStoreOwingACarryFollowsTheRefill(t *testing.T) {
	t.Parallel()
	paid := applyOwingACarry(t, nil, true)
	if paid.passesAtRefill != 0 || !slices.Equal(paid.tables, []string{"gh_commit", "gh_dependabot_alert_item", "gh_traffic"}) {
		t.Errorf("with the carry paid, %d passes ran before the refill and the store was handed %v",
			paid.passesAtRefill, paid.tables)
	}
	if !paid.recorded || paid.result.Err != nil || !strings.HasPrefix(paid.result.Outcome.Did, "removed the 4 rows") {
		t.Errorf("with the carry paid: recorded %v, %+v", paid.recorded, paid.result)
	}

	owed := applyOwingACarry(t, errors.New("rate limited"), true)
	if len(owed.tables) != 0 || owed.recorded || !errors.Is(owed.result.Err, teardown.ErrUntouched) ||
		!strings.Contains(owed.result.Err.Error(), "the refill of gh_dependabot_alert_item is owed") {
		t.Errorf("with the carry owed still the store was handed %v: recorded %v, %+v", owed.tables, owed.recorded,
			owed.result)
	}
	if said := linesOf(owed.log, "level=ERROR", `msg="rename failed"`, "is owed"); len(said) != 1 {
		t.Errorf("the rename held back is not said:\n%s", owed.log)
	}

	noCopy := applyOwingACarry(t, nil, false)
	if noCopy.passesAtRefill != 2 || !noCopy.recorded || noCopy.result.Err != nil {
		t.Errorf("a store that keeps no copy: %d passes before the refill, recorded %v, %+v",
			noCopy.passesAtRefill, noCopy.recorded, noCopy.result)
	}
}

// TestAChangeIsNotDecidedOnATableSetAside: a registry change of a table a
// rename's rewrite set aside is not decided on what the table answers, which
// lacks what the spool holds, and a start records nothing of it.
func TestAChangeIsNotDecidedOnATableSetAside(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	spool := in.Config.RewriteFile("gh_star_given")
	unfinishedSpool(t, spool, "gh_star_given")
	if it := itemOf(t, Make(t.Context(), in), "influxdb", stars); it.Status != Unreachable ||
		!strings.Contains(it.Evidence, "has not written all of "+spool+" back yet") {
		t.Errorf("a change of a table set aside is %s: %s", it.Status, it.Evidence)
	}
	in.TrustRecord, in.Resolve = true, nil
	s := Start{
		Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true },
		Service: true, State: in.State, Now: in.Now, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	for _, c := range s.Decide(t.Context()) {
		if c.Store == "influxdb" && c.Item.Migration.ID == stars {
			t.Error("a start applies a change of a table set aside")
		}
	}
	if _, recorded := in.State.Stores["influxdb"].NotNeeded[stars]; recorded {
		t.Error("a start recorded a change of a table set aside not needed")
	}
	if it := itemOf(t, Make(t.Context(), in), "postgres", stars); it.Status == Unreachable {
		t.Errorf("PostgreSQL, which spools nothing, is %s: %s", it.Status, it.Evidence)
	}
}

// TestEveryTableARewriteLeftIsWrittenBack: a rewrite of InfluxDB 3 stopped
// after the table was set aside is written back by the next -migrate -yes
// whatever table it is and whether or not anything pending names it, since a
// rename found by a table short of its rows is found no more. The plan says
// so, a start warns of it at every start, and the table's own pass writes it
// back alone; PostgreSQL, which spools nothing, has none.
func TestEveryTableARewriteLeftIsWrittenBack(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.State.Renames, in.Resolve = nil, nil
	stores["influxdb"].doubled, stores["elasticsearch"].doubled = nil, nil
	spool := in.Config.RewriteFile("gh_commits_week")
	unfinishedSpool(t, spool, "gh_commits_week")
	p := Make(t.Context(), in)
	var out bytes.Buffer
	p.Print(&out)
	if !strings.Contains(out.String(), "pending     the rewrite of gh_commits_week left unfinished: a rewrite set "+
		"gh_commits_week aside") {
		t.Errorf("the plan does not say the table is set aside:\n%s", out.String())
	}
	chosen, _ := p.Pending(false)
	chosen = slices.DeleteFunc(chosen, func(c Chosen) bool { return c.Store != "influxdb" })
	if len(chosen) != 1 || chosen[0].Rewrite != "gh_commits_week" {
		t.Fatalf("chosen in InfluxDB %+v", chosen)
	}

	var log bytes.Buffer
	in.TrustRecord = true
	s := Start{
		Plan: Make(t.Context(), in), Auto: true, CanApply: func(string) bool { return true }, Service: true,
		State: in.State, Now: in.Now, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	if applied := s.Decide(t.Context()); len(applied) != 0 {
		t.Errorf("a start applies %+v", applied)
	}
	if said := linesOf(log.String(), "level=WARN", "a table is set aside", "measurement=gh_commits_week",
		"stop this service"); len(said) != 1 {
		t.Errorf("a start does not warn of the table set aside:\n%s", log.String())
	}

	store := &renameStore{fakeStore: stores["influxdb"], resumeOn: "gh_commits_week"}
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	done, err := a.Apply(t.Context(), chosen)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.specs) != 1 || store.specs[0].Measurement != "gh_commits_week" || len(store.specs[0].Drop) != 0 ||
		len(store.specs[0].Steps) != 0 || store.specs[0].Spool != spool {
		t.Errorf("the table set aside was handed %+v, want its own pass naming nothing", store.specs)
	}
	if len(done.Results) != 1 || done.Results[0].Err != nil ||
		!strings.HasPrefix(done.Results[0].Outcome.Did, "wrote back every row its spool held") {
		t.Errorf("the write-back ended %+v", done.Results)
	}
	var report bytes.Buffer
	Report{Results: done.Results}.Print(&report)
	if !strings.Contains(report.String(), "applied     the rewrite of gh_commits_week left unfinished in influxdb") {
		t.Errorf("the report says:\n%s", report.String())
	}
}

// movingRenameStore is a renameStore whose move finishes the move's spool
// an earlier run left, which writes back the rows only the spool held: a run
// stored under both names among them.
type movingRenameStore struct {
	*renameStore
	spool string
	back  map[string][]teardown.Row
	moved []string
}

func (m *movingRenameStore) Move(_ context.Context, spec teardown.MoveSpec, _ time.Time) (teardown.Aside, error) {
	m.moved = append(m.moved, spec.Measurement)
	for _, f := range []string{m.spool, m.spool + ".json"} {
		if err := os.Remove(f); err != nil {
			return teardown.Aside{}, err
		}
	}
	m.doubled[spec.Measurement] = m.back
	return teardown.Aside{}, nil
}

// TestARenameWaitingOnAMoveCountsTheTableOnceItIsWhole: a 2.10.0 move of
// InfluxDB 3 stopped after the table was set aside leaves it short of the
// rows its spool holds, the old name's doubles among them, so the plan keeps
// the rename waiting on that table. -migrate -yes applies the move before the
// rename, which writes the table back, and the rename then asks the whole
// table which rows both names hold and removes them there too, rather than
// handing it a pass naming nothing and recording the rename done on the
// count of the short table.
func TestARenameWaitingOnAMoveCountsTheTableOnceItIsWhole(t *testing.T) {
	t.Parallel()
	const runs = "gh_workflow_run"
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].doubled = map[string]map[string][]teardown.Row{"gh_commit": bothNames()["gh_commit"]}
	spool := in.Config.MoveFile(runs)
	unfinishedSpool(t, spool, runs)
	ri := renameOf(t, Make(t.Context(), in), "influxdb")
	if ri.Status != Pending || !slices.Equal(ri.Waiting, []string{runs}) || ri.Doubled[runs] != 0 {
		t.Fatalf("a rename with a table a move set aside is %s, waiting on %v, doubled %v", ri.Status, ri.Waiting,
			ri.Doubled)
	}

	run1 := func(name string) teardown.Row {
		return namedRow(renamedAt.Add(-time.Hour), name, map[string]any{"workflow": "ci", "event": "push"})
	}
	store := &movingRenameStore{
		renameStore: &renameStore{fakeStore: stores["influxdb"]}, spool: spool,
		back: map[string][]teardown.Row{oldName: {run1(oldName)}, newName: {run1(newName)}},
	}
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	move := Chosen{
		Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination,
		Item: Item{
			Migration: Registry[slices.IndexFunc(Registry, func(m Migration) bool { return m.ID == runsMoved })],
			Status:    Pending,
		},
	}
	rename := Chosen{Store: "influxdb", Destination: move.Destination, Rename: &ri}
	done, err := a.Apply(t.Context(), []Chosen{rename, move})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.moved, []string{runs}) {
		t.Fatalf("the move was not applied: %v", store.moved)
	}
	var handed []string
	for _, s := range store.specs {
		handed = append(handed, fmt.Sprintf("%s %d", s.Measurement, len(s.Drop)))
	}
	if want := []string{"gh_commit 2", runs + " 1"}; !slices.Equal(handed, want) {
		t.Errorf("the store was handed %v, want %v", handed, want)
	}
	for _, r := range done.Results {
		if r.Rename != nil && (r.Err != nil || !strings.Contains(r.Outcome.Did, runs+" 1")) {
			t.Errorf("the rename ended %v: %q", r.Err, r.Outcome.Did)
		}
	}
}

// TestARenameFoundCleanWaitsForACarry: a store owing the refill of a change
// that carries its copy back is found holding no row under both names, but
// the carry writes the old name's rows of the copy back beside the new name's
// the refill reads. So the rename is pending there rather than recorded not
// needed by -migrate -yes, and is applied after the refill, reading the
// carried table. A rename whose carrying change was pending and not applied
// in the same run, held back or refused, is held back with it, and goes on
// once the change is applied.
func TestARenameFoundCleanWaitsForACarry(t *testing.T) {
	t.Parallel()
	const table = "gh_dependabot_alert_item"
	in, stores, _ := renameInput(t, nil)
	stores["influxdb"].doubled = nil
	in.State.Stores["influxdb"].OweRefill(alerts, table, []string{"security"}, time.Time{})
	p := Make(t.Context(), in)
	ri := renameOf(t, p, "influxdb")
	if ri.Status != Pending || ri.Total() != 0 || !slices.Equal(ri.Carries, []string{alerts}) ||
		!strings.Contains(ri.Evidence, "the refill of "+table+" this store owes") {
		t.Errorf("a rename found clean in a store owing a carry is %s, carries %v: %s", ri.Status, ri.Carries,
			ri.Evidence)
	}
	if got := renameOf(t, p, "postgres"); got.Status != NotNeeded || len(got.Carries) > 0 {
		t.Errorf("PostgreSQL, which owes nothing, is %s carrying %v", got.Status, got.Carries)
	}
	key := run.Rename{RepoID: renameID, From: oldName}.Key()
	p.SettleRenames(in.State, in.Now)
	if _, ok := in.State.Stores["influxdb"].Renames[key]; ok {
		t.Error("-migrate -yes recorded not needed a rename the carry it owes writes back")
	}

	paid := applyOwingACarry(t, nil, true)
	if !paid.recorded || paid.result.Err != nil || !slices.Contains(paid.tables, table) {
		t.Errorf("after the carry: handed %v, recorded %v, %+v", paid.tables, paid.recorded, paid.result)
	}

	// The change pending in the same plan and not applied: no refill owed.
	store := &renameStore{fakeStore: stores["influxdb"]}
	when := time.Date(2026, 12, 9, 9, 30, 0, 0, time.UTC)
	var log bytes.Buffer
	in.State.Stores["influxdb"].Refill = nil
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": Clearing{Store: store, Config: in.Config, Now: func() time.Time { return when }}},
		Rows:     map[string]teardown.RowReader{"influxdb": &fakeRows{name: "influxdb"}},
		Now:      func() time.Time { return when }, Log: slog.New(slog.NewTextHandler(&log, nil)),
	}
	rename := Chosen{Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination, Rename: &ri}
	done, _ := a.Apply(t.Context(), []Chosen{rename})
	if len(store.specs) != 0 || len(done.Results) != 1 || !errors.Is(done.Results[0].Err, teardown.ErrUntouched) ||
		!strings.Contains(done.Results[0].Err.Error(), "the change of "+table+" is pending in influxdb") {
		t.Errorf("a rename whose carrying change was not applied: handed %v, ended %+v", store.specs, done.Results)
	}
	if _, ok := in.State.Stores["influxdb"].Renames[key]; ok {
		t.Error("a rename held back for its carrying change is recorded")
	}
	if said := linesOf(log.String(), "level=ERROR", `msg="rename failed"`, "is pending"); len(said) != 1 {
		t.Errorf("the rename held back is not said:\n%s", log.String())
	}

	in.State.Stores["influxdb"].MarkApplied(alerts, when)
	if done, _ = a.Apply(t.Context(), []Chosen{rename}); len(done.Results) != 1 || done.Results[0].Err != nil {
		t.Errorf("once the change is applied the rename ended %+v", done.Results)
	}
	if _, ok := in.State.Stores["influxdb"].Renames[key]; !ok {
		t.Error("once the change is applied the rename is not recorded")
	}
}
