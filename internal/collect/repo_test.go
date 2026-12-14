package collect

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

func TestRepoCoreSnapshot(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world", "repo.json")
	f.file("/repos/octocat/hello-world/languages", "repo_languages.json")
	f.file("/repos/octocat/hello-world/community/profile", "repo_community.json")
	f.file("/repos/octocat/hello-world/topics", "repo_topics.json")
	f.file("/repos/octocat/hello-world/releases", "releases.json")
	f.file("/repos/octocat/hello-world/private-vulnerability-reporting", "private_vulnerability_reporting.json")
	f.file("/repos/octocat/hello-world/immutable-releases", "immutable_releases.json")

	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	// Languages, topics and rulesets are RepoDetail's now, in one batched
	// GraphQL query rather than a REST call each.
	wantMeasurements(t, points, "gh_repo", "gh_repo_community", "gh_release", "gh_release_asset",
		"gh_release_published", "gh_security_setting")

	checkRepoRow(t, points)
	checkSecuritySettings(t, points)

	community := only(t, points, "gh_repo_community")[0]
	if fieldInt(t, community, "health_percentage") != 100 {
		t.Errorf("health = %v", community.Fields["health_percentage"])
	}
	// The community page, built from the repository's own html_url. It is
	// asserted whole because half of it is a suffix this collector appends:
	// see TestRepoCoreWritesNoCommunityLinkWithoutAnHTMLURL for what the
	// other half being absent has to do.
	if community.Fields["url"] != "https://github.com/octocat/hello-world/community" {
		t.Errorf("community url = %v", community.Fields["url"])
	}
	if community.Fields["has_readme"] != true || community.Fields["has_issue_template"] != false {
		t.Errorf("community files = %v", community.Fields)
	}

	checkReleaseDownloads(t, points)
	checkReleaseAssetProvenance(t, points)
	checkReleasePublications(t, points)
}

// checkRepoRow reads the repository snapshot: its tags, its counts, and its
// ages measured against the sweep rather than stored as timestamps.
func checkRepoRow(t *testing.T, points []sink.Point) {
	t.Helper()
	repo := only(t, points, "gh_repo")[0]
	wantTags := map[string]string{
		"language": "Go", "license": "mit", "default_branch": "main",
		"visibility": "public", "fork": "false", "archived": "false",
	}
	for k, v := range wantTags {
		if repo.Tags[k] != v {
			t.Errorf("gh_repo tag %s = %q, want %q", k, repo.Tags[k], v)
		}
	}
	if fieldInt(t, repo, "stars") != 80 || fieldInt(t, repo, "forks") != 9 || fieldInt(t, repo, "watchers") != 42 {
		t.Errorf("gh_repo counts = %v", repo.Fields)
	}
	// Ages, not timestamps: pushed 2026-09-01T09:14 against a sweep on the 8th.
	if fieldInt(t, repo, "days_since_push") != 7 {
		t.Errorf("days_since_push = %v", repo.Fields["days_since_push"])
	}
	if fieldInt(t, repo, "age_days") < 5700 {
		t.Errorf("age_days = %v, a repository from 2011 is older than that", repo.Fields["age_days"])
	}
	if !repo.Time.Equal(testNow) {
		t.Errorf("a snapshot is stamped now, got %s", repo.Time)
	}
	// updated_at is the configuration clock and is two days behind
	// pushed_at in this fixture, exactly as it is on the live repository
	// this was measured against.
	if fieldInt(t, repo, "days_since_config_change") != 2 {
		t.Errorf("days_since_config_change = %v, want the distance to updated_at", repo.Fields["days_since_config_change"])
	}
	for name, want := range map[string]any{
		"is_template": false, "has_pages": true,
		"web_commit_signoff_required": false, "allow_update_branch": true,
		"pull_request_creation_policy": "all",
	} {
		if repo.Fields[name] != want {
			t.Errorf("gh_repo field %s = %v, want %v", name, repo.Fields[name], want)
		}
	}
}

// checkReleaseDownloads reads the per-asset downloads, and a release total
// that is their sum.
func checkReleaseDownloads(t *testing.T, points []sink.Point) {
	t.Helper()
	assets := only(t, points, "gh_release_asset")
	if len(assets) != 2 {
		t.Fatalf("got %d asset points, want 2", len(assets))
	}
	linux := find(t, points, "gh_release_asset", map[string]string{"tag": "v1.2.0", "asset": "ghchronicle_1.2.0_linux_amd64.tar.gz"})
	if fieldInt(t, linux, "downloads") != 12 || fieldInt(t, linux, "size_bytes") != 4812331 {
		t.Errorf("linux asset = %v", linux.Fields)
	}
	// Inventory, so a day's sweeps converge on one row per asset rather than
	// writing a fresh copy every hour.
	if !linux.Time.Equal(startOfDay(testNow)) {
		t.Errorf("asset stamped %s, want the start of the day %s", linux.Time, startOfDay(testNow))
	}
	rel := find(t, points, "gh_release", map[string]string{"tag": "v1.2.0"})
	if fieldInt(t, rel, "downloads") != 16 || fieldInt(t, rel, "assets") != 2 || rel.Tags["prerelease"] != "false" {
		t.Errorf("release = %v %v", rel.Tags, rel.Fields)
	}
	if !rel.Time.Equal(testNow) {
		t.Errorf("release stamped %s, want the sweep's own time %s", rel.Time, testNow)
	}
	rc := find(t, points, "gh_release", map[string]string{"tag": "v1.3.0-rc1"})
	if rc.Tags["prerelease"] != "true" || fieldInt(t, rc, "assets") != 0 {
		t.Errorf("prerelease = %v %v", rc.Tags, rc.Fields)
	}
}

// checkReleasePublications reads the row each publication writes, dated at
// published_at to the second, which is what gh_release's floored age_days
// cannot give back: counted back from the sweep, v1.2.0 lands on the 10th
// only because the sweep here runs later in the day than it was published.
func checkReleasePublications(t *testing.T, points []sink.Point) {
	t.Helper()
	if got := len(only(t, points, "gh_release_published")); got != 2 {
		t.Fatalf("got %d publications, want one for each of the two releases that are not drafts", got)
	}
	for _, want := range []struct {
		tag        string
		prerelease bool
		at         time.Time
	}{
		{"v1.2.0", false, time.Date(2026, 8, 10, 9, 30, 0, 0, time.UTC)},
		{"v1.3.0-rc1", true, time.Date(2026, 9, 1, 9, 5, 0, 0, time.UTC)},
	} {
		p := find(t, points, "gh_release_published", map[string]string{"tag": want.tag})
		if !p.Time.Equal(want.at) {
			t.Errorf("%s stamped %s, want its publication %s", want.tag, p.Time, want.at)
		}
		if p.Tags["full_name"] != "octocat/hello-world" {
			t.Errorf("%s tags = %v", want.tag, p.Tags)
		}
		if p.Fields["prerelease"] != want.prerelease {
			t.Errorf("%s prerelease = %v, want the field %v", want.tag, p.Fields["prerelease"], want.prerelease)
		}
		// Written false as well as true: GitHub sends it on every release.
		if p.Fields["immutable"] != !want.prerelease {
			t.Errorf("%s immutable = %v, want the field %v", want.tag, p.Fields["immutable"], !want.prerelease)
		}
		// Every row here is a release that is not a draft, so the tag would
		// hold the same value on all of them and only deepen the path.
		if draft, ok := p.Tags["draft"]; ok {
			t.Errorf("%s carries draft=%q, a tag with one possible value", want.tag, draft)
		}
		if fieldInt(t, p, "published") != 1 {
			t.Errorf("%s published = %v, want 1 so that counting rows is a sum", want.tag, p.Fields["published"])
		}
		if url := "https://github.com/octocat/hello-world/releases/tag/" + want.tag; p.Fields["url"] != url {
			t.Errorf("%s url = %v, want %s", want.tag, p.Fields["url"], url)
		}
	}
}

// TestAPromotedReleaseIsStillOneRow unticks the pre-release box on a release
// already published, which is how a pre-release is promoted: the publication
// keeps its date and only the flag moves. Every store keys a row by
// measurement, tags and time, so with the flag as a tag the promotion wrote a
// second row beside the first at the same instant, and counting publications
// counted the release twice. As a field the second sweep rewrites the row it
// wrote the first time.
func TestAPromotedReleaseIsStillOneRow(t *testing.T) {
	t.Parallel()
	identity := func(prerelease bool) string {
		f := newFixtureServer(t)
		f.file("/repos/octocat/hello-world", "repo.json")
		f.handle("/repos/octocat/hello-world/releases", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(repeat(t, "releases.json", "", 1, func(_ int, row map[string]any) {
				row["prerelease"] = prerelease
			}))
		})
		points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatal(err)
		}
		p := find(t, points, "gh_release_published", map[string]string{"tag": "v1.2.0"})
		if p.Fields["prerelease"] != prerelease {
			t.Errorf("prerelease = %v, want %v", p.Fields["prerelease"], prerelease)
		}
		return fmt.Sprintf("%s %v %s", p.Measurement, p.Tags, p.Time)
	}
	if before, after := identity(true), identity(false); before != after {
		t.Errorf("promoting the release moved its row:\n before %s\n after  %s", before, after)
	}
}

// TestADraftReleaseHasNoPublicationAndNoAge is the draft GitHub sends with
// published_at null. Measured from Go's zero time its age saturated, and every
// draft row held age_days = 106751 beside a real maximum of 271 on the account
// it was measured on. It is still a release on gh_release, tagged as a draft,
// and nothing about it is dated or aged.
func TestADraftReleaseHasNoPublicationAndNoAge(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world", "repo.json")
	f.file("/repos/octocat/hello-world/releases", "releases.json")
	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	draft := find(t, points, "gh_release", map[string]string{"tag": "v1.4.0"})
	if draft.Tags["draft"] != "true" || !draft.Time.Equal(testNow) {
		t.Errorf("draft = %v at %s, want the draft tag at the sweep", draft.Tags, draft.Time)
	}
	if age, ok := draft.Fields["age_days"]; ok {
		t.Errorf("the draft carries age_days = %v, and it has not been published", age)
	}
	for _, p := range byMeasurement(points)["gh_release_published"] {
		if p.Tags["tag"] == "v1.4.0" {
			t.Errorf("the draft wrote a publication dated %s", p.Time)
		}
	}
}

// TestAReleaseWithoutAPageWritesNoURL holds both release rows to the rule
// every url here obeys, absolute or absent. GitHub always sends html_url; a
// body without it wrote url="" on gh_release, which a table's Link column
// would have hung on the release and sent nowhere.
func TestAReleaseWithoutAPageWritesNoURL(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world", "repo.json")
	f.handle("/repos/octocat/hello-world/releases", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(repeat(t, "releases.json", "", 1, func(_ int, row map[string]any) {
			delete(row, "html_url")
		}))
	})
	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"gh_release", "gh_release_published"} {
		for _, p := range only(t, points, m) {
			if url, ok := p.Fields["url"]; ok {
				t.Errorf("%s %s carries url %q with no page to point at", m, p.Tags["tag"], url)
			}
		}
	}
}

// checkSecuritySettings reads the block GET /repos/{owner}/{repo} sends and
// GET /user/repos does not.
func checkSecuritySettings(t *testing.T, points []sink.Point) {
	t.Helper()
	settings := only(t, points, "gh_security_setting")
	if len(settings) != 7 {
		t.Fatalf("got %d security settings, want the five keys GitHub sends and the two endpoints", len(settings))
	}
	reporting := find(t, points, "gh_security_setting", map[string]string{"setting": "private_vulnerability_reporting"})
	if reporting.Tags["status"] != "enabled" || reporting.Fields["enabled"] != true {
		t.Errorf("private vulnerability reporting = %v %v", reporting.Tags, reporting.Fields)
	}
	immutable := find(t, points, "gh_security_setting", map[string]string{"setting": "immutable_releases"})
	if immutable.Tags["status"] != "disabled" || immutable.Fields["enabled"] != false || immutable.Fields["enforced_by_owner"] != false {
		t.Errorf("immutable releases = %v %v", immutable.Tags, immutable.Fields)
	}
	for _, p := range settings {
		if _, ok := p.Fields["enforced_by_owner"]; ok && p.Tags["setting"] != "immutable_releases" {
			t.Errorf("%s carries enforced_by_owner, which only the immutable releases row has", p.Tags["setting"])
		}
	}
	on := find(t, points, "gh_security_setting", map[string]string{"setting": "secret_scanning_push_protection"})
	if on.Tags["status"] != "enabled" || on.Fields["enabled"] != true {
		t.Errorf("push protection = %v %v", on.Tags, on.Fields)
	}
	if !on.Time.Equal(testNow) {
		t.Errorf("a security setting is current state and is stamped now, got %s", on.Time)
	}
	off := find(t, points, "gh_security_setting", map[string]string{"setting": "secret_scanning_validity_checks"})
	if off.Tags["status"] != "disabled" || off.Fields["enabled"] != false {
		t.Errorf("validity checks = %v %v", off.Tags, off.Fields)
	}
}

// checkReleaseAssetProvenance reads the half of each asset that says what the
// file is and who put it there.
func checkReleaseAssetProvenance(t *testing.T, points []sink.Point) {
	t.Helper()
	linux := find(t, points, "gh_release_asset", map[string]string{"asset": "ghchronicle_1.2.0_linux_amd64.tar.gz"})
	if linux.Fields["digest"] != "sha256:6d974306d539ea933a542913f5736ab490d43c46029665b9e83d5290e566f3b6" {
		t.Errorf("digest = %v", linux.Fields["digest"])
	}
	if linux.Fields["content_type"] != "application/gzip" || linux.Fields["uploader"] != "github-actions[bot]" {
		t.Errorf("asset provenance = %v", linux.Fields)
	}
	// The asset has its own clock: uploaded on 10 August against a sweep on
	// 8 September, which is not the age of the release it hangs off.
	if fieldInt(t, linux, "age_days") != 29 {
		t.Errorf("age_days = %v", linux.Fields["age_days"])
	}
	// Ten of the 1,260 assets on the account this was measured against
	// predate the digest and send an explicit null. The field is written
	// even so, empty, so the measurement keeps one field set.
	old := find(t, points, "gh_release_asset", map[string]string{"asset": "ghchronicle_1.2.0_darwin_arm64.tar.gz"})
	if !hasField(old, "digest") || old.Fields["digest"] != "" {
		t.Errorf("an asset with no digest = %v", old.Fields)
	}
	if old.Fields["uploader"] != "octocat" {
		t.Errorf("uploader = %v", old.Fields["uploader"])
	}
}

// TestRepoCoreFallsBackRatherThanEmittingAnEmptyTag pins that no tag of
// gh_repo can go out empty. InfluxDB's line protocol drops a tag whose value
// is empty, which would put those repositories in a second series of gh_repo
// that carries no language and no license tag at all.
func TestRepoCoreFallsBackRatherThanEmittingAnEmptyTag(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world", func(w http.ResponseWriter, _ *http.Request) {
		// A repository with no detected language and no license, which is
		// 18 and 9 of the 52 on the account this was measured against.
		_, _ = w.Write([]byte(`{"id":7,"full_name":"octocat/hello-world","default_branch":"main",` +
			`"language":null,"license":null,"created_at":"2026-01-01T00:00:00Z",` +
			`"updated_at":"2026-09-06T09:01:44Z","pushed_at":"2026-09-01T00:00:00Z"}`))
	})
	bare, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, bare)
	repo := only(t, bare, "gh_repo")[0]
	if repo.Tags["language"] != noneTag || repo.Tags["license"] != noneTag {
		t.Errorf("a repository with neither = %v", repo.Tags)
	}
	// Every date this measurement reports is a distance from now, so a body
	// that lost one would report the distance to the zero time rather than
	// nothing at all.
	if got := fieldInt(t, repo, "days_since_config_change"); got != 2 {
		t.Errorf("days_since_config_change = %v, want the distance to updated_at", got)
	}
}

// TestRepoCoreWritesNoCommunityLinkWithoutAnHTMLURL pins what a missing
// html_url does to the one field that exists to be clicked.
//
// gh_repo_community's url is html_url with /community appended, and appending
// to nothing used to produce "/community": a value no Link column can render
// as a url, whose data link is a relative path and resolves against the
// Grafana host rather than against GitHub. GitHub always sends html_url, so
// this is the guard rather than the case, and the guard is that the field is
// left off the point entirely.
func TestRepoCoreWritesNoCommunityLinkWithoutAnHTMLURL(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":7,"full_name":"octocat/hello-world","default_branch":"main",` +
			`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-09-06T09:01:44Z",` +
			`"pushed_at":"2026-09-01T00:00:00Z"}`))
	})
	f.file("/repos/octocat/hello-world/community/profile", "repo_community.json")

	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	community := only(t, points, "gh_repo_community")[0]
	if hasField(community, "url") {
		t.Errorf("url = %v, want no url field at all: a suffix on its own is a "+
			"relative path, not a link to GitHub", community.Fields["url"])
	}
	// The rest of the row still arrives, so the missing link costs the
	// measurement nothing else.
	if fieldInt(t, community, "health_percentage") != 100 {
		t.Errorf("health = %v", community.Fields["health_percentage"])
	}
}

// TestRepoCorePrivateRepositoryHasNoSecurityBlock pins the third state. GitHub
// omits security_and_analysis entirely on a private repository, which means
// the feature does not exist there. Reading that as `disabled` would repeat
// the confusion gh_security_feature already causes.
func TestRepoCorePrivateRepositoryHasNoSecurityBlock(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world", "repo_private.json")

	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	settings := only(t, points, "gh_security_setting")
	if len(settings) != 7 {
		t.Fatalf("got %d security settings, want all seven even where the block is absent", len(settings))
	}
	// GitHub serves private vulnerability reporting on a public repository
	// alone, so a private one is not asked.
	if n := len(f.calls("/repos/octocat/hello-world/private-vulnerability-reporting")); n != 0 {
		t.Errorf("private vulnerability reporting was asked %d times of a private repository", n)
	}
	for _, p := range settings {
		if p.Tags["status"] != "unavailable" || p.Fields["enabled"] != false {
			t.Errorf("%s = %v %v, want unavailable", p.Tags["setting"], p.Tags, p.Fields)
		}
	}
	repo := only(t, points, "gh_repo")[0]
	if repo.Tags["visibility"] != "private" {
		t.Errorf("visibility = %q", repo.Tags["visibility"])
	}
}

// TestUploaderOfHandlesANullObject covers the guard rather than faking a null
// uploader in a fixture: GitHub documents the field as nullable and every one
// of the 1,260 assets measured on this account carries an object.
func TestUploaderOfHandlesANullObject(t *testing.T) {
	t.Parallel()
	if got := uploaderOf(nil); got != "" {
		t.Errorf("uploaderOf(nil) = %q", got)
	}
	if got := uploaderOf(&releaseUploader{Login: "octocat"}); got != "octocat" {
		t.Errorf("uploaderOf = %q", got)
	}
}

func TestRepoCoreMissingRepositoryIsNotAnError(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	// No route: the repository answers 404, which is "nothing here".
	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("404 must be skipped: %v", err)
	}
	if len(points) != 0 {
		t.Errorf("got %d points for a missing repository", len(points))
	}
}

func TestRepoCoreSurvivesOptionalSurfacesBeingOff(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world", "repo.json")
	// Languages, community profile, topics and releases all 404: the
	// snapshot point must still be written.
	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	// The security block rides in the repository body, so it survives every
	// other surface being switched off.
	wantMeasurements(t, points, "gh_repo", "gh_security_setting")
	for _, m := range measurements(points) {
		if m != "gh_repo" && m != "gh_security_setting" {
			t.Errorf("got %s, want only the two that come from the repository body", m)
		}
	}
}

// TestRepoCoreAsksAForkForItsCommunityProfileOnceADay is issue #86. GitHub
// serves no community profile for a fork, and the 404 carries no ETag, so
// every pass paid in full to be told so again. Remembered, it is asked once a
// day, and nothing the family writes changes: the repository and its releases
// are still read on every pass, since they are what the rows come from.
func TestRepoCoreAsksAForkForItsCommunityProfileOnceADay(t *testing.T) {
	t.Parallel()
	const profile = "/repos/octocat/linguist/community/profile"
	fork := Repo{Owner: "octocat", Name: "linguist", FullName: "octocat/linguist", Fork: true}
	f := newFixtureServer(t)
	f.file("/repos/octocat/linguist", "repo_fork.json")
	f.status(profile, http.StatusNotFound, "Not Found")
	f.file("/repos/octocat/linguist/releases", "releases.json")

	clock := testNow
	rc := RepoCore{Refusals: &Refusals{For: 24 * time.Hour, now: func() time.Time { return clock }}}
	first, err := rc.Collect(ctx(t), f.Client, fork, testNow)
	if err != nil {
		t.Fatal(err)
	}
	second, err := rc.Collect(ctx(t), f.Client, fork, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls(profile)); n != 1 {
		t.Errorf("the community profile was asked %d times in two passes, want once: the refusal is remembered", n)
	}
	for _, path := range []string{"/repos/octocat/linguist", "/repos/octocat/linguist/releases"} {
		if n := len(f.calls(path)); n != 2 {
			t.Errorf("%s was asked %d times in two passes, want every pass", path, n)
		}
	}
	checkPoints(t, second)
	if !samePoints(first, second) {
		t.Errorf("a remembered refusal changed the points:\n%v\n%v", first, second)
	}
	wantMeasurements(t, second, "gh_repo", "gh_security_setting", "gh_release", "gh_release_asset", "gh_release_published")
	if got := byMeasurement(second)["gh_repo_community"]; len(got) != 0 {
		t.Errorf("a fork GitHub refused the profile of has a community row: %v", got)
	}
	if repo := only(t, second, "gh_repo")[0]; repo.Tags["fork"] != "true" {
		t.Errorf("gh_repo tagged %v, want the fork said", repo.Tags)
	}

	// A day later it is asked again, which is how a fork GitHub starts
	// answering for is noticed.
	clock = clock.Add(24 * time.Hour)
	if _, err = rc.Collect(ctx(t), f.Client, fork, testNow); err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls(profile)); n != 2 {
		t.Errorf("after a day the community profile was asked %d times in total, want 2", n)
	}
}

// TestSecuritySettingsReportingAndImmutable pins the two settings that are
// endpoints of their own: each answer's status, the refusal paid once a day,
// the 422 that is unavailable and not remembered, and a failure that writes
// no row for its setting, is returned, and leaves the rest of the repository
// read.
func TestSecuritySettingsReportingAndImmutable(t *testing.T) {
	t.Parallel()
	const (
		reporting = "/repos/octocat/hello-world/private-vulnerability-reporting"
		immutable = "/repos/octocat/hello-world/immutable-releases"
	)
	for _, tc := range []struct {
		name               string
		reporting          func(*fixtureServer)
		immutable          func(*fixtureServer)
		wantReporting      string
		wantImmutable      string
		wantErr            bool
		reportingRemembers bool
		immutableRemembers bool
	}{
		{
			name:          "enabled and disabled",
			reporting:     func(f *fixtureServer) { f.file(reporting, "private_vulnerability_reporting.json") },
			immutable:     func(f *fixtureServer) { f.file(immutable, "immutable_releases.json") },
			wantReporting: "enabled", wantImmutable: "disabled",
		},
		{
			// Measured on conda-forge/phonometry-feedstock, which the token
			// does not administer: immutable releases answer 404.
			name:          "a refusal is unavailable and asked once a day",
			reporting:     func(f *fixtureServer) { f.status(reporting, http.StatusNotFound, "Not Found") },
			immutable:     func(f *fixtureServer) { f.status(immutable, http.StatusNotFound, "Not Found") },
			wantReporting: "unavailable", wantImmutable: "unavailable",
			reportingRemembers: true, immutableRemembers: true,
		},
		{
			name: "a 422 is unavailable and not remembered",
			reporting: func(f *fixtureServer) {
				f.status(reporting, http.StatusUnprocessableEntity, "Repository must be public and not archived")
			},
			immutable:     func(f *fixtureServer) { f.file(immutable, "immutable_releases.json") },
			wantReporting: "unavailable", wantImmutable: "disabled",
		},
		{
			name:      "a failure writes no row for its setting",
			reporting: func(f *fixtureServer) { f.file(reporting, "private_vulnerability_reporting.json") },
			// A 4xx, which the client never asks again, so the count of
			// requests below is one a pass.
			immutable:     func(f *fixtureServer) { f.status(immutable, http.StatusBadRequest, "Bad Request") },
			wantReporting: "enabled", wantImmutable: "", wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.file("/repos/octocat/hello-world", "repo.json")
			f.file("/repos/octocat/hello-world/community/profile", "repo_community.json")
			f.file("/repos/octocat/hello-world/releases", "releases.json")
			tc.reporting(f)
			tc.immutable(f)
			rc := RepoCore{Refusals: &Refusals{For: 24 * time.Hour, now: func() time.Time { return testNow }}}
			var points []sink.Point
			for range 2 {
				var err error
				points, err = rc.Collect(ctx(t), f.Client, testRepo, testNow)
				if (err != nil) != tc.wantErr {
					t.Fatalf("err = %v, want an error %v", err, tc.wantErr)
				}
			}
			checkPoints(t, points)
			// The community profile and the releases are read whatever the
			// two settings answered.
			wantMeasurements(t, points, "gh_repo", "gh_repo_community", "gh_release", "gh_release_published", "gh_security_setting")
			wantSetting(t, points, "private_vulnerability_reporting", tc.wantReporting)
			wantSetting(t, points, "immutable_releases", tc.wantImmutable)
			wantAsked(t, f, reporting, tc.reportingRemembers)
			wantAsked(t, f, immutable, tc.immutableRemembers)
		})
	}
}

// settingOf is the gh_security_setting row of one setting, or nil.
func settingOf(points []sink.Point, name string) *sink.Point {
	for i := range points {
		if points[i].Measurement == "gh_security_setting" && points[i].Tags["setting"] == name {
			return &points[i]
		}
	}
	return nil
}

// wantSetting holds one setting's row to a status, or to having no row where
// want is empty, and enforced_by_owner to riding on an answered immutable
// releases row alone.
func wantSetting(t *testing.T, points []sink.Point, name, want string) {
	t.Helper()
	got := settingOf(points, name)
	switch {
	case want == "" && got != nil:
		t.Errorf("%s = %v after a failure, want no row rather than a false reading", name, got.Tags)
	case want != "" && got == nil:
		t.Errorf("%s has no row, want %s", name, want)
	case want != "" && (got.Tags["status"] != want || got.Fields["enabled"] != (want == "enabled")):
		t.Errorf("%s = %v %v, want %s", name, got.Tags, got.Fields, want)
	}
	if got == nil {
		return
	}
	_, has := got.Fields["enforced_by_owner"]
	if has != (name == "immutable_releases" && want != "unavailable") {
		t.Errorf("%s %s carries enforced_by_owner: %v", name, want, has)
	}
}

// wantAsked holds a path to being asked on both of two passes, or once where
// its refusal is remembered.
func wantAsked(t *testing.T, f *fixtureServer, path string, remembered bool) {
	t.Helper()
	want := 2
	if remembered {
		want = 1
	}
	if n := len(f.calls(path)); n != want {
		t.Errorf("%s asked %d times in two passes, want %d", path, n, want)
	}
}

// TestAnArchivedRepositoryIsNotAskedForPrivateReporting is the 422 measured on
// all 15 archived repositories of production on 2026-12-14, which carries no
// ETag: an archived repository is written unavailable without asking.
func TestAnArchivedRepositoryIsNotAskedForPrivateReporting(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id": 1, "html_url": "https://github.com/octocat/hello-world", "archived": true}`))
	})
	f.file("/repos/octocat/hello-world/immutable-releases", "immutable_releases.json")
	points, err := RepoCore{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("/repos/octocat/hello-world/private-vulnerability-reporting")); n != 0 {
		t.Errorf("an archived repository was asked %d times for private vulnerability reporting", n)
	}
	got := find(t, points, "gh_security_setting", map[string]string{"setting": "private_vulnerability_reporting"})
	if got.Tags["status"] != "unavailable" {
		t.Errorf("private vulnerability reporting of an archived repository = %v", got.Tags)
	}
}
