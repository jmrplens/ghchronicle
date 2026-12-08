package collect

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// warnings records what discovery says through Filter.Warn.
type warnings struct {
	mu   sync.Mutex
	said []string
}

func (w *warnings) warn(msg string, _ ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.said = append(w.said, msg)
}

func (w *warnings) all() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.said, "\n")
}

// renamedTo serves path as GitHub serves a repository's old name: a 301 to
// /repositories/{id} on the API's own host, which the client follows with
// the token, and there the repository as it is now.
func renamedTo(f *fixtureServer, path string, id int64, body string) {
	byID := fmt.Sprintf("/repositories/%d", id)
	f.handle(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", f.srv.URL+byID)
		w.WriteHeader(http.StatusMovedPermanently)
	})
	f.handle(byID, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
}

// TestTheListingCarriesEachRepositorysID: the id is what still names a
// repository after a rename, and the listing already sends it.
func TestTheListingCarriesEachRepositorysID(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/user/repos", "user_repos.json")
	found, err := Discover(ctx(t), f.Client, &Filter{User: "octocat", IncludeForks: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{
		"octocat/hello-world": 1296269, "octocat/linguist": 1296270, "octocat/experiment-1": 1296273,
		"octocat/old-thing": 1296271, "octocat/old-fork": 1296277,
	}
	for _, r := range append(found.Repos, found.Archived...) {
		if id, ok := want[r.FullName]; ok && r.ID != id {
			t.Errorf("%s has id %d, want %d", r.FullName, r.ID, id)
		}
		delete(want, r.FullName)
	}
	for name := range want {
		t.Errorf("%s was not discovered", name)
	}
}

// TestAConfiguredOldNameIsCollectedOnceUnderItsName: a name in targets.repos
// that GitHub now serves under another is collected under GitHub's, once,
// with a warning that says both. Before, a repository the account owns and
// the configuration names by its old name was collected twice every sweep,
// since discovery told repositories apart by name.
func TestAConfiguredOldNameIsCollectedOnceUnderItsName(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/user/repos", "user_repos.json")
	renamedTo(f, "/repos/octocat/old-name", 1296269,
		`{"id": 1296269, "name": "hello-world", "full_name": "octocat/hello-world", "owner": {"login": "octocat"}}`)
	renamedTo(f, "/repos/someone/before", 4242,
		`{"id": 4242, "name": "after", "full_name": "elsewhere/after", "fork": true, "owner": {"login": "elsewhere"}}`)
	var w warnings
	found, err := Discover(ctx(t), f.Client, &Filter{
		User: "octocat", Repos: []string{"octocat/old-name", "someone/before"}, Warn: w.warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(found.Repos), []string{"elsewhere/after", "octocat/experiment-1", "octocat/hello-world"}; !equalNames(got, want) {
		t.Errorf("collected %v, want %v", got, want)
	}
	for _, r := range found.Repos {
		if r.FullName == "elsewhere/after" && (r.ID != 4242 || r.Owner != "elsewhere" || r.Name != "after" || !r.Fork) {
			t.Errorf("a repository another owner's name was followed to is %+v", r)
		}
	}
	if n := len(f.calls("/repositories/1296269")); n != 1 {
		t.Errorf("the redirect was followed %d times, want once", n)
	}
	for _, req := range f.calls("/repositories/1296269") {
		if req.Header.Get("Authorization") == "" {
			t.Error("the redirect on the API was followed without the token")
		}
	}
	if want := map[int64]string{1296269: "octocat/old-name", 4242: "someone/before"}; !maps.Equal(found.Configured, want) {
		t.Errorf("Configured = %v, want %v: the names whose marks a first discovery carries", found.Configured, want)
	}
	said := w.all()
	for _, want := range []string{
		"targets.repos names octocat/old-name, which GitHub now calls octocat/hello-world (id 1296269)",
		"targets.repos names someone/before, which GitHub now calls elsewhere/after (id 4242)",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("discovery did not warn %q; it said:\n%s", want, said)
		}
	}
}

// TestACaseOnlyDifferenceKeepsTheConfiguredSpelling: GitHub serves a name in
// any case, and the configured spelling is the one the rows have always
// carried. It is kept whether the listing returned the repository or not, and
// a repository the listing collects and the configuration names in another
// case is collected once, under the configured spelling, where it used to be
// collected under both.
func TestACaseOnlyDifferenceKeepsTheConfiguredSpelling(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/user/repos", "user_repos.json")
	f.handle("/repos/Someone/Shared-Thing", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id": 77, "name": "shared-thing", "full_name": "someone/shared-thing"}`))
	})
	var w warnings
	found, err := Discover(ctx(t), f.Client, &Filter{
		User: "octocat", Repos: []string{"OctoCat/Hello-World", "Someone/Shared-Thing"}, Warn: w.warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(found.Repos), []string{"OctoCat/Hello-World", "Someone/Shared-Thing", "octocat/experiment-1"}; !equalNames(got, want) {
		t.Errorf("collected %v, want %v", got, want)
	}
	for _, r := range found.Repos {
		if r.FullName == "Someone/Shared-Thing" && r.ID != 77 {
			t.Errorf("%s lost its id: %+v", r.FullName, r)
		}
	}
	if said := w.all(); said != "" {
		t.Errorf("a name that differs only in case was warned about:\n%s", said)
	}
}

// TestAnExcludedFormerNameStaysExcluded: an exclude entry was written for a
// repository, and a rename is not the operator changing their mind.
func TestAnExcludedFormerNameStaysExcluded(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/user/repos", "user_repos.json")
	var w warnings
	found, err := Discover(ctx(t), f.Client, &Filter{
		User:    "octocat",
		Exclude: []string{"octocat/scratch-*"},
		Former:  map[int64][]string{1296269: {"octocat/scratch-pad"}},
		Warn:    w.warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(found.Repos), []string{"octocat/experiment-1"}; !equalNames(got, want) {
		t.Errorf("collected %v, want %v", got, want)
	}
	if want := "targets.exclude matches octocat/scratch-pad, a former name of octocat/hello-world (id 1296269)"; !strings.Contains(w.all(), want) {
		t.Errorf("discovery did not warn %q; it said:\n%s", want, w.all())
	}
	// Named, it is collected all the same: naming one wins over every filter.
	found, err = Discover(ctx(t), f.Client, &Filter{
		User: "octocat", Repos: []string{"octocat/hello-world"},
		Exclude: []string{"octocat/scratch-*"}, Former: map[int64][]string{1296269: {"octocat/scratch-pad"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(found.Repos), []string{"octocat/experiment-1", "octocat/hello-world"}; !equalNames(got, want) {
		t.Errorf("named, collected %v, want %v", got, want)
	}
}

// TestAFormerNameAnotherRepositoryHasExcludesThatOneAlone: once a new
// repository takes the name a renamed one left, an exclude entry naming it
// is written for the new one, and the renamed one goes on being collected.
func TestAFormerNameAnotherRepositoryHasExcludesThatOneAlone(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/user/repos", "user_repos.json")
	var w warnings
	// hello-world was octocat/experiment-1, the name id 1296273 has now.
	found, err := Discover(ctx(t), f.Client, &Filter{
		User:    "octocat",
		Exclude: []string{"octocat/experiment-1"},
		Former:  map[int64][]string{1296269: {"octocat/experiment-1"}},
		Warn:    w.warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(found.Repos), []string{"octocat/hello-world"}; !equalNames(got, want) {
		t.Errorf("collected %v, want %v", got, want)
	}
	if said := w.all(); said != "" {
		t.Errorf("an exclude entry of the name's holder was warned about as a former name:\n%s", said)
	}
}

// TestANameTheTokenCannotSeeIsKeptByName: a repository GitHub answers 404
// for has no id to tell it by, and is kept under its name, as before.
func TestANameTheTokenCannotSeeIsKeptByName(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var w warnings
	found, err := Discover(ctx(t), f.Client, &Filter{
		Repos: []string{"nobody/nothing", "nobody/else", "nobody/nothing"}, Warn: w.warn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(found.Repos), []string{"nobody/else", "nobody/nothing"}; !equalNames(got, want) {
		t.Errorf("collected %v, want %v", got, want)
	}
	for _, r := range found.Repos {
		if r.ID != 0 {
			t.Errorf("%s has id %d from a 404", r.FullName, r.ID)
		}
	}
	if said := w.all(); said != "" {
		t.Errorf("a name the token cannot see was warned about:\n%s", said)
	}
}
