package migrate

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// tagKind is what a tag of identity.json holds, as far as a login goes.
type tagKind int

const (
	// accountTag holds the configured account's login or a configured
	// organization's: whose rows these are. A rename of it is found by the
	// account's id at the start (run.Runner.CheckAccounts).
	accountTag tagKind = iota + 1
	// repositoryTag holds a repository's owner or its full name, which
	// 2.11.0 follows by the repository's id.
	repositoryTag
	// notALogin holds no login, for the reason given.
	notALogin
)

// tagLogin is one tag name and what it holds.
type tagLogin struct {
	kind tagKind
	why  string
}

// tagLogins is every tag name identity.json holds, and whether it holds a
// login. A tag that holds another account's login is a series a rename
// doubles, and GitHub gives a freed login to whoever asks: since 2.12.0 no
// tag holds one, and a tag added to a collector is on this list, with its
// reason, or TestEveryTagIsALoginOrSaysWhyNot fails.
var tagLogins = map[string]tagLogin{
	"user":      {kind: accountTag},
	"org":       {kind: accountTag},
	"owner":     {kind: repositoryTag},
	"full_name": {kind: repositoryTag},
	"repo":      {kind: repositoryTag, why: "a repository's short name, which a rename changes with full_name"},

	"achievement":    {kind: notALogin, why: "an achievement's slug, GitHub's own"},
	"action":         {kind: notALogin, why: "what a sponsorship activity was, GitHub's enum"},
	"active":         {kind: notALogin, why: "whether a webhook is on"},
	"activity":       {kind: notALogin, why: "the kind of a repository activity, GitHub's enum"},
	"actor_type":     {kind: notALogin, why: "the kind of account that saved a ruleset, never its login"},
	"answerable":     {kind: notALogin, why: "whether a discussion category takes an answer"},
	"app":            {kind: notALogin, why: "a GitHub App's slug, or a check's app, which no account rename changes"},
	"archived":       {kind: notALogin, why: "whether a repository is archived"},
	"artifact":       {kind: notALogin, why: "an artifact's name"},
	"asset":          {kind: notALogin, why: "a release asset's file name"},
	"attempt":        {kind: notALogin, why: "a run's attempt number"},
	"bot":            {kind: notALogin, why: "whether an author is an app, which no rename changes"},
	"branch":         {kind: notALogin, why: "a branch's name"},
	"budget":         {kind: notALogin, why: "a budget's id"},
	"cache":          {kind: notALogin, why: "an Actions cache's key prefix"},
	"category":       {kind: notALogin, why: "a discussion category's name"},
	"change":         {kind: notALogin, why: "what a dependency change was"},
	"check":          {kind: notALogin, why: "a check's name"},
	"code":           {kind: notALogin, why: "a webhook delivery's status code"},
	"comment":        {kind: notALogin, why: "a comment's id"},
	"conclusion":     {kind: notALogin, why: "a run's or a check's conclusion, GitHub's enum"},
	"contributor":    {kind: notALogin, why: "a contributor's GitHub id, which no rename changes"},
	"default_branch": {kind: notALogin, why: "a repository's default branch name"},
	"deployment":     {kind: notALogin, why: "a deployment's id"},
	"direction":      {kind: notALogin, why: "whether the account sponsors or is sponsored"},
	"draft":          {kind: notALogin, why: "whether a release is a draft"},
	"ecosystem":      {kind: notALogin, why: "a package ecosystem"},
	"enforcement":    {kind: notALogin, why: "a ruleset's enforcement, GitHub's enum"},
	"entity": {kind: notALogin, why: "what a budget covers, named by GitHub: an organization's own budget " +
		"names the organization configured, a repository or a cost center"},
	"environment":  {kind: notALogin, why: "a deployment environment's name"},
	"event":        {kind: notALogin, why: "an event's or a trigger's type, GitHub's enum"},
	"family":       {kind: notALogin, why: "a collector family's name"},
	"feature":      {kind: notALogin, why: "a security feature's name"},
	"file":         {kind: notALogin, why: "a policy file's name"},
	"flag":         {kind: notALogin, why: "a profile flag's name"},
	"fork":         {kind: notALogin, why: "whether a repository is a fork"},
	"ghsa":         {kind: notALogin, why: "an advisory's GHSA id"},
	"gist":         {kind: notALogin, why: "a gist's id"},
	"hook":         {kind: notALogin, why: "a webhook's id"},
	"host":         {kind: notALogin, why: "a webhook's host"},
	"hour":         {kind: notALogin, why: "an hour of the week"},
	"installation": {kind: notALogin, why: "an app installation's id"},
	"interval":     {kind: notALogin, why: "a Dependabot schedule"},
	"is_default":   {kind: notALogin, why: "whether a branch is the default"},
	"is_reply":     {kind: notALogin, why: "whether a comment answers another"},
	"job_name":     {kind: notALogin, why: "a workflow job's name"},
	"key":          {kind: notALogin, why: "a key's title or id"},
	"kind":         {kind: notALogin, why: "what kind of row this is"},
	"label":        {kind: notALogin, why: "a label's name"},
	"labels":       {kind: notALogin, why: "a runner's labels"},
	"language":     {kind: notALogin, why: "a language GitHub detected"},
	"license":      {kind: notALogin, why: "a license's SPDX id"},
	"list":         {kind: notALogin, why: "a star list's slug"},
	"manifest":     {kind: notALogin, why: "a dependency manifest's path"},
	"milestone":    {kind: notALogin, why: "a milestone's title"},
	"model":        {kind: notALogin, why: "an AI model's name"},
	"number":       {kind: notALogin, why: "an issue's, pull request's or alert's number"},
	"ok":           {kind: notALogin, why: "whether a delivery succeeded"},
	"own":          {kind: notALogin, why: "whether a repository is the account's own"},
	"package":      {kind: notALogin, why: "a package's name"},
	"path":         {kind: notALogin, why: "a file's path"},
	"pattern":      {kind: notALogin, why: "a branch protection's pattern"},
	"permissions":  {kind: notALogin, why: "an Actions policy's permissions"},
	"prerelease":   {kind: notALogin, why: "whether a release is a pre-release"},
	"product":      {kind: notALogin, why: "a billing product"},
	"provider":     {kind: notALogin, why: "a social account's provider"},
	"public":       {kind: notALogin, why: "whether a key or a gist is public"},
	"query_suite":  {kind: notALogin, why: "a code scanning query suite"},
	"read_only":    {kind: notALogin, why: "whether a deploy key is read only"},
	"reason":       {kind: notALogin, why: "why a thread or a refusal happened, GitHub's enum"},
	"ref":          {kind: notALogin, why: "a git ref"},
	"ref_type":     {kind: notALogin, why: "the kind of a ref"},
	"referrer":     {kind: notALogin, why: "a traffic referrer's site"},
	"resource":     {kind: notALogin, why: "a rate limit bucket"},
	"result":       {kind: notALogin, why: "a rule suite's result"},
	"rule":         {kind: notALogin, why: "a rule's id or type"},
	"rule_type":    {kind: notALogin, why: "a ruleset rule's type"},
	"ruleset":      {kind: notALogin, why: "a ruleset's name"},
	"ruleset_id":   {kind: notALogin, why: "a ruleset's id"},
	"run":          {kind: notALogin, why: "a run's id"},
	"runner_group": {kind: notALogin, why: "a runner group's name"},
	"schedule":     {kind: notALogin, why: "a code scanning schedule"},
	"scope":        {kind: notALogin, why: "a budget's or a dependency's scope"},
	"secret":       {kind: notALogin, why: "a secret's name"},
	"secret_type":  {kind: notALogin, why: "a secret scanning pattern"},
	"self":         {kind: notALogin, why: "whether a reviewer is the pull request's author, which no rename changes"},
	"setting":      {kind: notALogin, why: "a security setting's name"},
	"severity":     {kind: notALogin, why: "an alert's severity"},
	"sha":          {kind: notALogin, why: "a commit's sha"},
	"signature":    {kind: notALogin, why: "a commit signature's verdict"},
	"sku":          {kind: notALogin, why: "a billing SKU"},
	"source":       {kind: notALogin, why: "where a rule came from"},
	"state":        {kind: notALogin, why: "an item's state, GitHub's enum"},
	"status":       {kind: notALogin, why: "a webhook delivery's or a setting's status"},
	"step":         {kind: notALogin, why: "a job step's name"},
	"subject_type": {kind: notALogin, why: "an inbox thread's subject type"},
	"tag":          {kind: notALogin, why: "a git or container tag"},
	"target":       {kind: notALogin, why: "a ruleset's target"},
	"task":         {kind: notALogin, why: "a deployment's task"},
	"thread":       {kind: notALogin, why: "a review thread's id"},
	"tier":         {kind: notALogin, why: "a sponsorship tier's name"},
	"tool":         {kind: notALogin, why: "a code scanning tool"},
	"topic":        {kind: notALogin, why: "a repository topic"},
	"type":         {kind: notALogin, why: "a package's or an event's type"},
	"unit":         {kind: notALogin, why: "a billing unit"},
	"version":      {kind: notALogin, why: "a tool's or a package's version"},
	"visibility":   {kind: notALogin, why: "a repository's or package's visibility"},
	"weekday":      {kind: notALogin, why: "a day of the week"},
	"workflow":     {kind: notALogin, why: "a workflow's file path"},
	"year":         {kind: notALogin, why: "a calendar year"},
}

// TestEveryTagIsALoginOrSaysWhyNot: every tag name identity.json holds is on
// tagLogins, so a tag that holds a login cannot go unnoticed: one of another
// account is a field with its id (collect.LoginFields), never a tag.
func TestEveryTagIsALoginOrSaysWhyNot(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for m, tags := range identity() {
		for _, tag := range tags {
			seen[tag] = true
			l, listed := tagLogins[tag]
			switch {
			case !listed:
				t.Errorf("%s's tag %s is not on tagLogins: say whether it holds a login, and if it holds another "+
					"account's, make it a field with the account's id in collect.LoginFields", m, tag)
			case l.kind == notALogin && l.why == "":
				t.Errorf("tagLogins says %s holds no login and not why", tag)
			}
		}
	}
	for tag := range tagLogins {
		if !seen[tag] {
			t.Errorf("tagLogins names %s, which no measurement of identity.json has", tag)
		}
	}
	for _, tag := range accountTags {
		if tagLogins[tag].kind != accountTag {
			t.Errorf("%s is an account tag for -migrate and not for tagLogins", tag)
		}
	}
}

// pointSink keeps every point a sweep hands it, unfolded: each member of a
// second, with its id.
type pointSink struct {
	mu     sync.Mutex
	points []sink.Point
}

func (s *pointSink) Name() string { return "points" }
func (s *pointSink) Close() error { return nil }

func (s *pointSink) Write(_ context.Context, points []sink.Point) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points = append(s.points, points...)
	return len(points), nil
}

// sweptPoints is one sweep of every family of the fake, every point it wrote.
func sweptPoints(t *testing.T) []sink.Point {
	t.Helper()
	return sweepInto(t, sweptFamilies(), &pointSink{}).points
}

// otherLogins is every login the sweep's login fields name of an account
// other than the configured ones.
func otherLogins(points []sink.Point) map[string]bool {
	out := map[string]bool{}
	for _, p := range points {
		for _, f := range collect.LoginFields[p.Measurement] {
			v, _ := p.Fields[f.Login].(string)
			for login := range strings.SplitSeq(v, ",") {
				if !collect.NoLogin(login) && login != fakegh.Login && login != fakegh.Org {
					out[login] = true
				}
			}
		}
	}
	return out
}

// TestNoTagHoldsAnotherAccountsLogin sweeps the fake and holds every tag but
// those of the account and the repository to no value that is a login the
// fake names another account by, and the account tags to the configured
// login and organization: what keeps the rule from coming back with the next
// collector.
func TestNoTagHoldsAnotherAccountsLogin(t *testing.T) {
	t.Parallel()
	points := sweptPoints(t)
	others := otherLogins(points)
	if len(others) < 5 {
		t.Fatalf("the sweep named %d other accounts in its login fields, too few to say anything: %v", len(others),
			slices.Sorted(maps.Keys(others)))
	}
	for _, p := range points {
		for tag, v := range p.Tags {
			switch tagLogins[tag].kind {
			case accountTag:
				if v != fakegh.Login && v != fakegh.Org {
					t.Errorf("%s's account tag %s holds %q, not the configured account", p.Measurement, tag, v)
				}
			case repositoryTag:
			default:
				if others[v] {
					t.Errorf("%s's tag %s holds %q, the login of another account: make it a field", p.Measurement, tag, v)
				}
			}
		}
	}
}

// TestEveryLoginFieldCarriesItsID: every point whose login field names an
// account carries the id field collect.LoginFields names beside it, as an
// integer; a field LoginFields says carries none says why. A login field
// that holds several logins, a folded second's, is no point the sweep hands a
// sink: the folds happen behind Settle.
func TestEveryLoginFieldCarriesItsID(t *testing.T) {
	t.Parallel()
	for m, fields := range collect.LoginFields {
		for _, f := range fields {
			if f.ID == "" && f.Why == "" {
				t.Errorf("%s's %s carries no id and does not say why", m, f.Login)
			}
		}
	}
	carried := map[string]int{}
	for _, p := range sweptPoints(t) {
		for _, f := range collect.LoginFields[p.Measurement] {
			v, written := p.Fields[f.Login].(string)
			if !written {
				t.Errorf("a point of %s carries no %s: a login field is written on every row", p.Measurement, f.Login)
				continue
			}
			if f.ID == "" || collect.NoLogin(v) {
				continue
			}
			if _, ok := p.Fields[f.ID].(int64); !ok {
				t.Errorf("%s names %s in %s and carries %s = %#v, want its id as an int64", p.Measurement, v, f.Login,
					f.ID, p.Fields[f.ID])
				continue
			}
			carried[p.Measurement+"."+f.ID]++
		}
	}
	if len(carried) < 8 {
		t.Errorf("the sweep carried ids in only %v", carried)
	}
}

// TestOneIDIsOneLoginInTheSweep: within one sweep an account is one login,
// whichever road named it, which a rename must be compared by: two spellings
// of one app, with and without [bot], are one.
func TestOneIDIsOneLoginInTheSweep(t *testing.T) {
	t.Parallel()
	byID := map[int64]string{}
	for _, p := range sweptPoints(t) {
		for _, a := range collect.AccountsOf(p) {
			if was, ok := byID[a.ID]; ok && !collect.SameAccountLogin(was, a.Login) {
				t.Errorf("id %d is %s in one row and %s in another (%s)", a.ID, was, a.Login, p.Measurement)
			}
			byID[a.ID] = a.Login
		}
	}
	if len(byID) < 5 {
		t.Errorf("the sweep named %d accounts by id", len(byID))
	}
}

// TestEveryNewIDIsAGraphiteIdentifier: an account's or an item's id is an
// integer field, which Graphite would write as a path of meaningless values,
// so each is one of the ids it leaves out; gh_rule_suite's actor_id has been
// a path since 2.9.0 and stays one.
func TestEveryNewIDIsAGraphiteIdentifier(t *testing.T) {
	t.Parallel()
	for m, fields := range collect.LoginFields {
		for _, f := range fields {
			if f.ID == "" || m == "gh_rule_suite" {
				continue
			}
			if !sink.Identifier(m, f.ID) {
				t.Errorf("%s.%s is an id and Graphite writes it as a path", m, f.ID)
			}
		}
	}
	for m, id := range map[string]string{"gh_star": "stargazer_id", "gh_fork": "fork_id", "gh_pull_request_review": "review_id"} {
		if !sink.Identifier(m, id) {
			t.Errorf("%s.%s is an id and Graphite writes it as a path", m, id)
		}
	}
	if sink.Identifier("gh_rule_suite", "actor_id") {
		t.Error("gh_rule_suite.actor_id, a path since 2.9.0, is left out of Graphite")
	}
}

// TestEveryIDOfAMeasurement2120AddsIsAGraphiteIdentifier: every id a
// measurement new in 2.12.0 writes, whatever names it. No path of one was ever
// written, so none has a history to keep, and as a path each is a whisper file
// of meaningless values, repo_id one written as 1.23456789e+08.
// gh_agent_task's repo_id and gh_org_installation's app_id were missed while
// the login ids were all the test above held.
func TestEveryIDOfAMeasurement2120AddsIsAGraphiteIdentifier(t *testing.T) {
	t.Parallel()
	for _, p := range sweptPoints(t) {
		if !slices.Contains(newIn2120, p.Measurement) {
			continue
		}
		for f, v := range p.Fields {
			switch v.(type) {
			case int, int64, float64:
			default:
				continue
			}
			if strings.HasSuffix(f, "_id") && !sink.Identifier(p.Measurement, f) {
				t.Errorf("%s.%s is an id and Graphite writes it as a path", p.Measurement, f)
			}
		}
	}
}

// newIn2120 is every measurement 2.12.0 adds, which main's identity.json
// lacks.
var newIn2120 = []string{
	"gh_agent_task", "gh_contributor", "gh_org_app", "gh_org_budget", "gh_org_installation", "gh_org_policy",
	"gh_org_premium_request_usage", "gh_org_secret", "gh_pages", "gh_premium_request_usage",
	"gh_secret_scanning_alert_item", "gh_sponsors_activity", "gh_tag",
}

// TestAccountAndRepositoryRenameKeysDoNotCollide: a store's record holds the
// renames of repositories and of accounts in one map, by Key, so the two
// never name one record, whatever the id and the name.
func TestAccountAndRepositoryRenameKeysDoNotCollide(t *testing.T) {
	t.Parallel()
	repo := run.Rename{RepoID: 7, From: "octocat"}
	account := run.AccountRename{Tag: "user", ID: 7, From: "octocat"}
	if repo.Key() == account.Key() || !strings.HasPrefix(account.Key(), "account/") {
		t.Errorf("a repository's rename is %q and an account's %q", repo.Key(), account.Key())
	}
	if account.Rename().Key() != account.Key() || !account.Rename().Account() {
		t.Errorf("an account rename planned as %+v keys as %q, want %q", account.Rename(), account.Rename().Key(),
			account.Key())
	}
	if repo.Key() != "rename/7/octocat" {
		t.Errorf("a repository rename's key moved to %q, which every 2.11.0 record names", repo.Key())
	}
}

// TestOwnedIsEveryMeasurementOfTheAccount: an account rename is looked for in
// every measurement with an account tag, which is every measurement an
// account family writes the account's login in.
func TestOwnedIsEveryMeasurementOfTheAccount(t *testing.T) {
	t.Parallel()
	owned := Owned()
	for _, m := range []string{"gh_account", "gh_contribution_day", "gh_star_given", "gh_org", "gh_package"} {
		if owned[m] == "" {
			t.Errorf("%s is no measurement an account rename is looked for in: %v", m, owned)
		}
	}
	if owned["gh_org"] != "org" || owned["gh_account"] != "user" {
		t.Errorf("the account tags are %q and %q", owned["gh_org"], owned["gh_account"])
	}
	for _, m := range []string{"gh_star", "gh_fork", "gh_repo"} {
		if owned[m] != "" {
			t.Errorf("%s has an account tag %q", m, owned[m])
		}
	}
}

// accountRows are the rows of one measurement under an account's two logins:
// two days both logins hold, one only the old login holds, and a row dated
// after the rename was recorded.
func accountRows(renamed time.Time) (from, to []teardown.Row) {
	day := func(d int, user string) teardown.Row {
		return teardown.Row{
			Time:    time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC),
			Columns: map[string]any{"user": user, "count": int64(d)},
		}
	}
	from = []teardown.Row{day(1, "old"), day(2, "old"), day(3, "old")}
	to = []teardown.Row{day(1, "new"), day(2, "new")}
	late := teardown.Row{Time: renamed.Add(time.Hour), Columns: map[string]any{"user": "old"}}
	return append(from, late), append(to, teardown.Row{Time: late.Time, Columns: map[string]any{"user": "new"}})
}

// TestAnAccountRenameRemovesOnlyTheOldLoginsDoubles: of the old login's rows,
// only those whose instant and every other tag the new login holds go; a row
// only the old login holds is history and stays, and a row dated after the
// rename was recorded stays and says so, since only another configuration
// could have written it.
func TestAnAccountRenameRemovesOnlyTheOldLoginsDoubles(t *testing.T) {
	t.Parallel()
	renamed := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rn := run.AccountRename{Tag: "user", ID: 583231, From: "old", To: "new", Found: renamed}.Rename()
	from, to := accountRows(renamed)
	tags := []string{"user"}
	n := naming("gh_contribution_day", rn)
	fromRows := slices.DeleteFunc(slices.Clone(from), func(r teardown.Row) bool {
		return !slices.ContainsFunc(to, func(o teardown.Row) bool { return n.Key(o, tags) == n.Key(r, tags) })
	})
	drop, left := renameRule("gh_contribution_day", tags, rn, fromRows, to)
	if len(drop) != 2 || !drop[0].Time.Equal(from[0].Time) || !drop[1].Time.Equal(from[1].Time) {
		t.Errorf("the rule drops %v, want the two days both logins hold", drop)
	}
	if len(left) != 1 || !strings.Contains(left[0], "dated after the rename was recorded") {
		t.Errorf("the rule leaves %v, want the row dated after the rename named", left)
	}
}

// TestAnAccountRenameReadsTheRepositoriesUnderTheNewLogin: a rename of the
// account renames every repository it owns, so a row of the old login reads
// its owner and its full name's owner as the new login.
func TestAnAccountRenameReadsTheRepositoriesUnderTheNewLogin(t *testing.T) {
	t.Parallel()
	n := teardown.AccountNaming("user", "old", "new")
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	tags := []string{"full_name", "owner", "repo", "user"}
	before := teardown.Row{Time: at, Columns: map[string]any{
		"user": "old", "owner": "old", "full_name": "old/x", "repo": "x",
	}}
	after := teardown.Row{Time: at, Columns: map[string]any{
		"user": "new", "owner": "new", "full_name": "new/x", "repo": "x",
	}}
	other := teardown.Row{Time: at, Columns: map[string]any{
		"user": "old", "owner": "older", "full_name": "older/x", "repo": "x",
	}}
	if n.Key(before, tags) != n.Key(after, tags) {
		t.Error("the account's own repository does not read as the same row under the new login")
	}
	if n.Key(other, tags) == n.Key(after, tags) {
		t.Error("a repository of an owner whose login starts with the old one reads as renamed")
	}
}

// TestAnAccountRenameIsPlannedFromTheStateFile: a rename of the configured
// account the start recorded is a rename in -migrate's plan, labeled as an
// account's, looked for in every measurement with an account tag, and
// checked with GitHub by the account's id.
func TestAnAccountRenameIsPlannedFromTheStateFile(t *testing.T) {
	t.Parallel()
	in, _ := pruneInput(t, supersededShapes())
	renamed := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	in.State.RecordAccountRename(run.AccountRename{
		Tag: "user", ID: 583231, From: "octocat", To: "octocat-new", Found: renamed, By: "configured",
	})
	asked := 0
	in.Accounts = func(_ context.Context, tag string, id int64) (string, error) {
		asked++
		if tag != "user" || id != 583231 {
			return "", fmt.Errorf("asked about %s %d", tag, id)
		}
		return "octocat-new", nil
	}
	p := Make(t.Context(), in)
	found := false
	for _, st := range p.Stores {
		for _, ri := range st.Renames {
			if !ri.Rename.Account() {
				continue
			}
			found = true
			if ri.Label() != "account rename octocat to octocat-new (id 583231)" {
				t.Errorf("%s: the rename is labeled %q", st.Name, ri.Label())
			}
			if st.Name == "influxdb" && (!slices.Contains(ri.In, "gh_account") || slices.Contains(ri.In, "gh_star")) {
				t.Errorf("%s: looked for in %v", st.Name, ri.In)
			}
			if !strings.Contains(ri.Check, "GitHub answers account 583231 as octocat-new") {
				t.Errorf("%s: checked as %q", st.Name, ri.Check)
			}
		}
	}
	if !found || asked == 0 {
		t.Errorf("the plan holds no account rename, or GitHub was asked %d times", asked)
	}
}

// TestTheAccountSQLNamesOneTableAndTheRule: the DELETE the SQL file and
// Telegraf are handed names the measurement alone, asks the old login's rows
// dated before the rename was recorded, and reads the owner and the full
// name's owner under the new login.
func TestTheAccountSQLNamesOneTableAndTheRule(t *testing.T) {
	t.Parallel()
	rn := run.AccountRename{
		Tag: "user", ID: 583231, From: "o'ld", To: "new", Found: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}.Rename()
	sql := renameSQLOf("gh_contribution_day_repo", rn)
	for _, want := range []string{
		`DELETE FROM "gh_contribution_day_repo" o WHERE o."user" = 'o''ld'`,
		`o."time" < '2026-12-01T00:00:00Z'`,
		`n."user" = 'new'`,
		`THEN 'new' || substr(`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("the account SQL lacks %s:\n%s", want, sql)
		}
	}
	if _, err := teardown.PruneBlock("gh_contribution_day_repo", []string{sql}); err != nil {
		t.Errorf("the guard refuses the account SQL: %v", err)
	}
}

// TestTheReshapeFoldIsTheCollectorsFold renders one second of two members of
// each measurement whose rows fold, through the collector and Settle's fold,
// and through the reshape of the two rows 2.11.0 wrote of them, and holds the
// two to one row: the count, the sums and the joined logins agree, so a row a
// sweep writes since the reshape and the row the reshape made agree.
func TestTheReshapeFoldIsTheCollectorsFold(t *testing.T) {
	t.Parallel()
	for _, c := range foldCases(t) {
		entry := Registry[slices.IndexFunc(Registry, func(m Migration) bool {
			return m.Kind == Reshape && m.Measurement == c.measurement
		})]
		spec := entry.reshapeSpec(nil)
		var rows []teardown.Row
		for _, p := range c.old {
			cols := map[string]any{}
			maps.Copy(cols, p.Fields)
			for k, v := range p.Tags {
				cols[k] = v
			}
			for tag, field := range entry.Carry {
				if v, ok := cols[field]; ok {
					cols[tag] = v
					delete(cols, field)
				}
			}
			rows = append(rows, teardown.Row{Time: p.Time, Columns: cols})
		}
		folded, err := teardown.FoldRows(spec, rows)
		if err != nil || len(folded) != 1 {
			t.Errorf("%s: the reshape kept %v, %v, want one row", c.measurement, folded, err)
			continue
		}
		if len(c.now) != 1 {
			t.Errorf("%s: the collector wrote %d rows of the second, want one", c.measurement, len(c.now))
			continue
		}
		for _, f := range c.compare {
			got, want := fmt.Sprint(folded[0].Columns[f]), fmt.Sprint(c.now[0].Fields[f])
			if got != want {
				t.Errorf("%s: the reshape folds %s to %s, the collector to %s", c.measurement, f, got, want)
			}
		}
	}
}

// foldCase is one second of two members of a measurement: the rows 2.11.0
// wrote of it, one per member, and the row a sweep writes now, and the fields
// the two are held to.
type foldCase struct {
	measurement string
	old, now    []sink.Point
	compare     []string
}

// foldCases is a second of two of each folded measurement. The points of
// the measurements Settle folds are what their collectors write of each
// member, which the collectors' own tests hold them to, folded by sink.Fold
// as Settle folds them; the repository activity is read through its
// collector from a listing of two actors in one second, and folded so.
func foldCases(t *testing.T) []foldCase {
	t.Helper()
	at := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	repo := map[string]string{"owner": "o", "repo": "r", "full_name": "o/r"}
	member := func(m, id string, tags map[string]string, fields map[string]any) sink.Point {
		return sink.Point{Measurement: m, Tags: maps.Clone(tags), Fields: fields, Time: at, Member: id}
	}
	settled := func(m string, compare []string, members ...sink.Point) foldCase {
		return foldCase{measurement: m, old: members, now: sink.Fold(members), compare: compare}
	}
	event := maps.Clone(repo)
	maps.Copy(event, map[string]string{"event": "mentioned", "kind": "issue", "bot": "false", "label": "(none)", "milestone": "(none)"})
	suite := maps.Clone(repo)
	maps.Copy(suite, map[string]string{"result": "bypass", "ref_type": "branch"})
	return []foldCase{
		settled("gh_star", []string{"starred", "stargazer"},
			member("gh_star", "117532145", repo, map[string]any{"starred": 1, "stargazer": "antonfm-itx", "stargazer_id": int64(117532145)}),
			member("gh_star", "353552287", repo, map[string]any{"starred": 1, "stargazer": "AntFi03", "stargazer_id": int64(353552287)})),
		settled("gh_fork", []string{"forked", "forks", "stars", "listed", "forked_by"},
			member("gh_fork", "1469976344", repo, map[string]any{"forks": 1, "stars": 2, "listed": true, "forked_by": "santo-git-glitch"}),
			member("gh_fork", "1470161546", repo, map[string]any{"forks": 0, "stars": 5, "listed": false, "forked_by": "arifulislamsanto"})),
		settled("gh_issue_event", []string{"events", "mentioned_login", "actor_login"},
			member("gh_issue_event", "MEE_1", event, map[string]any{"events": 1, "number": 3, "actor_login": "(none)", "mentioned_login": "bob"}),
			member("gh_issue_event", "MEE_2", event, map[string]any{"events": 1, "number": 3, "actor_login": "(none)", "mentioned_login": "Alice"})),
		settled("gh_sponsorship", []string{"sponsorship", "amount_cents", "party"},
			member("gh_sponsorship", "S_1", map[string]string{"user": "octocat", "direction": "sponsor"},
				map[string]any{"sponsorship": 1, "amount_cents": 500, "party": "curl"}),
			member("gh_sponsorship", "S_2", map[string]string{"user": "octocat", "direction": "sponsor"},
				map[string]any{"sponsorship": 1, "amount_cents": 1000, "party": "private"})),
		settled("gh_rule_suite", []string{"suites", "actor_login"},
			member("gh_rule_suite", "11", suite, map[string]any{"suites": 1, "actor_login": "hubot"}),
			member("gh_rule_suite", "12", suite, map[string]any{"suites": 1, "actor_login": "octocat"})),
		settled("gh_rule_failure", []string{"failures", "actor_login"},
			member("gh_rule_failure", "11", withRule(suite), map[string]any{"failures": 1, "actor_login": "hubot"}),
			member("gh_rule_failure", "12", withRule(suite), map[string]any{"failures": 1, "actor_login": "octocat"})),
		activityCase(t, at, repo),
	}
}

// withRule is a rule suite's tags with the rule a failure names.
func withRule(tags map[string]string) map[string]string {
	out := maps.Clone(tags)
	maps.Copy(out, map[string]string{"source": "ruleset", "ruleset_id": "21", "rule_type": "non_fast_forward"})
	return out
}

// activityCase is a second of two actors' force pushes, as the collector
// reads it and as 2.11.0 wrote it, a row per actor.
func activityCase(t *testing.T, at time.Time, repo map[string]string) foldCase {
	t.Helper()
	stamp := at.Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `[
		  {"id": 3, "ref": "refs/heads/a", "timestamp": %[1]q, "activity_type": "force_push", "actor": {"login": "Bob"}},
		  {"id": 2, "ref": "refs/heads/b", "timestamp": %[1]q, "activity_type": "force_push", "actor": {"login": "Bob"}},
		  {"id": 1, "ref": "refs/heads/c", "timestamp": %[1]q, "activity_type": "force_push", "actor": {"login": "alice"}}
		]`, stamp)
	}))
	t.Cleanup(srv.Close)
	c := ghapi.New("test-token", 0)
	c.SetBaseURL(srv.URL)
	now, err := collect.RepoActivityLog{}.Collect(t.Context(), c, collect.Repo{Owner: "o", Name: "r", FullName: "o/r"}, at)
	if err != nil {
		t.Fatal(err)
	}
	tags := maps.Clone(repo)
	tags["activity"] = "force_push"
	row := func(actor, refs string, events int) sink.Point {
		return sink.Point{
			Measurement: "gh_repo_activity", Tags: maps.Clone(tags), Time: at,
			Fields: map[string]any{"events": events, "ref_name": refs, "actor_login": actor, "id": int64(events)},
		}
	}
	return foldCase{
		measurement: "gh_repo_activity", now: sink.Fold(now),
		old:     []sink.Point{row("Bob", "a,b", 2), row("alice", "c", 1)},
		compare: []string{"events", "actor_login", "ref_name"},
	}
}
