package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

type lokiBody struct {
	Streams []lokiStream `json:"streams"`
}

// lokiKinds is every stream label the sink can emit, one per measurement that
// has an event rendering. Anything else is a gauge in disguise and must not
// reach a log store.
var lokiKinds = map[string]bool{
	"star": true, "star_given": true, "fork": true, "release": true, "package": true,
	"pull_request": true, "review": true, "issue": true, "commit": true,
	"workflow_run": true, "repo_activity": true, "alert": true, "code_scanning": true,
	"event": true, "notification": true, "discussion": true, "webhook": true,
	"job_log": true, "external_contribution": true, "advisory": true, "advisory_reported": true, "advisory_fix": true,
	"deployment": true, "review_thread": true, "ruleset": true, "rule_suite": true,
	"secret_alert": true, "app_installed": true, "tag": true,
}

func decodeLoki(t *testing.T, body []byte) lokiBody {
	t.Helper()
	var out lokiBody
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("the Loki push is not JSON: %v\n%s", err, truncate(body))
	}
	return out
}

// lokiEntryCount is how many log lines the receiver accepted, across every
// push and every stream in it.
func lokiEntryCount(t *testing.T, rec *capture) int {
	t.Helper()
	entries := 0
	for _, r := range rec.Accepted() {
		for _, s := range decodeLoki(t, r.Body).Streams {
			entries += len(s.Values)
		}
	}
	return entries
}

func TestLokiSinkPushesEventsAsLogLines(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	rec := newCapture(t, nil)
	dir := t.TempDir()
	// Ten years of horizon, so the fixtures' own dates decide what is sent
	// rather than the age of the fixtures.
	cfg := writeSinkConfig(t, dir, gh.URL(), `  loki:
    url: `+rec.URL()+`/loki/api/v1/push
    tenant_id: e2e-tenant
    max_age: 87600h
    labels:
      job: ghchronicle-e2e
      env: test`)

	sweepOnce(t, cfg)

	reqs := rec.Accepted()
	if len(reqs) == 0 {
		t.Fatal("nothing reached the Loki push endpoint")
	}
	kinds := map[string]int{}
	for _, r := range reqs {
		assertLokiEnvelope(t, &r)
		for _, s := range decodeLoki(t, r.Body).Streams {
			kinds[s.Stream["kind"]] += len(s.Values)
			assertLokiStream(t, s)
		}
	}

	// A secret scanning alert's line names the kind of credential and never
	// the secret or where it was found.
	for _, r := range reqs {
		for _, leak := range []string{fakegh.Secret, ".env.example", "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d"} {
			if strings.Contains(string(r.Body), leak) {
				t.Errorf("a push to Loki carries %q", leak)
			}
		}
	}
	for _, want := range []string{"workflow_run", "star", "commit", "event", "release", "secret_alert", "tag"} {
		if kinds[want] == 0 {
			t.Errorf("no %s entries were pushed; kinds seen: %v", want, sortedNames(kinds))
		}
	}
	assertReleasesAtPublication(t, reqs)
	assertContributionsAtTheirClose(t, reqs)
}

// assertContributionsAtTheirClose holds the contribution stream to closings.
// The fixtures hold an item for each of the five outbound searches, a pull
// request and an issue still open among them, so both open searches write a
// row with the state open, and with ten years of horizon each would reach Loki
// if it were rendered. Neither may: an item's row in an open search is a
// reading repeated every day, not something that happened. The merge 59 days
// ago is, at the second it happened.
func assertContributionsAtTheirClose(t *testing.T, reqs []capturedRequest) {
	t.Helper()
	mergedAt := strconv.FormatInt(fakegh.DaysAgo(59).Add(10*time.Hour).UnixNano(), 10)
	merged := false
	for _, r := range reqs {
		for _, s := range decodeLoki(t, r.Body).Streams {
			if s.Stream["kind"] != "external_contribution" {
				continue
			}
			for _, v := range s.Values {
				message, pairs, _ := splitLogfmt(v[1])
				if pairs["state"] == "open" {
					t.Errorf("a row of an open search was sent, which is not an event: %s", v[1])
				}
				merged = merged || (pairs["state"] == "merged" && v[0] == mergedAt &&
					message == login+"'s pull request someone/else#118 was merged")
			}
		}
	}
	if !merged {
		t.Errorf("no line says someone/else#118 was merged, stamped %s", mergedAt)
	}
}

// assertReleasesAtPublication holds the release stream to the moments the
// fixtures' releases were published, and to nothing else. The line used to
// come from gh_release, stamped at the sweep, so each repository pass pushed
// every release again at the moment of that pass, and the stream read in
// order said a release had happened every hour.
func assertReleasesAtPublication(t *testing.T, reqs []capturedRequest) {
	t.Helper()
	published := map[int64]string{
		fakegh.DaysAgo(32).Add(9*time.Hour + 30*time.Minute).UnixNano(): "published release v1.2.0 of ",
		fakegh.DaysAgo(10).Add(9*time.Hour + 5*time.Minute).UnixNano():  "published prerelease v1.3.0-rc1 of ",
	}
	seen := map[int64]bool{}
	for _, r := range reqs {
		for _, s := range decodeLoki(t, r.Body).Streams {
			if s.Stream["kind"] != "release" {
				continue
			}
			for _, v := range s.Values {
				at, _ := strconv.ParseInt(v[0], 10, 64)
				sentence, ok := published[at]
				if !ok {
					t.Errorf("a release line is stamped %s, which is no publication in the fixtures: %s",
						time.Unix(0, at).UTC().Format(time.RFC3339Nano), v[1])
					continue
				}
				if !strings.HasPrefix(v[1], sentence) {
					t.Errorf("the line at %s reads %q, want %q", time.Unix(0, at).UTC().Format(time.RFC3339), v[1], sentence)
				}
				seen[at] = true
			}
		}
	}
	if len(seen) != len(published) {
		t.Errorf("the release stream holds %d of the fixtures' %d publications", len(seen), len(published))
	}
}

// assertLokiEnvelope checks what every push carries whatever is in it: where
// it went, how it was encoded, and the tenant the config asked for.
func assertLokiEnvelope(t *testing.T, r *capturedRequest) {
	t.Helper()
	if r.Method != http.MethodPost || r.Path != "/loki/api/v1/push" {
		t.Errorf("%s %s, want POST /loki/api/v1/push", r.Method, r.Path)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if got := r.Header.Get("X-Scope-OrgID"); got != "e2e-tenant" {
		t.Errorf("X-Scope-OrgID = %q, want the configured tenant", got)
	}
}

// assertLokiStream checks one stream's labels and the entries under it.
func assertLokiStream(t *testing.T, s lokiStream) {
	t.Helper()
	kind := s.Stream["kind"]
	if !lokiKinds[kind] {
		t.Errorf("stream label kind = %q, which is not an event rendering: %v", kind, s.Stream)
	}
	if s.Stream["job"] != "ghchronicle-e2e" || s.Stream["env"] != "test" {
		t.Errorf("the configured labels did not reach the stream: %v", s.Stream)
	}
	if len(s.Values) == 0 {
		t.Errorf("stream %q carries no entry", kind)
	}
	// Loki rejects a stream whose entries are not in ascending order.
	var previous int64
	for _, v := range s.Values {
		at, err := strconv.ParseInt(v[0], 10, 64)
		if err != nil {
			t.Fatalf("stream %q: entry timestamp %q does not parse: %v", kind, v[0], err)
		}
		if at < previous {
			t.Errorf("stream %q is not in ascending time order: %d after %d", kind, at, previous)
		}
		previous = at
		assertLokiEntry(t, kind, v[1])
	}
}

// assertLokiEntry checks one rendered entry: a sentence, then the structure
// after it.
func assertLokiEntry(t *testing.T, kind, entry string) {
	t.Helper()
	message, pairs, n := splitLogfmt(entry)
	if n < 2 {
		t.Errorf("stream %q: entry carries %d logfmt pairs: %s", kind, n, entry)
	}
	// The job log's line is the message, by design; every other rendering is a
	// sentence with the structure after it.
	if kind != "job_log" && strings.TrimSpace(message) == "" {
		t.Errorf("stream %q: entry has no sentence before its pairs: %s", kind, entry)
	}
	if kind == "workflow_run" && pairs["full_name"] != "octocat/hello-world" {
		t.Errorf("workflow_run entry lost its tags: %s", entry)
	}
	// A gauge-only field would mean a measurement with no event rendering had
	// been let through.
	if _, ok := pairs["has_code_of_conduct"]; ok {
		t.Errorf("a repository health gauge was pushed as a log line: %s", entry)
	}
}

// TestLokiDropsWhatItWouldBeRefusedFor pins the documented horizon: an entry
// too far behind is left out and counted, at debug level, rather than costing
// the whole push. It is a *sink.DroppedError, which the runner does not treat as a
// failure.
func TestLokiDropsWhatItWouldBeRefusedFor(t *testing.T) {
	t.Parallel()
	gh := fakegh.New(t, "testdata", releasedJustNowOverlay(t))
	rec := newCapture(t, nil)
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), `  loki:
    url: `+rec.URL()+`/loki/api/v1/push
    max_age: 1h`)

	out := sweepOnce(t, cfg)

	if !strings.Contains(out, "sink dropped old entries") || !strings.Contains(out, "sink=loki") {
		t.Errorf("the horizon dropped nothing, or said nothing about it:\n%s", out)
	}
	if strings.Contains(out, "sink write failed") {
		t.Errorf("a drop was reported as a failure:\n%s", out)
	}
	// What is inside the horizon still goes, and the overlay's release is the
	// entry inside it. The base fixtures have none: what went here before was
	// gh_release, stamped at the sweep and so inside any horizon, which is the
	// line a release stopped being rendered as.
	if lokiEntryCount(t, rec) == 0 {
		t.Errorf("the horizon dropped everything, including the entries inside it")
	}
	sent := false
	for _, r := range rec.Accepted() {
		for _, s := range decodeLoki(t, r.Body).Streams {
			for _, v := range s.Values {
				sent = sent || strings.HasPrefix(v[1], "published release v1.4.0 of octocat/hello-world ")
			}
		}
	}
	if !sent {
		t.Errorf("the release published a moment ago is not among the entries sent")
	}
}

// releasedJustNowOverlay is the base release list with one more release,
// published at the fake's own present.
func releasedJustNowOverlay(t *testing.T) string {
	t.Helper()
	return releasesOverlay(t, map[string]any{
		"id": 3, "tag_name": "v1.4.0", "name": "v1.4.0", "draft": false, "prerelease": false,
		"html_url":   "https://github.com/octocat/hello-world/releases/tag/v1.4.0",
		"created_at": "@NOW@", "published_at": "@NOW@", "assets": []any{},
	})
}

// releasesOverlay is the base release list with the given releases added, in
// a directory of its own for fakegh to serve over the base fixtures.
func releasesOverlay(t *testing.T, extra ...map[string]any) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "releases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var releases []map[string]any
	if err = json.Unmarshal(raw, &releases); err != nil {
		t.Fatalf("releases.json: %v", err)
	}
	body, err := json.Marshal(append(releases, extra...))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "releases.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestLokiSendsAReleaseTheLastPassCouldNotHaveSeen is the test issue #80 asked
// for, through the binary and the configuration it reads. The release line is
// dated at the publication, and the first repo pass to see a release is the
// one after it, so at the default hour of both repo and max_age a release
// published just after a pass read its repository was more than an hour old
// when the next pass wrote, and the sink's wall clock left it out for good.
// The release stream looks back a repo cadence plus max_age instead: one
// published a cadence minus a minute before the pass arrives, one published
// just after the previous pass read the repository of a pass that runs a
// quarter of an hour late arrives too, and one past the lookback, which an
// earlier pass would have sent, does not.
//
// The dates are the real clock rather than the fake's, because the horizon is
// the sink's own wall clock and not the sweep's.
func TestLokiSendsAReleaseTheLastPassCouldNotHaveSeen(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	published := func(id int, tag string, ago time.Duration) map[string]any {
		at := now.Add(-ago).Format(time.RFC3339)
		return map[string]any{
			"id": id, "tag_name": tag, "name": tag, "draft": false, "prerelease": false,
			"html_url":   "https://github.com/octocat/hello-world/releases/tag/" + tag,
			"created_at": at, "published_at": at, "assets": []any{},
		}
	}
	gh := fakegh.New(t, "testdata", releasesOverlay(t,
		published(3, "v1.4.0", 59*time.Minute),
		published(4, "v1.4.1", 75*time.Minute),
		published(5, "v1.3.9", 2*time.Hour+10*time.Minute),
	))
	rec := newCapture(t, nil)
	dir := t.TempDir()
	// Every family runs at a minute here; repo goes back to its own hour, and
	// max_age is left to its default, which is the configuration that lost
	// these lines.
	sweepOnce(t, writeSinkConfigAt(t, dir, gh.URL(), `  loki:
    url: `+rec.URL()+`/loki/api/v1/push`, map[string]string{"repo": "1h"}))

	sent := map[string]bool{}
	for _, r := range rec.Accepted() {
		for _, s := range decodeLoki(t, r.Body).Streams {
			if s.Stream["kind"] != "release" {
				continue
			}
			for _, v := range s.Values {
				if f := strings.Fields(v[1]); len(f) > 2 {
					sent[f[2]] = true
				}
			}
		}
	}
	for tag, want := range map[string]bool{"v1.4.0": true, "v1.4.1": true, "v1.3.9": false} {
		if sent[tag] != want {
			t.Errorf("release %s sent = %v, want %v; the release stream carried %v", tag, sent[tag], want, sent)
		}
	}
}

// TestLokiSendsAContributionTheLastPassCouldNotHaveSeen is the release test
// above for the contribution stream, through the binary and the configuration
// it reads. A contribution's line is dated when the item closed, and the first
// outbound pass to see it is the one after, so at the default hour of both
// `outbound` and max_age an item merged just after a pass read the searches
// was more than an hour old when the next pass wrote, and the sink's wall
// clock left it out for good. The stream looks back an outbound cadence plus
// max_age instead: an item merged an hour and a half ago arrives, and one
// merged past the lookback, which an earlier pass would have sent, does not.
// An item still open sends nothing whenever its row is stamped.
func TestLokiSendsAContributionTheLastPassCouldNotHaveSeen(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	item := func(number int, created time.Time, closed *time.Time) map[string]any {
		node := map[string]any{
			"number": number, "title": "Item " + strconv.Itoa(number),
			"url":       "https://github.com/someone/else/pull/" + strconv.Itoa(number),
			"createdAt": created.Format(time.RFC3339), "updatedAt": created.Format(time.RFC3339),
			"closedAt": nil, "additions": 3, "deletions": 1, "changedFiles": 1,
			"comments": map[string]any{"totalCount": 0},
			"repository": map[string]any{
				"nameWithOwner": "someone/else", "stargazerCount": 5152, "forkCount": 555,
				"isPrivate": false, "url": "https://github.com/someone/else",
				"primaryLanguage": map[string]any{"name": "Go"},
			},
		}
		if closed != nil {
			at := closed.Format(time.RFC3339)
			node["updatedAt"], node["closedAt"], node["mergedAt"] = at, at, at
		}
		return node
	}
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	gh := fakegh.New(t, "testdata", contributionsOverlay(t,
		item(301, now.Add(-72*time.Hour), ago(90*time.Minute)),
		item(302, now.Add(-72*time.Hour), ago(2*time.Hour+10*time.Minute)),
		item(303, now.Add(-72*time.Hour), nil),
	))
	rec := newCapture(t, nil)
	dir := t.TempDir()
	// Every family runs at a minute here; outbound goes back to its own hour,
	// and max_age is left to its default, which is the configuration that
	// lost these lines.
	sweepOnce(t, writeSinkConfigAt(t, dir, gh.URL(), `  loki:
    url: `+rec.URL()+`/loki/api/v1/push`, map[string]string{"outbound": "1h"}))

	merged := map[string]bool{}
	for _, r := range rec.Accepted() {
		for _, s := range decodeLoki(t, r.Body).Streams {
			if s.Stream["kind"] != "external_contribution" {
				continue
			}
			for _, v := range s.Values {
				_, pairs, _ := splitLogfmt(v[1])
				switch pairs["state"] {
				case "open":
					t.Errorf("a row of an open search was sent, which is not an event: %s", v[1])
				case "merged":
					merged[pairs["number"]] = true
				}
			}
		}
	}
	for number, want := range map[string]bool{"301": true, "302": false} {
		if merged[number] != want {
			t.Errorf("someone/else#%s merged sent = %v, want %v; the merged lines were of %v", number, merged[number], want, merged)
		}
	}
}

// contributionsOverlay is a directory holding one page of outbound search
// results made of these items, of which the fake serves each of the five
// searches those of its kind and state.
func contributionsOverlay(t *testing.T, nodes ...map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"data": map[string]any{"search": map[string]any{
		"issueCount": len(nodes),
		"pageInfo":   map[string]any{"hasNextPage": false, "endCursor": "Y3Vyc29yOjM="},
		"nodes":      nodes,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "graphql_search_issues.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}
