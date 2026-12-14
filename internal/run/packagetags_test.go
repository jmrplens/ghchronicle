package run

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// The fake's container package: version 90001 is tagged latest and 1.2.0,
// 90000 is untagged, and its version list is one short page.
var fakePackage = collect.PackageKey(fakegh.Login, "container", "ghchronicle")

// profileRunner is a runner over the fake that runs the profile family alone.
func profileRunner(t *testing.T) *Runner {
	t.Helper()
	r, _, _ := fakeRunner(t)
	r.Cfg.Every = everyOnly("profile")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return r
}

// untaggedRows is the version rows a sink received with tag_count 0.
func untaggedRows(k *kept) []sink.Point {
	return slices.DeleteFunc(k.rows("gh_package_version"), func(p sink.Point) bool { return p.Fields["tag_count"] != 0 })
}

// TestPackageTagsAreAddedAtOnceAndForgottenOnlyOnceEverySinkTookThem: a
// version written tagged is remembered by the pass that wrote it, whatever
// the sinks said; a remembered version written with tag_count 0, untagged now
// or deleted, is forgotten only once every sink took that row, a day of
// refusals later too, when the family is marked as run whatever the sink says,
// since forgotten then its row in that store would carry its last tags for
// good.
func TestPackageTagsAreAddedAtOnceAndForgottenOnlyOnceEverySinkTookThem(t *testing.T) {
	t.Parallel()
	r := profileRunner(t)
	untaggedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	deletedAt := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	r.State.PackageTags[fakePackage] = collect.TaggedPackage{
		Versions: map[string]time.Time{"90000": untaggedAt, "12345": deletedAt},
	}
	remembers := func(id string) bool {
		_, ok := r.State.PackageTags[fakePackage].Versions[id]
		return ok
	}

	r.Sinks = []sink.Sink{refusing{}}
	r.accountFamilies(t.Context(), time.Now())
	if !remembers("90001") {
		t.Error("a version a pass wrote tagged was not remembered at once")
	}
	if !remembers("90000") || !remembers("12345") {
		t.Fatal("a version whose untagged row a sink refused was forgotten")
	}

	// The sink has refused for more than a day: the family is marked as run,
	// and the versions are still remembered.
	r.State.LastRun["profile"+refusedSince] = time.Now().Add(-25 * time.Hour)
	delete(r.State.LastRun, "profile"+refusedLast)
	before := r.State.LastRun["profile"]
	r.accountFamilies(t.Context(), time.Now())
	if !r.State.LastRun["profile"].After(before) {
		t.Fatal("a family refused for a day was not marked as run, so this does not test the day")
	}
	if !remembers("90000") || !remembers("12345") {
		t.Fatal("a version whose untagged row a sink refused for a day was forgotten")
	}

	// The store is back, and the family is due again.
	store := &kept{}
	r.Sinks = []sink.Sink{store}
	r.State.LastRun["profile"] = time.Now().Add(-time.Hour)
	r.accountFamilies(t.Context(), time.Now())
	rows := untaggedRows(store)
	if len(rows) != 2 {
		t.Fatalf("the store took %d untagged rows, want the untagged version and the deleted one: %v", len(rows), rows)
	}
	for _, p := range rows {
		switch {
		case p.Time.Equal(deletedAt):
			if p.Fields["digest"] != nil {
				t.Errorf("the deleted version's row carries a digest GitHub no longer serves: %v", p.Fields)
			}
		case p.Fields["digest"] == nil:
			t.Errorf("the untagged version's row carries no digest: %v", p.Fields)
		}
	}
	if remembers("90000") || remembers("12345") {
		t.Error("a version whose untagged row every sink took is still remembered")
	}
	if !remembers("90001") {
		t.Error("the tagged version was forgotten")
	}
}

// TestABackfillFillsPackageTags: a backfill writes through the same rule, so
// the versions it reads tagged, past the newest five hundred a sweep reads,
// are remembered, and a resumed backfill gets back what the stopped one had
// learned of each package.
func TestABackfillFillsPackageTags(t *testing.T) {
	t.Parallel()
	r := profileRunner(t)
	r.Backfill = true
	r.Sinks = []sink.Sink{&kept{}}
	r.accountFamilies(t.Context(), time.Now())
	if _, ok := r.State.PackageTags[fakePackage].Versions["90001"]; !ok {
		t.Fatalf("the backfill remembered %v, want version 90001", r.State.PackageTags)
	}
	// What a package deleted whole is written under, since nothing of it is
	// served then.
	if got := r.State.PackageTags[fakePackage].Repo; got != fakegh.Login+"/hello-world" {
		t.Errorf("remembered the package under %q, want the repository it names", got)
	}
	if _, ok := r.State.PackageTags[fakePackage].Versions["90000"]; ok {
		t.Error("an untagged version was remembered")
	}

	resumed := decodeState(nil)
	resumed.PackageTags[fakePackage] = collect.TaggedPackage{Versions: map[string]time.Time{"1": time.Now()}}
	(&Progress{Learned: r.State}).Restore(resumed)
	if got, want := resumed.PackageTags[fakePackage], r.State.PackageTags[fakePackage]; got.Repo != want.Repo ||
		!maps.Equal(got.Versions, want.Versions) {
		t.Errorf("restored %v, want the stopped walk's memory of the package", resumed.PackageTags)
	}
}
