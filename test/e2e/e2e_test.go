// Package e2e drives the built binary against a fake GitHub.
//
// The unit tests in internal/ prove each collector against its own fixtures.
// These prove the wiring: the config file reaches the client, every family is
// scheduled, the sink writes what the collectors produced, and the state file
// records the sweep.
package e2e

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/racereport"
)

// binary is the path of the ghchronicle built by TestMain.
var binary string

func TestMain(m *testing.M) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: go not on PATH, nothing to build")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "ghchronicle-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}
	binary = filepath.Join(dir, "ghchronicle"+exeSuffix)
	// The arguments and the bound come from the race seam, so a `go test -race`
	// run builds an instrumented collector rather than driving an
	// uninstrumented one (harness_race_test.go). TestMain has no test to take a
	// context from, so the bound is the seam's own rather than a test's.
	ctx, cancel := context.WithTimeout(context.Background(), collectorBuildTimeout)
	build := exec.CommandContext(ctx, goTool, collectorBuildArgs(binary)...)
	build.Dir = moduleRoot()
	out, buildErr := build.CombinedOutput()
	cancel()
	if buildErr != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build failed: %v\n%s", buildErr, out)
		removeBuildDir(dir)
		os.Exit(1)
	}
	code := m.Run()
	removeBuildDir(dir)
	os.Exit(code)
}

// removeBuildDir takes the built binary away again, and says so when it
// cannot: a removal that fails quietly leaves one binary per run behind.
func removeBuildDir(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: %s was left behind: %v\n", dir, err)
	}
}

// moduleRoot is two directories up from test/e2e.
func moduleRoot() string {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		panic(err)
	}
	return root
}

// families is every collector family the suites switch on and
// expectedMeasurements at least one measurement per family, both from
// test/e2e/fakegh so that this suite and the containerized one cannot come to
// disagree about which families exist.
var (
	families             = fakegh.Families()
	expectedMeasurements = fakegh.Measurements
)

// point is one line of the file sink's JSON format.
type point struct {
	Time        string            `json:"time"`
	Measurement string            `json:"measurement"`
	Tags        map[string]string `json:"tags"`
	Fields      map[string]any    `json:"fields"`
}

// writeConfig writes a config that points the binary at base and every
// family at a one minute cadence, so a fresh state file runs them all.
func writeConfig(t *testing.T, dir, base, token, user, extra string) string {
	t.Helper()
	return writeConfigWithCadence(t, dir, base, token, user, "1m", extra)
}

// writeConfigWithCadence is writeConfig with every family at the given
// cadence, for a test that needs a second sweep to fall due while it watches.
func writeConfigWithCadence(t *testing.T, dir, base, token, user, cadence, extra string) string {
	t.Helper()
	var every strings.Builder
	for _, f := range families {
		fmt.Fprintf(&every, "    %s: %s\n", f, cadence)
	}
	cfg := fmt.Sprintf(`github:
  token: %s
  base_url: %s
  timeout: 20s
targets:
  user: %s
  orgs: [octo-org]
sinks:
  file:
    path: %s
    format: json
every:
  families:
%s
state_file: %s
log:
  level: debug
%s`, token, base, user, filepath.Join(dir, "points.jsonl"), every.String(), filepath.Join(dir, "state.json"), extra)
	return writeConfigFile(t, dir, cfg)
}

// writeConfigFile puts body in dir under the one name the tests use. The
// callers differ in what goes in the file, never in where it lands.
func writeConfigFile(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// run executes the binary and returns its combined output. A race report in
// that output fails the test here, whatever the caller goes on to assert.
func run(t *testing.T, timeout time.Duration, args ...string) ([]byte, error) {
	t.Helper()
	return runIn(t, "", timeout, args...)
}

// runIn is run from the directory dir, so a command line with relative paths
// in it, as a reader would type one, reads and writes where they would. An
// empty dir is the test's own working directory.
func runIn(t *testing.T, dir string, timeout time.Duration, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	cmd.Env = collectorEnviron()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	racereport.Check(t, out.String())
	return out.Bytes(), err
}

func readPoints(t *testing.T, path string) []point {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("the file sink wrote nothing: %v", err)
	}
	defer f.Close()
	var points []point
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var p point
		if decodeErr := json.Unmarshal(line, &p); decodeErr != nil {
			t.Fatalf("line %d is not JSON: %v\n%s", len(points)+1, decodeErr, line)
		}
		points = append(points, p)
	}
	if scanErr := sc.Err(); scanErr != nil {
		t.Fatal(scanErr)
	}
	return points
}

type state struct {
	LastRun  map[string]time.Time `json:"last_run"`
	FirstSaw map[string]time.Time `json:"first_saw"`
}

func readState(t *testing.T, path string) state {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("state file not written: %v", err)
	}
	var s state
	if decodeErr := json.Unmarshal(b, &s); decodeErr != nil {
		t.Fatalf("state file is not JSON: %v\n%s", decodeErr, b)
	}
	return s
}

func TestOnceAgainstFakeGitHub(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	cfg := writeConfig(t, dir, gh.URL(), "e2e-token", login, "")

	out, err := run(t, 2*time.Minute, "-config", cfg, "-once")
	if err != nil {
		t.Fatalf("ghchronicle -once failed: %v\n%s", err, out)
	}
	if bytes.Contains(out, []byte("collector failed")) || bytes.Contains(out, []byte("sink write failed")) {
		t.Errorf("the sweep logged a failure:\n%s", out)
	}

	assertRequestsCarriedTheToken(t, gh.Requests())

	points := readPoints(t, filepath.Join(dir, "points.jsonl"))
	if len(points) < 100 {
		t.Fatalf("only %d points written", len(points))
	}
	assertEveryFamilyIsRepresented(t, points)
	assertOneShapeNamesEveryRepository(t, points)
	assertTheForkWasFiltered(t, points)
	assertTheForksSayWhichGitHubCounts(t, points)
	assertDatingRulesSurvived(t, points)
	assertStarDaysWereWritten(t, points, time.Now())
	assertOneValuePerIdentity(t, points, "gh_contribution_day")
	assertAcceptedAnswersWereRead(t, points)
	assertThePagesSiteSaysWhatItServes(t, points)
	assertAICreditsWereReadByModel(t, points)
	assertPremiumRequestsAndBudgetsWereRead(t, points)
	assertCacheRowsAddUpToTheTotals(t, points)
	assertOutboundSaysWhereTheWorkWent(t, points)
	assertEachItemElsewhereIsInItsOwnState(t, points)
	assertDiscussionsSayWhetherTheyTakeAnAnswer(t, points)
	assertNoSecretLeftGitHub(t, points, gh.Requests(), filepath.Join(dir, "points.jsonl"), filepath.Join(dir, "state-cache.bin"))
	assertActionsPoliciesAreRulesets(t, points)
	assertAchievementProgressAgreesWithThePage(t, points, out)
	assertStateRecordsTheSweep(t, readState(t, filepath.Join(dir, "state.json")))

	// A second sweep straight after is an increment: nothing is due at a
	// one minute cadence, so nothing new is written and nothing fails.
	before := len(points)
	if out, err = run(t, time.Minute, "-config", cfg, "-once"); err != nil {
		t.Fatalf("second -once failed: %v\n%s", err, out)
	}
	if after := len(readPoints(t, filepath.Join(dir, "points.jsonl"))); after != before {
		t.Errorf("a sweep with nothing due wrote %d more points", after-before)
	}
}

// TestTheSecondSweepIsPricedByTheCache is the companion of the family
// coverage assertion above: that one proves every family wrote something,
// this one proves what a second sweep of the same process pays for it.
//
// The fake answers a repeat that presents a fixture's validator with a 304 and
// charges nothing for it, so a repeated URL that arrives without the
// validator, or is answered 200 with it, is a request the cache paid for
// twice. The URLs a second sweep is charged for are exactly the ones it did
// not ask for the first time: the moving windows in a query string, and the
// GraphQL queries, which carry no validator and are priced by the block every
// answer now carries. Both figures are read from the answers, never by
// subtracting two readings, which is the rule the client itself follows.
func TestTheSecondSweepIsPricedByTheCache(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	// Cadences shorter than the tick, so every tick is a sweep with every
	// family due, in the one process whose cache the first sweep filled. Two
	// -once runs would price the cache file as well, which is
	// TestARestartKeepsWhatTheCacheLearned's to do.
	cfg := writeConfigWithCadence(t, dir, gh.URL(), "e2e-token", login, "1s", "heartbeat: 2s\n")

	p := serveInBackground(t, cfg)
	finished := func(n int) func() bool {
		return func() bool { return strings.Count(p.Output(), "sweep finished") >= n || p.Exited() }
	}
	// The fake's log is cut where each sweep ended: nothing is asked between
	// one sweep's last answer and the next tick, so the count at "sweep
	// finished" is the boundary.
	if !waitFor(time.Minute, finished(1)) || p.Exited() {
		t.Fatalf("the first sweep never finished:\n%s", p.Output())
	}
	afterFirst := len(gh.Requests())
	if !waitFor(time.Minute, finished(2)) || p.Exited() {
		t.Fatalf("the second sweep never finished:\n%s", p.Output())
	}
	afterSecond := len(gh.Requests())
	p.Stop()

	all := gh.Requests()
	first, second := all[:afterFirst], all[afterFirst:afterSecond]
	if len(second) == 0 {
		t.Fatalf("the second sweep asked the fake nothing; the first asked %d", len(first))
	}
	assertRepeatsWereRevalidated(t, first, second)
	assertNothingMovedWasLeftUnread(t, second, p.Output())
	assertTheDeploymentListsWereWalkedOnce(t, first, second)
	core1, gql1 := sweepCost(first)
	core2, gql2 := sweepCost(second)
	t.Logf("first sweep: %d core, %d graphql; second sweep: %d core, %d graphql", core1, gql1, core2, gql2)
	if core2*2 > core1 {
		t.Errorf("the second sweep charged %d core requests against the first sweep's %d: fewer than half of the first sweep's URLs came back 304", core2, core1)
	}
	assertOwnSpendWasPriced(t, readPoints(t, filepath.Join(dir, "points.jsonl")))
}

// assertNothingMovedWasLeftUnread holds a sweep after the first to the
// movement query: the fake's one repository was last pushed to four days ago
// and its items touched a day ago, both before a window of two one second
// cadences, so the sweep asks once what moved, reads no commit history, and
// says in the log what it left unread.
func assertNothingMovedWasLeftUnread(t *testing.T, sweep []fakegh.Request, output string) {
	t.Helper()
	moved, history := 0, 0
	for _, req := range sweep {
		switch {
		case strings.Contains(req.GraphQL, "fragment moved on Repository"):
			moved++
		case strings.Contains(req.GraphQL, "history("):
			history++
		}
	}
	if moved != 1 || history != 0 {
		t.Errorf("the second sweep sent %d movement queries and %d commit history queries, want the one and none", moved, history)
	}
	if !strings.Contains(output, "repositories left unread") {
		t.Errorf("the second sweep did not say what it left unread:\n%s", output)
	}
}

// assertTheDeploymentListsWereWalkedOnce holds the deployments family to its
// one whole walk: the first sweep asks each list with its statuses and follows
// its cursor to the end, since no store holds its deployments' statuses yet,
// and the sweep after it, every row taken, reads the newest page alone.
func assertTheDeploymentListsWereWalkedOnce(t *testing.T, first, second []fakegh.Request) {
	t.Helper()
	paged := func(sweep []fakegh.Request) (pages, statuses int) {
		for _, req := range sweep {
			if !strings.Contains(req.GraphQL, "deployments(") {
				continue
			}
			if strings.Contains(req.GraphQL, `after: "deploy-cursor-1"`) {
				pages++
			}
			if strings.Contains(req.GraphQL, "statuses(last: 10)") {
				statuses++
			}
		}
		return pages, statuses
	}
	pages1, statuses1 := paged(first)
	pages2, _ := paged(second)
	if pages1 == 0 || statuses1 == 0 {
		t.Errorf("the first sweep followed %d deployment cursors in %d queries with statuses, want the whole list walked with them", pages1, statuses1)
	}
	if pages2 != 0 {
		t.Errorf("the second sweep followed %d deployment cursors, want the newest page alone once the list was read", pages2)
	}
}

// TestARestartKeepsWhatTheCacheLearned is the same price across a restart:
// -once, then -once again as a new process with the same state file. The
// first process leaves its cache beside the state file, so the second asks
// every URL the first was answered 200 for with the validator the first
// stored, and is answered 304. Before the file existed, a restart of the
// production service answered 130 requests of its first sweep and not one of
// them 304.
func TestARestartKeepsWhatTheCacheLearned(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	// Cadences under the loop's half tick of slack, so the second process
	// finds every family due again.
	cfg := writeConfigWithCadence(t, dir, gh.URL(), "e2e-token", login, "1s", "")
	if out, err := run(t, 2*time.Minute, "-config", cfg, "-once"); err != nil {
		t.Fatalf("the first -once failed: %v\n%s", err, out)
	}
	afterFirst := len(gh.Requests())
	if _, err := os.Stat(filepath.Join(dir, "state-cache.bin")); err != nil {
		t.Fatalf("the first process left no cache file beside its state file: %v", err)
	}
	out, err := run(t, 2*time.Minute, "-config", cfg, "-once")
	if err != nil {
		t.Fatalf("the second -once failed: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("cache file read")) {
		t.Errorf("the second process did not say it read the cache file:\n%s", out)
	}
	// A one-shot run opens no write ledger, so it lists the jobs of the runs
	// the cache file remembers at every run. That is how it always runs, not
	// news: it is said at Debug, and never at Info, where it used to be the
	// one line a cron job, the Action and a Docker one-shot all printed about
	// a ledger they had never been meant to keep.
	if !bytes.Contains(out, []byte("not every store keeps a write ledger")) {
		t.Errorf("the second process did not say at Debug why it lists the remembered runs' jobs again:\n%s", out)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.Contains(line, "listing the jobs of the runs the cache file remembers again") && strings.Contains(line, "level=INFO") {
			t.Errorf("a one-shot run reported its refill at Info: %s", line)
		}
	}
	all := gh.Requests()
	assertRepeatsWereRevalidated(t, all[:afterFirst], all[afterFirst:])
}

// assertRepeatsWereRevalidated: every GET the first sweep was answered 200
// for came back 304 when the second sweep asked again, and some did. A 404
// carries no validator, so a feature this account has switched off is
// charged every time it is asked about, exactly as api.github.com charges
// it, and is left out. So is everything off the API: the job log, read as
// text from object storage, and the profile page the achievements family
// reads anonymously, neither validated nor cached.
func assertRepeatsWereRevalidated(t *testing.T, first, second []recorded) {
	t.Helper()
	answered := map[string]int{}
	for _, r := range first {
		answered[r.Method+" "+r.Path+"?"+r.Query] = r.Status
	}
	var free, repeats int
	charged := map[string]int{}
	for _, r := range second {
		url := r.Method + " " + r.Path + "?" + r.Query
		if r.Method == http.MethodGet && answered[url] == http.StatusOK && !fakegh.OffAPI(r.Path) {
			repeats++
			if r.Status != http.StatusNotModified {
				t.Errorf("%s was answered 200 in the first sweep and %d in the second: the client did not present the validator it stored", url, r.Status)
			}
		}
		if r.Cost == 0 {
			free++
			continue
		}
		charged[r.Method+" "+r.Path]++
	}
	if repeats == 0 || free == 0 {
		t.Fatalf("the second sweep repeated %d URLs and %d answers were free; the first sweep asked %d, the second %d", repeats, free, len(first), len(second))
	}
	for path, n := range charged {
		t.Logf("charged in the second sweep: %d x %s", n, path)
	}
}

// sweepCost is what a sweep's answers said they charged, per bucket the
// suites care about.
func sweepCost(reqs []recorded) (core, graphql int) {
	for _, r := range reqs {
		if r.Path == "/graphql" {
			graphql += r.Cost
		} else {
			core += r.Cost
		}
	}
	return core, graphql
}

// assertOwnSpendWasPriced: the GraphQL spend the ratelimit family reports is
// this process's own, priced by the block each answer carried. With every
// query priced at one it is the number of charged queries made before the
// family ran, and it cannot exceed what the fake says the whole token spent.
func assertOwnSpendWasPriced(t *testing.T, points []point) {
	t.Helper()
	var own int
	for _, pt := range points {
		if pt.Measurement != "gh_rate_limit" || pt.Tags["resource"] != "graphql" {
			continue
		}
		own++
		queries, _ := pt.Fields["own_queries"].(float64)
		spent, _ := pt.Fields["own_cost"].(float64)
		if queries == 0 || spent != queries {
			t.Errorf("gh_rate_limit graphql at %s reports own_cost=%v own_queries=%v, want both equal and above zero", pt.Time, spent, queries)
		}
		if used, _ := pt.Fields["used"].(float64); used < spent {
			t.Errorf("gh_rate_limit graphql reports used=%v below this process's own spend of %v", used, spent)
		}
	}
	if own == 0 {
		t.Fatal("no gh_rate_limit point for graphql was written")
	}
}

// assertRequestsCarriedTheToken is the config reaching the client: every
// request went to the fake with the configured token, and nothing went
// anywhere else.
func assertRequestsCarriedTheToken(t *testing.T, reqs []recorded) {
	t.Helper()
	if len(reqs) < 30 {
		t.Errorf("only %d requests reached the fake GitHub", len(reqs))
	}
	for _, r := range reqs {
		if r.Auth != "Bearer e2e-token" && !fakegh.OffAPI(r.Path) {
			t.Errorf("%s %s carried Authorization %q, want the configured token", r.Method, r.Path, r.Auth)
		}
		if fakegh.OffAPI(r.Path) && r.Auth != "" {
			t.Errorf("%s is off the API and carried the token", r.Path)
		}
	}
}

// assertEveryFamilyIsRepresented checks each point over, and then that every
// family this fixture set has an answer for left at least one measurement
// behind, so an unscheduled family, or one whose routes the fake does not
// answer, cannot hide behind the others.
func assertEveryFamilyIsRepresented(t *testing.T, points []point) {
	t.Helper()
	byName := map[string]int{}
	for i, p := range points {
		byName[p.Measurement]++
		assertPointIsWellFormed(t, i, p)
	}
	for _, family := range fakegh.Answering() {
		if m := expectedMeasurements[family]; byName[m] == 0 {
			t.Errorf("family %s produced no %s points; measurements seen: %v", family, m, keys(byName))
		}
	}
	// Two-sided, so a family that starts answering stops being excused rather
	// than staying quietly on the list.
	for family, why := range fakegh.Unanswered {
		if m := expectedMeasurements[family]; byName[m] > 0 {
			t.Errorf("family %s is listed as answering nothing (%s) and wrote %d %s points",
				family, why, byName[m], m)
		}
	}
}

// assertPointIsWellFormed checks what every point has to carry whichever
// collector produced it.
func assertPointIsWellFormed(t *testing.T, i int, p point) {
	t.Helper()
	if _, err := time.Parse(time.RFC3339Nano, p.Time); err != nil {
		t.Errorf("point %d (%s): time %q does not parse: %v", i, p.Measurement, p.Time, err)
	}
	if !strings.HasPrefix(p.Measurement, "gh_") {
		t.Errorf("point %d: measurement %q", i, p.Measurement)
	}
	if len(p.Fields) == 0 {
		t.Errorf("point %d (%s) has no field", i, p.Measurement)
	}
	for k, v := range p.Tags {
		if v == "" {
			t.Errorf("point %d (%s): tag %q is empty", i, p.Measurement, k)
		}
	}
}

// assertAchievementProgressAgreesWithThePage: the progress half of the
// achievements family wrote its row per tiered badge, and the fixtures are
// consistent with the profile page they sit beside, so every row agrees with
// the page and the sweep had no disagreement to report. The page shows a
// gold Starstruck and a gold Pair Extraordinaire and neither Pull Shark nor
// Galaxy Brain, and the counts say 4,321 stars on the top repository, 48
// co-authored pull requests, one merged pull request and one accepted
// answer, so a rule that drifted from the page would fail here.
func assertAchievementProgressAgreesWithThePage(t *testing.T, points []point, out []byte) {
	t.Helper()
	rows := map[string]point{}
	for _, p := range points {
		if p.Measurement == "gh_achievement_progress" {
			rows[p.Tags["achievement"]] = p
		}
	}
	if len(rows) != 4 {
		t.Errorf("gh_achievement_progress has %d rows, want one per tiered badge: %v", len(rows), slices.Sorted(maps.Keys(rows)))
	}
	for slug, want := range map[string]float64{"pull-shark": 0, "starstruck": 4, "pair-extraordinaire": 4, "galaxy-brain": 0} {
		p, ok := rows[slug]
		if !ok {
			continue
		}
		if p.Fields["tier_number"] != want || p.Fields["page_tier"] != want || p.Fields["agrees"] != float64(1) {
			t.Errorf("%s progress = %v, want tier %v, the page's tier, and agreement", slug, p.Fields, want)
		}
		if !strings.HasSuffix(p.Time, "T00:00:00Z") {
			t.Errorf("%s progress stamped %s, want the start of the UTC day", slug, p.Time)
		}
	}
	if bytes.Contains(out, []byte("disagrees with the profile page")) {
		t.Errorf("the sweep reported a disagreement the fixtures do not have:\n%s", out)
	}
}

// assertTheForkWasFiltered: the fork in the repository list is left out by
// default, so nothing it owns should have reached a sink.
func assertTheForkWasFiltered(t *testing.T, points []point) {
	t.Helper()
	for _, p := range points {
		if p.Tags["repo"] == "linguist" || p.Tags["full_name"] == "octocat/linguist" {
			t.Errorf("a fork was collected: %+v", p)
			return
		}
	}
}

// assertDatingRulesSurvived spot checks the three datings that are decided in
// a collector and have to survive the whole pipeline unchanged.
func assertDatingRulesSurvived(t *testing.T, points []point) {
	t.Helper()
	for _, p := range points {
		switch p.Measurement {
		case "gh_traffic":
			if !strings.HasSuffix(p.Time, "T00:00:00Z") {
				t.Errorf("traffic day stamped %s, want GitHub's own midnight", p.Time)
			}
		case "gh_commits_week":
			at, _ := time.Parse(time.RFC3339Nano, p.Time)
			if at.Weekday() != time.Sunday {
				t.Errorf("weekly row stamped on a %s", at.Weekday())
			}
		case "gh_job_log":
			if s, _ := p.Fields["line"].(string); strings.ContainsRune(s, 0x1b) {
				t.Errorf("job log line kept an escape code: %q", s)
			}
		}
	}
}

// historyStars is how many stars the daily history fixture counts
// (testdata/stargazers_history.json): one on this week's Sunday and three on
// last week's Monday and Wednesday.
const historyStars = 4

// assertOneValuePerIdentity: every row of measurement that shares its
// identity with another, its tags and its time, carries the same fields. Two
// families that write one row reach the file sink both, since it keeps no
// ledger; a store keeps whichever came last, so two values would make the
// row change at every pass of either. The account and history both write
// 2025-12-31 of the calendar, from fixtures that give it one count, and up to
// 2.9.0 two levels: the trailing year's from the account and the calendar
// year's from history.
func assertOneValuePerIdentity(t *testing.T, points []point, measurement string) {
	t.Helper()
	seen := map[string]point{}
	shared := 0
	for _, p := range points {
		if p.Measurement != measurement {
			continue
		}
		var b strings.Builder
		b.WriteString(p.Time)
		for _, k := range slices.Sorted(maps.Keys(p.Tags)) {
			b.WriteString("," + k + "=" + p.Tags[k])
		}
		key := b.String()
		first, again := seen[key]
		if !again {
			seen[key] = p
			continue
		}
		shared++
		if !reflect.DeepEqual(first.Fields, p.Fields) {
			t.Errorf("%s at %s was written as %v and as %v", measurement, key, first.Fields, p.Fields)
		}
	}
	if shared == 0 {
		t.Errorf("no row of %s was written twice, so nothing held two families to one value", measurement)
	}
}

// assertStarDaysWereWritten: the daily star history reached the sink, which
// the family coverage above cannot say, because it names one measurement per
// family and the stars family's is gh_star. Every day is stamped at the start
// of its date, is about the repository and nothing else, and none is ahead of
// the sweep; and the days add up to the stars the fixture counts, each day
// once, whatever a store would keep of a day written twice.
func assertStarDaysWereWritten(t *testing.T, points []point, sweptBy time.Time) {
	t.Helper()
	days := map[string]float64{}
	for _, p := range points {
		if p.Measurement != "gh_star_day" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, p.Time)
		if err != nil || !strings.HasSuffix(p.Time, "T00:00:00Z") {
			t.Errorf("a star day stamped %s, want the start of a UTC date", p.Time)
			continue
		}
		if at.After(sweptBy) {
			t.Errorf("a star day ahead of the sweep was written: %s", p.Time)
		}
		if len(p.Tags) != 3 || p.Tags["full_name"] != "octocat/hello-world" {
			t.Errorf("a star day tagged %v, want the repository's three tags alone", p.Tags)
		}
		stars, isNumber := p.Fields["stars"].(float64)
		if !isNumber || len(p.Fields) != 1 {
			t.Errorf("a star day with fields %v, want stars alone", p.Fields)
		}
		days[p.Time] = stars
	}
	if len(days) == 0 {
		t.Fatal("no gh_star_day point was written")
	}
	total := 0.0
	for _, stars := range days {
		total += stars
	}
	if total != historyStars {
		t.Errorf("the star days add up to %v, want the fixture's %d", total, historyStars)
	}
}

// assertCacheRowsAddUpToTheTotals: the cache listing reached the sink as one
// row per cache on each ref, and those rows are the whole listing. The fixture
// holds three CodeQL caches on main whose keys cut to one tag, which a row per
// entry wrote three times over one row; its entries add up to the count and
// the bytes the usage call declares, so a row lost or counted twice shows as
// a total that no longer matches.
func assertCacheRowsAddUpToTheTotals(t *testing.T, points []point) {
	t.Helper()
	var declared point
	rows := map[string]point{}
	var entries, size float64
	for _, p := range points {
		switch p.Measurement {
		case "gh_actions_cache":
			declared = p
		case "gh_actions_cache_entry":
			id := p.Tags["cache"] + " " + p.Tags["ref"] + " " + p.Time
			if _, twice := rows[id]; twice {
				t.Errorf("two cache rows share %s", id)
			}
			rows[id] = p
			n, _ := p.Fields["caches"].(float64)
			b, _ := p.Fields["size_bytes"].(float64)
			entries += n
			size += b
		}
	}
	if len(rows) != 3 {
		t.Errorf("wrote %d cache rows, want one per cache and ref: 3", len(rows))
	}
	if entries != declared.Fields["count"] || size != declared.Fields["size_bytes"] {
		t.Errorf("the cache rows hold %v entries of %v bytes, want the %v of %v the usage declares",
			entries, size, declared.Fields["count"], declared.Fields["size_bytes"])
	}
	for _, p := range rows {
		if p.Tags["cache"] == "codeql-overlay-base-database-1" && p.Tags["ref"] == "refs/heads/main" &&
			(p.Fields["caches"] != float64(3) || p.Fields["size_bytes"] != float64(3871480+3801875+3835985)) {
			t.Errorf("the CodeQL caches on main = %v, want the three entries summed", p.Fields)
		}
	}
}

// assertAICreditsWereReadByModel: the day the bill charged AI credits on is
// read again by model, once, however many of the months read list it, into a
// row of that day per model, and the token counts are written only on the line
// that counted some. The fake answers the bill for every month it is asked
// about, so the one day is listed twice.
func assertAICreditsWereReadByModel(t *testing.T, points []point) {
	t.Helper()
	var day string
	for _, p := range points {
		if p.Measurement == "gh_billing_usage" && p.Tags["sku"] == "Copilot AI Credits" {
			day = p.Time
		}
	}
	models := map[string]point{}
	org := 0
	for _, p := range points {
		switch p.Measurement {
		case "gh_ai_credit_usage":
			if _, again := models[p.Tags["model"]]; again {
				t.Errorf("%s was written twice in one sweep: %v", p.Tags["model"], p.Tags)
			}
			models[p.Tags["model"]] = p
			if p.Time != day {
				t.Errorf("%s dated %s, want the bill's AI credit day %s", p.Tags["model"], p.Time, day)
			}
		case "gh_org_ai_credit_usage":
			org++
			if p.Tags["org"] != fakegh.Org {
				t.Errorf("an organization's AI credits name %v", p.Tags)
			}
		}
	}
	if len(models) != 2 || org != 1 {
		t.Fatalf("got AI credit rows for %d models and %d of the organization's, want 2 and 1", len(models), org)
	}
	if p := models["Code Review model"]; p.Fields["token_input"] != float64(174680) {
		t.Errorf("the line that counted tokens wrote %v", p.Fields)
	}
	if p := models["Auto: Claude Sonnet 4.6"]; p.Fields["token_input"] != nil || p.Fields["net"] != 0.4865148 {
		t.Errorf("the line with no token counted wrote %v", p.Fields)
	}
}

// assertPremiumRequestsAndBudgetsWereRead: the day the bill charged premium
// requests on is read again from the premium request report, into a row of
// that day per model and a measurement of its own, for the account and for the
// organization, and the organization's budgets are a snapshot of today.
func assertPremiumRequestsAndBudgetsWereRead(t *testing.T, points []point) {
	t.Helper()
	var day string
	for _, p := range points {
		if p.Measurement == "gh_billing_usage" && p.Tags["sku"] == "Copilot Premium Request" {
			day = p.Time
		}
	}
	models := map[string]bool{}
	org, budgets := 0, 0
	for _, p := range points {
		switch p.Measurement {
		case "gh_premium_request_usage":
			models[p.Tags["model"]] = true
			if p.Time != day {
				t.Errorf("%s dated %s, want the bill's premium request day %s", p.Tags["model"], p.Time, day)
			}
			if _, has := p.Fields["token_input"]; has {
				t.Errorf("a premium request line counts no tokens, and wrote %v", p.Fields)
			}
		case "gh_org_premium_request_usage":
			org++
			if p.Tags["org"] != fakegh.Org {
				t.Errorf("an organization's premium requests name %v", p.Tags)
			}
		case "gh_org_budget":
			budgets++
			if p.Tags["org"] != fakegh.Org || p.Tags["budget"] == "" || p.Tags["product"] == "" {
				t.Errorf("a budget names %v", p.Tags)
			}
		}
	}
	if len(models) != 2 || org != 1 || budgets != 2 {
		t.Errorf("got premium request rows for %d models, %d of the organization's and %d budgets, want 2, 1 and 2",
			len(models), org, budgets)
	}
}

// assertAcceptedAnswersWereRead: the accepted answers are a walk of their own
// beside the newest page of discussion comments. The fake's answers hold one
// comment older than that page, which reaches the sink only through them,
// and one the page holds too, which reaches it once. Whether a comment is the
// answer is the answers field and no tag: it moves after the comment's date,
// and as the tag is_answer, until 2.6.1, it gave an accepted comment a second
// identity.
func assertAcceptedAnswersWereRead(t *testing.T, points []point) {
	t.Helper()
	written := map[string]int{}
	for _, p := range points {
		if p.Measurement != "gh_discussion_comment" {
			continue
		}
		written[p.Tags["comment"]]++
		if _, tagged := p.Tags["is_answer"]; tagged {
			t.Errorf("comment %s carries is_answer as a tag: %v", p.Tags["comment"], p.Tags)
		}
		if p.Tags["comment"] == "7654321" && p.Fields["answers"] != float64(1) {
			t.Errorf("the answer older than the newest page was written as %v %v", p.Tags, p.Fields)
		}
	}
	if written["7654321"] != 1 || written["18283966"] != 1 {
		t.Errorf("discussion comments written %v, want the older answer and the one both walks see once each", written)
	}
}

// assertThePagesSiteSaysWhatItServes: the Pages site's row carries what its
// host served the handshake, which is the fake's own TLS server presenting a
// certificate no system trusts, beside GitHub's answer, and the sweep that
// found it refused did not count that as a failure.
func assertThePagesSiteSaysWhatItServes(t *testing.T, points []point) {
	t.Helper()
	var sites []point
	for _, p := range points {
		if p.Measurement == "gh_pages" {
			sites = append(sites, p)
		}
	}
	if len(sites) != 1 {
		t.Fatalf("got %d Pages rows, want the one site", len(sites))
	}
	f := sites[0].Fields
	if f["served_valid"] != false || f["served_error"] != "unknown authority" || f["served_issuer"] != "Acme Co" ||
		f["served_by_github"] != false || f["cert_state"] != "bad_authz" || f["domain"] != fakegh.PagesSite() {
		t.Errorf("the Pages site wrote %v", f)
	}
	// httptest's certificate is valid to 2084-01-29, whatever the day.
	if left, ok := f["served_days_left"].(float64); !ok || left < 365*50 {
		t.Errorf("served_days_left = %v, want the decades httptest's certificate has", f["served_days_left"])
	}
}

// assertOutboundSaysWhereTheWorkWent: every outbound row says whether its
// repository is private, a pull request says how large it was, and each
// repository the searches reached has one row of its own, stamped at the
// sweep, with the star count that would move a closed contribution's row of
// the past if it were written there.
func assertOutboundSaysWhereTheWorkWent(t *testing.T, points []point) {
	t.Helper()
	upstream := map[string]point{}
	for _, p := range points {
		switch p.Measurement {
		case "gh_upstream_repo":
			if _, twice := upstream[p.Tags["full_name"]]; twice {
				t.Errorf("%s has two gh_upstream_repo rows in one sweep", p.Tags["full_name"])
			}
			upstream[p.Tags["full_name"]] = p
		case "gh_external_contribution", "gh_issue_comment", "gh_discussion_comment":
			if _, ok := p.Fields["private"].(bool); !ok {
				t.Errorf("%s in %s carries no private: %v", p.Measurement, p.Tags["full_name"], p.Fields)
			}
			if p.Measurement == "gh_external_contribution" && p.Tags["number"] == "118" &&
				(p.Fields["additions"] != float64(167) || p.Fields["changed_files"] != float64(6)) {
				t.Errorf("the pull request carries no size: %v", p.Fields)
			}
			if _, stars := p.Fields["stars"]; stars {
				t.Errorf("%s carries the repository's stars on a dated row: %v", p.Measurement, p.Fields)
			}
		}
	}
	if len(upstream) != 2 {
		t.Fatalf("gh_upstream_repo rows for %v, want someone/else and another/project", sortedNames(upstream))
	}
	goRepo := upstream["someone/else"]
	if goRepo.Fields["stars"] != float64(5152) || goRepo.Fields["private"] != false ||
		goRepo.Fields["url"] != "https://github.com/someone/else" {
		t.Errorf("someone/else = %v", goRepo.Fields)
	}
	if at, err := time.Parse(time.RFC3339Nano, goRepo.Time); err != nil || time.Since(at) > time.Hour {
		t.Errorf("gh_upstream_repo stamped %s, want the sweep", goRepo.Time)
	}
}

// assertEachItemElsewhereIsInItsOwnState holds the outbound rows to what
// GitHub's searches return. Each of the five asks for one kind in one state,
// no two of them can find the same item, and the row takes its kind and its
// state from the search that found it, so each item is one row, in the state
// it is in. Until 2.6.2 the fake ignored the qualifiers and answered every
// search with every item, and the stores held the merged pull request as an
// open issue among four other things; the dashboards drew those rows, and a
// tie between two of them was blamed on the SQL.
func assertEachItemElsewhereIsInItsOwnState(t *testing.T, points []point) {
	t.Helper()
	want := map[string]string{
		"someone/else#118":  "pull_request merged",
		"someone/else#131":  "pull_request open",
		"someone/else#124":  "pull_request closed",
		"another/project#9": "issue open",
		"another/project#7": "issue closed",
		// The account's discussions are a list of its own, not a search,
		// and the one in its own repository is gh_discussion's.
		"another/project#15": "discussion open",
		"another/project#14": "discussion closed",
	}
	got := map[string][]string{}
	for _, p := range points {
		if p.Measurement != "gh_external_contribution" {
			continue
		}
		item := p.Tags["full_name"] + "#" + p.Tags["number"]
		got[item] = append(got[item], p.Tags["kind"]+" "+p.Tags["state"])
		if merged := p.Fields["merged"] == float64(1); merged != (p.Tags["state"] == "merged") {
			t.Errorf("%s is %s with merged=%v", item, p.Tags["state"], p.Fields["merged"])
		}
	}
	for item, state := range want {
		if rows := got[item]; len(rows) != 1 || rows[0] != state {
			t.Errorf("%s was written as %v, want the one row of the search it is in: %s", item, rows, state)
		}
	}
	for item, rows := range got {
		if _, known := want[item]; !known {
			t.Errorf("%s was written as %v, and no search of the fixture holds it", item, rows)
		}
	}
}

// assertDiscussionsSayWhetherTheyTakeAnAnswer: a discussion is tagged with
// whether its category takes an answer at all, which is what lets a panel say
// n/a for an idea rather than "not answered". The fixture's categories did not
// carry the flag until 2.6.2, so every discussion read as one that takes no
// answer, and "Latest discussions" drew n/a beside the question erin had
// answered.
func assertDiscussionsSayWhetherTheyTakeAnAnswer(t *testing.T, points []point) {
	t.Helper()
	want := map[string]string{"Q&A": "true", "Ideas": "false"}
	seen := map[string]bool{}
	for _, p := range points {
		if p.Measurement != "gh_discussion" {
			continue
		}
		category := p.Tags["category"]
		seen[category] = true
		if p.Tags["answerable"] != want[category] {
			t.Errorf("discussion %s in %q is answerable=%q, want %q", p.Tags["number"], category,
				p.Tags["answerable"], want[category])
		}
	}
	for category := range want {
		if !seen[category] {
			t.Errorf("no discussion in %q was written, so whether it takes an answer was not asked", category)
		}
	}
}

// assertActionsPoliciesAreRulesets holds the rulesets family to writing the
// Actions policy the fake serves as a ruleset of target actions beside the
// branch ruleset the repo family writes, and its rule with the events it
// allows: the listing of rulesets refuses that target, so nothing else would.
func assertActionsPoliciesAreRulesets(t *testing.T, points []point) {
	t.Helper()
	targets := map[string]bool{}
	var policy, rule *point
	for i := range points {
		p := &points[i]
		switch {
		case p.Measurement == "gh_ruleset":
			targets[p.Tags["target"]] = true
			if p.Tags["target"] == "actions" {
				policy = p
			}
		case p.Measurement == "gh_ruleset_rule" && p.Tags["rule"] == "restrict_action_events":
			rule = p
		}
	}
	if policy == nil || !targets["branch"] {
		t.Fatalf("gh_ruleset targets written: %v, want the branch ruleset and the Actions policy", targets)
	}
	if policy.Fields["source_type"] != "Repository" || policy.Tags["enforcement"] != "active" {
		t.Errorf("the Actions policy row is %v %v", policy.Tags, policy.Fields)
	}
	if rule == nil {
		t.Fatal("no gh_ruleset_rule of the Actions policy was written")
	}
	if got := rule.Fields["allowed_events"]; got != "pull_request_target workflow_dispatch issues" {
		t.Errorf("allowed_events = %v", got)
	}
}

// noRepository is collect.noneTag as it reaches a sink: what all three tags
// carry on a row that is about no repository at all.
const noRepository = "(none)"

// assertOneShapeNamesEveryRepository holds every point a sweep writes to one
// way of naming a repository: `owner`, a short `repo` and `full_name`, all
// three or none of them.
//
// This is the runtime half of the rule TestNoCollectorSpellsTheRepositoryTagsItself
// keeps at the source. That one proves no collector builds the tags itself;
// this one proves what actually comes out of a sweep, over every family the
// fake answers, which is where a value that is a full name in the wrong column
// would show. Three shapes stood side by side before this: sixty-one
// measurements in this one, twelve with the full name inside `repo` and no
// owner, and one with neither. A filter written against any of them matched
// nothing at all in the others, and a union of two counted every repository
// twice.
//
// The slash is the whole test. A `repo` that carries one is a full name in the
// column that holds short names, which is exactly how the shapes came apart,
// one collector at a time.
//
// What this cannot see, so that nobody goes looking for it here: a collector
// that passes the owner and the name the wrong way round writes a tag set that
// is self consistent and has no slash in `repo`, and no gate over shapes can
// tell that from the truth without knowing which repository the row was about.
// The reading of the constructor is pinned instead, by
// TestANameWithNoOwnerIsTheNameAndNotTheOwner in internal/collect.
func assertOneShapeNamesEveryRepository(t *testing.T, points []point) {
	t.Helper()
	named, namesOne := map[string]bool{}, map[string]bool{}
	sentinels := 0
	for _, p := range points {
		owner, hasOwner := p.Tags["owner"]
		repo, hasRepo := p.Tags["repo"]
		full, hasFull := p.Tags["full_name"]
		if !hasOwner && !hasRepo && !hasFull {
			continue
		}
		named[p.Measurement] = true
		namesOne[p.Measurement] = namesOne[p.Measurement] || repo != noRepository
		if !hasOwner || !hasRepo || !hasFull {
			t.Errorf("%s names a repository with %v: the three tags travel together, "+
				"so a query written against one measurement answers in the rest",
				p.Measurement, p.Tags)
			continue
		}
		if strings.Contains(repo, "/") {
			t.Errorf("%s has repo=%q, which is a full name in the column that holds "+
				"short names. It belongs in full_name; repo is what the dashboards' "+
				"repository variable is built from", p.Measurement, repo)
		}
		// A row about no repository at all is the one case where the three
		// say nothing, and all three have to say it: the three Copilot credit
		// rows of gh_billing_usage are the only ones in the store. Written
		// wider, as "full_name may always be the sentinel", this check let a
		// collector ship a short repo with no owner, which passes the source
		// gate too, because the constructor was called. That is a repository
		// row nobody owns, one of the two shapes this assertion exists to
		// forbid. Measured over a full sweep when the hole was found: 67
		// measurements name a repository and not one carries a sentinel, so
		// the narrow reading costs nothing.
		if full == noRepository {
			sentinels++
			if owner != noRepository || repo != noRepository {
				t.Errorf("%s has full_name=%q beside owner=%q and repo=%q: a row about no "+
					"repository names none of the three, and a row about one names all three",
					p.Measurement, full, owner, repo)
			}
			continue
		}
		if want := owner + "/" + repo; full != want {
			t.Errorf("%s has full_name=%q beside owner=%q and repo=%q", p.Measurement, full, owner, repo)
		}
	}
	// A rule nothing is measured against is not a rule. These are the families
	// that most recently carried the other shape, so a fixture that stopped
	// answering one of them would take this assertion's reach with it.
	//
	// Each has to name a real repository, not merely carry the three tags. The
	// list used to ask only whether they were present, and a collector that
	// dropped the identity altogether, fullNameTags(""), shipped every row as
	// the sentinel trio and passed: self consistent, no slash, three tags
	// there, and a measurement that is definitionally about a repository
	// naming none of them for a year with nothing failing.
	for _, m := range []string{
		"gh_repo", "gh_event", "gh_notification", "gh_star_given",
		"gh_external_contribution", "gh_upstream_repo", "gh_issue_comment", "gh_discussion_comment",
		"gh_package", "gh_pinned_item", "gh_contribution_repo", "gh_billing_usage",
	} {
		switch {
		case !named[m]:
			t.Errorf("no %s point names a repository, so this sweep did not test the shape "+
				"where it last went wrong; measurements seen: %v", m, sortedNames(named))
		case !namesOne[m]:
			t.Errorf("every %s point carries %q for its repository, so the measurement claims "+
				"no repository at all and the shape it would have is untested", m, noRepository)
		}
	}
	// The arm that permits the trio has to be reached by a real row, or a
	// later edit could invert it and nothing here would fail. The row is
	// gh_billing_usage's monthly Copilot credit, which is charged to the
	// account and to no repository, and the fake answers one because the live
	// endpoint does.
	if sentinels == 0 {
		t.Error("no point in this sweep is about no repository at all, so the rule that lets " +
			"all three tags say (none) together is never exercised. The billing fixture's " +
			"credit row, charged to no repository, is what reaches it")
	}
}

// assertStateRecordsTheSweep: the state file remembers when each family last
// ran and when the repository was first seen, which is what makes the next
// sweep an increment.
func assertStateRecordsTheSweep(t *testing.T, st state) {
	t.Helper()
	for _, f := range families {
		if _, ok := st.LastRun[f]; !ok {
			t.Errorf("state has no last_run for %s: %v", f, keys2(st.LastRun))
		}
	}
	if _, ok := st.FirstSaw["octocat/hello-world"]; !ok {
		t.Errorf("state does not remember first sight of the repository: %v", st.FirstSaw)
	}
}

func TestListPrintsTheDiscoveredRepositories(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	cfg := writeConfig(t, dir, gh.URL(), "e2e-token", login, "")
	// Split rather than combined: the log goes to standard error, and this
	// harness runs every family at a minute, which the config package now
	// warns about family by family.
	out, logs, err := runSplit(t, time.Minute, "-config", cfg, "-list")
	if err != nil {
		t.Fatalf("-list failed: %v\n%s\n%s", err, out, logs)
	}
	if got := strings.TrimSpace(out); got != "octocat/hello-world" {
		t.Errorf("-list printed %q, want the one non-fork repository", got)
	}
}

func TestCardOnlyWritesValidSVG(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	cfg := writeConfig(t, dir, gh.URL(), "e2e-token", login, "")
	card := filepath.Join(dir, "card.svg")

	out, err := run(t, 2*time.Minute, "-config", cfg, "-card", card, "-card-only")
	if err != nil {
		t.Fatalf("-card-only failed: %v\n%s", err, out)
	}
	svg, err := os.ReadFile(card)
	if err != nil {
		t.Fatalf("card not written: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(card + ".tmp"); statErr == nil {
		t.Error("the temporary file was left behind")
	}
	// Card only: the file sink must not have been written.
	if _, statErr := os.Stat(filepath.Join(dir, "points.jsonl")); statErr == nil {
		t.Error("-card-only wrote to the file sink")
	}

	dec := xml.NewDecoder(bytes.NewReader(svg))
	var root string
	var elements int
	for {
		tok, tokenErr := dec.Token()
		if tokenErr != nil {
			if errors.Is(tokenErr, io.EOF) {
				break
			}
			t.Fatalf("card is not well-formed XML: %v\n%s", tokenErr, truncate(svg))
		}
		if se, ok := tok.(xml.StartElement); ok {
			elements++
			if root == "" {
				root = se.Name.Local
				if se.Name.Space != "http://www.w3.org/2000/svg" {
					t.Errorf("root namespace = %q", se.Name.Space)
				}
			}
		}
	}
	if root != "svg" {
		t.Errorf("root element = %q, want svg", root)
	}
	if elements < 5 {
		t.Errorf("card has only %d elements", elements)
	}
	if !bytes.Contains(svg, []byte(login)) {
		t.Errorf("card does not name the account:\n%s", truncate(svg))
	}
	// The numbers on the card come from the same points the sinks get.
	if !bytes.Contains(svg, []byte("1,200")) && !bytes.Contains(svg, []byte("1.2k")) && !bytes.Contains(svg, []byte("1200")) {
		t.Errorf("the follower count from the account fixture is not on the card:\n%s", truncate(svg))
	}
}

// TestLiveAPI runs the binary against api.github.com. It is gated so it
// never runs in CI by accident: set GHC_E2E_LIVE=1 and GITHUB_TOKEN, and
// optionally GHC_E2E_USER for an account other than the module's owner.
func TestLiveAPI(t *testing.T) {
	user := requireLiveAPI(t)
	dir := t.TempDir()
	// The default cadences and families: history and job logs stay off, so a
	// live run costs what a normal first sweep costs.
	body := fmt.Sprintf(`github:
  token: ${GITHUB_TOKEN}
  timeout: 60s
targets:
  user: %s
  orgs: [octo-org]
sinks:
  file:
    path: %s
    format: json
state_file: %s
`, user, filepath.Join(dir, "points.jsonl"), filepath.Join(dir, "state.json"))
	cfg := writeConfigFile(t, dir, body)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-config", cfg, "-once")
	// The whole environment, token included, since the config asks for it by
	// name; only the detector's settings are added.
	cmd.Env = append(os.Environ(), raceEnviron()...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	racereport.Check(t, out.String())
	if err != nil {
		t.Fatalf("live run failed: %v\n%s", err, out.String())
	}
	points := readPoints(t, filepath.Join(dir, "points.jsonl"))
	if len(points) < 100 {
		t.Errorf("live run wrote %d points, want at least 100\n%s", len(points), out.String())
	}
}

// requireLiveAPI skips unless the live test is switched on and a token is
// there to run it with, and answers with the account to sweep. The token
// itself stays in the environment: the config asks for it by name.
func requireLiveAPI(t *testing.T) string {
	t.Helper()
	if os.Getenv("GHC_E2E_LIVE") != "1" {
		t.Skip("set GHC_E2E_LIVE=1 to run against the real API")
	}
	if os.Getenv("GITHUB_TOKEN") == "" {
		t.Skip("GITHUB_TOKEN is not set")
	}
	if user := os.Getenv("GHC_E2E_USER"); user != "" {
		return user
	}
	return "jmrplens"
}

func keys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func keys2(m map[string]time.Time) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func truncate(b []byte) string {
	if len(b) > 2000 {
		return string(b[:2000]) + "..."
	}
	return string(b)
}

// cacheContents is the cache file inside its gzip stream: the gob messages
// keep each answer's body as raw bytes, so a value in a body can be looked
// for there as it is.
func cacheContents(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cache file not written: %v", err)
	}
	_, stream, found := bytes.Cut(raw, []byte("\n"))
	if !found {
		t.Fatalf("the cache file %s has no magic line", path)
	}
	z, err := gzip.NewReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("the cache file %s is not gzip after its magic: %v", path, err)
	}
	out, err := io.ReadAll(z)
	if err != nil {
		t.Fatalf("the cache file %s: %v", path, err)
	}
	return out
}

// assertNoSecretLeftGitHub holds the secret scanning alerts to what reaches a
// store: every list request hid the secret, which the fake sends otherwise,
// neither the points file nor the cache file holds it or where the alert was
// found, and both alerts were written, the one in two places counted from
// its locations.
func assertNoSecretLeftGitHub(t *testing.T, points []point, reqs []recorded, file, cache string) {
	t.Helper()
	asked := 0
	for _, r := range reqs {
		if !strings.HasSuffix(r.Path, "/secret-scanning/alerts") {
			continue
		}
		asked++
		if q, err := url.ParseQuery(r.Query); err != nil || q.Get("hide_secret") != "true" {
			t.Errorf("%s?%s asked without hide_secret=true", r.Path, r.Query)
		}
	}
	if asked == 0 {
		t.Error("no secret scanning list was asked")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// The cache file keeps each answer with an ETag as the value it was
	// decoded into, and the Action keeps the file in the repository's
	// Actions cache, so it is held to the same as a store.
	kept := cacheContents(t, cache)
	if !bytes.Contains(kept, []byte("/secret-scanning/alerts?")) {
		t.Error("the cache file keeps no secret scanning list, so it proves nothing about one")
	}
	for _, leak := range []string{fakegh.Secret, ".env.example", "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d", "0d1c2b3a4f5e6d7c8b9a"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Errorf("the points file holds %q, which no store may", leak)
		}
		if bytes.Contains(kept, []byte(leak)) {
			t.Errorf("the cache file holds %q, which no store may", leak)
		}
	}
	alerts := map[string]point{}
	for _, p := range points {
		if p.Measurement == "gh_secret_scanning_alert_item" && p.Tags["full_name"] == "octocat/hello-world" {
			alerts[p.Tags["number"]] = p
		}
	}
	if len(alerts) != 2 {
		t.Fatalf("got %d secret scanning alerts of hello-world, want 2", len(alerts))
	}
	if n, _ := alerts["2"].Fields["locations"].(float64); n != 2 {
		t.Errorf("alert 2 locations = %v, want the two of its list", alerts["2"].Fields["locations"])
	}
	if alerts["1"].Fields["alert_state"] != "resolved" || alerts["1"].Fields["resolution"] != "revoked" {
		t.Errorf("alert 1 = %v", alerts["1"].Fields)
	}
}
