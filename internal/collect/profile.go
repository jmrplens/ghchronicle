package collect

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Profile collects the account-wide surfaces that are not repositories:
// packages, gists, social accounts and Copilot agent tasks.
//
// Packages come from REST deliberately. GraphQL reports zero packages for this
// account while REST lists four containers in the registry, so the pretty
// query is simply wrong here.
//
// Orgs are the configured organizations, whose packages are read beside the
// account's under the organization's own paths, with `user` naming the
// organization: the namespace that owns a package is what tells an account's
// package from an organization's of the same name and type, which would
// otherwise be one row, since a package attached to no repository names none.
//
// Tagged is the state file's memory of the versions an earlier pass wrote
// carrying a tag, read and never changed; Seen, when set, is handed what this
// pass learned of them. See PackagesSeen.
type Profile struct {
	Login  string
	Orgs   []string
	Walk   Walk
	Tagged map[string]TaggedPackage
	Seen   *PackagesSeen
}

// TaggedPackage is what the state file remembers of one package: the
// repository its rows name, which a package deleted whole no longer says, and
// every version a pass wrote carrying a tag, by id, with its created_at.
type TaggedPackage struct {
	Repo     string               `json:"repo,omitempty"`
	Versions map[string]time.Time `json:"versions"`
}

// PackagesSeen is what a profile pass learned of each package's versions, by
// PackageKey.
//
// A container tag moves: latest goes to each new release, and a tag such as
// nightly leaves a version that carries no other. GitHub dates nothing when
// it does (none of 1,695 versions measured on 2026-12-14 had an updated_at
// other than its created_at), and an untagged version is never a row, so only
// a memory of the versions written tagged says which to write again with
// tag_count 0. Tagged is every version written tagged, with the repository
// the package names, which the runner keeps at once, since that claims
// nothing a store lacks; Untagged is every remembered version written with
// tag_count 0, untagged now or deleted, alone or with its whole package, which
// it forgets only once every sink took that row.
type PackagesSeen struct {
	Tagged   map[string]TaggedPackage
	Untagged map[string][]string
}

// PackageKey names a package in the memory: its owner, which is the account
// or an organization (the `user` tag), its type and its name.
func PackageKey(owner, kind, name string) string {
	return owner + "/" + kind + "/" + name
}

// learn records what one package's walk wrote.
func (s *PackagesSeen) learn(key, repo string, tagged map[string]time.Time, untagged []string) {
	if s == nil {
		return
	}
	if len(tagged) > 0 {
		if s.Tagged == nil {
			s.Tagged = map[string]TaggedPackage{}
		}
		s.Tagged[key] = TaggedPackage{Repo: repo, Versions: tagged}
	}
	if len(untagged) > 0 {
		if s.Untagged == nil {
			s.Untagged = map[string][]string{}
		}
		s.Untagged[key] = untagged
	}
}

func (p Profile) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	base := map[string]string{"user": p.Login}
	var points []sink.Point

	// What could not be confirmed gone is handed up at the end, with every
	// other row of the pass: see confirmGone.
	var unconfirmed []error
	packages, err := p.packagePoints(ctx, c, "/user/packages", base, now, &unconfirmed)
	points = append(points, packages...)
	if err != nil {
		return points, errors.Join(append(unconfirmed, err)...)
	}
	for _, org := range p.Orgs {
		owned, orgErr := p.packagePoints(ctx, c, "/orgs/"+url.PathEscape(org)+"/packages",
			map[string]string{"user": org}, now, &unconfirmed)
		points = append(points, owned...)
		if orgErr != nil {
			return points, errors.Join(append(unconfirmed, orgErr)...)
		}
	}
	rest, err := p.surfaces(ctx, c, base, now)
	return append(points, rest...), errors.Join(append(unconfirmed, err)...)
}

// surfaces is the profile's surfaces that are not packages.
func (p Profile) surfaces(ctx context.Context, c *ghapi.Client, base map[string]string, now time.Time) ([]sink.Point, error) {
	points, err := gistPoints(ctx, c, base, now)
	if err != nil {
		return points, err
	}
	socials, err := p.socialAccountPoints(ctx, c, base, now)
	points = append(points, socials...)
	if err != nil {
		return points, err
	}
	// Last, since it is charged to a bucket of its own: a spent
	// mission_control hands up the error with every other row of the pass.
	tasks, err := agentTasks(ctx, c, p.Walk, base)
	return append(points, tasks...), err
}

// packageKinds are the registries REST lists one at a time; there is no
// listing across all of them. Shared with the account family, which counts
// the same listings for gh_account.packages.
var packageKinds = []string{"container", "npm", "maven", "rubygems", "docker", "nuget"}

// packagePoints is one point per package with its version count and
// visibility, plus a point per version that carries a tag or that an earlier
// pass wrote carrying one (see renderVersions). owner is the path the
// namespace's packages are listed under, /user/packages for the account and
// /orgs/{org}/packages for an organization, and every other path of a package
// hangs from it.
//
// A failure to confirm whether a remembered version or package is gone is
// added to unconfirmed and decides nothing about it, rather than ending the
// pass: see confirmGone.
func (p Profile) packagePoints(ctx context.Context, c *ghapi.Client, owner string, base map[string]string,
	now time.Time, unconfirmed *[]error,
) ([]sink.Point, error) {
	var points []sink.Point
	for _, kind := range packageKinds {
		var pkgs []struct {
			Name       string    `json:"name"`
			Type       string    `json:"package_type"`
			Visibility string    `json:"visibility"`
			HTMLURL    string    `json:"html_url"`
			CreatedAt  time.Time `json:"created_at"`
			UpdatedAt  time.Time `json:"updated_at"`
			Repository *struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		}
		path := owner + "?package_type=" + kind + "&per_page=100"
		if _, _, err := c.GetJSON(ctx, path, &pkgs, ""); err != nil {
			if isSkippable(err) {
				continue
			}
			return points, err
		}
		listed := map[string]bool{}
		for _, pk := range pkgs {
			listed[PackageKey(base["user"], pk.Type, pk.Name)] = true
			repo := ""
			if pk.Repository != nil {
				repo = pk.Repository.FullName
			}
			// A package GitHub attaches to no repository names none of the
			// three rather than dropping the keys: an empty tag value is not
			// written at all, which would put those rows in a series of their
			// own carrying no repository column for a query to name.
			tags := merge(base, fullNameTags(repo), map[string]string{
				"package": pk.Name, "type": pk.Type,
				"visibility": pk.Visibility,
			})
			fields := map[string]any{
				"age_days":          int(now.Sub(pk.CreatedAt).Hours() / 24),
				"days_since_update": int(now.Sub(pk.UpdatedAt).Hours() / 24),
				"url":               pk.HTMLURL,
			}
			key := PackageKey(base["user"], pk.Type, pk.Name)
			read, err := p.versionsOf(ctx, c, owner, pk.Type, pk.Name)
			if err != nil {
				return points, err
			}
			memory := p.Tagged[key].Versions
			gone, err := confirmGone(ctx, c, owner, pk.Type, pk.Name, &read, memory)
			if err != nil {
				*unconfirmed = append(*unconfirmed, err)
			}
			vpts, tagged, learned := renderVersions(read, memory, gone, tags)
			p.Seen.learn(key, repo, learned.tagged, learned.untagged)
			fields["versions"] = read.total
			fields["tagged_versions"] = tagged
			points = append(points, sink.Point{
				Measurement: "gh_package", Tags: tags, Fields: fields, Time: now,
			})
			points = append(points, vpts...)
		}
		// A listing shorter than its page lists every package of the kind,
		// so a remembered package it lacks was deleted whole, or is no longer
		// this token's to see, which its own element says.
		if len(pkgs) < 100 {
			deleted, err := p.packagesGone(ctx, c, owner, base, kind, listed)
			points = append(points, deleted...)
			if err != nil {
				*unconfirmed = append(*unconfirmed, err)
			}
		}
	}
	return points, nil
}

// packagesGone writes every remembered version of each package of one owner
// and kind that a whole listing no longer names, and whose own element
// answers 404 or 410, with tag_count 0 at its remembered instant: a package
// deleted whole takes every version with it, and its rows would otherwise
// list them with the tags they last carried for good. The rows name the
// repository the memory kept, since nothing else of the package is served.
// A package whose element still answers is decided nothing about.
func (p Profile) packagesGone(ctx context.Context, c *ghapi.Client, owner string, base map[string]string,
	kind string, listed map[string]bool,
) ([]sink.Point, error) {
	prefix := PackageKey(base["user"], kind, "")
	var points []sink.Point
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(p.Tagged)) {
		name, ok := strings.CutPrefix(key, prefix)
		if !ok || name == "" || listed[key] {
			continue
		}
		var element struct{}
		_, _, err := c.GetJSON(ctx, fmt.Sprintf("%s/%s/%s", owner, kind, url.PathEscape(name)), &element, "")
		if !isGone(err) {
			if err != nil && !isSkippable(err) {
				errs = append(errs, err)
			}
			continue
		}
		memory := p.Tagged[key]
		tags := merge(base, fullNameTags(memory.Repo), map[string]string{"package": name, "type": kind})
		var rows []versionRow
		var untagged []string
		for _, id := range slices.Sorted(maps.Keys(memory.Versions)) {
			n, _ := strconv.ParseInt(id, 10, 64)
			rows = append(rows, versionRow{id: n, at: memory.Versions[id]})
			untagged = append(untagged, id)
		}
		p.Seen.learn(key, memory.Repo, nil, untagged)
		points = append(points, versionPoints(rows, tags, "")...)
	}
	return points, errors.Join(errs...)
}

// isGone says GitHub answered 404 or 410 for an element: it does not exist,
// which a 403 does not say.
func isGone(err error) bool {
	if unavailable, ok := errors.AsType[*ghapi.UnavailableError](err); ok {
		return unavailable.Status == http.StatusNotFound || unavailable.Status == http.StatusGone
	}
	status, ok := errors.AsType[*ghapi.StatusError](err)
	return ok && status.Code == http.StatusGone
}

// confirmGone asks, of each remembered version a walk that reached the end of
// the list did not find, its own element: a 404 or 410 is a version GitHub
// deleted, and an answer is one the walk missed, added to what it read.
//
// The list pages by offset, newest created first, so a version deleted from
// an earlier page while the walk reads a later one moves every older version
// a place up, and the one at the top of the next page is on neither: written
// as deleted, it left "Container tags published" while GitHub still served it
// tagged, until the next pass, and Elasticsearch, which replaces a document
// whole, kept its row without its digest or its url. One request per version
// a whole walk misses, which is a version deleted almost every time. A walk
// cut short decides nothing and asks nothing. A failure to ask decides
// nothing about that version, which is counted as remembered, and is handed
// up.
func confirmGone(ctx context.Context, c *ghapi.Client, owner, kind, name string, read *versionWalk,
	memory map[string]time.Time,
) (map[string]bool, error) {
	gone := map[string]bool{}
	if !read.ended || len(memory) == 0 {
		return gone, nil
	}
	reached := map[string]bool{}
	for _, v := range read.read {
		reached[strconv.FormatInt(v.ID, 10)] = true
	}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(memory)) {
		if reached[id] {
			continue
		}
		var v packageVersion
		_, _, err := c.GetJSON(ctx, fmt.Sprintf("%s/%s/%s/versions/%s", owner, kind, url.PathEscape(name), id), &v, "")
		switch {
		case err == nil:
			read.read = append(read.read, v)
		case isGone(err):
			gone[id] = true
		case !isSkippable(err):
			errs = append(errs, err)
		}
	}
	return gone, errors.Join(errs...)
}

// versionsOf walks a package's version list and counts its versions.
//
// The version list is walked for the publication dates, which exist nowhere
// else, and the walk also counts what it saw. That count is a floor, not the
// total: it is bounded by Walk, and a package can have far more versions than
// the walk is allowed to page through, so the element's own number wins when
// there is one.
//
// version_count is absent from the listing and present on the element, which
// the old comment here had half right. Measured on this account: GET
// /user/packages?package_type=container returns no such key at all, while GET
// /user/packages/container/{name} answers 105 for a package whose version list
// declares rel="last" at page 35 with per_page=3. One request, and it is the
// only authoritative number.
func (p Profile) versionsOf(ctx context.Context, c *ghapi.Client, owner, kind, name string) (versionWalk, error) {
	read, err := p.versions(ctx, c, owner, kind, name)
	if err != nil {
		return versionWalk{}, err
	}
	declared, err := p.versionCount(ctx, c, owner, kind, name)
	if err != nil {
		return versionWalk{}, err
	}
	if declared > 0 {
		read.total = declared
	}
	return read, nil
}

// gistPoints counts the gists and what is in them.
//
// A gist is a repository GitHub hides from every repository listing, so
// nothing else counts them. Each is stamped now, not at its last edit: a gist
// is inventory, and one untouched for a year would otherwise fall outside
// every sensible dashboard range and read as "no gists".
func gistPoints(ctx context.Context, c *ghapi.Client, base map[string]string, now time.Time) ([]sink.Point, error) {
	var gists []struct {
		ID          string    `json:"id"`
		Description string    `json:"description"`
		Public      bool      `json:"public"`
		HTMLURL     string    `json:"html_url"`
		Comments    int       `json:"comments"`
		CreatedAt   time.Time `json:"created_at"`
		UpdatedAt   time.Time `json:"updated_at"`
		Files       map[string]struct {
			Language string `json:"language"`
			Size     int    `json:"size"`
		} `json:"files"`
	}
	if _, _, err := c.GetJSON(ctx, "/gists?per_page=100", &gists, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	var points []sink.Point
	for _, g := range gists {
		var size int
		for _, f := range g.Files {
			size += f.Size
		}
		points = append(points, sink.Point{
			Measurement: "gh_gist",
			Tags:        merge(base, map[string]string{"gist": g.ID, "public": boolTag(g.Public)}),
			Fields: map[string]any{
				"files": len(g.Files), "comments": g.Comments,
				"size_bytes": size, "description": g.Description,
				"age_days":          int(now.Sub(g.CreatedAt).Hours() / 24),
				"days_since_update": int(now.Sub(g.UpdatedAt).Hours() / 24),
				"url":               g.HTMLURL,
			},
			Time: now,
		})
	}
	return points, nil
}

// socialAccountPoints records the identity the profile advertises, so it sits
// alongside the numbers rather than being assumed.
//
// The homepage is one of them and comes from the other endpoint: the profile
// page lists the website above the social accounts, and it is the `blog` of
// GET /users/{login}, which the social_accounts listing does not repeat.
// Verified on 2026-09-12: the listing answers mastodon, linkedin and bluesky
// and the profile answers blog https://jmrp.io/. It is written under the
// provider `website`, which is not a name GitHub's enum can produce, so it
// cannot collide with an account. The ORCID iD the same page shows is in
// neither endpoint nor in GraphQL's socialAccounts, and there is no ORCID in
// SocialAccountProvider; it exists in the profile HTML only, and the
// achievements family, which reads that page on every pass, writes it from
// there under the provider orcid (see Achievements.vcardSocialPoints).
func (p Profile) socialAccountPoints(ctx context.Context, c *ghapi.Client, base map[string]string, now time.Time) ([]sink.Point, error) {
	var socials []struct {
		Provider string `json:"provider"`
		URL      string `json:"url"`
	}
	if _, _, err := c.GetJSON(ctx, fmt.Sprintf("/users/%s/social_accounts", p.Login), &socials, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	var points []sink.Point
	for _, s := range socials {
		points = append(points, sink.Point{
			Measurement: "gh_social_account",
			Tags:        merge(base, map[string]string{"provider": s.Provider}),
			Fields:      map[string]any{"url": s.URL, "present": 1},
			Time:        now,
		})
	}
	website, err := p.websitePoint(ctx, c, base, now)
	return append(points, website...), err
}

// websitePoint is the homepage row, or nothing when the profile names none. The
// profile field is free text that GitHub stores as typed, so a bare host is
// given the scheme the profile page itself adds when it links it; a value
// that still is not an absolute url is dropped rather than written, since a
// url field is absolute or absent.
func (p Profile) websitePoint(ctx context.Context, c *ghapi.Client, base map[string]string, now time.Time) ([]sink.Point, error) {
	var profile struct {
		Blog string `json:"blog"`
	}
	if _, _, err := c.GetJSON(ctx, "/users/"+url.PathEscape(p.Login), &profile, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	link := websiteURL(profile.Blog)
	if link == "" {
		return nil, nil
	}
	return []sink.Point{{
		Measurement: "gh_social_account",
		Tags:        merge(base, map[string]string{"provider": "website"}),
		Fields:      map[string]any{"url": link, "present": 1},
		Time:        now,
	}}, nil
}

// websiteURL is the profile's blog field as an absolute url, or empty.
func websiteURL(blog string) string {
	blog = strings.TrimSpace(blog)
	if blog == "" {
		return ""
	}
	if !strings.HasPrefix(blog, "http://") && !strings.HasPrefix(blog, "https://") {
		blog = "https://" + blog
	}
	u, err := url.Parse(blog)
	if err != nil || u.Host == "" {
		return ""
	}
	return blog
}

// versionCount reads the version total from the package element.
//
// It is the one place GitHub serves the number for a personal account: the
// listing omits the key entirely, so a decoded zero there means "not told",
// not "no versions".
func (p Profile) versionCount(ctx context.Context, c *ghapi.Client, owner, kind, name string) (int, error) {
	var pkg struct {
		VersionCount int `json:"version_count"`
	}
	path := fmt.Sprintf("%s/%s/%s", owner, kind, url.PathEscape(name))
	if _, _, err := c.GetJSON(ctx, path, &pkg, ""); err != nil {
		if isSkippable(err) {
			return 0, nil
		}
		return 0, err
	}
	return pkg.VersionCount, nil
}

// isReferrerTag reports whether a container tag is the OCI referrers fallback
// tag, "sha256-" followed by the sixty four hex digits of the digest it hangs
// from. GitHub publishes one for every attestation and signature manifest.
//
// It is not a release: nobody pulls it, it names the digest the row already
// carries in its digest field, and there is a new one on every build, so as a
// tag value it grows without bound. Measured on this account: of the 201
// gh_package_version rows the walk produces today, 94 are these, 69 of them on
// gitlab-mcp-server alone. They are skipped, so tagged_versions counts the
// versions a person could name.
func isReferrerTag(tag string) bool {
	const prefix = "sha256-"
	if len(tag) != len(prefix)+64 || !strings.HasPrefix(tag, prefix) {
		return false
	}
	for _, r := range tag[len(prefix):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// packageMetadata is the ecosystem specific half of a package version. Only
// the container tags are read: a version with no tag is one nothing points at.
type packageMetadata struct {
	Container struct {
		Tags []string `json:"tags"`
	} `json:"container"`
}

// packageVersion is one version as the list serves it.
type packageVersion struct {
	ID        int64           `json:"id"`
	Name      string          `json:"name"`
	CreatedAt time.Time       `json:"created_at"`
	HTMLURL   string          `json:"html_url"`
	Metadata  packageMetadata `json:"metadata"`
}

// versionWalk is what one walk of a version list read: the versions on the
// pages it reached, how many there are, and whether it reached the end of the
// list, which is the only walk that says a version it did not find is gone.
type versionWalk struct {
	total int
	read  []packageVersion
	ended bool
}

// versions walks a package's version list, newest created first, to a page
// shorter than a hundred or to the pages its walk allows. A 403 or 404 ends
// it with what it read, and says nothing of the end of the list.
func (p Profile) versions(ctx context.Context, c *ghapi.Client, owner, kind, name string) (versionWalk, error) {
	var out versionWalk
	most := p.Walk.limit(5)
	for page := 1; page <= most; page++ {
		var vs []packageVersion
		path := fmt.Sprintf("%s/%s/%s/versions?per_page=100&page=%d",
			owner, kind, url.PathEscape(name), page)
		if _, _, e := c.GetJSON(ctx, path, &vs, ""); e != nil {
			if isSkippable(e) {
				return out, nil
			}
			return out, e
		}
		out.total += len(vs)
		out.read = append(out.read, vs...)
		if len(vs) < 100 {
			out.ended = true
			break
		}
	}
	return out, nil
}

// namedTags is a version's container tags a person can name, sorted bytewise
// so that GitHub answering one set in another order is not a new value for
// the write ledger. The OCI referrers fallback tag is left out: see
// isReferrerTag.
func namedTags(tags []string) []string {
	var named []string
	for _, tag := range tags {
		if !isReferrerTag(tag) {
			named = append(named, tag)
		}
	}
	slices.Sort(named)
	return slices.Compact(named)
}

// versionsLearned is what renderVersions wrote of the versions it was told to
// remember: every one written tagged, with its created_at, and every
// remembered one written with tag_count 0.
type versionsLearned struct {
	tagged   map[string]time.Time
	untagged []string
}

// versionRow is one version on its way to a row.
type versionRow struct {
	id     int64
	at     time.Time
	tags   []string
	digest string
	url    string
}

// renderVersions is one row per version of a package that carries a tag now,
// or that the memory holds, dated when it was published, and the count of
// versions that carry a tag.
//
// A version is the row and its tags are a value: version_tags, every tag it
// carries when read, and tag_count, how many, on every row. A tag that moves,
// latest to each new release, is then on the version it names when read and
// no longer on each version it once named, and a version tagged twice is one
// row. Untagged versions are counted but not kept: a build that produced fifty
// untagged layers would otherwise bury the releases nobody can name. A
// remembered version that carries no tag now is written with tag_count 0, and
// so is one GitHub deleted, which gone names (see confirmGone), at its
// remembered instant and with nothing but the count and the package's
// visibility, since nothing else of it is served; a remembered version that
// is neither read nor gone, past a walk that stopped before the end or not
// confirmed either way, is counted by tagged_versions as it was remembered, so
// that a sweep and a backfill agree once the state file has seen the whole
// list.
//
// Versions of one second are one row, as a batch carries each row once: their
// tags joined, and the digest and url of the newest id. None of 1,695
// versions measured on 2026-12-14 shared a second with another tagged one;
// the 460 shared seconds were an image and its attestation manifest.
func renderVersions(read versionWalk, memory map[string]time.Time, gone map[string]bool, tags map[string]string,
) (points []sink.Point, tagged int, learned versionsLearned) {
	base := maps.Clone(tags)
	visibility := base["visibility"]
	delete(base, "visibility")
	learned.tagged = map[string]time.Time{}
	reached := map[string]bool{}
	var rows []versionRow
	for _, v := range read.read {
		id := strconv.FormatInt(v.ID, 10)
		if reached[id] {
			continue // a version pushed during the walk moves the others a place down
		}
		reached[id] = true
		named := namedTags(v.Metadata.Container.Tags)
		_, remembered := memory[id]
		switch {
		case len(named) > 0:
			tagged++
			learned.tagged[id] = v.CreatedAt
		case remembered:
			learned.untagged = append(learned.untagged, id)
		default:
			continue
		}
		rows = append(rows, versionRow{id: v.ID, at: v.CreatedAt, tags: named, digest: v.Name, url: v.HTMLURL})
	}
	for _, id := range slices.Sorted(maps.Keys(memory)) {
		switch {
		case reached[id]:
		case gone[id]:
			learned.untagged = append(learned.untagged, id)
			n, _ := strconv.ParseInt(id, 10, 64)
			rows = append(rows, versionRow{id: n, at: memory[id]})
		default:
			tagged++
		}
	}
	return versionPoints(rows, base, visibility), tagged, learned
}

// versionPoints folds the rows of one second into one point and renders it.
func versionPoints(rows []versionRow, base map[string]string, visibility string) []sink.Point {
	bySecond := map[time.Time][]versionRow{}
	for _, row := range rows {
		at := row.at.Truncate(time.Second)
		bySecond[at] = append(bySecond[at], row)
	}
	var points []sink.Point
	for _, at := range slices.SortedFunc(maps.Keys(bySecond), func(a, b time.Time) int { return b.Compare(a) }) {
		group := bySecond[at]
		slices.SortFunc(group, func(a, b versionRow) int { return cmp.Compare(a.id, b.id) })
		var union []string
		var newest versionRow
		for _, row := range group {
			union = append(union, row.tags...)
			if row.digest != "" {
				newest = row
			}
		}
		slices.Sort(union)
		union = slices.Compact(union)
		fields := map[string]any{"tag_count": len(union)}
		setNonEmpty(fields, "version_tags", strings.Join(union, ","))
		setNonEmpty(fields, "package_visibility", visibility)
		if newest.digest != "" {
			fields["digest"] = newest.digest
			fields["published"] = 1
			setNonEmpty(fields, "url", newest.url)
		}
		points = append(points, sink.Point{
			Measurement: "gh_package_version", Tags: maps.Clone(base), Fields: fields, Time: at,
		})
	}
	return points
}

// Keys collects the account's own SSH, SSH signing and GPG keys.
//
// The per-repository twin already exists as gh_deploy_key, with the same
// "never used" reading. The account's are the ones that sign everything: two
// SSH keys here have never been used at all, and the GPG key that signs every
// commit has an expiry date that nothing else would mention until the day the
// signatures stopped verifying.
type Keys struct {
	Login string
}

// keysPage is where the account manages every kind of key Keys reads, so it
// is the url of each.
const keysPage = "https://github.com/settings/keys"

func (k Keys) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	var points []sink.Point
	day := now.UTC().Truncate(24 * time.Hour)

	var ssh []struct {
		ID        int64      `json:"id"`
		Title     string     `json:"title"`
		CreatedAt time.Time  `json:"created_at"`
		LastUsed  *time.Time `json:"last_used"`
		ReadOnly  bool       `json:"read_only"`
		Verified  bool       `json:"verified"`
	}
	if _, _, err := c.GetJSON(ctx, "/user/keys?per_page=100", &ssh, ""); err == nil {
		for _, key := range ssh {
			fields := map[string]any{"keys": 1, "verified": key.Verified}
			if key.LastUsed != nil {
				fields["days_since_use"] = int(now.Sub(*key.LastUsed).Hours() / 24)
			} else {
				// Never used is not the same as used long ago, and it is the
				// reading that says a key can be removed.
				fields["never_used"] = 1
			}
			fields["age_days"] = int(now.Sub(key.CreatedAt).Hours() / 24)
			fields["url"] = keysPage
			points = append(points, sink.Point{
				Measurement: "gh_key",
				Tags:        map[string]string{"user": k.Login, "kind": "ssh", "key": key.Title},
				Fields:      fields,
				// Stamped at the start of the day, not at creation. A key is a
				// standing fact like a deploy key, and dating it when it was
				// created would hide every key older than the dashboard range,
				// which is most of them.
				Time: day,
			})
		}
	} else if !isSkippable(err) {
		return points, err
	}

	var gpg []struct {
		KeyID     string     `json:"key_id"`
		CreatedAt time.Time  `json:"created_at"`
		ExpiresAt *time.Time `json:"expires_at"`
		Revoked   bool       `json:"revoked"`
		CanSign   bool       `json:"can_sign"`
		Emails    []struct {
			Email    string `json:"email"`
			Verified bool   `json:"verified"`
		} `json:"emails"`
	}
	if _, _, err := c.GetJSON(ctx, "/user/gpg_keys?per_page=100", &gpg, ""); err == nil {
		for _, key := range gpg {
			fields := map[string]any{
				"keys": 1, "revoked": key.Revoked, "can_sign": key.CanSign,
				"emails": len(key.Emails),
			}
			if key.ExpiresAt != nil {
				fields["days_to_expiry"] = int(key.ExpiresAt.Sub(now).Hours() / 24)
			}
			fields["age_days"] = int(now.Sub(key.CreatedAt).Hours() / 24)
			fields["url"] = keysPage
			points = append(points, sink.Point{
				Measurement: "gh_key",
				Tags:        map[string]string{"user": k.Login, "kind": "gpg", "key": key.KeyID},
				Fields:      fields,
				Time:        day,
			})
		}
	} else if !isSkippable(err) {
		return points, err
	}
	signing, err := k.signingKeys(ctx, c, day, now)
	return append(points, signing...), err
}

// signingKeys is the account's SSH signing keys, a kind of its own beside the
// authentication keys: GitHub keeps the two lists apart, and one key added
// for both is listed in each, so the kind is what keeps its two rows apart.
//
// GitHub serves less for a signing key than for an authentication key: its
// title, its key and when it was added, and no last use and no verification
// (the documented schema of GET /user/ssh_signing_keys, read on 2026-12-14).
// So the row carries no days_since_use and, unlike an authentication key's,
// no never_used either, which would claim something nobody was told. The key
// itself is never written. A 403 or 404 is a token without
// read:ssh_signing_key, and nothing to say.
func (k Keys) signingKeys(ctx context.Context, c *ghapi.Client, day, now time.Time) ([]sink.Point, error) {
	var keys []struct {
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"created_at"`
	}
	if _, _, err := c.GetJSON(ctx, "/user/ssh_signing_keys?per_page=100", &keys, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	points := make([]sink.Point, 0, len(keys))
	for _, key := range keys {
		points = append(points, sink.Point{
			Measurement: "gh_key",
			Tags:        map[string]string{"user": k.Login, "kind": "ssh_signing", "key": key.Title},
			Fields: map[string]any{
				"keys":     1,
				"age_days": int(now.Sub(key.CreatedAt).Hours() / 24),
				"url":      keysPage,
			},
			Time: day,
		})
	}
	return points, nil
}
