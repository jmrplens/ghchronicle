package collect

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// orgFixture answers two organizations: acme, which the token owns and where
// every part answers, and guild, where it is a member and refused what an
// owner alone may read, with the codes conda-forge answered on 2026-11-21 and,
// for the apps' details, the policy and the Dependabot secrets, on 2026-12-14.
func orgFixture(t *testing.T) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.handle("/orgs/acme", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"acme","html_url":"https://github.com/acme","public_repos":4,` +
			`"total_private_repos":4,"followers":1,"two_factor_requirement_enabled":true,` +
			`"plan":{"name":"free","seats":0,"filled_seats":1}}`))
	})
	f.handle("/orgs/guild", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"guild","html_url":"https://github.com/guild","public_repos":30214,` +
			`"followers":9,"plan":{"name":"team","seats":0,"filled_seats":0}}`))
	})
	list := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			size := n
			if n > 100 {
				size = 100
				if page == "2" {
					size = n - 100
				}
			}
			_, _ = w.Write([]byte("[" + strings.TrimSuffix(strings.Repeat("{},", size), ",") + "]"))
		}
	}
	total := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"total_count":%d}`, n)
		}
	}
	refuse := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"message":"refused"}`))
		}
	}
	// members answers role=admin with one and the whole list with 130, two
	// pages, so the walk past a full page is exercised.
	f.handle("/orgs/acme/members", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("role") == "admin" {
			list(1)(w, r)
			return
		}
		list(130)(w, r)
	})
	for path, h := range map[string]http.HandlerFunc{
		"/orgs/acme/teams": list(2), "/orgs/acme/outside_collaborators": list(0),
		"/orgs/acme/invitations": list(1), "/orgs/acme/projectsV2": list(0),
		"/orgs/acme/properties/schema": list(0), "/orgs/acme/hooks": list(0),
		"/orgs/acme/actions/runners": total(0), "/orgs/acme/actions/variables": total(2),
		"/orgs/guild/members": list(30), "/orgs/guild/teams": list(30),
		"/orgs/guild/projectsV2": list(2), "/orgs/guild/properties/schema": list(0),
		"/orgs/guild/outside_collaborators": refuse(403), "/orgs/guild/invitations": refuse(403),
		"/orgs/guild/actions/runners": refuse(403), "/orgs/guild/actions/secrets": refuse(403),
		"/orgs/guild/actions/variables": refuse(403), "/orgs/guild/actions/cache/usage": refuse(403),
		"/orgs/guild/hooks": refuse(404), "/orgs/guild/installations": refuse(404),
		"/orgs/guild/copilot/billing":     refuse(404),
		"/orgs/guild/actions/permissions": refuse(403), "/orgs/guild/actions/permissions/workflow": refuse(403),
		"/orgs/guild/actions/permissions/artifact-and-log-retention":      refuse(403),
		"/orgs/guild/actions/permissions/fork-pr-contributor-approval":    refuse(403),
		"/orgs/guild/actions/permissions/fork-pr-workflows-private-repos": refuse(403),
		"/orgs/guild/code-security/configurations/defaults":               refuse(403),
		"/orgs/guild/dependabot/repository-access":                        refuse(404),
		"/orgs/guild/settings/immutable-releases":                         refuse(404),
		"/orgs/guild/dependabot/secrets":                                  refuse(403),
	} {
		f.handle(path, h)
	}
	f.handle("/orgs/acme/copilot/billing", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"plan_type":"business","seat_breakdown":{"total":2,"active_this_cycle":1}}`))
	})
	f.handle("/orgs/acme/actions/cache/usage", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"total_active_caches_count":5,"total_active_caches_size_in_bytes":1048576}`))
	})
	acmeParts(f)
	return f
}

// acmeParts answers the apps, the policy and the secrets of acme, in the
// shapes kleidos-dev answered on 2026-12-14: dates sent with an offset, the
// allowed actions selected, one default security configuration.
func acmeParts(f *fixtureServer) {
	answer := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
	}
	for path, body := range map[string]string{
		"/orgs/acme/installations": `{"total_count":2,"installations":[` +
			`{"id":184747537,"app_id":867647,"app_slug":"greptile-apps","repository_selection":"selected",` +
			`"permissions":{"contents":"read","pull_requests":"write","checks":"write","metadata":"read",` +
			`"administration":"admin"},"events":["pull_request","push"],` +
			`"created_at":"2026-08-22T19:27:20.000+01:00","updated_at":"2026-09-01T10:00:00.000+01:00",` +
			`"suspended_at":null,"html_url":"https://github.com/organizations/acme/settings/installations/184747537"},` +
			`{"id":189050968,"app_id":4039358,"app_slug":"synchub-to","repository_selection":"all",` +
			`"permissions":{"metadata":"read","issues":"read"},"events":[],` +
			`"created_at":"2026-09-04T16:07:12.000+01:00","updated_at":"2026-09-04T16:07:13.000+01:00",` +
			`"suspended_at":"2026-09-05T00:00:00Z","html_url":"https://github.com/organizations/acme/settings/installations/189050968"}]}`,
		"/orgs/acme/actions/secrets": `{"total_count":3,"secrets":[` +
			`{"name":"DENY_EXTRA","created_at":"2026-08-19T14:25:25Z","updated_at":"2026-08-19T14:25:25Z","visibility":"all"},` +
			`{"name":"NPM_TOKEN","created_at":"2026-01-02T00:00:00Z","updated_at":"2026-09-01T12:00:00Z","visibility":"selected"},` +
			`{"name":"SONAR_TOKEN","created_at":"2026-03-10T08:00:00Z","updated_at":"2026-03-10T08:00:00Z","visibility":"private"}]}`,
		"/orgs/acme/dependabot/secrets": `{"total_count":1,"secrets":[` +
			`{"name":"REGISTRY_TOKEN","created_at":"2026-07-01T00:00:00Z","updated_at":"2026-07-01T00:00:00Z","visibility":"all"}]}`,
		"/orgs/acme/actions/permissions": `{"enabled_repositories":"all","allowed_actions":"selected",` +
			`"selected_actions_url":"https://api.github.com/organizations/1/actions/permissions/selected-actions",` +
			`"sha_pinning_required":false}`,
		"/orgs/acme/actions/permissions/selected-actions": `{"github_owned_allowed":true,"patterns_allowed":["acme/*"],` +
			`"verified_allowed":false}`,
		"/orgs/acme/actions/permissions/workflow":                     `{"default_workflow_permissions":"read","can_approve_pull_request_reviews":false}`,
		"/orgs/acme/actions/permissions/artifact-and-log-retention":   `{"days":90,"maximum_allowed_days":400}`,
		"/orgs/acme/actions/permissions/fork-pr-contributor-approval": `{"approval_policy":"all_external_contributors"}`,
		"/orgs/acme/actions/permissions/fork-pr-workflows-private-repos": `{"run_workflows_from_fork_pull_requests":true,` +
			`"send_write_tokens_to_workflows":false,"send_secrets_and_variables":false,"require_approval_for_fork_pr_workflows":true}`,
		"/orgs/acme/code-security/configurations/defaults": `[{"default_for_new_repos":"all","configuration":` +
			`{"id":17,"target_type":"global","name":"GitHub recommended","enforcement":"unenforced"}}]`,
		"/orgs/acme/dependabot/repository-access":    `{"accessible_repositories":[{"id":1},{"id":2}],"default_level":"public"}`,
		"/orgs/acme/settings/immutable-releases":     `{"enforced_repositories":"none"}`,
		"/user/installations/184747537/repositories": `{"total_count":3,"repositories":[{"id":1}]}`,
		"/user/installations/189050968/repositories": `{"total_count":12,"repositories":[{"id":1}]}`,
	} {
		f.handle(path, answer(body))
	}
}

// TestAnOrganizationIsReadWhole: an owner's organization writes every count,
// and a member's leaves out what it was refused rather than writing a zero
// that would read as none.
func TestAnOrganizationIsReadWhole(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	points, err := Orgs{Orgs: []string{"acme", "guild"}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if n := len(only(t, points, "gh_org")); n != 2 {
		t.Fatalf("got %d gh_org rows, want one per organization", n)
	}
	acme := find(t, points, "gh_org", map[string]string{"org": "acme"})
	if !acme.Time.Equal(testNow) {
		t.Errorf("stamped %s, want now: an organization is a current state", acme.Time)
	}
	for field, want := range map[string]int64{
		"members": 130, "admins": 1, "teams": 2, "outside_collaborators": 0,
		"pending_invitations": 1, "projects": 0, "hooks": 0, "installations": 2,
		"runners": 0, "secrets": 3, "variables": 2, "copilot_seats": 2, "copilot_active": 1,
		"public_repos": 4, "private_repos": 4, "followers": 1, "two_factor_required": 1,
		"actions_caches": 5, "actions_cache_bytes": 1048576,
	} {
		if got := fieldInt(t, acme, field); got != want {
			t.Errorf("acme %s = %d, want %d", field, got, want)
		}
	}
	if acme.Fields["plan"] != "free" || acme.Fields["url"] != "https://github.com/acme" {
		t.Errorf("acme plan %v url %v", acme.Fields["plan"], acme.Fields["url"])
	}
	guild := find(t, points, "gh_org", map[string]string{"org": "guild"})
	if fieldInt(t, guild, "members") != 30 || fieldInt(t, guild, "teams") != 30 {
		t.Errorf("guild = %v, want what a member may read", guild.Fields)
	}
	for _, refused := range []string{
		"outside_collaborators", "pending_invitations", "runners", "secrets", "variables",
		"hooks", "installations", "copilot_seats", "copilot_active", "actions_caches",
		"private_repos", "two_factor_required",
	} {
		if v, ok := guild.Fields[refused]; ok {
			t.Errorf("guild writes %s = %v, a part it was refused", refused, v)
		}
	}
	for _, m := range []string{"gh_org_installation", "gh_org_app", "gh_org_policy", "gh_org_secret"} {
		for _, p := range only(t, points, m) {
			if p.Tags["org"] != "acme" {
				t.Errorf("%s has a row of %s, which refused every part it comes from", m, p.Tags["org"])
			}
		}
	}
	checkOrgApps(t, points)
	checkOrgSecrets(t, points)
	checkOrgPolicy(t, points)
}

// checkOrgApps holds acme's two installations to what GitHub answered.
func checkOrgApps(t *testing.T, points []sink.Point) {
	t.Helper()
	if n := len(only(t, points, "gh_org_installation")); n != 2 {
		t.Fatalf("%d gh_org_installation rows, want one per installation", n)
	}
	in := find(t, points, "gh_org_installation", map[string]string{"org": "acme", "installation": "184747537"})
	// 19:27:20 at +01:00 is 18:27:20 in UTC.
	if want := time.Date(2026, 8, 22, 18, 27, 20, 0, time.UTC); !in.Time.Equal(want) || in.Time.Location() != time.UTC {
		t.Errorf("installation dated %s, want %s: the moment it was made, in UTC", in.Time, want)
	}
	if in.Fields["app"] != "greptile-apps" || fieldInt(t, in, "app_id") != 867647 || fieldInt(t, in, "installed") != 1 ||
		in.Fields["url"] != "https://github.com/organizations/acme/settings/installations/184747537" {
		t.Errorf("installation fields %v", in.Fields)
	}
	day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	app := find(t, points, "gh_org_app", map[string]string{"org": "acme", "app": "greptile-apps"})
	if !app.Time.Equal(day) {
		t.Errorf("gh_org_app stamped %s, want the start of the UTC day: a daily snapshot", app.Time)
	}
	if app.Fields["selection"] != "selected" || app.Fields["url"] == nil {
		t.Errorf("app fields %v", app.Fields)
	}
	for field, want := range map[string]int64{
		// administration's admin counts as a write, with the two writes.
		"permissions_held": 5, "permissions_write": 3, "webhook_events": 2, "suspended": 0, "repositories": 3,
		// 2026-08-22T18:27:20Z to the day's 00:00 is 16 days and some hours;
		// 2026-09-01T09:00Z is 6 days and some.
		"age_days": 16, "days_since_update": 6,
	} {
		if got := fieldInt(t, app, field); got != want {
			t.Errorf("greptile-apps %s = %d, want %d", field, got, want)
		}
	}
	suspended := find(t, points, "gh_org_app", map[string]string{"org": "acme", "app": "synchub-to"})
	if fieldInt(t, suspended, "suspended") != 1 || fieldInt(t, suspended, "permissions_write") != 0 ||
		fieldInt(t, suspended, "webhook_events") != 0 || suspended.Fields["selection"] != "all" ||
		fieldInt(t, suspended, "repositories") != 12 {
		t.Errorf("synchub-to = %v, want suspended, nothing written, no events", suspended.Fields)
	}
	for _, p := range only(t, points, "gh_org_app") {
		if _, ok := p.Fields["events"]; ok {
			t.Errorf("gh_org_app writes `events`, the name the count reduction keeps for a marker")
		}
	}
}

// checkOrgSecrets holds acme's secrets of both kinds to what GitHub answered.
func checkOrgSecrets(t *testing.T, points []sink.Point) {
	t.Helper()
	if n := len(only(t, points, "gh_org_secret")); n != 4 {
		t.Fatalf("%d gh_org_secret rows, want the three Actions secrets and the Dependabot one", n)
	}
	day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	rotated := find(t, points, "gh_org_secret", map[string]string{"org": "acme", "kind": "actions", "secret": "NPM_TOKEN"})
	if !rotated.Time.Equal(day) || rotated.Fields["visibility"] != "selected" ||
		rotated.Fields["url"] != "https://github.com/organizations/acme/settings/secrets/actions" {
		t.Errorf("NPM_TOKEN = %s %v", rotated.Time, rotated.Fields)
	}
	if age, rot := fieldInt(t, rotated, "age_days"), fieldInt(t, rotated, "days_since_rotation"); age != 249 || rot != 6 {
		t.Errorf("NPM_TOKEN age %d rotated %d days ago, want 249 and 6", age, rot)
	}
	dep := find(t, points, "gh_org_secret", map[string]string{"org": "acme", "kind": "dependabot", "secret": "REGISTRY_TOKEN"})
	if fieldInt(t, dep, "secrets") != 1 || dep.Fields["url"] != "https://github.com/organizations/acme/settings/secrets/dependabot" {
		t.Errorf("REGISTRY_TOKEN = %v", dep.Fields)
	}
}

// checkOrgPolicy holds acme's policy row to the nine answers.
func checkOrgPolicy(t *testing.T, points []sink.Point) {
	t.Helper()
	policy := only(t, points, "gh_org_policy")
	if len(policy) != 1 {
		t.Fatalf("%d gh_org_policy rows, want acme's alone", len(policy))
	}
	p := policy[0]
	if !p.Time.Equal(time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("gh_org_policy stamped %s, want the start of the UTC day", p.Time)
	}
	for field, want := range map[string]any{
		"actions_repositories": "all", "allowed_actions": "selected", "workflow_permissions": "read",
		"fork_pr_approval": "all_external_contributors", "security_default": "GitHub recommended",
		"security_default_for": "all", "dependabot_access": "public", "immutable_releases": "none",
		"url": "https://github.com/organizations/acme/settings/actions",
	} {
		if p.Fields[field] != want {
			t.Errorf("policy %s = %v, want %v", field, p.Fields[field], want)
		}
	}
	for field, want := range map[string]int64{
		"sha_pinning_required": 0, "github_owned_allowed": 1, "verified_allowed": 0, "allowed_patterns": 1,
		"can_approve_pr": 0, "retention_days": 90, "retention_max_days": 400,
		"fork_pr_private_runs": 1, "fork_pr_write_tokens": 0, "fork_pr_secrets": 0, "fork_pr_private_approval": 1,
		"security_enforced": 0, "dependabot_access_repos": 2,
	} {
		if got := fieldInt(t, p, field); got != want {
			t.Errorf("policy %s = %d, want %d", field, got, want)
		}
	}
}

// TestSelectedActionsAreAskedOnlyWhenSelected: GitHub has nothing to say about
// the selected actions of an organization that allows all of them, so the
// part is not asked and its fields are not written.
func TestSelectedActionsAreAskedOnlyWhenSelected(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	f.handle("/orgs/acme/actions/permissions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"enabled_repositories":"all","allowed_actions":"all","sha_pinning_required":true}`))
	})
	points, err := Orgs{Orgs: []string{"acme"}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("/orgs/acme/actions/permissions/selected-actions")); n != 0 {
		t.Errorf("selected-actions asked %d times with every action allowed", n)
	}
	p := find(t, points, "gh_org_policy", map[string]string{"org": "acme"})
	for _, field := range []string{"github_owned_allowed", "verified_allowed", "allowed_patterns"} {
		if v, ok := p.Fields[field]; ok {
			t.Errorf("policy writes %s = %v with every action allowed", field, v)
		}
	}
	if p.Fields["allowed_actions"] != "all" || fieldInt(t, p, "sha_pinning_required") != 1 {
		t.Errorf("policy = %v", p.Fields)
	}
}

// guildRefused is every part a member was refused on conda-forge, the nine of
// 2026-11-21 and the nine more this family reads since 2.12.0.
var guildRefused = []string{
	"/orgs/guild/outside_collaborators", "/orgs/guild/invitations", "/orgs/guild/actions/runners",
	"/orgs/guild/actions/secrets", "/orgs/guild/actions/variables", "/orgs/guild/actions/cache/usage",
	"/orgs/guild/hooks", "/orgs/guild/installations", "/orgs/guild/copilot/billing",
	"/orgs/guild/actions/permissions", "/orgs/guild/actions/permissions/workflow",
	"/orgs/guild/actions/permissions/artifact-and-log-retention",
	"/orgs/guild/actions/permissions/fork-pr-contributor-approval",
	"/orgs/guild/actions/permissions/fork-pr-workflows-private-repos",
	"/orgs/guild/code-security/configurations/defaults", "/orgs/guild/dependabot/repository-access",
	"/orgs/guild/settings/immutable-releases", "/orgs/guild/dependabot/secrets",
}

// TestAMemberWritesOnlyWhatItMayRead: an organization the account is only a
// member of refuses eighteen parts, each a 403 or 404 with no ETag that was
// charged every hour. It writes no app, policy or secret row, its gh_org row
// keeps what a member may read, and a second pass with the same memory asks
// none of the refused parts again.
func TestAMemberWritesOnlyWhatItMayRead(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	o := Orgs{Orgs: []string{"guild"}, Refusals: &Refusals{}}
	first, err := o.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	second, err := o.Collect(ctx(t), f.Client, testNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, points := range [][]sink.Point{first, second} {
		if got := measurements(points); len(got) != 1 || got[0] != "gh_org" {
			t.Errorf("a member wrote %v, want gh_org alone", got)
		}
	}
	a := find(t, first, "gh_org", map[string]string{"org": "guild"})
	b := find(t, second, "gh_org", map[string]string{"org": "guild"})
	if fmt.Sprint(a.Fields) != fmt.Sprint(b.Fields) {
		t.Errorf("the second pass wrote %v, the first %v: a remembered refusal must read as the refusal", b.Fields, a.Fields)
	}
	for _, path := range guildRefused {
		if n := len(f.calls(path)); n != 1 {
			t.Errorf("%s asked %d times over two passes, want once: a refusal is remembered for the day", path, n)
		}
	}
	if len(guildRefused) != 18 {
		t.Errorf("%d refused parts listed, the documentation says eighteen", len(guildRefused))
	}
	// Eight policy parts and not nine: the selected actions are asked only
	// when the allowed actions say `selected`, which a refusal never says.
	if n := len(f.calls("/orgs/guild/actions/permissions/selected-actions")); n != 0 {
		t.Errorf("a member was asked the selected actions %d times, want never", n)
	}
	// The members and the owners among them are one path, asked twice a pass.
	if n := len(f.calls("/orgs/guild/members")); n != 4 {
		t.Errorf("members asked %d times, want twice a pass: it answered", n)
	}
}

// TestAPolicyPartRefusedLeavesOnlyItsFieldsOut: one part a plan refuses
// writes nothing of its own, and the rest of the row stands.
func TestAPolicyPartRefusedLeavesOnlyItsFieldsOut(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	f.status("/orgs/acme/actions/permissions/fork-pr-workflows-private-repos", http.StatusForbidden, "refused")
	f.status("/orgs/acme/settings/immutable-releases", http.StatusNotFound, "Not Found")
	points, err := Orgs{Orgs: []string{"acme"}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	p := find(t, points, "gh_org_policy", map[string]string{"org": "acme"})
	for _, field := range []string{
		"fork_pr_private_runs", "fork_pr_write_tokens", "fork_pr_secrets", "fork_pr_private_approval", "immutable_releases",
	} {
		if v, ok := p.Fields[field]; ok {
			t.Errorf("policy writes %s = %v from a part it was refused", field, v)
		}
	}
	if fieldInt(t, p, "retention_days") != 90 || p.Fields["workflow_permissions"] != "read" {
		t.Errorf("policy = %v, want the parts that answered", p.Fields)
	}
}

// TestEveryInstallationPageIsRead: an organization with more apps than a page
// holds is read to the count GitHub gives.
func TestEveryInstallationPageIsRead(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	f.handle("/orgs/acme/installations", func(w http.ResponseWriter, r *http.Request) {
		size, first := 100, 1
		if r.URL.Query().Get("page") == "2" {
			size, first = 30, 101
		}
		var rows []string
		for i := range size {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"app_id":%d,"app_slug":"app-%d","repository_selection":"all",`+
				`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`, first+i, first+i, first+i))
		}
		_, _ = fmt.Fprintf(w, `{"total_count":130,"installations":[%s]}`, strings.Join(rows, ","))
	})
	points, err := Orgs{Orgs: []string{"acme"}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n, apps := len(only(t, points, "gh_org_installation")), len(only(t, points, "gh_org_app")); n != 130 || apps != 130 {
		t.Errorf("%d installations and %d apps, want 130 of each", n, apps)
	}
	if got := fieldInt(t, find(t, points, "gh_org", map[string]string{"org": "acme"}), "installations"); got != 130 {
		t.Errorf("gh_org.installations = %d, want the count GitHub gives", got)
	}
	if n := len(f.calls("/orgs/acme/installations")); n != 2 {
		t.Errorf("installations asked %d times, want two pages", n)
	}
	for _, p := range only(t, points, "gh_org_app") {
		if v, ok := p.Fields["repositories"]; ok {
			t.Errorf("%s writes repositories = %v where its list was refused", p.Tags["app"], v)
		}
	}
}

// TestAnOrganizationThatFailsDoesNotStopTheNext: a server error two requests
// met is about that organization, and the next is still read; a refused token
// is about every request, and the walk ends there.
func TestAnOrganizationThatFailsDoesNotStopTheNext(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	f.handle("/orgs/broken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"broken","html_url":"https://github.com/broken","public_repos":1,"followers":0}`))
	})
	f.status("/orgs/broken/members", http.StatusBadGateway, "Server Error")
	points, err := Orgs{Orgs: []string{"broken", "acme"}}.Collect(ctx(t), f.Client, testNow)
	if err == nil || !strings.Contains(err.Error(), "organization broken") {
		t.Fatalf("err = %v, want broken's failure handed up", err)
	}
	for _, p := range points {
		if p.Tags["org"] == "broken" {
			t.Errorf("broken wrote %s, a row missing every part after its failure", p.Measurement)
		}
	}
	find(t, points, "gh_org", map[string]string{"org": "acme"})
	find(t, points, "gh_org_policy", map[string]string{"org": "acme"})

	g := orgFixture(t)
	g.handle("/orgs/broken", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
	})
	points, err = Orgs{Orgs: []string{"broken", "acme"}}.Collect(ctx(t), g.Client, testNow)
	if err == nil {
		t.Fatal("a refused token passed for nothing")
	}
	if len(points) != 0 || len(g.calls("/orgs/acme")) != 0 {
		t.Errorf("acme was asked after a refused token: %d rows", len(points))
	}
}

// TestAgeHoldsStillThroughTheDay: the ages on a daily snapshot are counted
// from its day, so two passes an hour after midnight and an hour before the
// next write the same value, which the ledger then sends once.
func TestAgeHoldsStillThroughTheDay(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	early := time.Date(2026, 9, 8, 1, 0, 0, 0, time.UTC)
	late := time.Date(2026, 9, 8, 23, 0, 0, 0, time.UTC)
	a, err := Orgs{Orgs: []string{"acme"}}.Collect(ctx(t), f.Client, early)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Orgs{Orgs: []string{"acme"}}.Collect(ctx(t), f.Client, late)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"gh_org_app", "gh_org_secret", "gh_org_policy"} {
		x, y := only(t, a, m), only(t, b, m)
		if len(x) != len(y) || len(x) == 0 {
			t.Fatalf("%s: %d rows then %d", m, len(x), len(y))
		}
		for i := range x {
			if !x[i].Time.Equal(y[i].Time) || fmt.Sprint(x[i].Fields) != fmt.Sprint(y[i].Fields) {
				t.Errorf("%s moved through the day: %s %v, then %s %v", m, x[i].Time, x[i].Fields, y[i].Time, y[i].Fields)
			}
		}
	}
}

// TestAnOrganizationThatDoesNotAnswerWritesNothing: an organization renamed
// or gone is a 404 on its own page, nothing to write and not a failure that
// would stop the next one.
func TestAnOrganizationThatDoesNotAnswerWritesNothing(t *testing.T) {
	t.Parallel()
	f := orgFixture(t)
	f.handle("/orgs/gone", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	})
	points, err := Orgs{Orgs: []string{"gone", "acme"}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range points {
		if p.Tags["org"] != "acme" {
			t.Errorf("got a %s row of %s, want acme's rows alone", p.Measurement, p.Tags["org"])
		}
	}
	find(t, points, "gh_org", map[string]string{"org": "acme"})
}
