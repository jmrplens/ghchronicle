package collect

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// RepoInventory collects the per-repository policy surfaces that change on a
// scale of months, five of them a REST call each: what the GITHUB_TOKEN of a
// workflow is allowed to do, how old every secret of the two repository stores
// is, the environments whose own secrets follow at one call per environment,
// and whether code scanning is switched on by GitHub rather than by a workflow
// of its own. Last, for a repository whose listing says it has one, the Pages
// site: how it is built, its domain and its certificate.
//
// All of them are settings, not events. They are stamped at the start of the UTC
// day so a re-run converges on the row it already wrote, and so a change shows
// as the day the value moved.
//
// Universe. This runs over the repositories config.yaml sweeps, and that is a
// narrower set than the account. Measured on 2026-09-10: the two oldest
// secrets of the account, both API_TOKEN_GITHUB at 1,971 days, live in
// getANSIfrequencies and FFT2octave, which the sweep does not touch. The
// oldest secret this collector can ever see is therefore not the oldest secret
// there is. Widening the universe is a decision for the owner, not for this
// file.
type RepoInventory struct {
	// Refusals remembers the endpoints a repository refused, which for this
	// family is a 403 on the secret stores of a repository the token does not
	// administer, paid once a day rather than on every sweep. Nil asks every
	// time.
	Refusals *Refusals
	// Served reads the certificate each Pages site serves its visitors, one
	// handshake per host and pass, so the runner hands every repository of a
	// pass the same one. Nil asks no host.
	Served *ServedSites
}

func (inv RepoInventory) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	base := repoTags(repo.Owner, repo.Name)
	day := now.UTC().Truncate(24 * time.Hour)
	var points []sink.Point

	// What a workflow's own token may do by default. Of the six endpoints
	// under /actions/permissions this is the only one that separates
	// repositories at all: the other five were measured constant across the
	// 52 repositories of the account, or answer 422 for a public repository,
	// or 422 for a private one. Read means a workflow cannot push; write
	// means a compromised action can, and the same repositories are the ones
	// whose token can approve a pull request.
	var policy struct {
		DefaultWorkflowPermissions string `json:"default_workflow_permissions"`
		CanApprovePullRequests     bool   `json:"can_approve_pull_request_reviews"`
	}
	if _, _, err := inv.Refusals.GetJSON(ctx, c, repoPathPrefix+repo.FullName+"/actions/permissions/workflow", &policy, ""); err == nil {
		points = append(points, sink.Point{
			Measurement: "gh_actions_policy",
			Tags:        merge(base, map[string]string{"permissions": orNone(policy.DefaultWorkflowPermissions)}),
			Fields:      map[string]any{"policies": 1, "can_approve_pr": policy.CanApprovePullRequests},
			Time:        day,
		})
	} else if !isSkippable(err) {
		return points, err
	}

	for _, kind := range []string{"actions", "dependabot"} {
		secrets, err := secretsOf(ctx, c, inv.Refusals, repo, kind)
		if err != nil {
			return points, err
		}
		for _, s := range secrets {
			if s.Name == "" {
				continue
			}
			points = append(points, secretPoint(base, kind, s.Name, s, now, day))
		}
	}

	envSecrets, err := environmentSecrets(ctx, c, inv.Refusals, repo, base, now, day)
	points = append(points, envSecrets...)
	if err != nil {
		return points, err
	}

	setup, err := codeScanningSetup(ctx, c, inv.Refusals, repo, base, now, day)
	if err != nil {
		return points, err
	}
	points = append(points, setup...)

	if repo.HasPages {
		site, pagesErr := inv.pagesOf(ctx, c, repo, base, now)
		points = append(points, site...)
		if pagesErr != nil {
			return points, pagesErr
		}
	}
	return points, nil
}

// secretPoint is one secret of any of the three stores as a gh_secret row.
func secretPoint(base map[string]string, kind, name string, s repoSecret, now, day time.Time) sink.Point {
	return sink.Point{
		Measurement: "gh_secret",
		// The name is public already: it is written in the workflow file
		// that reads it. The value is not, and the API never returns it.
		// Bounded too, at 96 names across the account.
		Tags: merge(base, map[string]string{"kind": kind, "secret": name}),
		Fields: map[string]any{
			"secrets":  1,
			"age_days": int(now.Sub(s.CreatedAt).Hours() / 24),
			// Equal to age_days until somebody rotates the secret, which is
			// the point: the gap between the two is the only evidence a
			// credential was ever replaced.
			"days_since_rotation": int(now.Sub(s.UpdatedAt).Hours() / 24),
		},
		Time: day,
	}
}

// environmentSecrets reads the secrets each deployment environment holds,
// which reach only a job that deploys to that environment.
//
// The environment is part of the secret's name on the row, as
// `<environment>:<NAME>`, because one name can be held by two environments of
// one repository: measured on 2026-12-14, jmrplens/kleidos holds
// CLOUDFLARE_API_TOKEN in both kleidos-dev and api-reference, created three
// days apart. An environment tag would have been a tag added to an existing
// measurement, which changes every row's identity. A secret's name holds only
// letters, digits and underscores, so the last colon always separates the two
// whatever the environment is called; a colon and not a slash because Graphite
// keeps a colon in a path node and turns a slash into an underscore. The
// environment is a field as well, so a SQL store groups by it without
// splitting the tag.
//
// The list of environments is the one Settings reads, decoded into the same
// type, so the two families share one cached answer. Each environment's
// secrets are one page, as secretsOf reads a repository's: the longest list
// measured holds two.
func environmentSecrets(ctx context.Context, c *ghapi.Client, m *Refusals, repo Repo, base map[string]string, now, day time.Time) ([]sink.Point, error) {
	envs, err := environmentsOf(ctx, c, m, repo)
	if err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	var points []sink.Point
	for _, e := range envs.Environments {
		if e.Name == "" {
			continue
		}
		var body struct {
			Secrets []repoSecret `json:"secrets"`
		}
		path := repoPathPrefix + repo.FullName + "/environments/" + url.PathEscape(e.Name) + "/secrets?per_page=100"
		if _, _, askErr := m.GetJSON(ctx, c, path, &body, ""); askErr != nil {
			if isSkippable(askErr) {
				continue
			}
			return points, askErr
		}
		for _, s := range body.Secrets {
			if s.Name == "" {
				continue
			}
			p := secretPoint(base, "environment", e.Name+":"+s.Name, s, now, day)
			p.Fields["environment"] = e.Name
			points = append(points, p)
		}
	}
	return points, nil
}

type repoSecret struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// secretsOf reads one of the two secret stores of a repository.
//
// Both are asked for on every repository. Pruning dependabot to the
// repositories with dependency updates switched on would halve the calls,
// measured at 51 of 52 repositories holding none, but the flag that says so is
// not on Repo, and a repository that has secrets with the feature off is
// exactly the leftover worth seeing.
//
// One page, and no walk behind it: the longest secret list on this account is
// twelve names (gitlab-mcp-server, measured 2026-09-10), so a hundred is a
// ceiling nothing is near. A repository that did outgrow it would be silently
// short here.
func secretsOf(ctx context.Context, c *ghapi.Client, m *Refusals, repo Repo, kind string) ([]repoSecret, error) {
	var body struct {
		Secrets []repoSecret `json:"secrets"`
	}
	path := repoPathPrefix + repo.FullName + "/" + kind + "/secrets?per_page=100"
	if _, _, err := m.GetJSON(ctx, c, path, &body, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	return body.Secrets, nil
}

// codeScanningSetup reads whether GitHub's own default code scanning is
// configured, and records the answer even when there is none.
//
// not-configured does not mean "no code scanning". gitlab-mcp-server answers
// not-configured and runs CodeQL from a workflow it wrote itself, which
// gh_code_scanning_analysis sees and this does not. In that state the
// languages list is what GitHub detected in the repository, not what anything
// analyzed, so the field counts a possibility rather than a fact. The two
// measurements only mean something read together.
//
// A 403 is a state as well: measured on 24 of the 52 repositories, with the
// literal message "Code scanning is not enabled for this repository". Writing
// no row for those would make them indistinguishable from a repository the
// sweep never reached.
func codeScanningSetup(ctx context.Context, c *ghapi.Client, m *Refusals, repo Repo, base map[string]string, now, day time.Time) ([]sink.Point, error) {
	var setup struct {
		State      string     `json:"state"`
		Languages  []string   `json:"languages"`
		QuerySuite string     `json:"query_suite"`
		Schedule   string     `json:"schedule"`
		UpdatedAt  *time.Time `json:"updated_at"`
	}
	fields := map[string]any{"setups": 1}
	state := "unavailable"
	if _, _, err := m.GetJSON(ctx, c, repoPathPrefix+repo.FullName+"/code-scanning/default-setup", &setup, ""); err == nil {
		state = setup.State
		fields["languages"] = len(setup.Languages)
		// updated_at is null whenever the state is not-configured, measured on
		// gitlab-mcp-server and mcp.jmrp.io. Reading it as a zero time would
		// publish an age of about twenty thousand days, which is worse than
		// publishing nothing: it is a number a panel will happily chart.
		if setup.UpdatedAt != nil && !setup.UpdatedAt.IsZero() {
			fields["days_since_change"] = int(now.Sub(*setup.UpdatedAt).Hours() / 24)
		}
	} else if !isSkippable(err) {
		// A rate limit or a broken token arrives here and must not be filed
		// as "this repository has no code scanning".
		return nil, err
	}
	return []sink.Point{{
		Measurement: "gh_code_scanning_setup",
		Tags: merge(base, map[string]string{
			"state": orNone(state),
			// Both are absent on a 403 and schedule is null on
			// not-configured, so both carry a fallback. A tag written on some
			// rows and not others gives one measurement two Graphite depths.
			"query_suite": orNone(setup.QuerySuite),
			"schedule":    orNone(setup.Schedule),
		}),
		Fields: fields,
		Time:   day,
	}}, nil
}

// pagesOf reads a repository's GitHub Pages site as a daily snapshot.
//
// A site's state has no date of its own, a domain added, a build switched, a
// certificate renewed, so it is stamped at the start of the UTC day and
// rewritten through it, and everything but the repository is a field: as a
// tag, a renewal would open a second row on the day it happened.
//
// It is asked only of a repository whose listing says it has a site, which 12
// of the account's repositories did on 2026-12-14, and it carries a validator:
// a day on which nothing moved is a 304. A 404 is a site switched off since
// the listing was read, and through the family's refusals it is not asked
// again that day. pages/health, GitHub's verdict on the domain's DNS, answered
// 202 with every field null and is not read.
//
// The certificate is the reason the row exists. A project site is served under
// the account site's domain and GitHub repeats that site's certificate on it:
// on 2026-12-14 the account site's was in state bad_authz ("The ACME
// authorization is in a bad state. We need to start over.") with 29 days
// left, and the ten project sites under it said the same. A certificate GitHub
// cannot renew keeps serving until the day it expires, and nothing else says
// so before then. Unless the site is served through a proxy, which GitHub's
// answer cannot say: what the site's host really serves is read beside it
// (ServedSites). A state GitHub no longer renews from is a fault where
// visitors are served GitHub's own certificate (served_by_github), which
// keeps serving until the day it expires, and the proxy's doing where they
// are not; there the fault is a certificate a browser refuses or one near its
// end.
func (inv RepoInventory) pagesOf(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, now time.Time) ([]sink.Point, error) {
	m, served, day := inv.Refusals, inv.Served, now.UTC().Truncate(24*time.Hour)
	var site struct {
		// A null decodes as the empty string, which setNonEmpty leaves out.
		Status          string            `json:"status"`
		CNAME           string            `json:"cname"`
		HTMLURL         string            `json:"html_url"`
		BuildType       string            `json:"build_type"`
		Public          bool              `json:"public"`
		HTTPSEnforced   bool              `json:"https_enforced"`
		ProtectedDomain string            `json:"protected_domain_state"`
		Certificate     *namedCertificate `json:"https_certificate"`
	}
	if _, _, err := m.GetJSON(ctx, c, repoPathPrefix+repo.FullName+"/pages", &site, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	// The certificate's state, the build and the domain are written on every
	// row, (none) where GitHub names nothing, so the columns a panel reads
	// exist from the first row a store keeps: a site under github.io is
	// served on GitHub's own certificate and its answer has no
	// https_certificate at all (octocat/octocat.github.io, 2026-12-14).
	certState := noneTag
	if site.Certificate != nil {
		certState = orNone(site.Certificate.State)
	}
	fields := map[string]any{
		"pages":          1,
		"https_enforced": site.HTTPSEnforced,
		"public":         site.Public,
		"cert_state":     certState,
		"build_type":     orNone(site.BuildType),
		// The host the site is served at, which every answer names: a
		// project site has no cname of its own, and a site under github.io
		// no certificate to name a domain, so neither of those can be what
		// a panel lists the sites by.
		"domain": orNone(hostOf(site.HTMLURL)),
	}
	// status is null on every workflow-built project site measured and
	// "built" only on the account site, so it is written only when sent.
	setNonEmpty(fields, "status", site.Status)
	setNonEmpty(fields, "cname", site.CNAME)
	setNonEmpty(fields, "protected_domain", site.ProtectedDomain)
	if cert := site.Certificate; cert != nil {
		setNonEmpty(fields, "cert_domain", strings.Join(cert.Domains, ","))
		// Whole days from the day of the read to the day it expires,
		// negative once it has: GitHub names the expiry as a date.
		if expires, ok := expiryDay(cert.ExpiresAt); ok {
			fields["cert_days_left"] = int(expires.Sub(day).Hours() / 24)
		}
	}
	servedFields(ctx, served, fields, site.HTMLURL, site.Certificate, now, day)
	p := sink.Point{
		Measurement: "gh_pages",
		Tags:        merge(base),
		// GitHub's own address of the site: http:// for one that does not
		// enforce HTTPS, which is still absolute.
		Fields: withURL(fields, site.HTMLURL),
		Time:   day,
	}
	// A pass stopped during the handshake wrote the row without what the
	// host served: the error keeps the repository out of a backfill's
	// checkpoint, so that a resumed one asks the host again.
	return []sink.Point{p}, ctx.Err()
}

// servedFields writes on a Pages row what the site's host served its
// visitors (ServedSites): whether that certificate is valid for the host, why
// not, who issued it, the names it covers, the days it has left counted as
// cert_days_left is, and whether it is the certificate GitHub names. A host
// that was not asked writes none of them, and one that presented no
// certificate only the first two.
func servedFields(ctx context.Context, served *ServedSites, fields map[string]any, siteURL string, named *namedCertificate, now, day time.Time) {
	got, asked := served.read(ctx, siteURL, now)
	if asked {
		fields["served_valid"] = got.err == nil
	}
	if asked && got.err != nil {
		fields["served_error"] = servedProblem(got.err, got.chain, now)
	}
	if leaf := got.leaf(); leaf != nil {
		setNonEmpty(fields, "served_issuer", issuerOf(leaf))
		setNonEmpty(fields, "served_issuer_cn", leaf.Issuer.CommonName)
		setNonEmpty(fields, "served_domains", strings.Join(servedNames(leaf), ","))
		fields["served_days_left"] = int(leaf.NotAfter.UTC().Truncate(24*time.Hour).Sub(day).Hours() / 24)
		if expires, ok := expiryDay(named.expiry()); ok && len(named.domains()) > 0 {
			fields["served_by_github"] = isNamed(leaf, named.Domains, expires)
		}
	}
}

// expiryDay reads a certificate's expiry, which GitHub sends as a date and is
// read as a full timestamp too, as the start of its UTC day.
func expiryDay(s string) (time.Time, bool) {
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Truncate(24 * time.Hour), true
	}
	return time.Time{}, false
}
