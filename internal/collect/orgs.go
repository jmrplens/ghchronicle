package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Orgs reads what each organization in targets.orgs says about itself: its
// people, its plan and the machinery its owners set up, which no repository
// family sees. One row per organization, gh_org, stamped now, since all of it
// is a current state; beside it the GitHub Apps installed on it, each dated
// when it was installed (gh_org_installation) and what each may do now
// (gh_org_app), its Actions and security policy (gh_org_policy) and its
// Actions and Dependabot secrets (gh_org_secret), the last three daily
// snapshots, since GitHub changes them in place and dates none of the change.
//
// Much of it answers an owner alone. A member is refused the outside
// collaborators, the invitations, the runners, the secrets, the variables and
// the cache usage (403), and Copilot, the hooks and the installations (404),
// measured on conda-forge on 2026-11-21, where this account is a member,
// while the members, the teams, the projects and the custom properties
// answered; on kleidos-dev, which it owns, every part answered. A refused part leaves its fields out
// rather than writing a zero that would read as none. Every part answered 304
// to If-None-Match there, so a pass over an organization that has not moved
// costs nothing. Measured again on 2026-12-14 with the apps, the policy and
// the secrets: every part answered kleidos-dev, and twenty 304s in a row moved
// the core budget by two while the service was sweeping beside them, so a
// 304 is not charged; conda-forge refused every one of the new parts too, 403
// or 404.
type Orgs struct {
	Orgs []string

	// Refusals remembers the parts an organization refused. A member is
	// refused eighteen, each a 403 or 404 that carries no ETag and was charged
	// in full every hour; remembered, each is asked once a day. Nil asks every
	// time, which is what a backfill gets.
	Refusals *Refusals
}

// orgsPath opens every path of an organization's.
const orgsPath = "/orgs/"

// orgProfile is the organization as GET /orgs/{org} returns it.
type orgProfile struct {
	Login             string `json:"login"`
	HTMLURL           string `json:"html_url"`
	PublicRepos       int    `json:"public_repos"`
	TotalPrivateRepos *int   `json:"total_private_repos"`
	Followers         int    `json:"followers"`
	TwoFactorRequired *bool  `json:"two_factor_requirement_enabled"`
	// Plan is a member's to read too (conda-forge answered "team"), and
	// null to an outsider.
	Plan *struct {
		Name string `json:"name"`
	} `json:"plan"`
}

// orgCount is one count of an organization's: the field it is written as and
// the list or object that answers it.
type orgCount struct {
	field string
	path  string
	// total names the object's count field where the answer is an object
	// carrying one, as the Actions lists do; empty means a plain list, counted
	// by walking it.
	total string
}

// orgCounts are the counts every organization is asked for, in the order the
// fields are documented. The installations and the Actions secrets are not
// among them: they are counted from the lists orgInstallations and orgSecrets
// read whole, which cost the same one request as the count did.
func orgCounts(org string) []orgCount {
	base := orgsPath + org
	return []orgCount{
		{field: "members", path: base + "/members"},
		{field: "admins", path: base + "/members?role=admin"},
		{field: "teams", path: base + "/teams"},
		{field: "outside_collaborators", path: base + "/outside_collaborators"},
		{field: "pending_invitations", path: base + "/invitations"},
		{field: "projects", path: base + "/projectsV2"},
		{field: "custom_properties", path: base + "/properties/schema"},
		{field: "hooks", path: base + "/hooks"},
		{field: "runners", path: base + "/actions/runners", total: "total_count"},
		{field: "variables", path: base + "/actions/variables", total: "total_count"},
	}
}

// Collect renders each organization's rows.
//
// One organization that fails does not stop the next when what failed is
// about that organization alone: a server error two requests met, which
// runAlone tells apart from a spent budget, a bad token or a canceled sweep,
// any of which is about every request after it. Up to 2.11.0 the first
// failing organization ended the family. The failure goes up joined with the
// rows the others gave, and the organization that failed writes none of its
// own, since a row missing the parts after the failure would read as parts it
// has not got.
func (o Orgs) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	points := make([]sink.Point, 0, len(o.Orgs))
	var failed error
	for _, org := range o.Orgs {
		rows, err := o.orgPoints(ctx, c, org, now)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("organization %s: %w", org, err))
			if !runAlone(err) {
				return points, failed
			}
			continue
		}
		points = append(points, rows...)
	}
	return points, failed
}

// orgPoints is one organization's rows: gh_org, and those of every part
// beside it. None when the organization does not answer at all.
func (o Orgs) orgPoints(ctx context.Context, c *ghapi.Client, org string, now time.Time) ([]sink.Point, error) {
	m := o.Refusals
	var prof orgProfile
	if _, _, err := m.GetJSON(ctx, c, orgsPath+org, &prof, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	// The snapshots are stamped at the start of the UTC day, and their ages
	// are counted from it rather than from now, so a value holds still through
	// the day and the ledger sends the row once a day, not again each time an
	// hour boundary ticks a count over.
	day := now.UTC().Truncate(24 * time.Hour)
	fields := withURL(map[string]any{
		"public_repos": prof.PublicRepos,
		"followers":    prof.Followers,
	}, prof.HTMLURL)
	if prof.TotalPrivateRepos != nil {
		fields["private_repos"] = *prof.TotalPrivateRepos
	}
	if prof.TwoFactorRequired != nil {
		fields["two_factor_required"] = boolInt(*prof.TwoFactorRequired)
	}
	if prof.Plan != nil {
		setNonEmpty(fields, "plan", prof.Plan.Name)
	}
	for _, oc := range orgCounts(org) {
		n, ok, err := orgCountOf(ctx, c, m, oc)
		if err != nil {
			return nil, err
		}
		if ok {
			fields[oc.field] = n
		}
	}
	if err := orgCopilot(ctx, c, m, org, fields); err != nil {
		return nil, err
	}
	if err := orgCache(ctx, c, m, org, fields); err != nil {
		return nil, err
	}
	apps, err := orgInstallations(ctx, c, m, org, day, fields)
	if err != nil {
		return nil, err
	}
	secrets, err := orgSecrets(ctx, c, m, org, day, fields)
	if err != nil {
		return nil, err
	}
	row := sink.Point{
		Measurement: "gh_org",
		Tags:        map[string]string{"org": org},
		Fields:      fields,
		Time:        now,
	}
	points := append([]sink.Point{row}, apps...)
	points = append(points, secrets...)
	policy, ok, err := orgPolicy(ctx, c, m, org, day)
	if err != nil {
		return nil, err
	}
	if ok {
		points = append(points, policy)
	}
	return points, nil
}

// orgCountOf answers one count, and whether the organization let the token
// read it at all.
func orgCountOf(ctx context.Context, c *ghapi.Client, m *Refusals, oc orgCount) (n int, ok bool, err error) {
	sep := "?"
	if strings.Contains(oc.path, "?") {
		sep = "&"
	}
	if oc.total != "" {
		var res map[string]any
		if _, _, getErr := m.GetJSON(ctx, c, oc.path+sep+"per_page=1", &res, ""); getErr != nil {
			if isSkippable(getErr) {
				return 0, false, nil
			}
			return 0, false, getErr
		}
		v, _ := res[oc.total].(float64)
		return int(v), true, nil
	}
	// A list has no count of its own, so it is walked, a page of a hundred
	// at a time. An organization the size where that is slow belongs in
	// targets.repos by name, not in targets.orgs.
	for page := 1; ; page++ {
		var rows []struct{}
		path := fmt.Sprintf("%s%sper_page=100&page=%d", oc.path, sep, page)
		if _, _, getErr := m.GetJSON(ctx, c, path, &rows, ""); getErr != nil {
			if isSkippable(getErr) {
				return 0, false, nil
			}
			return 0, false, getErr
		}
		n += len(rows)
		if len(rows) < 100 {
			return n, true, nil
		}
	}
}

// orgCopilot writes the organization's Copilot seats: how many it holds and
// how many were used this cycle. Business and Enterprise plans have a seat
// breakdown; an organization without Copilot answers 404, and a member 403.
func orgCopilot(ctx context.Context, c *ghapi.Client, m *Refusals, org string, fields map[string]any) error {
	var res struct {
		PlanType      string `json:"plan_type"`
		SeatBreakdown *struct {
			Total             int `json:"total"`
			ActiveThisCycle   int `json:"active_this_cycle"`
			PendingInvitation int `json:"pending_invitation"`
		} `json:"seat_breakdown"`
	}
	if _, _, err := m.GetJSON(ctx, c, orgsPath+org+"/copilot/billing", &res, ""); err != nil {
		if isSkippable(err) {
			return nil
		}
		return err
	}
	if res.SeatBreakdown != nil {
		fields["copilot_seats"] = res.SeatBreakdown.Total
		fields["copilot_active"] = res.SeatBreakdown.ActiveThisCycle
	}
	return nil
}

// orgCache writes what the organization's repositories hold in the Actions
// cache, all of them together: the per-repository rows are gh_actions_cache.
func orgCache(ctx context.Context, c *ghapi.Client, m *Refusals, org string, fields map[string]any) error {
	var res struct {
		Count int64 `json:"total_active_caches_count"`
		Bytes int64 `json:"total_active_caches_size_in_bytes"`
	}
	if _, _, err := m.GetJSON(ctx, c, orgsPath+org+"/actions/cache/usage", &res, ""); err != nil {
		if isSkippable(err) {
			return nil
		}
		return err
	}
	fields["actions_caches"] = res.Count
	fields["actions_cache_bytes"] = res.Bytes
	return nil
}

// orgInstallation is one GitHub App installed on an organization, as
// /orgs/{org}/installations lists it.
type orgInstallation struct {
	ID          int64             `json:"id"`
	AppID       int64             `json:"app_id"`
	AppSlug     string            `json:"app_slug"`
	Selection   string            `json:"repository_selection"`
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	SuspendedAt *time.Time        `json:"suspended_at"`
	HTMLURL     string            `json:"html_url"`
}

// orgInstallations reads the GitHub Apps installed on an organization and
// counts them onto gh_org as `installations`, as the count it replaces did.
//
// Each installation is two rows, the way a release is gh_release and
// gh_release_published. gh_org_installation is the installation itself, dated
// when it was made and carrying only what never changes after it; keyed by
// the installation's id, since the slug is a name the app's owner can change,
// and a reinstall, which GitHub gives a new id and a new date, is a second
// row because it was installed twice. gh_org_app is what each app may do
// now, a daily snapshot: GitHub changes the repositories it reaches, its
// permissions and its events in place, and two of the six apps on
// kleidos-dev did on 2026-12-11, so on the dated row each change would have
// rewritten what the installation looked like the day it arrived.
//
// How many repositories each installation reaches is one more request per
// installation, /user/installations/{id}/repositories, which answered an
// owner's personal access token on kleidos-dev on 2026-12-14 (7, 1, 5 and 9
// for four of its apps) and answers 304 until the list moves. `selection`
// alone says `selected` and not how far that goes.
func orgInstallations(ctx context.Context, c *ghapi.Client, m *Refusals, org string, day time.Time,
	fields map[string]any,
) ([]sink.Point, error) {
	var all []orgInstallation
	var total int
	for page := 1; ; page++ {
		var res struct {
			TotalCount    int               `json:"total_count"`
			Installations []orgInstallation `json:"installations"`
		}
		path := fmt.Sprintf("%s%s/installations?per_page=100&page=%d", orgsPath, org, page)
		if _, _, err := m.GetJSON(ctx, c, path, &res, ""); err != nil {
			if isSkippable(err) && page == 1 {
				return nil, nil
			}
			return nil, err
		}
		total = res.TotalCount
		all = append(all, res.Installations...)
		if len(res.Installations) < 100 || len(all) >= total {
			break
		}
	}
	fields["installations"] = total
	points := make([]sink.Point, 0, 2*len(all))
	for i := range all {
		in := &all[i]
		if in.ID == 0 {
			continue
		}
		slug := orNone(in.AppSlug)
		points = append(points, sink.Point{
			Measurement: "gh_org_installation",
			Tags:        map[string]string{"org": org, "installation": strconv.FormatInt(in.ID, 10)},
			// GitHub sends the date with an offset (+01:00 on kleidos-dev);
			// in UTC it is one instant whichever offset a later read carries.
			Fields: withURL(map[string]any{"installed": 1, "app": slug, "app_id": in.AppID}, in.HTMLURL),
			Time:   in.CreatedAt.UTC().Truncate(time.Second),
		})
		reach, reached, err := installationReach(ctx, c, m, in.ID)
		if err != nil {
			return nil, err
		}
		writes := 0
		for _, level := range in.Permissions {
			if level == "write" || level == "admin" {
				writes++
			}
		}
		f := withURL(map[string]any{
			"selection": orNone(in.Selection),
			// Not `permissions`, which gh_actions_policy holds as a
			// tag: Elasticsearch maps that one as text in its index, and a
			// max over the pattern failed on that shard whatever the query.
			"permissions_held":  len(in.Permissions),
			"permissions_write": writes,
			// Not `events`, the marker gh_event and the count reduction
			// keep that name for: this one counts something.
			"webhook_events":    len(in.Events),
			"suspended":         boolInt(in.SuspendedAt != nil),
			"age_days":          daysBefore(day, in.CreatedAt),
			"days_since_update": daysBefore(day, in.UpdatedAt),
		}, in.HTMLURL)
		if reached {
			f["repositories"] = reach
		}
		points = append(points, sink.Point{
			Measurement: "gh_org_app",
			Tags:        map[string]string{"org": org, "app": slug},
			Fields:      f,
			Time:        day,
		})
	}
	return points, nil
}

// installationReach is how many repositories one installation reaches, and
// whether the token may ask. GitHub's count rides on a page of one.
func installationReach(ctx context.Context, c *ghapi.Client, m *Refusals, id int64) (reach int, ok bool, err error) {
	var res struct {
		TotalCount int `json:"total_count"`
	}
	path := fmt.Sprintf("/user/installations/%d/repositories?per_page=1", id)
	if _, _, err = m.GetJSON(ctx, c, path, &res, ""); err != nil {
		if isSkippable(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return res.TotalCount, true, nil
}

// daysBefore is how many whole days lie between when and the snapshot's
// day, and zero for a moment inside that day.
func daysBefore(day, when time.Time) int {
	if when.IsZero() || !when.Before(day) {
		return 0
	}
	return int(day.Sub(when).Hours() / 24)
}

// orgSecret is one organization secret, as either list names it.
type orgSecret struct {
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	Visibility string    `json:"visibility"`
}

// orgSecrets reads the organization's Actions and Dependabot secrets as
// gh_org_secret, the daily snapshot gh_secret is for a repository's, and
// counts the Actions list onto gh_org as `secrets`, from the same answer that
// used to be asked for its count alone.
//
// A measurement of its own rather than rows of gh_secret: that one is keyed
// by the repository's three tags, and an `org` tag there would change the key
// of every row it holds. The lists are walked while a page is full, unlike a
// repository's single page: an organization's secrets are shared by every
// repository it owns and can outgrow a hundred. How many repositories a
// `selected` secret reaches is not read, one more request per such secret.
func orgSecrets(ctx context.Context, c *ghapi.Client, m *Refusals, org string, day time.Time,
	fields map[string]any,
) ([]sink.Point, error) {
	var points []sink.Point
	for _, kind := range []string{"actions", "dependabot"} {
		secrets, total, ok, err := orgSecretsOf(ctx, c, m, org, kind)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if kind == "actions" {
			fields["secrets"] = total
		}
		for _, s := range secrets {
			if s.Name == "" {
				continue
			}
			f := withURL(map[string]any{
				"secrets":  1,
				"age_days": daysBefore(day, s.CreatedAt),
				// Equal to age_days until somebody rotates the secret, as on
				// gh_secret: the gap is the only sign a credential was replaced.
				"days_since_rotation": daysBefore(day, s.UpdatedAt),
			}, githubPage("organizations", org, "settings", "secrets", kind))
			// A field, since an owner changes who may read the secret in place,
			// and written on every row: GitHub names it on every secret.
			f["visibility"] = orNone(s.Visibility)
			points = append(points, sink.Point{
				Measurement: "gh_org_secret",
				Tags:        map[string]string{"org": org, "kind": kind, "secret": s.Name},
				Fields:      f,
				Time:        day,
			})
		}
	}
	return points, nil
}

// orgSecretsOf reads one of the organization's two secret lists whole, with
// the count GitHub gives, and whether the token may read it at all.
func orgSecretsOf(ctx context.Context, c *ghapi.Client, m *Refusals, org, kind string) (all []orgSecret, total int, ok bool, err error) {
	for page := 1; ; page++ {
		var res struct {
			TotalCount int         `json:"total_count"`
			Secrets    []orgSecret `json:"secrets"`
		}
		path := fmt.Sprintf("%s%s/%s/secrets?per_page=100&page=%d", orgsPath, org, kind, page)
		if _, _, err = m.GetJSON(ctx, c, path, &res, ""); err != nil {
			if isSkippable(err) && page == 1 {
				return nil, 0, false, nil
			}
			return nil, 0, false, err
		}
		total = res.TotalCount
		all = append(all, res.Secrets...)
		if len(res.Secrets) < 100 || len(all) >= total {
			return all, total, true, nil
		}
	}
}

// orgPolicy is the organization's Actions and security policy, one row a day:
// which repositories may run Actions and which actions, what a workflow's
// token may do, what a fork's pull request may run, how long logs are kept,
// the code security configuration a new repository gets, what Dependabot may
// reach and whether releases are immutable. Settings with no date of their
// own, so a daily snapshot, and every one of them a field, since every one
// can change after the row's date.
//
// Nine paths, the second only when the first says the allowed actions are
// `selected`, since GitHub has nothing to say there otherwise. A part refused
// with 403 or 404 leaves its fields out rather than writing a value that
// would read as the setting; a pass in which every part was refused writes no
// row, so an organization the account is only a member of, refused all eight
// it is asked (conda-forge, 2026-12-14: the selected actions are never asked
// once the allowed actions are refused), has none. The list of code security
// configurations is not read: kleidos-dev held only the global one, the
// default is what a new repository gets, and which one each repository has is
// gh_security_setting's.
func orgPolicy(ctx context.Context, c *ghapi.Client, m *Refusals, org string, day time.Time) (sink.Point, bool, error) {
	base := orgsPath + org
	fields := map[string]any{}
	// ask reads one part, and answers whether it was there to read.
	ask := func(path string, out any) (bool, error) {
		if _, _, err := m.GetJSON(ctx, c, base+path, out, ""); err != nil {
			if isSkippable(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	// Each part called by name, so its fields stay where the scan of the
	// conditional columns finds them, and none asked after one failed.
	if err := policyActions(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	if err := policyWorkflow(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	if err := policyRetention(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	if err := policyForkApproval(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	if err := policyForkPrivate(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	if err := policySecurityDefault(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	if err := policyImmutable(ask, fields); err != nil {
		return sink.Point{}, false, err
	}
	access, accessible, ok, err := dependabotAccess(ctx, c, m, base)
	if err != nil {
		return sink.Point{}, false, err
	}
	if ok {
		setNonEmpty(fields, "dependabot_access", access)
		fields["dependabot_access_repos"] = accessible
	}
	if len(fields) == 0 {
		return sink.Point{}, false, nil
	}
	return sink.Point{
		Measurement: "gh_org_policy",
		Tags:        map[string]string{"org": org},
		Fields:      withURL(fields, githubPage("organizations", org, "settings", "actions")),
		Time:        day,
	}, true, nil
}

// policyAsk reads one part of an organization's policy, and answers whether
// the organization let the token read it.
type policyAsk func(path string, out any) (bool, error)

// policyActions is which repositories may run Actions and which actions, and
// the selected ones when only some are allowed, the one part asked only then.
func policyActions(ask policyAsk, fields map[string]any) error {
	var actions struct {
		Repositories string `json:"enabled_repositories"`
		Allowed      string `json:"allowed_actions"`
		SHAPinning   *bool  `json:"sha_pinning_required"`
	}
	ok, err := ask("/actions/permissions", &actions)
	if ok {
		setNonEmpty(fields, "actions_repositories", actions.Repositories)
		setNonEmpty(fields, "allowed_actions", actions.Allowed)
		if actions.SHAPinning != nil {
			fields["sha_pinning_required"] = boolInt(*actions.SHAPinning)
		}
	}
	if err != nil || actions.Allowed != "selected" {
		return err
	}
	var selected struct {
		GitHubOwned bool     `json:"github_owned_allowed"`
		Verified    bool     `json:"verified_allowed"`
		Patterns    []string `json:"patterns_allowed"`
	}
	ok, err = ask("/actions/permissions/selected-actions", &selected)
	if ok {
		fields["github_owned_allowed"] = boolInt(selected.GitHubOwned)
		fields["verified_allowed"] = boolInt(selected.Verified)
		fields["allowed_patterns"] = len(selected.Patterns)
	}
	return err
}

// policyWorkflow is what a workflow's own token may do.
func policyWorkflow(ask policyAsk, fields map[string]any) error {
	var workflow struct {
		Permissions string `json:"default_workflow_permissions"`
		CanApprove  bool   `json:"can_approve_pull_request_reviews"`
	}
	ok, err := ask("/actions/permissions/workflow", &workflow)
	if ok {
		setNonEmpty(fields, "workflow_permissions", workflow.Permissions)
		fields["can_approve_pr"] = boolInt(workflow.CanApprove)
	}
	return err
}

// policyRetention is how many days logs and artifacts are kept, and the most
// the organization may keep them.
func policyRetention(ask policyAsk, fields map[string]any) error {
	var retention struct {
		Days    int `json:"days"`
		MaxDays int `json:"maximum_allowed_days"`
	}
	ok, err := ask("/actions/permissions/artifact-and-log-retention", &retention)
	if ok {
		fields["retention_days"] = retention.Days
		fields["retention_max_days"] = retention.MaxDays
	}
	return err
}

// policyForkApproval is whose pull requests from a fork wait for approval.
func policyForkApproval(ask policyAsk, fields map[string]any) error {
	var approval struct {
		Policy string `json:"approval_policy"`
	}
	ok, err := ask("/actions/permissions/fork-pr-contributor-approval", &approval)
	if ok {
		setNonEmpty(fields, "fork_pr_approval", approval.Policy)
	}
	return err
}

// policyForkPrivate is what a private repository's fork may run and receive.
func policyForkPrivate(ask policyAsk, fields map[string]any) error {
	var forks struct {
		Run      bool `json:"run_workflows_from_fork_pull_requests"`
		Write    bool `json:"send_write_tokens_to_workflows"`
		Secrets  bool `json:"send_secrets_and_variables"`
		Approval bool `json:"require_approval_for_fork_pr_workflows"`
	}
	ok, err := ask("/actions/permissions/fork-pr-workflows-private-repos", &forks)
	if ok {
		fields["fork_pr_private_runs"] = boolInt(forks.Run)
		fields["fork_pr_write_tokens"] = boolInt(forks.Write)
		fields["fork_pr_secrets"] = boolInt(forks.Secrets)
		fields["fork_pr_private_approval"] = boolInt(forks.Approval)
	}
	return err
}

// policySecurityDefault is the code security configuration a new repository
// gets. One default per kind of new repository at most (all, public, private
// and internal), so two are named together, ordered by the kind so a
// reordered answer is not a new value; an answer with none is an answer.
func policySecurityDefault(ask policyAsk, fields map[string]any) error {
	var defaults []securityDefault
	ok, err := ask("/code-security/configurations/defaults", &defaults)
	if ok {
		slices.SortFunc(defaults, func(a, b securityDefault) int { return strings.Compare(a.For, b.For) })
		var names, kinds []string
		enforced := false
		for _, d := range defaults {
			names = append(names, d.Configuration.Name)
			kinds = append(kinds, d.For)
			enforced = enforced || d.Configuration.Enforcement == "enforced"
		}
		fields["security_default"] = orNone(strings.Join(names, ", "))
		fields["security_default_for"] = orNone(strings.Join(kinds, ", "))
		fields["security_enforced"] = boolInt(enforced)
	}
	return err
}

// policyImmutable is which repositories' releases are immutable.
func policyImmutable(ask policyAsk, fields map[string]any) error {
	var immutable struct {
		Enforced string `json:"enforced_repositories"`
	}
	ok, err := ask("/settings/immutable-releases", &immutable)
	if ok {
		setNonEmpty(fields, "immutable_releases", immutable.Enforced)
	}
	return err
}

// securityDefault is one code security configuration an organization gives
// its new repositories by default.
type securityDefault struct {
	For           string `json:"default_for_new_repos"`
	Configuration struct {
		Name        string `json:"name"`
		Enforcement string `json:"enforcement"`
	} `json:"configuration"`
}

// dependabotAccess is the level of repository Dependabot may reach by default
// and how many repositories the organization granted it besides, a list
// walked while a page is full, since GitHub gives no count of it.
func dependabotAccess(ctx context.Context, c *ghapi.Client, m *Refusals, base string) (level string, repos int, ok bool, err error) {
	for page := 1; ; page++ {
		var res struct {
			Level        string            `json:"default_level"`
			Repositories []json.RawMessage `json:"accessible_repositories"`
		}
		path := fmt.Sprintf("%s/dependabot/repository-access?per_page=100&page=%d", base, page)
		if _, _, getErr := m.GetJSON(ctx, c, path, &res, ""); getErr != nil {
			if isSkippable(getErr) && page == 1 {
				return "", 0, false, nil
			}
			return "", 0, false, getErr
		}
		if page == 1 {
			level = res.Level
		}
		repos += len(res.Repositories)
		if len(res.Repositories) < 100 {
			return level, repos, true, nil
		}
	}
}
