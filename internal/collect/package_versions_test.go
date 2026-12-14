package collect

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// containerKey is the recorded container package's name in the memory.
var containerKey = PackageKey("octocat", "container", "ghchronicle")

// version is one version of the recorded container package as the list
// serves it.
type version struct {
	id   int64
	at   time.Time
	tags []string
}

// referrer is the attestation manifest's tag for the digest of id: the OCI
// referrers fallback tag, which names no release.
func referrer(id int64) string {
	return "sha256-" + strings.Repeat("0", 64-len(strconv.FormatInt(id, 10))) + strconv.FormatInt(id, 10)
}

// served is one version as the list and its element serve it.
func served(v version) map[string]any {
	id := strconv.FormatInt(v.id, 10)
	return map[string]any{
		"id":         v.id,
		"name":       "sha256:" + strings.Repeat("a", 64-len(id)) + id,
		"html_url":   "https://github.com/users/octocat/packages/container/ghchronicle/" + id,
		"created_at": v.at.Format(time.RFC3339),
		"metadata":   map[string]any{"container": map[string]any{"tags": append([]string{}, v.tags...)}},
	}
}

// serveVersions serves the recorded container package with each page of its
// version list as given, an empty page past them and no element, so the
// walked count is the one written. A version's own element answers 404 unless
// serveVersion serves it.
func serveVersions(t *testing.T, f *fixtureServer, pages ...[]version) {
	t.Helper()
	accountContainerOnly(f)
	f.handle("/user/packages/container/ghchronicle/versions", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if n < 1 || n > len(pages) {
			accountEmptyList(w, r)
			return
		}
		var out []map[string]any
		for _, v := range pages[n-1] {
			out = append(out, served(v))
		}
		body, err := json.Marshal(out)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(body)
	})
	f.handle("/gists", accountEmptyList)
	f.handle("/users/octocat/social_accounts", accountEmptyList)
}

// serveVersion serves one version's own element.
func serveVersion(t *testing.T, f *fixtureServer, v version) {
	t.Helper()
	f.handle("/user/packages/container/ghchronicle/versions/"+strconv.FormatInt(v.id, 10),
		func(w http.ResponseWriter, _ *http.Request) {
			body, err := json.Marshal(served(v))
			if err != nil {
				t.Error(err)
			}
			_, _ = w.Write(body)
		})
}

// profilePass is one profile pass over the served versions with the memory
// given, and what it learned.
func profilePass(t *testing.T, f *fixtureServer, walk Walk, memory map[string]time.Time) ([]sink.Point, *PackagesSeen) {
	t.Helper()
	points, seen, err := profilePassErr(t, f, walk, memory)
	if err != nil {
		t.Fatal(err)
	}
	return points, seen
}

// profilePassErr is profilePass for a pass that may hand up an error.
func profilePassErr(t *testing.T, f *fixtureServer, walk Walk, memory map[string]time.Time,
) ([]sink.Point, *PackagesSeen, error) {
	t.Helper()
	seen := &PackagesSeen{}
	p := Profile{Login: "octocat", Walk: walk, Seen: seen}
	if memory != nil {
		p.Tagged = map[string]TaggedPackage{containerKey: {Repo: "octocat/hello-world", Versions: memory}}
	}
	points, err := p.Collect(ctx(t), f.Client, testNow)
	checkPoints(t, points)
	return points, seen, err
}

// versionAt is the one version row at an instant, or nil.
func versionAt(t *testing.T, points []sink.Point, at time.Time) *sink.Point {
	t.Helper()
	var found []sink.Point
	for _, p := range points {
		if p.Measurement == "gh_package_version" && p.Time.Equal(at) {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 0:
		return nil
	case 1:
		return &found[0]
	}
	t.Fatalf("%d version rows at %s, want one", len(found), at)
	return nil
}

var (
	versionA = time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	versionB = time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
)

// TestAMovedTagLeavesTheVersionItNamed: latest moves from A to B, which GitHub
// dates nowhere, and A's row read again carries its own tag alone where the
// tag used to stay on every version it had named.
func TestAMovedTagLeavesTheVersionItNamed(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	serveVersions(t, f, []version{{id: 1, at: versionA, tags: []string{"latest", "1.0.0", referrer(1)}}})
	first, seen := profilePass(t, f, Walk{}, nil)
	if a := versionAt(t, first, versionA); a == nil || a.Fields["version_tags"] != "1.0.0,latest" {
		t.Fatalf("first pass wrote %v", a)
	}

	f = newFixtureServer(t)
	serveVersions(t, f, []version{
		{id: 2, at: versionB, tags: []string{"1.1.0", "latest"}},
		{id: 1, at: versionA, tags: []string{"1.0.0"}},
	})
	second, _ := profilePass(t, f, Walk{}, seen.Tagged[containerKey].Versions)
	a, b := versionAt(t, second, versionA), versionAt(t, second, versionB)
	if a == nil || a.Fields["version_tags"] != "1.0.0" || fieldInt(t, *a, "tag_count") != 1 {
		t.Errorf("A after latest left it = %v, want 1.0.0 alone", a)
	}
	if b == nil || b.Fields["version_tags"] != "1.1.0,latest" || fieldInt(t, *b, "tag_count") != 2 {
		t.Errorf("B = %v, want 1.1.0 and latest", b)
	}
	if got := fieldInt(t, only(t, second, "gh_package")[0], "tagged_versions"); got != 2 {
		t.Errorf("tagged_versions = %d, want the two versions, not three tags", got)
	}
}

// TestAVersionThatLostItsLastTagIsWrittenUntagged: nightly moved off a
// version that carried no other tag, which no untagged listing can say by
// itself; the memory does, and the version is written once with tag_count 0
// and no version_tags, and handed back to be forgotten.
func TestAVersionThatLostItsLastTagIsWrittenUntagged(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	serveVersions(t, f, []version{
		{id: 2, at: versionB, tags: []string{"nightly"}},
		{id: 1, at: versionA, tags: []string{referrer(1)}},
	})
	points, seen := profilePass(t, f, Walk{}, map[string]time.Time{"1": versionA})
	a := versionAt(t, points, versionA)
	if a == nil {
		t.Fatal("the version nightly left is not written again")
	}
	if fieldInt(t, *a, "tag_count") != 0 || hasField(*a, "version_tags") || a.Fields["digest"] == nil ||
		a.Fields["package_visibility"] != "public" {
		t.Errorf("untagged row = %v, want tag_count 0, no version_tags, its digest and the visibility", a.Fields)
	}
	if !slices.Equal(seen.Untagged[containerKey], []string{"1"}) {
		t.Errorf("untagged = %v, want version 1 to forget", seen.Untagged)
	}
	if _, kept := seen.Tagged[containerKey].Versions["1"]; kept {
		t.Error("version 1 is remembered as tagged")
	}
	if got, want := seen.Tagged[containerKey].Versions["2"], versionB; !got.Equal(want) {
		t.Errorf("version 2 remembered at %s, want %s", got, want)
	}
}

// TestAVersionNeverTaggedIsNeverARow: an untagged layer and an attestation
// manifest, whose only tag is the referrers fallback, write nothing and
// count nothing, as before.
func TestAVersionNeverTaggedIsNeverARow(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	serveVersions(t, f, []version{
		{id: 2, at: versionB, tags: []string{referrer(1)}},
		{id: 1, at: versionA},
	})
	points, seen := profilePass(t, f, Walk{}, nil)
	for _, p := range points {
		if p.Measurement == "gh_package_version" {
			t.Errorf("a version never tagged is a row: %v", p)
		}
	}
	if got := fieldInt(t, only(t, points, "gh_package")[0], "tagged_versions"); got != 0 {
		t.Errorf("tagged_versions = %d, want 0", got)
	}
	if len(seen.Tagged) != 0 || len(seen.Untagged) != 0 {
		t.Errorf("learned %+v from versions never tagged", seen)
	}
}

// TestADeletedVersionIsWrittenUntaggedOnlyWhenTheWalkEnded: a remembered
// version a walk that reached a short page did not find was deleted, and is
// written at its remembered instant with the count and the visibility alone;
// one a walk cut at its page bound did not reach is left as it was.
func TestADeletedVersionIsWrittenUntaggedOnlyWhenTheWalkEnded(t *testing.T) {
	t.Parallel()
	gone := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	memory := map[string]time.Time{"9": gone}

	f := newFixtureServer(t)
	serveVersions(t, f, []version{{id: 10, at: versionB, tags: []string{"2.0.0"}}})
	points, seen := profilePass(t, f, Walk{}, memory)
	row := versionAt(t, points, gone)
	if row == nil {
		t.Fatal("a deleted version is not written when the walk reached the end of the list")
	}
	if len(row.Fields) != 2 || fieldInt(t, *row, "tag_count") != 0 || row.Fields["package_visibility"] != "public" {
		t.Errorf("deleted row = %v, want tag_count 0 and package_visibility alone", row.Fields)
	}
	if !slices.Equal(seen.Untagged[containerKey], []string{"9"}) {
		t.Errorf("untagged = %v, want the deleted version", seen.Untagged)
	}

	full := make([]version, 100)
	for i := range full {
		full[i] = version{id: int64(1000 - i), at: versionB.Add(-time.Duration(i) * time.Hour)}
	}
	f = newFixtureServer(t)
	serveVersions(t, f, full, []version{{id: 9, at: gone}})
	points, seen = profilePass(t, f, Walk{Pages: 1}, memory)
	if cut := versionAt(t, points, gone); cut != nil {
		t.Errorf("a walk cut at its page bound wrote %v for a version it did not reach", cut.Fields)
	}
	if len(seen.Untagged) != 0 {
		t.Errorf("a walk cut short hands %v to forget", seen.Untagged)
	}
}

// TestVersionsOfOneSecondAreOneRow: two tagged versions published in one
// second are one row, since a batch carries each row once: the tags joined
// and counted, and the digest and url of the newer id.
func TestVersionsOfOneSecondAreOneRow(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	serveVersions(t, f, []version{
		{id: 11, at: versionB, tags: []string{"b"}},
		{id: 10, at: versionB, tags: []string{"a"}},
	})
	points, seen := profilePass(t, f, Walk{}, nil)
	row := versionAt(t, points, versionB)
	if row == nil {
		t.Fatal("no row")
	}
	if row.Fields["version_tags"] != "a,b" || fieldInt(t, *row, "tag_count") != 2 ||
		!strings.HasSuffix(row.Fields["digest"].(string), "11") || !strings.HasSuffix(row.Fields["url"].(string), "/11") {
		t.Errorf("row = %v, want a,b, 2 and version 11's digest and url", row.Fields)
	}
	if len(seen.Tagged[containerKey].Versions) != 2 {
		t.Errorf("remembered %v, want both versions", seen.Tagged)
	}
	if got := fieldInt(t, only(t, points, "gh_package")[0], "tagged_versions"); got != 2 {
		t.Errorf("tagged_versions = %d, want both versions", got)
	}
}

// TestTaggedVersionsCountsVersionsPastTheWalk: a walk of one page counts the
// tagged version it read and the two remembered ones it did not reach, which
// a backfill reading the whole list would count too.
func TestTaggedVersionsCountsVersionsPastTheWalk(t *testing.T) {
	t.Parallel()
	page := make([]version, 100)
	for i := range page {
		page[i] = version{id: int64(1000 - i), at: versionB.Add(-time.Duration(i) * time.Hour)}
	}
	page[0].tags = []string{"3.0.0"}
	f := newFixtureServer(t)
	serveVersions(t, f, page)
	points, _ := profilePass(t, f, Walk{Pages: 1}, map[string]time.Time{"5": versionA, "6": versionA.Add(time.Hour)})
	if got := fieldInt(t, only(t, points, "gh_package")[0], "tagged_versions"); got != 3 {
		t.Errorf("tagged_versions = %d, want the tagged version read and the two remembered past the walk", got)
	}
	if n := len(only(t, points, "gh_package_version")); n != 1 {
		t.Errorf("%d version rows, want the one read", n)
	}
}

// TestAVersionTheWalkMissedIsAskedBeforeItIsWrittenDeleted: the list pages by
// offset, so a version deleted from the first page while the walk reads the
// second moves the version at the top of the second onto the first, and the
// walk, which still ends on a short page, reads it on neither. Its own element
// says it is there, tagged, and it is written as it is; one whose element
// answers 404 was deleted; one whose element fails is decided nothing about,
// counted as remembered, and the failure is handed up with every row.
func TestAVersionTheWalkMissedIsAskedBeforeItIsWrittenDeleted(t *testing.T) {
	t.Parallel()
	at := func(id int64) time.Time { return versionB.Add(-time.Duration(1000-id) * time.Hour) }
	first := make([]version, 100)
	for i := range first {
		id := int64(1000 - i)
		first[i] = version{id: id, at: at(id)}
	}
	// 1000 was deleted after the first page was read: the second starts at
	// 899, and 900 is on neither.
	var second []version
	for id := int64(899); id > 850; id-- {
		second = append(second, version{id: id, at: at(id)})
	}
	f := newFixtureServer(t)
	serveVersions(t, f, first, second)
	serveVersion(t, f, version{id: 900, at: at(900), tags: []string{"1.0.0", referrer(900)}})
	f.status("/user/packages/container/ghchronicle/versions/700", http.StatusBadRequest, "Bad Request")
	deleted := at(800)
	memory := map[string]time.Time{"900": at(900), "800": deleted, "700": at(700)}

	points, seen, err := profilePassErr(t, f, Walk{}, memory)
	if err == nil || !strings.Contains(err.Error(), "versions/700") {
		t.Errorf("err = %v, want the failure to ask about version 700", err)
	}
	if row := versionAt(t, points, at(900)); row == nil || row.Fields["version_tags"] != "1.0.0" ||
		fieldInt(t, *row, "tag_count") != 1 || row.Fields["digest"] == nil {
		t.Errorf("the version the walk missed = %v, want it as its element serves it, tagged 1.0.0", row)
	}
	if row := versionAt(t, points, deleted); row == nil || fieldInt(t, *row, "tag_count") != 0 || hasField(*row, "digest") {
		t.Errorf("the version whose element answers 404 = %v, want tag_count 0 alone", row)
	}
	if row := versionAt(t, points, at(700)); row != nil {
		t.Errorf("a version GitHub was not asked about successfully was written: %v", row.Fields)
	}
	if !slices.Equal(seen.Untagged[containerKey], []string{"800"}) {
		t.Errorf("untagged = %v, want the deleted version alone", seen.Untagged)
	}
	if _, kept := seen.Tagged[containerKey].Versions["900"]; !kept {
		t.Error("the version the walk missed is not remembered as tagged")
	}
	// 900 read through its element, and 700 remembered past what was decided.
	if got := fieldInt(t, only(t, points, "gh_package")[0], "tagged_versions"); got != 2 {
		t.Errorf("tagged_versions = %d, want the version asked and the one not decided", got)
	}
}

// TestAPackageDeletedWholeIsWrittenUntagged: a remembered package a whole
// listing no longer names and whose element answers 404 takes every version
// with it, each written with tag_count 0 at its remembered instant under the
// repository the memory kept; one whose element still answers, and one of an
// owner this pass does not read, are decided nothing about.
func TestAPackageDeletedWholeIsWrittenUntagged(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	serveVersions(t, f, []version{{id: 1, at: versionA, tags: []string{"1.0.0"}}})
	f.handle("/user/packages/container/kept", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"name":"kept","package_type":"container"}`))
	})
	gone := map[string]time.Time{"7": versionA.Add(-time.Hour), "8": versionB.Add(-time.Hour)}
	seen := &PackagesSeen{}
	p := Profile{Login: "octocat", Seen: seen, Tagged: map[string]TaggedPackage{
		PackageKey("octocat", "container", "gone"): {Repo: "octocat/gone-repo", Versions: gone},
		PackageKey("octocat", "container", "kept"): {Versions: map[string]time.Time{"9": versionA}},
		PackageKey("acme", "container", "theirs"):  {Versions: map[string]time.Time{"10": versionA}},
	}}
	points, err := p.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	var rows []sink.Point
	for _, pt := range only(t, points, "gh_package_version") {
		if pt.Tags["package"] != "ghchronicle" {
			rows = append(rows, pt)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("%d rows of packages not listed, want the deleted package's two versions: %v", len(rows), rows)
	}
	for _, row := range rows {
		if !row.Time.Equal(gone["7"]) && !row.Time.Equal(gone["8"]) {
			t.Errorf("a row at %s, want the remembered instants", row.Time)
		}
		want := map[string]string{
			"user": "octocat", "owner": "octocat", "repo": "gone-repo", "full_name": "octocat/gone-repo",
			"package": "gone", "type": "container",
		}
		for k, v := range want {
			if row.Tags[k] != v {
				t.Errorf("tag %s = %q, want %q: %v", k, row.Tags[k], v, row.Tags)
			}
		}
		if len(row.Fields) != 1 || fieldInt(t, row, "tag_count") != 0 {
			t.Errorf("fields = %v, want tag_count 0 alone", row.Fields)
		}
	}
	key := PackageKey("octocat", "container", "gone")
	if !slices.Equal(seen.Untagged[key], []string{"7", "8"}) {
		t.Errorf("untagged = %v, want both versions of the deleted package", seen.Untagged)
	}
	for _, other := range []string{PackageKey("octocat", "container", "kept"), PackageKey("acme", "container", "theirs")} {
		if _, ok := seen.Untagged[other]; ok {
			t.Errorf("%s was decided gone", other)
		}
	}
	for _, r := range f.requests {
		if strings.Contains(r.Path, "acme") || strings.Contains(r.Path, "theirs") {
			t.Errorf("asked %s, of an owner this pass does not read", r.Path)
		}
	}
}
