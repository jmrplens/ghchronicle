package migrate

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

var publishedAt = time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

// oldVersion is a container version's row as 2.11.0 wrote it: one per tag,
// the tag and the package's visibility in the key.
func oldVersion(tag string) teardown.Row {
	return teardown.Row{Time: publishedAt, Columns: map[string]any{
		"user": "octocat", "owner": "octocat", "repo": "hello-world", "full_name": "octocat/hello-world",
		"package": "ghchronicle", "type": "container", "tag": tag, "visibility": "public",
		"digest": "sha256:0f1e", "published": int64(1), "url": "https://github.com/users/octocat/packages/container/ghchronicle/90001",
	}}
}

// TestTwoRowsOfOneVersionAreCarriedAsOne: 2.11.0 wrote a version tagged
// 1.2.0 and latest as two rows at one instant; carried over they are one row
// in the new shape, keyed by neither, with one of the two tags in
// version_tags until the walk writes every tag it carries, and the
// visibility as package_visibility. A row 2.12.0 already wrote beside them
// wins.
func TestTwoRowsOfOneVersionAreCarriedAsOne(t *testing.T) {
	t.Parallel()
	m, ok := registered(versions)
	if !ok {
		t.Fatalf("%s is not registered", versions)
	}
	points, err := carried(m, []teardown.Row{oldVersion("1.2.0"), oldVersion("latest")})
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 {
		t.Fatalf("carried %d rows of one version, want one", len(points))
	}
	p := points[0]
	for _, old := range []string{"tag", "visibility"} {
		if _, tagged := p.Tags[old]; tagged {
			t.Errorf("the old tag %s came back as a tag: %v", old, p.Tags)
		}
	}
	if tags := p.Fields["version_tags"]; tags != "1.2.0" && tags != "latest" {
		t.Errorf("version_tags = %v, want one of the two tags", tags)
	}
	if p.Fields["package_visibility"] != "public" || p.Fields["digest"] != "sha256:0f1e" {
		t.Errorf("fields = %v", p.Fields)
	}
	if _, counted := p.Fields["tag_count"]; counted {
		t.Errorf("a carried row claims a tag_count, which only a read of GitHub gives: %v", p.Fields)
	}

	current := oldVersion("")
	delete(current.Columns, "tag")
	delete(current.Columns, "visibility")
	current.Columns["version_tags"] = "1.2.0,latest"
	current.Columns["tag_count"] = int64(2)
	current.Columns["package_visibility"] = "public"
	points, err = carried(m, []teardown.Row{oldVersion("latest"), current, oldVersion("1.2.0")})
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || points[0].Fields["version_tags"] != "1.2.0,latest" || points[0].Fields["tag_count"] != int64(2) {
		t.Errorf("carried %v, want the row 2.12.0 wrote", points)
	}
}

// TestThePackageVersionsAreSafeWhereACopyIsKept: the change is applied on its
// own in the three stores that set a copy aside, reads profile again for the
// versions alone, and where no copy is kept the plan says what does not come
// back; tagged_versions is a note everywhere.
func TestThePackageVersionsAreSafeWhereACopyIsKept(t *testing.T) {
	t.Parallel()
	shape := func() map[string]teardown.Shape {
		return map[string]teardown.Shape{
			"gh_package_version": {Exists: true, Old: []string{"tag", "visibility"}, Rows: 249, Oldest: publishedAt},
			"gh_package":         {Exists: true, Rows: 7, Oldest: publishedAt},
		}
	}
	in := upgradeInput(t, shape(), shape(), shape())
	for _, st := range in.Inspectors {
		st.(*fakeStore).rows["gh_package_version"] = []map[string]string{{"user": "octocat"}}
	}
	p := Make(t.Context(), in)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		it := itemOf(t, p, store, versions)
		if it.Status != Pending || !it.Safe || len(it.Refill) != 1 || it.Refill[0] != "profile" {
			t.Errorf("%s plans the versions as %s, safe %v %v, refill %v", store, it.Status, it.Safe, it.Unsafe, it.Refill)
		}
		if note := itemOf(t, p, store, "2.12.0/gh_package/tagged_versions"); note.Status != Noted {
			t.Errorf("%s plans tagged_versions as %s, want a note", store, note.Status)
		}
	}
	var out bytes.Buffer
	p.Print(&out)
	if got := strings.Count(out.String(), "carried over: every row of the copy, before the history is read again, "+
		"with tag as version_tags, visibility as package_visibility"); got != 3 {
		t.Errorf("the plan says the whole copy is carried in %d stores, want 3:\n%s", got, out.String())
	}
	for _, store := range []string{"telegraf", "graphite", "sql"} {
		_, section, _ := strings.Cut(out.String(), "\n"+store+"  ")
		section, _, _ = strings.Cut(section, "\n\n")
		_, item, _ := strings.Cut(section, versions+"\n")
		item, _, _ = strings.Cut(item, "\n  "+"pending")
		if !strings.Contains(item, "not coming back: versions deleted from a package since they were read") {
			t.Errorf("%s is not told which versions do not come back:\n%s", store, item)
		}
	}
}
