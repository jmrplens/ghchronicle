package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// hourlyBudget is any way of writing the budget the SBOM endpoint does not
// have. Measured on 2026-09-12 and pinned by
// TestRateLimitPrefersTheHeadersOfABucketTheEndpointInvents: dependency_sbom
// is a hundred requests in a window of sixty seconds.
//
// The space may be a line break: the one that outlived the first round of this
// test was split across two comment lines, "a hundred" and "// an hour".
var hourlyBudget = regexp.MustCompile(`hundred(?:-|\s+(?://\s*)?)an?(?:-|\s+(?://\s*)?)hour`)

// TestTheSBOMBudgetIsDescribedByTheMinuteItIs holds the two files that write
// the number down to the measurement.
//
// The comments in dependencies.go had it as "its own hundred-an-hour bucket"
// while the cadence in config.go said a minute, so the same repository's
// dependency graph was sixty times cheaper or sixty times dearer depending on
// which file a reader opened, and three documents were written from the wrong
// one.
func TestTheSBOMBudgetIsDescribedByTheMinuteItIs(t *testing.T) {
	for _, path := range []string{
		"dependencies.go",
		filepath.Join("..", "config", "config.go"),
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("cannot read %s: %v", path, err)
		}
		if loc := hourlyBudget.FindString(string(b)); loc != "" {
			t.Errorf("%s calls the dependency_sbom budget %q; its window is a minute", path, loc)
		}
	}
}

// The three addresses of one photograph, and the one it replaced, for the
// repository every fixture describes.
const (
	sbomExport   = "/repos/octocat/hello-world/dependency-graph/sbom"
	sbomGenerate = sbomExport + "/generate-report"
	sbomReportID = "85474f49-b30c-4724-b6dc-108cf166da73"
	sbomFetch    = sbomExport + "/fetch-report/" + sbomReportID
)

// sbomStorage is the object storage a report is downloaded from, on a host of
// its own so a test can see what the client sends it.
type sbomStorage struct {
	mu   sync.Mutex
	auth []string
}

// headers is the Authorization header of every download, one per request.
func (s *sbomStorage) headers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.auth)
}

// sbomRoutes answers the SBOM as GitHub was measured answering it on
// 2026-12-02: a 201 naming the report, a 202 for as many asks as pending says,
// then a redirect to a bare SPDX document in object storage. The report's
// address names api.github.com whatever host was asked, as it does through a
// proxy, so a collector that follows it as written asks the wrong host.
func sbomRoutes(f *fixtureServer, pending int, packages ...any) *sbomStorage {
	f.t.Helper()
	if packages == nil {
		packages = []any{}
	}
	s := &sbomStorage{}
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		// GitHub's storage types the document as text.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"spdxVersion": "SPDX-2.3", "packages": packages})
	}))
	f.t.Cleanup(blob.Close)
	f.handle(sbomGenerate, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-ratelimit-resource", "dependency_sbom")
		w.Header().Set("ETag", `"a new report every time"`)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"sbom_url":"https://api.github.com%s"}`, sbomFetch)
	})
	var asked atomic.Int32
	f.handle(sbomFetch, func(w http.ResponseWriter, _ *http.Request) {
		if int(asked.Add(1)) <= pending {
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{}`)
			return
		}
		w.Header().Set("Location", blob.URL+"/sbom.json?sig=signed")
		w.WriteHeader(http.StatusFound)
		fmt.Fprint(w, `{}`)
	})
	return s
}

// leftPad is the one package most of these photographs hold.
var leftPad = map[string]any{
	"name": "left-pad", "licenseConcluded": "MIT",
	"externalRefs": []any{map[string]any{"referenceLocator": "pkg:npm/left-pad@1.3.0"}},
}

// photographer is the collector on a repository whose head moved, with a
// pause a test does not have to wait out.
func photographer(m *Refusals) *Dependencies {
	return &Dependencies{Base: "base9876", Head: "head1234", SBOM: true, Refusals: m, Pause: time.Millisecond}
}

// compareRoute answers the range photographer opens with one package added.
func compareRoute(f *fixtureServer) {
	f.handle("/repos/octocat/hello-world/dependency-graph/compare/base9876...head1234", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[{"change_type":"added","ecosystem":"npm","name":"left-pad"}]`)
	})
}

// wantPhotograph asserts one npm package and the head recorded as read.
func wantPhotograph(t *testing.T, d *Dependencies, f *fixtureServer) {
	t.Helper()
	points, err := d.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if npm := find(t, points, "gh_dependency", map[string]string{"ecosystem": "npm"}); fieldInt(t, npm, "packages") != 1 {
		t.Errorf("npm packages = %v, want 1", npm.Fields)
	}
	if d.ResolvedHead != "head1234" {
		t.Errorf("ResolvedHead = %q after the photograph was read", d.ResolvedHead)
	}
}

// wantNothingRead asserts a failure that leaves the head to be read again, and
// writes neither the photograph nor the range: a range written now would be
// counted a second time when the next pass opens it from the same base.
func wantNothingRead(t *testing.T, d *Dependencies, f *fixtureServer) error {
	t.Helper()
	points, err := d.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("a photograph nobody took was reported as read")
	}
	if len(points) != 0 {
		t.Errorf("%d points beside a photograph that was not read, want none", len(points))
	}
	if d.ResolvedHead != "" {
		t.Errorf("ResolvedHead = %q, want empty so the next pass asks again", d.ResolvedHead)
	}
	if got := d.Refusals.Standing(); len(got) != 0 {
		t.Errorf("remembered %+v as a refusal", got)
	}
	return err
}

// TestThePhotographIsAReportAskedForAndThenFetched is the whole flow: the
// report is asked for once, asked after until it is there, and downloaded
// from storage without the token.
func TestThePhotographIsAReportAskedForAndThenFetched(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	storage := sbomRoutes(f, 2, leftPad)
	wantPhotograph(t, photographer(&Refusals{}), f)

	for path, want := range map[string]int{sbomGenerate: 1, sbomFetch: 3, sbomExport: 0} {
		if n := len(f.calls(path)); n != want {
			t.Errorf("%d requests for %s, want %d", n, path, want)
		}
	}
	for _, r := range append(f.calls(sbomGenerate), f.calls(sbomFetch)...) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("%s was asked without the token", r.Path)
		}
	}
	if got := storage.headers(); len(got) != 1 || got[0] != "" {
		t.Errorf("storage was sent Authorization %q, want one download with none", got)
	}
	// The same head later is another report, never a replay of this one.
	wantPhotograph(t, photographer(&Refusals{}), f)
	for _, r := range append(f.calls(sbomGenerate), f.calls(sbomFetch)...) {
		if r.Header.Get("If-None-Match") != "" {
			t.Errorf("%s was asked conditionally", r.Path)
		}
	}
}

// TestAReportThatIsNotReadyIsAskedForAgainNextPass: the wait is bounded, what
// it ends in is neither a photograph nor a repository without a graph, and the
// next pass reads the report that was late rather than starting another.
func TestAReportThatIsNotReadyIsAskedForAgainNextPass(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	sbomRoutes(f, 4, leftPad)
	d := photographer(&Refusals{})
	err := wantNothingRead(t, d, f)
	if _, ok := errors.AsType[*ghapi.NotReadyError](err); !ok || FailureReason(err) != "not ready" {
		t.Errorf("err = %v, reason %q; want not ready", err, FailureReason(err))
	}
	if n := len(f.calls(sbomFetch)); n != 4 {
		t.Errorf("asked %d times for a report that never came, want 4", n)
	}

	wantPhotograph(t, d, f)
	if n := len(f.calls(sbomGenerate)); n != 1 {
		t.Errorf("%d reports asked for over two passes, want the one that was late", n)
	}
	if d.Pending != (PendingReport{}) {
		t.Errorf("%+v is still remembered after it was read", d.Pending)
	}
}

// TestALateReportIsAskedOnceAPass: a report that takes longer than one pass
// waits is read by the pass that finds it built, and the passes before that
// one spend one request on it and no wait.
func TestALateReportIsAskedOnceAPass(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	sbomRoutes(f, 6, leftPad)
	d := photographer(&Refusals{})
	for range 3 {
		wantNothingRead(t, d, f)
	}
	if n := len(f.calls(sbomFetch)); n != 6 {
		t.Errorf("asked %d times over three passes, want four and then once each", n)
	}
	wantPhotograph(t, d, f)
	if n := len(f.calls(sbomGenerate)); n != 1 {
		t.Errorf("%d reports asked for, want 1", n)
	}
}

// TestALateReportThatCannotServeIsReplaced: a report asked when the head could
// not be read is of no commit a range could end at, one GitHub no longer holds
// cannot be read, and one still not built after a day is not coming. Each
// makes way for a new one in the same pass.
func TestALateReportThatCannotServeIsReplaced(t *testing.T) {
	t.Parallel()
	const late = "/repos/octocat/hello-world/dependency-graph/sbom/fetch-report/late"
	for _, tc := range []struct {
		name    string
		pending PendingReport
		status  int
		asked   int
	}{
		{"of a head nobody could read", PendingReport{ID: "late", Asked: testNow}, http.StatusAccepted, 0},
		{"expired", PendingReport{ID: "late", Head: "head1234", Asked: testNow}, http.StatusNotFound, 1},
		{"a day old", PendingReport{ID: "late", Head: "head1234", Asked: testNow.Add(-25 * time.Hour)}, http.StatusAccepted, 1},
	} {
		f := newFixtureServer(t)
		compareRoute(f)
		sbomRoutes(f, 0, leftPad)
		f.handle(late, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) })
		d := photographer(&Refusals{})
		d.Pending = tc.pending
		wantPhotograph(t, d, f)
		if n := len(f.calls(late)); n != tc.asked {
			t.Errorf("%s: asked %d times for the late report, want %d", tc.name, n, tc.asked)
		}
		if n := len(f.calls(sbomGenerate)); n != 1 {
			t.Errorf("%s: %d reports asked for, want a new one", tc.name, n)
		}
	}
}

// TestALateReportOfAHeadThatMovedIsRead: on a repository whose head moves
// between every two passes and whose report takes longer than a pass waits,
// a report kept only for the head it was asked at was dropped by every pass,
// and neither a photograph nor a range was ever written. The late report is
// the photograph of the commit it was asked at, dated the day it was asked,
// and the range ends there; a report for the new head is asked for and not
// waited for, and the next pass reads that one the same way.
func TestALateReportOfAHeadThatMovedIsRead(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	sbomRoutes(f, 0, leftPad)
	for _, r := range []string{"base9876...head0000", "head0000...head1234"} {
		f.handle("/repos/octocat/hello-world/dependency-graph/compare/"+r, func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `[{"change_type":"added","ecosystem":"npm","name":"left-pad"}]`)
		})
	}
	asked := testNow.Add(-20 * time.Hour)
	d := photographer(&Refusals{})
	d.Pending = PendingReport{ID: sbomReportID, Head: "head0000", Asked: asked}

	points, err := d.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	npm := find(t, points, "gh_dependency", map[string]string{"ecosystem": "npm"})
	if want := asked.Truncate(24 * time.Hour); !npm.Time.Equal(want) {
		t.Errorf("photograph dated %s, want %s, the day its commit was the head", npm.Time, want)
	}
	added := find(t, points, "gh_dependency_change", map[string]string{"change": "added"})
	if added.Fields["base"] != "base9876" || added.Fields["head"] != "head0000" {
		t.Errorf("range %v...%v, want it to end where the photograph was taken", added.Fields["base"], added.Fields["head"])
	}
	if d.ResolvedHead != "head0000" {
		t.Errorf("ResolvedHead = %q, want the photograph's head", d.ResolvedHead)
	}
	if want := (PendingReport{ID: sbomReportID, Head: "head1234", Asked: testNow}); d.Pending != want {
		t.Errorf("Pending = %+v, want %+v", d.Pending, want)
	}
	if g, r := len(f.calls(sbomGenerate)), len(f.calls(sbomFetch)); g != 1 || r != 1 {
		t.Errorf("%d reports asked for and %d asks for one, want the new one asked and not waited for", g, r)
	}

	// The head moves again before the next pass, which reads the report the
	// last one asked for.
	next := &Dependencies{
		Base: d.ResolvedHead, Head: "head5678", SBOM: true,
		Refusals: d.Refusals, Pause: time.Millisecond, Pending: d.Pending,
	}
	points, err = next.Collect(ctx(t), f.Client, testRepo, testNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if again := find(t, points, "gh_dependency", map[string]string{"ecosystem": "npm"}); !again.Time.Equal(testNow.Truncate(24 * time.Hour)) {
		t.Errorf("second photograph dated %s, want the day of the pass that asked for it", again.Time)
	}
	if next.ResolvedHead != "head1234" || next.Pending.Head != "head5678" {
		t.Errorf("ResolvedHead %q and a report pending for %q, want head1234 and head5678", next.ResolvedHead, next.Pending.Head)
	}
}

// TestALateReportOfTheSameHeadIsToday: a report asked the day before for the
// head that is still the head holds today's packages, so it is today's
// photograph and not the day before's. Dated when it was asked, today would
// have no row at all.
func TestALateReportOfTheSameHeadIsToday(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	sbomRoutes(f, 0, leftPad)
	d := photographer(&Refusals{})
	asked := testNow.Add(-20 * time.Hour)
	if asked.Truncate(24 * time.Hour).Equal(testNow.Truncate(24 * time.Hour)) {
		t.Fatalf("the fixture asked for the report on %s, which is not the day before %s", asked, testNow)
	}
	d.Pending = PendingReport{ID: sbomReportID, Head: "head1234", Asked: asked}
	points, err := d.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	npm := find(t, points, "gh_dependency", map[string]string{"ecosystem": "npm"})
	if want := testNow.Truncate(24 * time.Hour); !npm.Time.Equal(want) {
		t.Errorf("photograph dated %s, want %s, today, since its commit is still the head", npm.Time, want)
	}
	if d.ResolvedHead != "head1234" || d.Pending != (PendingReport{}) {
		t.Errorf("ResolvedHead %q and %+v pending, want head1234 and nothing", d.ResolvedHead, d.Pending)
	}
	if g, r := len(f.calls(sbomGenerate)), len(f.calls(sbomFetch)); g != 0 || r != 1 {
		t.Errorf("%d reports asked for and %d asks for one, want the late one read and no other", g, r)
	}
}

// TestALateReportOfAHeadThatMovedIsWaitedFor: one not built yet is still the
// nearest photograph, so it is kept for the next pass and no other is asked
// for, as for a head that did not move.
func TestALateReportOfAHeadThatMovedIsWaitedFor(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	sbomRoutes(f, 100, leftPad)
	d := photographer(&Refusals{})
	late := PendingReport{ID: sbomReportID, Head: "head0000", Asked: testNow.Add(-time.Hour)}
	d.Pending = late
	if err := wantNothingRead(t, d, f); !isNotReady(err) {
		t.Errorf("err = %v, want not ready", err)
	}
	if d.Pending != late {
		t.Errorf("Pending = %+v, want %+v kept", d.Pending, late)
	}
	if g, r := len(f.calls(sbomGenerate)), len(f.calls(sbomFetch)); g != 0 || r != 1 {
		t.Errorf("%d reports asked for and %d asks for one, want none and one", g, r)
	}
}

// TestALateReportThatFailsIsForgotten: anything but a 202 about a remembered
// report is a failure, and the next pass makes a report of its own rather than
// meeting the same one again.
func TestALateReportThatFailsIsForgotten(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"not JSON": `<html>`, "no list": `{}`} {
		f := newFixtureServer(t)
		compareRoute(f)
		storage := sbomRoutes(f, 0, leftPad)
		f.handle("/repos/octocat/hello-world/dependency-graph/sbom/fetch-report/late", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, body)
		})
		d := photographer(&Refusals{})
		d.Pending = PendingReport{ID: "late", Head: "head1234", Asked: testNow}
		wantNothingRead(t, d, f)
		if n := len(f.calls(sbomGenerate)); n != 0 || d.Pending.ID != "" {
			t.Errorf("%s: %d new reports and %+v remembered, want neither", name, n, d.Pending)
		}
		wantPhotograph(t, d, f)
		if n := len(storage.headers()); n != 1 {
			t.Errorf("%s: %d downloads, want the new report's", name, n)
		}
	}
}

// TestAWaitLongerThanThePatienceIsNotWaited: GitHub's own Retry-After is kept
// to, and one past the bound ends the wait at once instead of being cut short.
func TestAWaitLongerThanThePatienceIsNotWaited(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	sbomRoutes(f, 0, leftPad)
	f.handle(sbomFetch, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusAccepted)
	})
	wantNothingRead(t, photographer(&Refusals{}), f)
	if n := len(f.calls(sbomFetch)); n != 1 {
		t.Errorf("asked %d times inside an hour GitHub asked to be left alone for, want 1", n)
	}
}

// TestTheWaitForAReportEndsWithTheContext: a stop does not wait for GitHub.
func TestTheWaitForAReportEndsWithTheContext(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	sbomRoutes(f, 0, leftPad)
	d := photographer(&Refusals{})
	d.Pause = time.Hour
	// Long enough for the report to be asked for on a busy machine, and an
	// hour short of the first ask after it.
	stop, cancel := context.WithTimeout(ctx(t), time.Second)
	defer cancel()
	points, err := d.Collect(stop, f.Client, testRepo, testNow)
	if !errors.Is(err, context.DeadlineExceeded) || len(points) != 0 || d.ResolvedHead != "" {
		t.Errorf("stopped while waiting: %d points, ResolvedHead %q, err %v", len(points), d.ResolvedHead, err)
	}
	if generated, fetched := len(f.calls(sbomGenerate)), len(f.calls(sbomFetch)); generated != 1 || fetched != 0 {
		t.Errorf("%d reports asked for and %d asks after one, want the stop between the two", generated, fetched)
	}
}

// TestARenamedRepositoryIsPhotographed: targets.repos may list an old name,
// and GitHub answers each call under it with a 301 to the repository's number
// on the same host, where a private repository without the token is a 404.
func TestARenamedRepositoryIsPhotographed(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	sbomRoutes(f, 0, leftPad)
	for _, path := range []string{sbomGenerate, sbomFetch} {
		f.mu.Lock()
		answer := f.routes[path]
		f.mu.Unlock()
		moved := "/repositories/1" + strings.TrimPrefix(path, "/repos/octocat/hello-world")
		f.handle(path, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, moved, http.StatusMovedPermanently)
		})
		f.handle(moved, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			answer(w, r)
		})
	}
	wantPhotograph(t, photographer(&Refusals{}), f)
}

// TestARepositoryWithNoDependencyGraphIsRememberedOnce: its 404 is paid once a
// day, the closing endpoint is not asked as well, and the range is still read.
func TestARepositoryWithNoDependencyGraphIsRememberedOnce(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	compareRoute(f)
	m := &Refusals{}
	for range 2 {
		d := photographer(m)
		points, err := d.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatal(err)
		}
		wantMeasurements(t, points, "gh_dependency_change")
		if len(byMeasurement(points)["gh_dependency"]) != 0 || d.ResolvedHead != "head1234" {
			t.Errorf("no graph: %d points, ResolvedHead %q", len(points), d.ResolvedHead)
		}
	}
	for path, want := range map[string]int{sbomGenerate: 1, sbomExport: 0} {
		if n := len(f.calls(path)); n != want {
			t.Errorf("%d requests for %s over two sweeps, want %d", n, path, want)
		}
	}
	if got := m.Standing(); len(got) != 1 || got[0].Path != sbomGenerate {
		t.Errorf("remembered %+v, want the 404 of %s", got, sbomGenerate)
	}
}

// enterprise makes an answer name its server, as every answer of GitHub
// Enterprise Server does.
func enterprise(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GitHub-Enterprise-Version", "3.19.2")
		h(w, r)
	}
}

// TestAnEnterpriseServerWithoutReportsIsAskedTheOldWay: up to 3.21 it has one
// call, and a 404 from the new one says only that.
func TestAnEnterpriseServerWithoutReportsIsAskedTheOldWay(t *testing.T) {
	t.Parallel()
	notFound := enterprise(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	f := newFixtureServer(t)
	compareRoute(f)
	f.handle(sbomGenerate, notFound)
	f.handle(sbomExport, enterprise(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sbom": map[string]any{"packages": []any{leftPad}}})
	}))
	m := &Refusals{}
	wantPhotograph(t, photographer(m), f)
	wantPhotograph(t, photographer(m), f)
	for path, want := range map[string]int{sbomGenerate: 1, sbomExport: 2, sbomFetch: 0} {
		if n := len(f.calls(path)); n != want {
			t.Errorf("%d requests for %s over two sweeps, want %d", n, path, want)
		}
	}

	// A graph that is off answers both 404, each paid once.
	off := newFixtureServer(t)
	compareRoute(off)
	off.handle(sbomGenerate, notFound)
	off.handle(sbomExport, notFound)
	m = &Refusals{}
	for range 2 {
		d := photographer(m)
		if _, err := d.Collect(ctx(t), off.Client, testRepo, testNow); err != nil || d.ResolvedHead != "head1234" {
			t.Errorf("a graph that is off: ResolvedHead %q, err %v", d.ResolvedHead, err)
		}
	}
	for _, path := range []string{sbomGenerate, sbomExport} {
		if n := len(off.calls(path)); n != 1 {
			t.Errorf("%d requests for %s over two sweeps, want its 404 remembered", n, path)
		}
	}

	// A 202 from the one call is a photograph not taken either.
	slow := newFixtureServer(t)
	compareRoute(slow)
	slow.handle(sbomGenerate, notFound)
	slow.handle(sbomExport, enterprise(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	d := photographer(&Refusals{})
	points, err := d.Collect(ctx(t), slow.Client, testRepo, testNow)
	if err == nil || len(points) != 0 || d.ResolvedHead != "" {
		t.Errorf("a 202 from the one call: %d points, ResolvedHead %q, err %v", len(points), d.ResolvedHead, err)
	}
}

// TestAReportThatCannotBeReadIsAFailure: each of these once named a
// repository with a dependency graph, so none of them is a repository without
// one, and none of them is a photograph of no packages.
func TestAReportThatCannotBeReadIsAFailure(t *testing.T) {
	t.Parallel()
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		}
	}
	for _, tc := range []struct {
		name, reason, path string
		handler            http.HandlerFunc
	}{
		{"the report expired", "404", sbomFetch, answer(http.StatusNotFound, `{"message":"SBOM report not found or has expired."}`)},
		{"the report is refused", "403", sbomFetch, answer(http.StatusForbidden, `{"message":"Forbidden"}`)},
		{"the report fails twice", "502", sbomFetch, answer(http.StatusBadGateway, ``)},
		{"the document has no packages list", "other", sbomFetch, answer(http.StatusOK, `{"spdxVersion":"SPDX-2.3"}`)},
		{"the document is not JSON", "other", sbomFetch, answer(http.StatusOK, `<html>`)},
		{"the answer names no report", "other", sbomGenerate, answer(http.StatusCreated, `{}`)},
		{"the answer names an empty report", "other", sbomGenerate, answer(http.StatusCreated, `{"sbom_url":"https://api.github.com/x/fetch-report/"}`)},
		{"the answer names another path", "other", sbomGenerate, answer(http.StatusCreated, `{"sbom_url":"https://api.github.com/x/fetch-report/../../../user"}`)},
		{"the request for a report is not taken yet", "not ready", sbomGenerate, answer(http.StatusAccepted, `{}`)},
		{"the request for a report fails twice", "500", sbomGenerate, answer(http.StatusInternalServerError, ``)},
	} {
		f := newFixtureServer(t)
		compareRoute(f)
		sbomRoutes(f, 0, leftPad)
		f.handle(tc.path, tc.handler)
		if got := FailureReason(wantNothingRead(t, photographer(&Refusals{}), f)); got != tc.reason {
			t.Errorf("%s: reason %q, want %q", tc.name, got, tc.reason)
		}
	}
}
