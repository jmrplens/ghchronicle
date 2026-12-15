package collect

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

func TestProfile(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/user/packages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("package_type") == "container" {
			f.write(w, "packages_container.json")
			return
		}
		_, _ = w.Write([]byte("[]"))
	})
	f.file("/user/packages/container/ghchronicle", "package_element.json")
	f.file("/user/packages/container/ghchronicle/versions", "package_versions.json")
	f.file("/gists", "gists.json")
	f.file("/users/octocat/social_accounts", "social_accounts.json")
	// The profile document, blog null: octocat names no homepage.
	f.file("/users/octocat", "user_profile.json")

	points, err := Profile{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_package", "gh_package_version", "gh_gist", "gh_social_account")

	// Every package type is asked for; GraphQL cannot be trusted to count them.
	if n := len(f.calls("/user/packages")); n != 6 {
		t.Errorf("asked for %d package types, want 6", n)
	}
	checkContainerPackage(t, points)

	gist := only(t, points, "gh_gist")[0]
	if gist.Tags["gist"] != "aa5a315d61ae9438b18d" || gist.Tags["public"] != "true" {
		t.Errorf("gist tags = %v", gist.Tags)
	}
	if fieldInt(t, gist, "files") != 2 || fieldInt(t, gist, "size_bytes") != 206 || fieldInt(t, gist, "comments") != 2 {
		t.Errorf("gist fields = %v", gist.Fields)
	}
	if !gist.Time.Equal(testNow) {
		t.Errorf("a gist is inventory and is stamped now, got %s", gist.Time)
	}

	social := only(t, points, "gh_social_account")
	if len(social) != 2 {
		t.Fatalf("got %d social accounts", len(social))
	}
	m := find(t, points, "gh_social_account", map[string]string{"provider": "mastodon"})
	if m.Fields["url"] != "https://mastodon.social/@octocat" {
		t.Errorf("social url = %v", m.Fields["url"])
	}
}

// TestProfileListsTheHomepageAsASocialAccount pins the row the social
// listing cannot supply. Both fixtures were recorded from the live API on
// 2026-09-12: /users/jmrplens/social_accounts answers three accounts and
// /users/jmrplens answers blog https://jmrp.io/, which the profile page shows
// above them as the website.
func TestProfileListsTheHomepageAsASocialAccount(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/jmrplens/social_accounts", "social_accounts_jmrplens.json")
	f.file("/users/jmrplens", "user_profile_website.json")
	f.handle("/user/packages", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) })
	f.handle("/gists", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) })

	points, err := Profile{Login: "jmrplens"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if got := len(only(t, points, "gh_social_account")); got != 4 {
		t.Fatalf("got %d social accounts, want mastodon, linkedin, bluesky and the website", got)
	}
	site := find(t, points, "gh_social_account", map[string]string{"user": "jmrplens", "provider": "website"})
	if site.Fields["url"] != "https://jmrp.io/" || site.Fields["present"] != 1 {
		t.Errorf("website row = %v", site.Fields)
	}
	if !site.Time.Equal(testNow) {
		t.Errorf("the website is a current state and is stamped now, got %s", site.Time)
	}
}

// The blog field is free text. A bare host gets a scheme, as the profile
// page gives it one when it links it, and anything that is still not an
// absolute url is no row at all.
func TestWebsiteURLIsAbsoluteOrAbsent(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://jmrp.io/": "https://jmrp.io/",
		"jmrp.io":          "https://jmrp.io",
		" http://a.b ":     "http://a.b",
		"":                 "",
		"   ":              "",
		"not a url":        "",
	} {
		if got := websiteURL(in); got != want {
			t.Errorf("websiteURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// checkContainerPackage reads the one container package and its tagged
// version, the attestation manifest left out: one row for the version tagged
// both 1.2.0 and latest, with every tag it carries.
func checkContainerPackage(t *testing.T, points []sink.Point) {
	t.Helper()
	pkg := only(t, points, "gh_package")[0]
	if pkg.Tags["package"] != "ghchronicle" || pkg.Tags["type"] != "container" ||
		pkg.Tags["visibility"] != "public" || pkg.Tags["full_name"] != "octocat/hello-world" ||
		pkg.Tags["owner"] != "octocat" || pkg.Tags["repo"] != "hello-world" {
		t.Errorf("package tags = %v", pkg.Tags)
	}
	// The listing carries no version_count at all, so the total is the one the
	// package element declares, not the versions the walk happened to see.
	// tagged_versions counts the one version that carries a tag a person can
	// name, not its two tags and not the attestation manifest.
	if fieldInt(t, pkg, "versions") != 105 || fieldInt(t, pkg, "tagged_versions") != 1 {
		t.Errorf("package fields = %v", pkg.Fields)
	}
	if !pkg.Time.Equal(testNow) {
		t.Errorf("a package is inventory and is stamped now, got %s", pkg.Time)
	}
	versions := only(t, points, "gh_package_version")
	if len(versions) != 1 {
		t.Fatalf("got %d version points, want one for the tagged version and none for the untagged digest", len(versions))
	}
	v := versions[0]
	if got := slices.Sorted(maps.Keys(v.Tags)); !slices.Equal(got, []string{"full_name", "owner", "package", "repo", "type", "user"}) {
		t.Errorf("version tags %v: neither a container tag nor the visibility may key the row", got)
	}
	// The OCI referrers fallback tag is a new value on every build and names
	// no release.
	if v.Fields["version_tags"] != "1.2.0,latest" || fieldInt(t, v, "tag_count") != 2 ||
		v.Fields["package_visibility"] != "public" || v.Fields["published"] != 1 {
		t.Errorf("version fields = %v", v.Fields)
	}
	if want := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC); !v.Time.Equal(want) {
		t.Errorf("version stamped %s, want created_at %s", v.Time, want)
	}
	if v.Fields["digest"] != "sha256:0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0" {
		t.Errorf("digest = %v", v.Fields["digest"])
	}
}

func TestProfilePackageCountFallsBackToTheWalk(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/user/packages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("package_type") == "container" {
			f.write(w, "packages_container.json")
			return
		}
		_, _ = w.Write([]byte("[]"))
	})
	f.file("/user/packages/container/ghchronicle/versions", "package_versions.json")
	// The element 404s, as it does for a token without the packages scope.
	points, err := Profile{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("a missing package element is not a failure: %v", err)
	}
	checkPoints(t, points)
	pkg := only(t, points, "gh_package")[0]
	// Three versions were walked, one of them an attestation manifest: the
	// fallback is the number of versions seen, the same thing the element
	// would have declared, not the number of releases.
	if fieldInt(t, pkg, "versions") != 3 {
		t.Errorf("versions = %v, want the walked count when the element says nothing", pkg.Fields["versions"])
	}
}

func TestProfileWithNothing(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	// Everything 404s: a token without the packages scope, no gists.
	points, err := Profile{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("404 everywhere is not a failure: %v", err)
	}
	if len(points) != 0 {
		t.Errorf("got %d points", len(points))
	}
}

// TestAnOrganizationsPackagesAreItsOwn: an organization's packages are read
// under /orgs/{org}/packages, its element and versions under the same
// prefix, and written with `user` naming the organization, so an account
// package and an organization package of one name and type, attached to no
// repository, are two rows and not one.
func TestAnOrganizationsPackagesAreItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	unattached := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("package_type") != "container" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte(`[{"name":"ghchronicle","package_type":"container","visibility":"public",` +
			`"created_at":"2026-05-28T10:00:00Z","updated_at":"2026-09-01T10:00:00Z","repository":null}]`))
	}
	f.handle("/user/packages", unattached)
	f.handle("/orgs/octo-org/packages", unattached)
	f.file("/user/packages/container/ghchronicle/versions", "package_versions.json")
	f.file("/orgs/octo-org/packages/container/ghchronicle/versions", "package_versions.json")
	f.file("/orgs/octo-org/packages/container/ghchronicle", "package_element.json")

	points, err := Profile{Login: "octocat", Orgs: []string{"octo-org"}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if n := len(f.calls("/orgs/octo-org/packages")); n != 6 {
		t.Errorf("asked the organization for %d package types, want 6", n)
	}
	pkgs := only(t, points, "gh_package")
	if len(pkgs) != 2 {
		t.Fatalf("got %d gh_package rows, want the account's and the organization's", len(pkgs))
	}
	mine := find(t, points, "gh_package", map[string]string{"user": "octocat"})
	theirs := find(t, points, "gh_package", map[string]string{"user": "octo-org"})
	if theirs.Tags["full_name"] != noneTag || theirs.Tags["package"] != mine.Tags["package"] {
		t.Errorf("organization package tags = %v beside %v", theirs.Tags, mine.Tags)
	}
	// The element answers only under the organization's prefix: its count
	// is the organization's, and the account's falls back to the walk.
	if fieldInt(t, theirs, "versions") != 105 || fieldInt(t, mine, "versions") != 3 {
		t.Errorf("versions %v and %v, want 105 from the organization's element and 3 walked for the account's",
			theirs.Fields["versions"], mine.Fields["versions"])
	}
	versions := 0
	for _, v := range only(t, points, "gh_package_version") {
		if v.Tags["user"] == "octo-org" {
			versions++
		}
	}
	if versions != 1 {
		t.Errorf("got %d tagged versions of the organization's package, want 1", versions)
	}
}

// TestSSHSigningKeysAreAKind: the signing keys are gh_key rows of kind
// ssh_signing beside the authentication keys of the same title, with the
// fields GitHub serves for them and never the key; a 404, a token without
// read:ssh_signing_key, costs those rows alone.
func TestSSHSigningKeysAreAKind(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/user/keys", "user_keys.json")
	f.file("/user/ssh_signing_keys", "user_ssh_signing_keys.json")
	points, err := Keys{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	signing := find(t, points, "gh_key", map[string]string{"key": "nginx", "kind": "ssh_signing"})
	auth := find(t, points, "gh_key", map[string]string{"key": "nginx", "kind": "ssh"})
	if fieldInt(t, signing, "age_days") != 103 || fieldInt(t, signing, "keys") != 1 ||
		signing.Fields["url"] != auth.Fields["url"] {
		t.Errorf("signing key fields = %v", signing.Fields)
	}
	for _, absent := range []string{"days_since_use", "never_used", "verified"} {
		if hasField(signing, absent) {
			t.Errorf("a signing key carries %s, which GitHub does not serve for one", absent)
		}
	}
	if !signing.Time.Equal(auth.Time) {
		t.Errorf("signing key stamped %s, want the day %s like every key", signing.Time, auth.Time)
	}
	for _, p := range points {
		for _, v := range p.Fields {
			if s, ok := v.(string); ok && strings.Contains(s, "PRIVATEKEYMATERIAL") {
				t.Errorf("the key itself was written: %v", p.Fields)
			}
		}
	}

	f = newFixtureServer(t)
	f.file("/user/keys", "user_keys.json")
	f.status("/user/ssh_signing_keys", http.StatusForbidden, "Must have admin rights")
	points, err = Keys{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil || len(points) != 2 {
		t.Errorf("signing keys refused: %d rows, err %v, want the two SSH keys alone", len(points), err)
	}
}
