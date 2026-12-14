package collect

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// inventoryRoutes serves the four calls of one repository, from responses
// captured on 2026-09-10: the workflow policy of phonometry (write, and so
// able to approve a pull request) and the secrets and code scanning setup of
// jmrp.io.
func inventoryRoutes(f *fixtureServer) {
	f.file("/repos/octocat/hello-world/actions/permissions/workflow", "actions_permissions_workflow.json")
	f.file("/repos/octocat/hello-world/actions/secrets", "actions_secrets.json")
	f.file("/repos/octocat/hello-world/dependabot/secrets", "dependabot_secrets.json")
	f.file("/repos/octocat/hello-world/code-scanning/default-setup", "code_scanning_setup.json")
}

func TestRepoInventory(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_actions_policy", "gh_secret", "gh_code_scanning_setup")
	day := startOfDay(testNow)
	for _, p := range points {
		// All three are settings, not events. A re-run has to land on the row
		// it already wrote instead of adding a second one.
		if !p.Time.Equal(day) {
			t.Errorf("%s stamped %s, want the start of the UTC day %s", p.Measurement, p.Time, day)
		}
	}
	checkActionsPolicy(t, points)
	checkSecrets(t, points)
	checkCodeScanningConfigured(t, points)
}

func checkActionsPolicy(t *testing.T, points []sink.Point) {
	t.Helper()
	policy := only(t, points, "gh_actions_policy")
	if len(policy) != 1 {
		t.Fatalf("got %d policy rows, want one per repository", len(policy))
	}
	if policy[0].Tags["permissions"] != "write" {
		t.Errorf("permissions = %v", policy[0].Tags)
	}
	if policy[0].Fields["can_approve_pr"] != true || fieldInt(t, policy[0], "policies") != 1 {
		t.Errorf("policy fields = %v", policy[0].Fields)
	}
	if hasField(policy[0], "permissions") {
		t.Error("permissions is a tag and must not also be a field")
	}
}

// checkSecrets reads the age of a stored credential, which is the number the
// measurement exists for, and the kind tag that separates the two stores.
func checkSecrets(t *testing.T, points []sink.Point) {
	t.Helper()
	secrets := only(t, points, "gh_secret")
	if len(secrets) != 12 {
		t.Fatalf("got %d secrets, want 8 actions plus 4 dependabot", len(secrets))
	}
	// Every secret keeps its own row: the name is the identity, so two
	// secrets of the same repository must not collapse into one series.
	seen := map[string]bool{}
	for _, p := range secrets {
		key := p.Tags["kind"] + "/" + p.Tags["secret"]
		if seen[key] {
			t.Errorf("two rows share the series %q", key)
		}
		seen[key] = true
		if p.Tags["secret"] == "" {
			t.Error("the secret name is a tag and is never allowed to be empty")
		}
	}
	// SONAR_TOKEN exists in both stores with different dates, which is what
	// makes kind a tag rather than a field.
	act := find(t, points, "gh_secret", map[string]string{"kind": "actions", "secret": "SONAR_TOKEN"})
	created := time.Date(2025, 12, 19, 15, 4, 41, 0, time.UTC)
	if want := int(testNow.Sub(created).Hours() / 24); fieldInt(t, act, "age_days") != int64(want) {
		t.Errorf("age_days = %v, want %d", act.Fields["age_days"], want)
	}
	// None of jmrp.io's secrets has ever been rotated, so the two ages
	// agree here. TestRepoInventoryRotatedSecret covers the other case.
	if act.Fields["age_days"] != act.Fields["days_since_rotation"] {
		t.Errorf("an unrotated secret has one age: %v", act.Fields)
	}
	dep := find(t, points, "gh_secret", map[string]string{"kind": "dependabot", "secret": "SONAR_TOKEN"})
	if fieldInt(t, dep, "age_days") == fieldInt(t, act, "age_days") {
		t.Error("the two stores hold the same name with different dates")
	}
	if fieldInt(t, dep, "secrets") != 1 {
		t.Errorf("dependabot secret fields = %v", dep.Fields)
	}
}

func checkCodeScanningConfigured(t *testing.T, points []sink.Point) {
	t.Helper()
	setup := only(t, points, "gh_code_scanning_setup")
	if len(setup) != 1 {
		t.Fatalf("got %d setup rows, want one per repository", len(setup))
	}
	p := setup[0]
	if p.Tags["state"] != "configured" || p.Tags["query_suite"] != "default" || p.Tags["schedule"] != "weekly" {
		t.Errorf("setup tags = %v", p.Tags)
	}
	if fieldInt(t, p, "languages") != 5 {
		t.Errorf("languages = %v, want the five of the captured response", p.Fields["languages"])
	}
	changed := time.Date(2026, 7, 26, 2, 55, 11, 0, time.UTC)
	if want := int(testNow.Sub(changed).Hours() / 24); fieldInt(t, p, "days_since_change") != int64(want) {
		t.Errorf("days_since_change = %v, want %d", p.Fields["days_since_change"], want)
	}
}

// TestRepoInventoryRotatedSecret is why age_days and days_since_rotation are
// two fields rather than one. Measured on 2026-09-10: WINGET_TOKEN was created
// 64 days ago and replaced 14 days ago, and ADMIN_TOKEN 133 and 101. Keeping
// only created_at would report a credential as four times more stale than it
// is; keeping only updated_at would lose that it has been in place since April.
func TestRepoInventoryRotatedSecret(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.file("/repos/octocat/hello-world/actions/secrets", "actions_secrets_rotated.json")

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	rotated := find(t, points, "gh_secret", map[string]string{"kind": "actions", "secret": "WINGET_TOKEN"})
	created := time.Date(2026, 7, 8, 0, 20, 36, 0, time.UTC)
	changed := time.Date(2026, 8, 27, 12, 58, 11, 0, time.UTC)
	if want := int64(testNow.Sub(created).Hours() / 24); fieldInt(t, rotated, "age_days") != want {
		t.Errorf("age_days = %v, want %d from created_at", rotated.Fields["age_days"], want)
	}
	if want := int64(testNow.Sub(changed).Hours() / 24); fieldInt(t, rotated, "days_since_rotation") != want {
		t.Errorf("days_since_rotation = %v, want %d from updated_at", rotated.Fields["days_since_rotation"], want)
	}
	if fieldInt(t, rotated, "days_since_rotation") >= fieldInt(t, rotated, "age_days") {
		t.Error("a rotated secret is younger than it is old")
	}
	never := find(t, points, "gh_secret", map[string]string{"kind": "actions", "secret": "PYPI_TOKEN"})
	if never.Fields["age_days"] != never.Fields["days_since_rotation"] {
		t.Errorf("an untouched secret in the same list keeps one age: %v", never.Fields)
	}
}

// TestRepoInventoryNotConfigured is the trap of this collector: updated_at is
// null when the state is not-configured, and an age computed from a zero time
// reads as about twenty thousand days.
func TestRepoInventoryNotConfigured(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.file("/repos/octocat/hello-world/code-scanning/default-setup", "code_scanning_setup_not_configured.json")

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	p := only(t, points, "gh_code_scanning_setup")[0]
	if p.Tags["state"] != "not-configured" {
		t.Errorf("state = %v", p.Tags)
	}
	if hasField(p, "days_since_change") {
		t.Errorf("updated_at is null here, so there is no age to publish: %v", p.Fields)
	}
	// schedule is null too, and a tag written on some rows and not others
	// gives one measurement two shapes.
	if p.Tags["schedule"] != noneTag {
		t.Errorf("schedule = %q, want the fallback", p.Tags["schedule"])
	}
	// The languages of a not-configured repository are the ones GitHub
	// detected, not the ones anything analyzed. Still counted, because the
	// count is what gh_code_scanning_analysis is read against.
	if fieldInt(t, p, "languages") != 7 {
		t.Errorf("languages = %v", p.Fields["languages"])
	}
}

// TestRepoInventoryCodeScanningOff pins the state that 24 of the 52
// repositories of this account are in. A 403 here is an answer, not a failure,
// and writing no row would make those repositories look unswept.
func TestRepoInventoryCodeScanningOff(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.status("/repos/octocat/hello-world/code-scanning/default-setup", 403,
		"Code scanning is not enabled for this repository. Please enable code scanning in the repository settings.")

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("a 403 here is a state, not a failure: %v", err)
	}
	checkPoints(t, points)
	p := only(t, points, "gh_code_scanning_setup")[0]
	if p.Tags["state"] != "unavailable" {
		t.Errorf("state = %v", p.Tags)
	}
	// Every tag is written on every row, whatever the state, or the
	// measurement has two Graphite depths.
	for _, tag := range []string{"owner", "repo", "full_name", "state", "query_suite", "schedule"} {
		if p.Tags[tag] == "" {
			t.Errorf("tag %q is missing on an unavailable row: %v", tag, p.Tags)
		}
	}
	if hasField(p, "languages") || hasField(p, "days_since_change") {
		t.Errorf("there is no body to read these from: %v", p.Fields)
	}
	if fieldInt(t, p, "setups") != 1 {
		t.Errorf("an unavailable row still needs a field: %v", p.Fields)
	}
}

// TestRepoInventoryWithoutAdminAccess covers a repository the token only
// reads: all three surfaces need admin and answer 404.
func TestRepoInventoryWithoutAdminAccess(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("404 must be skipped: %v", err)
	}
	checkPoints(t, points)
	// The code scanning row survives as unavailable; the other two do not
	// exist at all, because there is nothing to say about them.
	if got := byMeasurement(points); len(got["gh_actions_policy"]) != 0 || len(got["gh_secret"]) != 0 {
		t.Errorf("got %v", measurements(points))
	}
	if only(t, points, "gh_code_scanning_setup")[0].Tags["state"] != "unavailable" {
		t.Error("a repository the token cannot read is unavailable, not configured")
	}
	if got := len(f.calls("/repos/octocat/hello-world/actions/secrets")); got != 1 {
		t.Errorf("%d calls to actions/secrets, want one per sweep", got)
	}
}

// TestRepoInventoryAsksBothSecretStores keeps the call count honest: this is
// the family's whole cost, four requests per repository per day.
func TestRepoInventoryAsksBothSecretStores(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	if _, err := (RepoInventory{}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/repos/octocat/hello-world/actions/permissions/workflow",
		"/repos/octocat/hello-world/actions/secrets",
		"/repos/octocat/hello-world/dependabot/secrets",
		"/repos/octocat/hello-world/code-scanning/default-setup",
	} {
		if got := len(f.calls(path)); got != 1 {
			t.Errorf("%d calls to %s, want exactly one", got, path)
		}
	}
	// The five sibling endpoints under /actions/permissions were measured
	// constant or 422 across the account, so none of them is asked for.
	if got := len(f.calls("/repos/octocat/hello-world/actions/permissions")); got != 0 {
		t.Errorf("%d calls to the constant endpoint", got)
	}
	if q := f.calls("/repos/octocat/hello-world/actions/secrets")[0].Query["per_page"]; q != "100" {
		t.Errorf("per_page = %q; a repository can hold more than the default page", q)
	}
}

// TestRepoInventorySpentBudgetIsNotAState is the other half of the 403 above,
// and the more dangerous half: GitHub answers a spent budget with the same
// status a switched-off feature does, and the headers are the only difference.
// Reading one as the other would file all 52 repositories as `unavailable` on
// the day the budget ran out, which is a lie that looks exactly like a fact.
func TestRepoInventorySpentBudgetIsNotAState(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.handle("/repos/octocat/hello-world/code-scanning/default-setup",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("x-ratelimit-remaining", "0")
			w.Header().Set("x-ratelimit-reset", strconv.FormatInt(testNow.Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for user ID 1."}`))
		})

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	// The type, not merely an error: this has to be the budget the runner
	// knows how to stop a family for, and not some other failure that happens
	// to arrive from the same handler.
	if _, ok := errors.AsType[*ghapi.RateLimitedError](err); !ok {
		t.Fatalf("a spent budget must be reported as one, got %T %v", err, err)
	}
	for _, p := range points {
		if p.Measurement == "gh_code_scanning_setup" {
			t.Errorf("a budget that ran out produced a setup row: %v", p.Tags)
		}
	}
}

// inventoryDay is when the environment and Pages fixtures were captured,
// 2026-12-14: every secret they hold is older than it, which testNow is not.
var inventoryDay = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// environmentRoutes serves three environments of one repository: the two of
// jmrplens/kleidos that hold one name, measured on 2026-12-14, and one whose
// name a path must escape.
func environmentRoutes(f *fixtureServer) {
	const envs = "/repos/octocat/hello-world/environments"
	f.file(envs, "environments_secrets_list.json")
	f.file(envs+"/kleidos-dev/secrets", "environment_secrets_kleidos_dev.json")
	f.file(envs+"/api-reference/secrets", "environment_secrets_api_reference.json")
	f.handle(envs+"/review/pr 7/secrets", func(w http.ResponseWriter, r *http.Request) {
		// Unescaped, the slash would make this two segments and the
		// route below it a different path.
		if got, want := r.URL.EscapedPath(), envs+"/review%2Fpr%207/secrets"; got != want {
			f.t.Errorf("the environment's secrets were asked at %s, want %s", got, want)
		}
		f.write(w, "environment_secrets_review.json")
	})
}

// TestRepoInventoryEnvironmentSecrets is why the environment is part of the
// secret's name: one repository holds CLOUDFLARE_API_TOKEN in two
// environments, created three days apart and one of them rotated, and as one
// name they would be one row.
func TestRepoInventoryEnvironmentSecrets(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	environmentRoutes(f)

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, inventoryDay)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	var env []sink.Point
	for _, p := range only(t, points, "gh_secret") {
		if p.Tags["kind"] == "environment" {
			env = append(env, p)
		}
	}
	if len(env) != 3 {
		t.Fatalf("got %d environment secrets, want one per environment and name: %v", len(env), env)
	}
	day := startOfDay(inventoryDay)
	dev := find(t, points, "gh_secret", map[string]string{"kind": "environment", "secret": "kleidos-dev:CLOUDFLARE_API_TOKEN"})
	ref := find(t, points, "gh_secret", map[string]string{"kind": "environment", "secret": "api-reference:CLOUDFLARE_API_TOKEN"})
	find(t, points, "gh_secret", map[string]string{"kind": "environment", "secret": "review/pr 7:PREVIEW_TOKEN"})
	for _, p := range []sink.Point{dev, ref} {
		if !p.Time.Equal(day) {
			t.Errorf("%s stamped %s, want the start of the UTC day", p.Tags["secret"], p.Time)
		}
		if fieldInt(t, p, "secrets") != 1 {
			t.Errorf("%s: secrets = %v", p.Tags["secret"], p.Fields["secrets"])
		}
		if _, tagged := p.Tags["environment"]; tagged {
			t.Error("an environment tag would change every gh_secret row's identity")
		}
	}
	if dev.Fields["environment"] != "kleidos-dev" || ref.Fields["environment"] != "api-reference" {
		t.Errorf("environment fields = %v and %v", dev.Fields["environment"], ref.Fields["environment"])
	}
	created := time.Date(2026, 11, 26, 10, 58, 17, 0, time.UTC)
	rotated := time.Date(2026, 11, 26, 11, 3, 34, 0, time.UTC)
	if want := int64(inventoryDay.Sub(created).Hours() / 24); fieldInt(t, ref, "age_days") != want {
		t.Errorf("age_days = %v, want %d", ref.Fields["age_days"], want)
	}
	if want := int64(inventoryDay.Sub(rotated).Hours() / 24); fieldInt(t, ref, "days_since_rotation") != want {
		t.Errorf("days_since_rotation = %v, want %d", ref.Fields["days_since_rotation"], want)
	}
	// The repository's own secrets carry no environment field.
	if act := find(t, points, "gh_secret", map[string]string{"kind": "actions", "secret": "SONAR_TOKEN"}); hasField(act, "environment") {
		t.Errorf("a repository secret carries environment = %v", act.Fields["environment"])
	}
}

// TestRepoInventoryEnvironmentListRefused keeps the repository's own secrets
// when the environment list is refused, and asks no environment's secrets.
func TestRepoInventoryEnvironmentListRefused(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	environmentRoutes(f)
	f.status("/repos/octocat/hello-world/environments", http.StatusNotFound, "Not Found")

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, inventoryDay)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(only(t, points, "gh_secret")); got != 12 {
		t.Errorf("got %d secrets, want the repository's 12", got)
	}
	if calls := f.calls("/repos/octocat/hello-world/environments/kleidos-dev/secrets"); len(calls) != 0 {
		t.Errorf("an environment of a refused list was asked %d times", len(calls))
	}
	// A failure that is not a refusal is reported, with the rows read
	// before it.
	f = newFixtureServer(t)
	inventoryRoutes(f)
	environmentRoutes(f)
	reposFail(f, "/repos/octocat/hello-world/environments/api-reference/secrets")
	points, err = RepoInventory{}.Collect(ctx(t), f.Client, testRepo, inventoryDay)
	if err == nil {
		t.Fatal("a 500 on an environment's secrets was not reported")
	}
	find(t, points, "gh_secret", map[string]string{"kind": "environment", "secret": "kleidos-dev:CLOUDFLARE_API_TOKEN"})
}

// TestRepoInventoryPages reads the account site of jmrplens.github.io and a
// project site under it, as GitHub answered both on 2026-12-14.
func TestRepoInventoryPages(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.file("/repos/octocat/hello-world/pages", "pages.json")
	repo := testRepo
	repo.HasPages = true

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, repo, inventoryDay)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	sites := only(t, points, "gh_pages")
	if len(sites) != 1 {
		t.Fatalf("got %d Pages rows, want one per repository", len(sites))
	}
	p := sites[0]
	if len(p.Tags) != 3 || p.Tags["full_name"] != "octocat/hello-world" || p.Tags["owner"] != "octocat" || p.Tags["repo"] != "hello-world" {
		t.Errorf("tags = %v, want the repository's three and nothing else", p.Tags)
	}
	if !p.Time.Equal(startOfDay(inventoryDay)) {
		t.Errorf("stamped %s, want the start of the UTC day", p.Time)
	}
	want := map[string]any{
		"pages": 1, "status": "built", "cname": "docs.jmrp.io", "build_type": "workflow",
		"https_enforced": true, "public": true, "protected_domain": "verified",
		"cert_state": "bad_authz", "cert_domain": "docs.jmrp.io", "url": "https://docs.jmrp.io/",
		"domain": "docs.jmrp.io",
		// 2027-01-12 is 29 days from 2026-12-14, whatever the hour.
		"cert_days_left": 29,
	}
	for k, v := range want {
		if p.Fields[k] != v {
			t.Errorf("%s = %#v, want %#v", k, p.Fields[k], v)
		}
	}
	if len(p.Fields) != len(want) {
		t.Errorf("fields = %v, want exactly %d", p.Fields, len(want))
	}
}

// TestRepoInventoryProjectSite is a site with no status, no domain of its own
// and HTTPS not enforced, whose certificate is the account site's.
func TestRepoInventoryProjectSite(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.file("/repos/octocat/hello-world/pages", "pages_project.json")
	repo := testRepo
	repo.HasPages = true

	points, err := RepoInventory{}.Collect(ctx(t), f.Client, repo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	p := only(t, points, "gh_pages")[0]
	for _, absent := range []string{"status", "cname", "protected_domain"} {
		if hasField(p, absent) {
			t.Errorf("%s = %v, which GitHub sent as null", absent, p.Fields[absent])
		}
	}
	if p.Fields["https_enforced"] != false || p.Fields["url"] != "http://docs.jmrp.io/arcane-mcp/" ||
		p.Fields["domain"] != "docs.jmrp.io" || p.Fields["cert_domain"] != "docs.jmrp.io" {
		t.Errorf("fields = %v", p.Fields)
	}
	expires := time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)
	if want := int64(expires.Sub(startOfDay(testNow)).Hours() / 24); fieldInt(t, p, "cert_days_left") != want {
		t.Errorf("cert_days_left = %v, want %d", p.Fields["cert_days_left"], want)
	}

	// A site under github.io, served on GitHub's own certificate, answers
	// with no certificate at all (octocat/octocat.github.io, 2026-12-14):
	// it says so, and has no expiry to count to.
	f.handle("/repos/octocat/hello-world/pages", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":null,"cname":null,"html_url":"https://octocat.github.io/hello-world/",` +
			`"build_type":"legacy","public":true,"https_certificate":null,"https_enforced":false}`))
	})
	f.Client = ghapi.New("test-token", 0)
	f.Client.SetBaseURL(f.srv.URL)
	points, err = RepoInventory{}.Collect(ctx(t), f.Client, repo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	p = only(t, points, "gh_pages")[0]
	if p.Fields["cert_state"] != "(none)" || hasField(p, "cert_days_left") || hasField(p, "cert_domain") ||
		p.Fields["domain"] != "octocat.github.io" || p.Fields["build_type"] != "legacy" {
		t.Errorf("a site without a certificate wrote %v", p.Fields)
	}
}

// TestRepoInventoryAsksPagesOnlyWhereThereIsASite holds the cost: a
// repository whose listing names no site is never asked about one, and a site
// switched off since the listing was read writes nothing.
func TestRepoInventoryAsksPagesOnlyWhereThereIsASite(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	f.file("/repos/octocat/hello-world/pages", "pages.json")
	points, err := RepoInventory{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if calls := f.calls("/repos/octocat/hello-world/pages"); len(calls) != 0 {
		t.Errorf("a repository without a site was asked about it %d times", len(calls))
	}
	if sites := pagesRows(points); len(sites) != 0 {
		t.Errorf("got %d Pages rows for a repository without a site", len(sites))
	}

	f = newFixtureServer(t)
	inventoryRoutes(f)
	f.status("/repos/octocat/hello-world/pages", http.StatusNotFound, "Not Found")
	repo := testRepo
	repo.HasPages = true
	refusals := &Refusals{}
	points, err = RepoInventory{Refusals: refusals}.Collect(ctx(t), f.Client, repo, testNow)
	if err != nil {
		t.Fatalf("a 404 on the site stopped the inventory: %v", err)
	}
	if sites := pagesRows(points); len(sites) != 0 {
		t.Errorf("a site switched off wrote %v", sites)
	}
	if _, err := (RepoInventory{Refusals: refusals}).Collect(ctx(t), f.Client, repo, testNow); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls("/repos/octocat/hello-world/pages"); len(calls) != 1 {
		t.Errorf("a refused site was asked %d times in one day, want once", len(calls))
	}
}

// pagesRows is the gh_pages rows of a pass, which may be none.
func pagesRows(points []sink.Point) []sink.Point {
	var out []sink.Point
	for _, p := range points {
		if p.Measurement == "gh_pages" {
			out = append(out, p)
		}
	}
	return out
}
