//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// What the migration of 2.12.0 does to the container versions in the real
// stores: 2.11.0 wrote a row per container tag, so the version tagged both
// 1.2.0 and latest is two rows at one instant, latest stayed on the version
// it named before (1.1.0's digest holds a latest row too), and a version
// deleted since is held nowhere else. A start under migrate: auto brings
// InfluxDB 3, PostgreSQL and Elasticsearch along on its own: the table is set
// aside, every row of the copy is written back in the new shape, and the
// profile family is read again for the versions alone, which rewrites what
// GitHub still serves with every tag each version carries. Graphite and the
// SQL file are left to their operator. "Container tags published" then lists
// the two versions GitHub serves with a tag, each once, through Grafana.

const packagesNamespace = "migrate212packages"

// The digests the fake serves: 90001 tagged latest and 1.2.0, 89999 tagged
// 1.1.0 alone. The third version is one GitHub no longer lists.
const (
	digestLatest  = "sha256:0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
	digestOlder   = "sha256:5e4d3c2b1a0f9e8d7c6b5a4938271605f4e3d2c1b0a9f8e75e4d3c2b1a0f9e8d"
	digestDeleted = "sha256:dead00000000000000000000000000000000000000000000000000000000beef"
)

// oldVersion is a version's row for one tag as 2.11.0 wrote it.
func oldVersion(digest, tag string, at time.Time, id int) sink.Point {
	return sink.Point{
		Measurement: "gh_package_version", Time: at,
		Tags: map[string]string{
			"user": fakegh.Login, "owner": fakegh.Login, "repo": "hello-world", "full_name": fakegh.Login + "/hello-world",
			"package": "ghchronicle", "type": "container", "visibility": "public", "tag": tag,
		},
		Fields: map[string]any{
			"digest": digest, "published": 1,
			"url": fmt.Sprintf("https://github.com/users/%s/packages/container/ghchronicle/%d", fakegh.Login, id),
		},
	}
}

// oldPackageVersions is 2.11.0's five rows of three versions, dated where the
// fake dates the two it still serves.
func oldPackageVersions(at time.Time) []sink.Point {
	latest := fakegh.DaysAgoFrom(at, 10).Add(10 * time.Hour)
	older := fakegh.DaysAgoFrom(at, 20).Add(10 * time.Hour)
	deleted := fakegh.DaysAgoFrom(at, 25).Add(10 * time.Hour)
	return []sink.Point{
		oldVersion(digestLatest, "1.2.0", latest, 90001),
		oldVersion(digestLatest, "latest", latest, 90001),
		oldVersion(digestOlder, "1.1.0", older, 89999),
		oldVersion(digestOlder, "latest", older, 89999),
		oldVersion(digestDeleted, "0.9.0", deleted, 89000),
	}
}

func TestAStartBringsTheContainerVersionsAlong(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	requireTheSuiteDay(t, "the range the container versions are asked over")
	dir, err := sqlStoresWorkDir("migrate-packages")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	ns := seedPanels(ctx, t, s, packagesNamespace, oldPackageVersions(suiteNow()), dir)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		if got := packageVersionRows(ctx, t, ns, store); len(got) != 5 {
			t.Fatalf("%s holds %v before the start, want 2.11.0's five rows", store, got)
		}
		// A table of 2.11.0's rows alone holds neither version_tags nor
		// tag_count, and InfluxDB 3 and PostgreSQL refuse a query naming a
		// column the table lacks: the panel reads them through versionsRead,
		// and answers no row rather than an error (drawnPanels fails on one).
		pic := ns.drawnPanels(ctx, t, store, []string{"Container tags published"}, "package_version", nil)["Container tags published"]
		if got := tagsDrawn(pic); len(got) != 0 {
			t.Errorf("%s's Container tags published lists %v over 2.11.0's rows, want none", store, got)
		}
	}

	gh := newSuiteGitHub(t)
	cfg := ns.configWith(t, dir, gh.URL(), "every:\n  default: 0\n  families:\n    profile: 1m\n")
	stdout, stderr, err := panelsExec(ctx, t, binary, cfg, "-once")
	if err != nil {
		t.Fatalf("-once: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		want := `msg="applying a migration before the first sweep" sink=` + store + ` measurement=gh_package_version`
		if !strings.Contains(stderr, want) {
			t.Errorf("the start does not say it applies to %s:\n%s", store, stderr)
		}
	}
	for _, store := range []string{"graphite", "sql"} {
		want := `msg="migration pending" sink=` + store + ` measurement=gh_package_version`
		if !strings.Contains(stderr, want) {
			t.Errorf("the start does not warn that %s is pending", store)
		}
	}
	if !strings.Contains(stderr, `msg="refill complete" families=profile measurements=gh_package_version `+
		`sinks=elasticsearch,influxdb,postgres`) {
		t.Error("the start does not say it read the versions back into the three stores it cleared")
	}
	packagesAside(ctx, t, ns)

	// One row a version: the two GitHub serves with every tag each carries
	// now, and the deleted one carried from the copy with the one tag its
	// row kept and no tag_count, which no panel lists.
	want := []string{
		digestDeleted + "|0.9.0|", digestLatest + "|1.2.0,latest|2", digestOlder + "|1.1.0|1",
	}
	// In packageVersionRows' order, which sorts by digest.
	slices.Sort(want)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		if got := packageVersionRows(ctx, t, ns, store); !slices.Equal(got, want) {
			t.Errorf("%s holds %v after the start, want %v", store, got, want)
		}
	}
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		pic := ns.drawnPanels(ctx, t, store, []string{"Container tags published"}, "package_version", nil)["Container tags published"]
		if got := tagsDrawn(pic); !slices.Equal(got, []string{"1.1.0", "1.2.0,latest"}) {
			t.Errorf("%s's Container tags published lists %v, want each version GitHub serves once", store, got)
		}
	}
}

// packageVersionRows is every gh_package_version row a store holds of the
// namespace, as digest|version_tags|tag_count, sorted.
func packageVersionRows(ctx context.Context, t *testing.T, ns *panelsNS, store string) []string {
	t.Helper()
	var out []string
	switch store {
	case "influxdb":
		var rows []struct {
			Digest string   `json:"digest"`
			Tags   *string  `json:"version_tags"`
			Count  *float64 `json:"tag_count"`
			Tag    *string  `json:"tag"`
		}
		q := `SELECT * FROM gh_package_version`
		asideInfluxSQL(ctx, t, ns.s, ns.name, q, &rows)
		for _, r := range rows {
			tags := ""
			switch {
			case r.Tags != nil:
				tags = *r.Tags
			case r.Tag != nil:
				tags = *r.Tag
			}
			count := ""
			if r.Count != nil {
				count = fmt.Sprintf("%.0f", *r.Count)
			}
			out = append(out, r.Digest+"|"+tags+"|"+count)
		}
	case "postgres":
		// Spaced at both ends whatever psql ends its answer with: the last
		// column came back with the newline, and " tag_count " missed it.
		columns := strings.Join(strings.Fields(ns.psql(ctx, t, "SELECT string_agg(column_name, ' ') FROM information_schema.columns "+
			"WHERE table_schema = 'public' AND table_name = 'gh_package_version'")), " ")
		tags, count := "''", "''"
		switch {
		case strings.Contains(" "+columns+" ", " version_tags "):
			tags = "COALESCE(version_tags, '')"
		case strings.Contains(" "+columns+" ", " tag "):
			tags = "tag"
		}
		if strings.Contains(" "+columns+" ", " tag_count ") {
			count = "COALESCE(tag_count::bigint::text, '')"
		}
		for line := range strings.SplitSeq(ns.psql(ctx, t, "SELECT digest || '|' || "+tags+" || '|' || "+count+
			" FROM gh_package_version"), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				out = append(out, line)
			}
		}
	case "elasticsearch":
		index := ns.name + "-gh_package_version"
		storeCall(ctx, t, "POST", ns.s.ElasticsearchURL+"/"+index+"/_refresh", "", "")
		for _, digest := range []string{digestLatest, digestOlder, digestDeleted} {
			out = append(out, esPackageRows(ctx, t, ns, index, digest)...)
		}
	}
	slices.Sort(out)
	return out
}

// esPackageRows is one digest's documents in the index, as
// digest|version_tags|tag_count, the shapes asked one by one since a count is
// all the helpers read back.
func esPackageRows(ctx context.Context, t *testing.T, ns *panelsNS, index, digest string) []string {
	t.Helper()
	q := `digest.keyword:"` + digest + `"`
	n := asideESCount(ctx, t, ns.s, index, q)
	var out []string
	for _, shape := range []struct{ query, row string }{
		{` AND version_tags.keyword:"1.2.0,latest" AND tag_count:2`, "|1.2.0,latest|2"},
		{` AND version_tags.keyword:"1.1.0" AND tag_count:1`, "|1.1.0|1"},
		{` AND version_tags.keyword:"0.9.0" AND NOT _exists_:tag_count`, "|0.9.0|"},
		{` AND _exists_:tag AND NOT _exists_:version_tags`, "|old|"},
	} {
		for range asideESCount(ctx, t, ns.s, index, q+shape.query) {
			out = append(out, digest+shape.row)
			n--
		}
	}
	for range n {
		out = append(out, digest+"|unexpected|")
	}
	return out
}

// packagesAside holds each of the three stores to one copy set aside, of the
// versions.
func packagesAside(ctx context.Context, t *testing.T, ns *panelsNS) {
	t.Helper()
	isAside := func(name string) bool { return strings.Contains(name, "-20") }
	pgTables := strings.Fields(ns.psql(ctx, t, "SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY 1"))
	for store, names := range map[string][]string{
		"influxdb":      asideInfluxTables(ctx, t, ns.s, ns.name),
		"postgres":      pgTables,
		"elasticsearch": refillIndices(ctx, t, ns.s, ns.name),
	} {
		got := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !isAside(n) })
		if len(got) != 1 || !strings.Contains(got[0], "gh_package_version-") {
			t.Errorf("%s set aside %v, want the versions alone", store, got)
		}
	}
}

// tagsDrawn is the Tags column of a table, sorted.
func tagsDrawn(pic grafana.Picture) []string {
	for _, c := range pic.Columns {
		if c.Name != "Tags" && c.Display != "Tags" {
			continue
		}
		var out []string
		for _, v := range c.Values {
			out = append(out, fmt.Sprint(v))
		}
		slices.Sort(out)
		return out
	}
	return nil
}
