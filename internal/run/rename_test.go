package run

import (
	"bytes"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// notByName is every map of State that a rename leaves where it is, with the
// reason. A map added to State is on this list or moved by State.Rename, or
// TestEveryRepositoryKeyOfTheStateIsCarried fails: a mark kept by full name
// and not carried is a walk a renamed repository does again from the start,
// or a claim left under a name nothing reads.
var notByName = map[string]string{
	"LastRun":        "per family, and the families' own records of refusals and stops",
	"RepoIDs":        "by repository id, which a rename keeps; followRenames rewrites the name it holds",
	"HeldRuns":       "by repository id, which a rename keeps",
	"ForkLists":      "by repository id, which a rename keeps",
	"PackageTags":    "by package owner, type and name; a package belongs to no repository a rename carries, and GitHub renames no package",
	"Stores":         "by the sink's name in the configuration",
	"AccountIDs":     "by account login; a repository rename changes none",
	"AccountsSeen":   "by account id, which no rename changes",
	"Reported.Repos": "other people's repositories, which no listing of the account's finds renamed",
	"Reported.Fixes": "by advisory and pull request, in other people's repositories",
}

// TestEveryRepositoryKeyOfTheStateIsCarried walks State by reflection, puts a
// mark under an old name in every map it holds, renames, and holds every map
// either to carrying the mark to the new name or to being on notByName. A
// last_full key is "<family>/<full_name>", and is carried for any family.
func TestEveryRepositoryKeyOfTheStateIsCarried(t *testing.T) {
	t.Parallel()
	const from, to = "octocat/old", "octocat/new"
	s := decodeState(nil)
	held := stateMaps("", reflect.ValueOf(s).Elem())
	for name, m := range held {
		if _, listed := notByName[name]; listed {
			continue
		}
		if m.Type().Key().Kind() != reflect.String {
			t.Errorf("%s is a map keyed by %s: say on notByName why a rename leaves it", name, m.Type().Key())
			continue
		}
		for _, k := range markKeys(name, from) {
			m.SetMapIndex(reflect.ValueOf(k), reflect.Zero(m.Type().Elem()))
		}
	}

	carried := s.Rename(from, to)

	for name, m := range held {
		if _, listed := notByName[name]; !listed && m.Type().Key().Kind() == reflect.String {
			assertCarried(t, name, m, from, to)
		}
	}
	for listed := range notByName {
		if _, there := held[listed]; !there {
			t.Errorf("notByName names %s, which State no longer has", listed)
		}
	}
	want := []string{"first_saw", "history_read", "deployments_read", "last_head", "commit_head", "open_alerts", "last_full/actions", "last_full/issues"}
	if !slices.Equal(carried, want) {
		t.Errorf("Rename said it carried %v, want %v", carried, want)
	}
}

// stateMaps is every map v holds, through the structs it holds, by its path
// of field names, each made writable.
func stateMaps(prefix string, v reflect.Value) map[string]reflect.Value {
	out := map[string]reflect.Value{}
	for i := range v.NumField() {
		f, field := v.Type().Field(i), v.Field(i)
		switch {
		case !f.IsExported():
		case field.Kind() == reflect.Map:
			if field.IsNil() {
				field.Set(reflect.MakeMap(field.Type()))
			}
			out[prefix+f.Name] = field
		case field.Kind() == reflect.Struct:
			maps.Copy(out, stateMaps(prefix+f.Name+".", field))
		}
	}
	return out
}

// assertCarried holds the map name to having moved every key of a mark from
// the old name to the new.
func assertCarried(t *testing.T, name string, m reflect.Value, from, to string) {
	t.Helper()
	for _, k := range markKeys(name, to) {
		if !m.MapIndex(reflect.ValueOf(k)).IsValid() {
			t.Errorf("%s: a rename did not carry %q; carry it in State.Rename, or say on notByName why not", name, k)
		}
	}
	for _, k := range markKeys(name, from) {
		if m.MapIndex(reflect.ValueOf(k)).IsValid() && !slices.Contains(markKeys(name, to), k) {
			t.Errorf("%s still holds %q after the rename", name, k)
		}
	}
}

// markKeys is the keys a mark of the repository full takes in the map name:
// the name itself, or for last_full a key per family that takes a day's read
// of a repository, beside a family's own key, which a rename leaves alone.
func markKeys(name, full string) []string {
	if name == "LastFull" {
		return []string{"issues/" + full, "actions/" + full, "issues"}
	}
	return []string{full}
}

// TestARenameCarriesEveryMark: the marks move with their values, and a mark
// the new name already has is its own and wins.
func TestARenameCarriesEveryMark(t *testing.T) {
	t.Parallel()
	seen := time.Date(2026, 11, 28, 1, 45, 19, 0, time.UTC)
	own := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	s := decodeState(nil)
	s.FirstSaw["jmrplens/cxxward"] = seen
	s.HistoryRead["jmrplens/cxxward"] = seen
	s.HistoryRead["jmrplens/safekeel"] = own
	s.LastHead["jmrplens/cxxward"] = "abc123"
	s.CommitHead["jmrplens/cxxward"] = ReadHead{OID: "abc123", Commits: "abc123@2026-12-05"}
	s.LastFull["issues/jmrplens/cxxward"] = seen
	s.LastFull["issues"] = seen
	s.KeepOpenAlerts("jmrplens/cxxward", []collect.DependabotAlert{{Number: 3}})

	s.Rename("jmrplens/cxxward", "jmrplens/safekeel")

	if got := s.FirstSaw["jmrplens/safekeel"]; !got.Equal(seen) {
		t.Errorf("first_saw = %v, want %v", got, seen)
	}
	if got := s.HistoryRead["jmrplens/safekeel"]; !got.Equal(own) {
		t.Errorf("history_read = %v, want the new name's own %v", got, own)
	}
	if got := s.LastHead["jmrplens/safekeel"]; got != "abc123" {
		t.Errorf("last_head = %q", got)
	}
	if got := s.CommitHead["jmrplens/safekeel"]; got.OID != "abc123" || got.Commits != "abc123@2026-12-05" {
		t.Errorf("commit_head = %+v", got)
	}
	if got := s.LastFull["issues/jmrplens/safekeel"]; !got.Equal(seen) {
		t.Errorf("last_full = %v", got)
	}
	if got := s.OpenAlerts["jmrplens/safekeel"]; len(got) != 1 || got[0].Number != 3 {
		t.Errorf("open_alerts = %+v", got)
	}
	if _, kept := s.LastFull["issues"]; !kept {
		t.Error("the family's own last_full was taken for a repository's")
	}
	for _, m := range []map[string]time.Time{s.FirstSaw, s.HistoryRead} {
		if _, left := m["jmrplens/cxxward"]; left {
			t.Error("the old name kept a mark")
		}
	}
	if _, left := s.CommitHead["jmrplens/cxxward"]; left {
		t.Error("the old name kept its commit head")
	}
}

// discovered is a Discovery of the repositories given.
func discovered(repos ...collect.Repo) collect.Discovery {
	return collect.Discovery{Repos: repos}
}

// TestARenameChainPointsEveryOldNameAtTheCurrentOne: A renamed B, then B
// renamed C, leaves the marks under C and two records, A to C and B to C,
// each kept once however many discoveries find it.
func TestARenameChainPointsEveryOldNameAtTheCurrentOne(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	r := &Runner{State: LoadState(""), Log: slog.New(slog.NewTextHandler(&log, nil))}
	at := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	repo := func(name string) collect.Repo { return collect.Repo{ID: 1475026730, FullName: name} }

	r.followRenames(discovered(repo("jmrplens/a")), at)
	r.State.FirstSaw["jmrplens/a"] = at
	r.followRenames(discovered(repo("jmrplens/b")), at.Add(time.Hour))
	r.followRenames(discovered(repo("jmrplens/b")), at.Add(2*time.Hour))
	r.followRenames(discovered(repo("jmrplens/c")), at.Add(3*time.Hour))

	if _, carried := r.State.FirstSaw["jmrplens/c"]; !carried || len(r.State.FirstSaw) != 1 {
		t.Errorf("first_saw after the chain is %v, want the mark under jmrplens/c alone", r.State.FirstSaw)
	}
	got := map[string]string{}
	for _, rn := range r.State.Renames {
		got[rn.From] = rn.To
		if rn.By != "listing" || rn.RepoID != 1475026730 {
			t.Errorf("record %+v", rn)
		}
	}
	if len(r.State.Renames) != 2 || got["jmrplens/a"] != "jmrplens/c" || got["jmrplens/b"] != "jmrplens/c" {
		t.Errorf("renames recorded %+v, want a to c and b to c, once each", r.State.Renames)
	}
	if !r.State.Renames[0].Found.Equal(at.Add(time.Hour)) {
		t.Errorf("the first record's Found moved to %v", r.State.Renames[0].Found)
	}
	if r.State.RepoIDs["1475026730"] != "jmrplens/c" {
		t.Errorf("repo_ids = %v", r.State.RepoIDs)
	}
	if former := r.State.Former()[1475026730]; !slices.Equal(former, []string{"jmrplens/a", "jmrplens/b"}) {
		t.Errorf("former names %v", former)
	}
	if n := strings.Count(log.String(), "repository renamed"); n != 2 {
		t.Errorf("%d rename lines, want one per rename:\n%s", n, log.String())
	}
	if !strings.Contains(log.String(), "from=jmrplens/a to=jmrplens/b carried=first_saw") {
		t.Errorf("the rename line does not say what was carried:\n%s", log.String())
	}
}

// TestARenameBackLeavesNoRecordFromANameToItself: a repository renamed back
// to a name it had is not renamed from that name any more. A record from a
// name to itself would have every row under it twinned by itself, and the
// name would read as a former one while the repository has it.
func TestARenameBackLeavesNoRecordFromANameToItself(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		names []string
		want  map[string]string // from -> to
	}{
		{[]string{"o/a", "o/b", "o/a"}, map[string]string{"o/b": "o/a"}},
		{[]string{"o/a", "o/b", "o/c", "o/a"}, map[string]string{"o/b": "o/a", "o/c": "o/a"}},
		{[]string{"o/a", "o/b", "o/a", "o/b"}, map[string]string{"o/a": "o/b"}},
	} {
		r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
		for i, name := range tc.names {
			r.followRenames(discovered(collect.Repo{ID: 7, FullName: name}), at.Add(time.Duration(i)*time.Hour))
		}
		got := map[string]string{}
		for _, rn := range r.State.Renames {
			if rn.From == rn.To {
				t.Errorf("%v: a record from %s to itself", tc.names, rn.From)
			}
			got[rn.From] = rn.To
		}
		if !maps.Equal(got, tc.want) || len(r.State.Renames) != len(tc.want) {
			t.Errorf("%v: renames %+v, want %v", tc.names, r.State.Renames, tc.want)
		}
		current := tc.names[len(tc.names)-1]
		if slices.Contains(r.State.Former()[7], current) {
			t.Errorf("%v: %s is a former name while the repository has it: %v", tc.names, current, r.State.Former())
		}
	}
}

// TestAReusedOldNameStartsWithNoMarks: a name a renamed repository left, taken
// by a new repository of the account, is a new id, and its walks are its own.
// Whether the rename was seen or not: an id the file has never listed, under
// a name another id held, finds the marks under it forgotten.
func TestAReusedOldNameStartsWithNoMarks(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	old := collect.Repo{ID: 1, FullName: "octocat/tool"}

	t.Run("the rename seen", func(t *testing.T) {
		t.Parallel()
		r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
		r.followRenames(discovered(old), at)
		r.State.FirstSaw["octocat/tool"] = at
		r.State.LastHead["octocat/tool"] = "abc"
		r.followRenames(discovered(collect.Repo{ID: 1, FullName: "octocat/tool-v1"}, collect.Repo{ID: 2, FullName: "octocat/tool"}), at)
		if _, has := r.State.FirstSaw["octocat/tool"]; has {
			t.Error("the new repository under the old name inherited first_saw")
		}
		if r.State.LastHead["octocat/tool-v1"] != "abc" {
			t.Errorf("the renamed repository lost its marks: %v", r.State.LastHead)
		}
	})

	t.Run("the rename missed", func(t *testing.T) {
		t.Parallel()
		r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
		r.Progress = &Progress{path: "checkpoint.json", Written: map[string][]string{"stars": {"octocat/a", "octocat/tool"}}}
		r.followRenames(discovered(old), at)
		r.State.FirstSaw["octocat/tool"] = at
		r.State.HistoryRead["octocat/tool"] = at
		r.lateReports = map[string]collect.PendingReport{"octocat/tool": {}}
		// Transferred to another owner the account does not list, and the
		// name taken by a new repository, between two discoveries.
		r.followRenames(discovered(collect.Repo{ID: 2, FullName: "octocat/tool"}), at)
		if len(r.State.FirstSaw)+len(r.State.HistoryRead) != 0 {
			t.Errorf("the new repository inherited marks: %v %v", r.State.FirstSaw, r.State.HistoryRead)
		}
		if got := r.Progress.Written["stars"]; !slices.Equal(got, []string{"octocat/a"}) {
			t.Errorf("the checkpoint names %v as written, and a resumed backfill would skip the new repository", got)
		}
		if _, late := r.lateReports["octocat/tool"]; late {
			t.Error("the new repository was handed the old one's late SBOM report")
		}
		if got := r.State.RepoIDs; len(got) != 1 || got["2"] != "octocat/tool" {
			t.Errorf("repo_ids = %v, want the name held by the new id alone", got)
		}
		// And the first id, listed again under yet another name, is not
		// handed what the second has since earned under the name.
		r.State.FirstSaw["octocat/tool"] = at
		r.followRenames(discovered(collect.Repo{ID: 1, FullName: "octocat/tool-moved"}, collect.Repo{ID: 2, FullName: "octocat/tool"}), at)
		if _, kept := r.State.FirstSaw["octocat/tool"]; !kept {
			t.Error("the first id's return took the second's marks")
		}
	})

	t.Run("renamed onto a name another repository left", func(t *testing.T) {
		t.Parallel()
		r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
		r.followRenames(discovered(old, collect.Repo{ID: 3, FullName: "octocat/next"}), at)
		r.State.LastHead["octocat/tool"] = "tool's"
		r.State.LastHead["octocat/next"] = "next's"
		r.State.HistoryRead["octocat/next"] = at
		// next deleted, and tool renamed to the name it left.
		r.followRenames(discovered(collect.Repo{ID: 1, FullName: "octocat/next"}), at)
		if got := r.State.LastHead["octocat/next"]; got != "tool's" {
			t.Errorf("last_head under the name is %q, want the renamed repository's own", got)
		}
		if _, has := r.State.HistoryRead["octocat/next"]; has {
			t.Error("the renamed repository inherited a mark of the one that had its name")
		}
	})

	t.Run("two repositories swap names", func(t *testing.T) {
		t.Parallel()
		r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
		a, b := collect.Repo{ID: 1, FullName: "octocat/a"}, collect.Repo{ID: 2, FullName: "octocat/b"}
		r.followRenames(discovered(a, b), at)
		r.State.LastHead["octocat/a"] = "a's"
		r.State.LastHead["octocat/b"] = "b's"
		a.FullName, b.FullName = b.FullName, a.FullName
		r.followRenames(discovered(a, b), at)
		if got := r.State.LastHead; got["octocat/b"] != "a's" || got["octocat/a"] != "b's" || len(got) != 2 {
			t.Errorf("last_head after the swap is %v, want each repository's own under its new name", got)
		}
	})
}

// TestARenameIsFollowedInTheCheckpoint: a backfill that delivered a
// repository under its old name does not walk it again under the new.
func TestARenameIsFollowedInTheCheckpoint(t *testing.T) {
	t.Parallel()
	p := &Progress{path: "checkpoint.json", Written: map[string][]string{
		"stars":   {"octocat/a", "octocat/old"},
		"commits": {"octocat/old", "octocat/new"},
		"issues":  {"octocat/a"},
	}}
	p.Rename("octocat/old", "octocat/new")
	want := map[string][]string{
		"stars":   {"octocat/a", "octocat/new"},
		"commits": {"octocat/new"},
		"issues":  {"octocat/a"},
	}
	if !reflect.DeepEqual(p.Written, want) {
		t.Errorf("checkpoint after the rename %v, want %v", p.Written, want)
	}
}

// TestAConfiguredNameRenamedBeforeTheUpgradeCarriesItsMarks: up to 2.10.0 a
// name in targets.repos was collected under the configured name whatever
// GitHub called the repository, so the first discovery that keeps its id
// finds no name on record for it and the marks under the configured name.
// They are carried to GitHub's name, or the repository would be read whole
// again under it.
func TestAConfiguredNameRenamedBeforeTheUpgradeCarriesItsMarks(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	repo := collect.Repo{ID: 4242, FullName: "elsewhere/after"}
	found := collect.Discovery{Repos: []collect.Repo{repo}, Configured: map[int64]string{4242: "someone/before"}}

	t.Run("marks under the configured name", func(t *testing.T) {
		t.Parallel()
		var log bytes.Buffer
		r := &Runner{State: LoadState(""), Log: slog.New(slog.NewTextHandler(&log, nil))}
		r.State.FirstSaw["someone/before"] = at
		r.State.CommitHead["someone/before"] = ReadHead{OID: "abc"}
		r.followRenames(found, at)
		if _, carried := r.State.FirstSaw["elsewhere/after"]; !carried || len(r.State.FirstSaw) != 1 {
			t.Errorf("first_saw = %v, want the mark under elsewhere/after alone", r.State.FirstSaw)
		}
		if r.State.CommitHead["elsewhere/after"].OID != "abc" {
			t.Errorf("commit_head = %v", r.State.CommitHead)
		}
		if len(r.State.Renames) != 1 || r.State.Renames[0].From != "someone/before" || r.State.Renames[0].To != "elsewhere/after" {
			t.Errorf("renames = %+v", r.State.Renames)
		}
		if !strings.Contains(log.String(), "from=someone/before to=elsewhere/after carried=first_saw,commit_head") {
			t.Errorf("the rename line:\n%s", log.String())
		}
	})

	t.Run("a new state file", func(t *testing.T) {
		t.Parallel()
		var log bytes.Buffer
		r := &Runner{State: LoadState(""), Log: slog.New(slog.NewTextHandler(&log, nil))}
		r.followRenames(found, at)
		if len(r.State.Renames) != 0 || strings.Contains(log.String(), "repository renamed") {
			t.Errorf("a rename was recorded with nothing kept under the old name: %+v\n%s", r.State.Renames, log.String())
		}
	})

	t.Run("the name another id had", func(t *testing.T) {
		t.Parallel()
		r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
		r.State.RepoIDs["9"] = "someone/before"
		r.State.FirstSaw["someone/before"] = at
		r.followRenames(found, at)
		if _, carried := r.State.FirstSaw["elsewhere/after"]; carried {
			t.Error("the marks of another id's name were carried")
		}
		if len(r.State.Renames) != 0 {
			t.Errorf("renames = %+v", r.State.Renames)
		}
	})
}

// TestADiscoveryKeepsEveryListedID: repo_ids holds every repository the
// listing gave an id, the archived ones set aside included, and none for a
// name the token cannot see.
func TestADiscoveryKeepsEveryListedID(t *testing.T) {
	t.Parallel()
	r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
	r.followRenames(collect.Discovery{
		Repos:    []collect.Repo{{ID: 10, FullName: "octocat/live"}, {FullName: "nobody/unseen"}},
		Archived: []collect.Repo{{ID: 11, FullName: "octocat/archived"}},
	}, time.Now())
	if want := map[string]string{"10": "octocat/live", "11": "octocat/archived"}; !reflect.DeepEqual(r.State.RepoIDs, want) {
		t.Errorf("repo_ids = %v, want %v", r.State.RepoIDs, want)
	}
}

// TestWorkElsewhereLeavesOutANamedRepositoryUnderItsNewName: a name in
// targets.repos transferred to another owner is collected under the new
// one, and the searches for work elsewhere leave that one out as well, since
// search does not follow a rename.
func TestWorkElsewhereLeavesOutANamedRepositoryUnderItsNewName(t *testing.T) {
	t.Parallel()
	r := &Runner{Cfg: &config.Config{Targets: config.Targets{User: "octocat", Repos: []string{"someone/before"}}}}
	r.repos = []collect.Repo{{FullName: "octocat/hello-world"}, {ID: 4242, FullName: "elsewhere/after"}}
	got := r.collected().Repos
	for _, want := range []string{"someone/before", "elsewhere/after"} {
		if !slices.Contains(got, want) {
			t.Errorf("the searches leave out %v, and not %s", got, want)
		}
	}
}
