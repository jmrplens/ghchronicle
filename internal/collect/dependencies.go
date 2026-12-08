package collect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Dependencies collects what a repository depends on, and what changed.
//
// Two endpoints that answer different questions:
//
//   - The SBOM is a photograph: every package present today, with its license.
//     It is a report asked for and then fetched (see photograph), 1.8 MB on a
//     repository with two thousand packages, so only the aggregate is kept. A
//     row per package would be a series per package version and would say
//     nothing a license histogram does not.
//   - The dependency diff is the change: which packages entered and left
//     between two commits, with the license each brought and the advisory each
//     one carried. A single dependency bump measured 370 changes, one of them
//     removing a package with a known advisory. Again only the aggregate is
//     kept, six rows per range rather than three hundred and seventy.
//
// Both are off by default. The SBOM has its own rate limit bucket of a hundred
// a minute, and neither is worth a call on an account that does not care about
// its dependency graph.
type Dependencies struct {
	// Base is the commit the diff starts from, usually the head of the last
	// sweep. Empty means no diff, only the photograph.
	Base string
	// Head is where the diff ends. Empty means the default branch.
	Head string
	// SBOM asks for the photograph as well as the diff.
	SBOM bool
	// ResolvedHead is the commit the diff ended at, for the caller to store as
	// the base of the next one.
	ResolvedHead string
	// Refusals remembers the repositories whose dependency graph is off, so
	// the SBOM's 404 is paid once a day from its own bucket of a hundred a
	// minute rather than on every sweep. The compare endpoint is not
	// remembered: its path names a fresh range each time. Nil asks every time.
	Refusals *Refusals
	// Pending is the report an earlier pass left unread because it was not
	// ready in time, and after Collect the one to hand the next pass. Empty
	// when there is none.
	Pending PendingReport
	// Pause is how long to leave a report before the first ask for it. Zero
	// means reportPause; see fetchReport.
	Pause time.Duration
}

// PendingReport is a report GitHub was still building when the wait for it
// ended. Losing one costs asking for another.
type PendingReport struct {
	ID string
	// Head is the commit the report was asked for at, and Asked is when.
	Head  string
	Asked time.Time
}

func (d *Dependencies) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	base := repoTags(repo.Owner, repo.Name)
	var points []sink.Point

	head := d.Head
	if head == "" {
		resolved, err := defaultBranchHead(ctx, c, repo)
		if err != nil {
			return points, err
		}
		head = resolved
	}
	moved := d.Base == "" || head == "" || d.Base != head

	// The photograph is read when the default branch moved, and on the first
	// sweep, which has no base to compare against. GitHub makes a new report
	// on every request, so each read is charged from that bucket of a hundred
	// a minute, while the head is a 40 byte answer that is a free 304 when
	// nothing changed: a repository without a commit since the last sweep has
	// the same packages it had, and asking again would only spend the bucket
	// to be told so. ResolvedHead stays empty until the photograph is taken,
	// so a read that failed, or a report that was not ready in time, is asked
	// for again at the family's next pass. The range waits with it: written
	// now and again from the same base next time, it would be counted twice.
	//
	// A report an earlier pass left is of the head it was asked at, which may
	// not be this one, and the range ends where the photograph was taken: the
	// next pass opens it from there, so the ranges still join up.
	if d.SBOM && moved {
		shot, err := d.photograph(ctx, c, repo, head, now)
		if err != nil {
			return points, err
		}
		points = append(points, sbomPoints(shot.packages, base, shot.at.UTC().Truncate(24*time.Hour))...)
		head = shot.head
		moved = d.Base == "" || d.Base != head
	}

	d.ResolvedHead = head
	if head == "" {
		// The head could not be read, so there is no range and nothing to
		// say about one.
		return points, nil
	}
	if d.Base == "" || !moved {
		// No range yet, or nothing has moved since the last one: a row that
		// says so, rather than no row, for the reason on noDependencyChange.
		return append(points, noDependencyChange(base, d.Base, head, now)), nil
	}
	changes, err := dependencyChangePoints(ctx, c, repo, base, d.Base, head, now)
	if err != nil {
		return points, err
	}
	return append(points, changes...), nil
}

// noDependencyChange is the row a sweep writes when there is nothing to
// report: no range yet, a head that did not move, or a compare that came
// back empty.
//
// A table that is only ever written when something changed does not exist
// until something does, and InfluxDB 3 answers a query naming a table it
// has not seen with an error, not with no rows. Measured on 2026-09-12: the
// Dependency changes panel was an error on every time range after a day of
// sweeps, because no default branch had carried a dependency change yet. One
// zero row per sweep is what makes the table exist from the first sweep,
// under a `change` of (none) the panels leave out. It costs no request: two
// of the three cases never reach the compare endpoint at all.
func noDependencyChange(base map[string]string, from, to string, now time.Time) sink.Point {
	fields := map[string]any{"packages": 0, "vulnerable": 0, "head": to}
	// The first sweep has no base to name; a field left out is what the
	// sinks write for a string they do not have.
	setNonEmpty(fields, "base", from)
	return sink.Point{
		Measurement: "gh_dependency_change",
		Tags:        merge(base, map[string]string{"change": noneTag, "ecosystem": noneTag}),
		Fields:      fields,
		Time:        now,
	}
}

// sbomPackage is one entry of the repository's software bill of materials.
type sbomPackage struct {
	Name             string `json:"name"`
	VersionInfo      string `json:"versionInfo"`
	LicenseConcluded string `json:"licenseConcluded"`
	ExternalRefs     []struct {
		ReferenceLocator string `json:"referenceLocator"`
	} `json:"externalRefs"`
}

// sbomDocument is the part of an SPDX document this reads. Packages stays nil
// when the document has no such list, which is not a list of none.
type sbomDocument struct {
	Packages []sbomPackage `json:"packages"`
}

// photograph reads the SBOM. A repository with no dependency graph has none,
// which is not an error.
//
// It is two calls: generate-report answers 201 with the address of a report,
// and fetch-report answers 202 until that report is built and then redirects
// to it. The one call that answered with the SBOM itself is closing down:
// GitHub said it would not be accessible after 2026-11-13. On 2026-12-02 it
// still answered, with a Sunset header of that date, and for
// jmrplens/phonometry it held the same 1,018 packages as the report, the same
// number in each ecosystem and under each license.
//
// Measured the same day: every generate-report makes a new report, asked
// conditionally or not, and charges dependency_sbom; every fetch-report
// charges core. The report is the bare SPDX document, without the "sbom" key
// the one call wraps it in. A repository with no dependency graph answers
// generate-report 404, which is what Refusals remembers.
//
// GitHub Enterprise Server, up to 3.21 by its documentation, has only the one
// call, so there a 404 is asked again of it. Not on github.com, where the 404
// already means there is no graph and a second call would say nothing more.
//
// A report an earlier pass left unread is asked for first, once and with no
// wait, and read whatever the head did since. A pass that only ever asked for
// a report of its own would never read one that takes longer than a pass
// waits, and would hold the family for that long every time; and one that
// read only a report of the head it found would never read any on a
// repository whose head moves between every two passes, nor write its range,
// which waits for the photograph.
//
// A late report read for a head that has moved since is followed by a new one
// for this head, asked for and not waited for: the repository has shown it
// takes longer than the wait, and the next pass reads it. Without it every
// other pass would wait the whole fifteen seconds and fail.
func (d *Dependencies) photograph(ctx context.Context, c *ghapi.Client, repo Repo, head string, now time.Time) (sbomShot, error) {
	path := repoPathPrefix + repo.FullName + "/dependency-graph/sbom"
	if shot, done, err := d.lateReport(ctx, c, path, now); done {
		if err == nil && shot.head == head {
			// The same commit's packages are today's.
			shot.at = now
		}
		if err == nil && shot.head != head && head != "" {
			// A failure here costs this pass nothing it has not read: the next
			// one asks for a report of its own, and waits for it.
			if id, askErr := d.generateReport(ctx, c, path); askErr == nil {
				d.Pending = PendingReport{ID: id, Head: head, Asked: now}
			}
		}
		return shot, err
	}
	shot := sbomShot{head: head, at: now}
	id, err := d.generateReport(ctx, c, path)
	if isRefusal(err) {
		if c.EnterpriseServer() {
			shot.packages, err = d.exportSBOM(ctx, c, path)
			return shot, err
		}
		return shot, nil
	}
	if err != nil {
		return shot, err
	}
	doc, err := d.fetchReport(ctx, c, path+fetchReportPath+id)
	if isNotReady(err) {
		d.Pending = PendingReport{ID: id, Head: head, Asked: now}
	}
	shot.packages, err = packagesOf(doc, path, err)
	return shot, err
}

// sbomShot is a photograph read: the packages, and the commit and the time
// they are of.
type sbomShot struct {
	packages []sbomPackage
	head     string
	at       time.Time
}

// generateReport asks GitHub to build a report and answers with its id. A
// refusal comes back as it came, for the caller to read as no graph.
func (d *Dependencies) generateReport(ctx context.Context, c *ghapi.Client, path string) (string, error) {
	var report struct {
		URL string `json:"sbom_url"`
	}
	if err := d.Refusals.GetFresh(ctx, c, path+"/generate-report", &report); err != nil {
		return "", err
	}
	// Only the id is taken from the address. The host is the one this client
	// was pointed at, never one an answer names: it is sent the token, and the
	// address says api.github.com through a proxy too.
	_, id, found := strings.Cut(report.URL, fetchReportPath)
	if !found || id == "" || strings.ContainsAny(id, "/?#%") {
		return "", fmt.Errorf("%s/generate-report: no report in the answer: %q", path, report.URL)
	}
	return id, nil
}

// fetchReportPath is what comes between the SBOM's path and a report's id.
const fetchReportPath = "/fetch-report/"

// pendingFor is how long a report that is still being built is asked for
// before another is. GitHub keeps a report for up to a week, and one a day old
// and not built is more likely lost than slow.
const pendingFor = 24 * time.Hour

// lateReport asks for the report an earlier pass left unread, which is the
// photograph of the head it was asked at, dated when it was asked. Not done is
// that there is none, or none that can be read: one asked when the head could
// not be read is of no commit a range could end at, GitHub answers a report it
// no longer holds 404, and one past pendingFor is given up on.
func (d *Dependencies) lateReport(ctx context.Context, c *ghapi.Client, path string, now time.Time) (shot sbomShot, done bool, err error) {
	late := d.Pending
	d.Pending = PendingReport{}
	if late.ID == "" || late.Head == "" {
		return shot, false, nil
	}
	var doc sbomDocument
	err = c.GetReport(ctx, path+fetchReportPath+late.ID, &doc)
	if isRefusal(err) {
		return shot, false, nil
	}
	if isNotReady(err) {
		if now.Sub(late.Asked) >= pendingFor {
			return shot, false, nil
		}
		d.Pending = late
	}
	shot = sbomShot{head: late.Head, at: late.Asked}
	shot.packages, err = packagesOf(doc, path, err)
	return shot, true, err
}

// packagesOf is what a report listed, or why there is no report to read.
func packagesOf(doc sbomDocument, path string, err error) ([]sbomPackage, error) {
	if err != nil {
		return nil, err
	}
	if doc.Packages == nil {
		// Counting this as no packages would store the head over a document
		// nobody read.
		return nil, fmt.Errorf("%s/fetch-report: the report has no list of packages", path)
	}
	return doc.Packages, nil
}

// isNotReady reports whether GitHub is still building the answer.
func isNotReady(err error) bool {
	_, ok := errors.AsType[*ghapi.NotReadyError](err)
	return ok
}

// exportSBOM is the single call the reports replaced.
func (d *Dependencies) exportSBOM(ctx context.Context, c *ghapi.Client, path string) ([]sbomPackage, error) {
	var res struct {
		SBOM sbomDocument `json:"sbom"`
	}
	_, _, err := d.Refusals.GetJSON(ctx, c, path, &res, "")
	if isRefusal(err) {
		return nil, nil
	}
	return res.SBOM.Packages, err
}

const (
	// reportPause is how long a report is left before the first ask for it.
	// Measured on 2026-12-02: a fetch made at once was answered 202 with
	// Retry-After: 1, and the reports of three repositories, cli/cli among
	// them, were each there within two seconds of being asked for.
	reportPause = time.Second
	// reportPatience bounds the whole wait, in first pauses: four asks, after
	// 1, 2, 4 and 8 of them.
	reportPatience = 15
)

// fetchReport asks for a report until it is built, for as long as it is worth
// holding the family for it.
//
// What comes back after that is the NotReadyError, as a failure. The pass goes
// on to the next repository, and a repository whose report never comes is seen
// to have no photograph, rather than taken for one with no graph.
func (d *Dependencies) fetchReport(ctx context.Context, c *ghapi.Client, path string) (sbomDocument, error) {
	var doc sbomDocument
	first := d.Pause
	if first <= 0 {
		first = reportPause
	}
	var waited time.Duration
	for pause := first; ; {
		select {
		case <-ctx.Done():
			return doc, ctx.Err()
		case <-time.After(pause):
		}
		waited += pause
		err := c.GetReport(ctx, path, &doc)
		pending, ok := errors.AsType[*ghapi.NotReadyError](err)
		if !ok {
			return doc, missingReport(err)
		}
		pause = max(2*pause, pending.RetryAfter)
		if waited+pause > reportPatience*first {
			return doc, fmt.Errorf("after %s: %w", waited, err)
		}
	}
}

// missingReport turns a refusal of a report GitHub has just named into the
// failure it is. The same 403 or 404 from generate-report says there is no
// dependency graph, and read that way here it would store the head of a
// repository whose photograph nobody took.
func missingReport(err error) error {
	refused, ok := errors.AsType[*ghapi.UnavailableError](err)
	if !ok {
		return err
	}
	return &ghapi.StatusError{
		Path: refused.Path, Code: refused.Status,
		Status: fmt.Sprintf("%d %s", refused.Status, http.StatusText(refused.Status)),
		Body:   refused.Reason,
	}
}

// isRefusal reports whether the answer was that there is nothing here. A 202
// is not one: a photograph GitHub is still making is one to ask for again.
func isRefusal(err error) bool {
	_, ok := errors.AsType[*ghapi.UnavailableError](err)
	return ok
}

// sbomPoints is the photograph: how many packages there are, by ecosystem and
// by license.
func sbomPoints(packages []sbomPackage, base map[string]string, day time.Time) []sink.Point {
	byEcosystem, byLicense := map[string]int{}, map[string]int{}
	for i := range packages {
		p := &packages[i]
		byEcosystem[ecosystemOf(p.ExternalRefs)]++
		license := p.LicenseConcluded
		if license == "" || license == "NOASSERTION" {
			// Not "unknown license" as a fact about the package: it is what
			// GitHub says when it could not determine one, and counting them
			// is how a reader spots a blind spot.
			license = "undetermined"
		}
		byLicense[license]++
	}
	var points []sink.Point
	for ecosystem, n := range byEcosystem {
		points = append(points, sink.Point{
			Measurement: "gh_dependency",
			Tags:        merge(base, map[string]string{"ecosystem": ecosystem}),
			Fields:      map[string]any{"packages": n},
			Time:        day,
		})
	}
	for license, n := range byLicense {
		points = append(points, sink.Point{
			Measurement: "gh_dependency_license",
			Tags:        merge(base, map[string]string{"license": license}),
			Fields:      map[string]any{"packages": n},
			Time:        day,
		})
	}
	return points
}

// shaMediaType asks the commit endpoint for the bare SHA. It is the one
// narrow representation REST offers: the default form of a single commit is
// its author, tree, stats and file diff, and the one-commit listing this used
// to read was five and a half kilobytes for forty characters.
const shaMediaType = "application/vnd.github.sha"

// defaultBranchHead is the head of the default branch, which is both the end
// of this range and the start of the next one.
//
// One call, and the only way to know where the diff stopped: the compare
// endpoint answers with changes, not with refs. HEAD is the default branch on
// GitHub's side, so the branch name need not be known here. An empty answer
// means the range cannot be computed yet, which is not a failure.
func defaultBranchHead(ctx context.Context, c *ghapi.Client, repo Repo) (string, error) {
	sha, err := c.GetTextAs(ctx, repoPathPrefix+repo.FullName+"/commits/HEAD", shaMediaType)
	if err != nil {
		if isSkippable(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(sha), nil
}

// dependencyChangePoints is what the dependency graph says moved between two
// commits.
//
// Aggregated by what changed and where, never a row per package: one
// dependency bump is three hundred and seventy of them.
func dependencyChangePoints(ctx context.Context, c *ghapi.Client, repo Repo,
	base map[string]string, from, to string, now time.Time,
) ([]sink.Point, error) {
	var changes []struct {
		ChangeType      string `json:"change_type"`
		Ecosystem       string `json:"ecosystem"`
		Name            string `json:"name"`
		License         string `json:"license"`
		Scope           string `json:"scope"`
		Vulnerabilities []struct {
			Severity string `json:"severity"`
		} `json:"vulnerabilities"`
	}
	path := repoPathPrefix + repo.FullName + "/dependency-graph/compare/" + from + "..." + to
	if _, _, err := c.GetJSON(ctx, path, &changes, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	type key struct{ change, ecosystem string }
	counts := map[key]int{}
	vulnerable := map[key]int{}
	for _, ch := range changes {
		k := key{ch.ChangeType, ch.Ecosystem}
		counts[k]++
		if len(ch.Vulnerabilities) > 0 {
			vulnerable[k]++
		}
	}
	if len(counts) == 0 {
		// A real range with no dependency in it, which is most commits.
		return []sink.Point{noDependencyChange(base, from, to, now)}, nil
	}
	var points []sink.Point
	for k, n := range counts {
		points = append(points, sink.Point{
			Measurement: "gh_dependency_change",
			Tags: merge(base, map[string]string{
				"change": k.change, "ecosystem": k.ecosystem,
			}),
			Fields: map[string]any{
				"packages": n, "vulnerable": vulnerable[k],
				"base": from, "head": to,
			},
			Time: now,
		})
	}
	return points, nil
}

// ecosystemOf reads the package manager out of an SPDX purl, which is the only
// place the SBOM says it: "pkg:npm/left-pad@1.3.0" is npm.
func ecosystemOf(refs []struct {
	ReferenceLocator string `json:"referenceLocator"`
},
) string {
	for _, r := range refs {
		if rest, ok := strings.CutPrefix(r.ReferenceLocator, "pkg:"); ok {
			if name, _, found := strings.Cut(rest, "/"); found {
				return name
			}
			return rest
		}
	}
	return noneTag
}
