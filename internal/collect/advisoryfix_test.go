package collect

import (
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// fixAdvisory is one advisory in other/repo that octocat reported, in the
// given state, naming fork as its temporary private fork unless fork is "".
func fixAdvisory(state, fork string) string {
	forkJSON := "null"
	if fork != "" {
		forkJSON = `{"full_name": "` + fork + `"}`
	}
	published := "null"
	if state == "published" {
		published = `"2026-09-07T10:00:00Z"`
	}
	return `[{
	  "ghsa_id": "GHSA-fixx-aaaa-0001",
	  "html_url": "https://github.com/other/repo/security/advisories/GHSA-fixx-aaaa-0001",
	  "summary": "Path traversal in the loader", "severity": "high", "state": "` + state + `",
	  "author": {"login": "octocat"},
	  "created_at": "2026-09-01T00:00:00Z", "updated_at": "2026-09-07T10:00:00Z",
	  "published_at": ` + published + `, "closed_at": null, "withdrawn_at": null,
	  "submission": {"accepted": true}, "vulnerabilities": [],
	  "cvss_severities": {"cvss_v3": {"score": null}, "cvss_v4": {"score": null}},
	  "cwe_ids": [], "credits_detailed": [], "collaborating_users": [{"login": "octocat"}],
	  "comments": 0, "private_fork": ` + forkJSON + `
	}]`
}

// forkPulls is a fork's pull request list: octocat's open fix, octocat's
// merged one and a maintainer's.
const forkPulls = `[
  {"number": 3, "title": "Reject dot-dot segments", "state": "open", "user": {"login": "OctoCat"},
   "created_at": "2026-09-05T12:00:00Z", "closed_at": null, "merged_at": null,
   "head": {"sha": "aaa333"}, "base": {"ref": "main"}},
  {"number": 2, "title": "Backport to 1.x", "state": "closed", "user": {"login": "octocat"},
   "created_at": "2026-09-04T12:00:00Z", "closed_at": "2026-09-06T12:00:00Z", "merged_at": "2026-09-06T12:00:00Z",
   "head": {"sha": "aaa222"}, "base": {"ref": "release-1.x"}},
  {"number": 1, "title": "Maintainer's own", "state": "open", "user": {"login": "maintainer"},
   "created_at": "2026-09-03T12:00:00Z", "closed_at": null, "merged_at": null,
   "head": {"sha": "aaa111"}, "base": {"ref": "main"}}
]`

// fixServer answers other/repo's advisory list with body and nothing else
// the collector's sources would add.
func fixServer(t *testing.T, body string) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.handle("/notifications", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	f.handle("/advisories", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_, _ = w.Write([]byte(`{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[]},` +
			`"viewer":{"repositoriesContributedTo":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
	})
	f.handle("/repos/other/repo/security-advisories", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
	return f
}

func fixesOf(points []sink.Point) map[string]sink.Point {
	out := map[string]sink.Point{}
	for _, p := range points {
		if p.Measurement == "gh_advisory_fix" {
			out[p.Tags["number"]] = p
		}
	}
	return out
}

// forkRun reads other/repo's one advisory, in triage, whose fork lists
// forkPulls.
func forkRun(t *testing.T, details bool) ReportedRun {
	t.Helper()
	f := fixServer(t, fixAdvisory("triage", "other/repo-ghsa-fixx-aaaa-0001"))
	f.handle("/repos/other/repo-ghsa-fixx-aaaa-0001/pulls", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(forkPulls))
	})
	r := reportedOf()
	r.Known, r.Details = []string{"other/repo"}, details
	return runReported(t, f, r)
}

func TestReportedReadsTheAccountsFixesInThePrivateFork(t *testing.T) {
	t.Parallel()
	run := forkRun(t, false)
	fixes := fixesOf(run.Points)
	if len(fixes) != 2 || fixes["1"].Measurement != "" {
		t.Fatalf("fixes %v, want octocat's 2 and 3 and not the maintainer's 1", slices.Sorted(maps.Keys(fixes)))
	}
	open := fixes["3"]
	day := testNow.UTC().Truncate(24 * time.Hour)
	if !open.Time.Equal(day) || open.Fields["fix_state"] != "open" || open.Fields["merged"] != 0 {
		t.Errorf("open fix %v at %v, want a daily snapshot at %v", open.Fields, open.Time, day)
	}
	if got, want := open.Fields["seconds_open"], int(day.Sub(time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)).Seconds()); got != want {
		t.Errorf("seconds_open = %v, want %d", got, want)
	}
	if _, ok := open.Fields["read_from"]; ok {
		t.Errorf("an open fix says where it was settled: %v", open.Fields)
	}
	want := map[string]string{
		"full_name": "other/repo", "owner": "other", "repo": "repo",
		"ghsa": "GHSA-fixx-aaaa-0001", "number": "3", "user": "octocat",
	}
	if !maps.Equal(open.Tags, want) {
		t.Errorf("tags %v, want %v", open.Tags, want)
	}
	if open.Fields["url"] != "https://github.com/other/repo/security/advisories/GHSA-fixx-aaaa-0001" {
		t.Errorf("url = %v, want the advisory's page, which outlives the fork", open.Fields["url"])
	}
	// The title names the flaw, and the advisory is still in triage.
	if open.Fields["title"] != withheldSummary {
		t.Errorf("title = %v under embargo, want %q", open.Fields["title"], withheldSummary)
	}
}

func TestReportedReadsAMergeFromTheFork(t *testing.T) {
	t.Parallel()
	run := forkRun(t, false)
	merged := fixesOf(run.Points)["2"]
	mergedAt := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	if !merged.Time.Equal(mergedAt) || merged.Fields["fix_state"] != "merged" || merged.Fields["merged"] != 1 ||
		merged.Fields["seconds_to_merge"] != 2*86400 || merged.Fields["read_from"] != "fork" {
		t.Errorf("merged fix %v at %v, want merged at %v after two days, read from the fork", merged.Fields, merged.Time, mergedAt)
	}
	if len(run.Pending) != 1 || run.Pending[0].Number != 3 || run.Pending[0].Head != "aaa333" ||
		run.Pending[0].Base != "main" || run.Pending[0].Title != "Reject dot-dot segments" {
		t.Errorf("pending %+v, want the open fix with its head, base and title", run.Pending)
	}
	if !slices.Equal(run.Settled, []string{"GHSA-FIXX-AAAA-0001#2"}) {
		t.Errorf("settled %v, want the merged fix", run.Settled)
	}
}

func TestReportedNamesAFixOnlyWhenDetailsAreAsked(t *testing.T) {
	t.Parallel()
	run := forkRun(t, true)
	if got := fixesOf(run.Points)["3"].Fields["title"]; got != "Reject dot-dot segments" {
		t.Errorf("title = %v with unpublished_details on, want the pull request's", got)
	}
}

// pendingFix is octocat's fix 3 as the state file keeps it.
func pendingFix() PendingFix {
	return PendingFix{
		Repository: "other/repo", GHSA: "GHSA-fixx-aaaa-0001", Number: 3,
		Head: "aaa333", Base: "main", Opened: time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC),
		Title: "Reject dot-dot segments", Seen: time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC),
	}
}

func TestReportedSettlesAFixUpstreamOnceTheForkIsGone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		answer    func(w http.ResponseWriter)
		state     string
		merged    int
		wantError bool
	}{
		{"the head in the base branch is the merge", func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"status":"behind","ahead_by":0,"behind_by":4}`))
		}, "merged", 1, false},
		{"the base branch at the head itself is the merge", func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"status":"identical"}`))
		}, "merged", 1, false},
		{"a head upstream never received ended unmerged", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}, "unknown", 0, false},
		{"a head on a branch beside the base did not reach it", func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"status":"diverged"}`))
		}, "unknown", 0, false},
		{"a failure decides nothing", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"No commit found"}`))
		}, "", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := fixServer(t, fixAdvisory("published", ""))
			f.handle("/repos/other/repo/compare/main...aaa333", func(w http.ResponseWriter, _ *http.Request) { tc.answer(w) })
			r := reportedOf()
			r.Known, r.Pending = []string{"other/repo"}, []PendingFix{pendingFix()}
			run, err := r.Collect(ctx(t), f.Client, testNow)
			if tc.wantError {
				if err == nil || len(run.Settled) != 0 || len(fixesOf(run.Points)) != 0 {
					t.Fatalf("err %v, settled %v, rows %d: a failed answer must keep the fix pending and write nothing",
						err, run.Settled, len(fixesOf(run.Points)))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkPoints(t, run.Points)
			checkSettledUpstream(t, run, tc.state, tc.merged)
		})
	}
}

// checkSettledUpstream holds a fix settled upstream to what that settling can
// know: its state, the advisory's end as its date, no moment of the merge, and
// the title the state file kept, the advisory being published.
func checkSettledUpstream(t *testing.T, run ReportedRun, state string, merged int) {
	t.Helper()
	p := fixesOf(run.Points)["3"]
	published := time.Date(2026, 9, 7, 10, 0, 0, 0, time.UTC)
	if p.Fields["fix_state"] != state || p.Fields["merged"] != merged || p.Fields["read_from"] != "upstream" {
		t.Errorf("fields %v, want %s read from upstream", p.Fields, state)
	}
	if !p.Time.Equal(published) {
		t.Errorf("dated %v, want the publication that deleted the fork, %v", p.Time, published)
	}
	if _, ok := p.Fields["seconds_to_merge"]; ok {
		t.Errorf("seconds_to_merge written with no moment of the merge known: %v", p.Fields)
	}
	if p.Fields["title"] != "Reject dot-dot segments" {
		t.Errorf("title = %v, want the one the state file kept, the advisory being published", p.Fields["title"])
	}
	if !slices.Equal(run.Settled, []string{"GHSA-FIXX-AAAA-0001#3"}) {
		t.Errorf("settled %v, want the fix forgotten once decided", run.Settled)
	}
}

func TestReportedAsksUpstreamWhenTheNamedForkAnswers404(t *testing.T) {
	t.Parallel()
	// Publication deletes the fork, and the advisory's own answer may still
	// name it.
	f := fixServer(t, fixAdvisory("triage", "other/repo-ghsa-fixx-aaaa-0001"))
	f.handle("/repos/other/repo/compare/main...aaa333", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"behind"}`))
	})
	r := reportedOf()
	r.Known, r.Pending = []string{"other/repo"}, []PendingFix{pendingFix()}
	run := runReported(t, f, r)
	p := fixesOf(run.Points)["3"]
	if want := pendingFix().Seen.Add(time.Second); p.Fields["fix_state"] != "merged" || !p.Time.Equal(want) {
		t.Errorf("fix %v at %v, want merged, dated a second after it was last seen open (%v) for an advisory not yet ended",
			p.Fields, p.Time, want)
	}
}

func TestReportedAsksUpstreamForAFixTheForkNoLongerLists(t *testing.T) {
	t.Parallel()
	// The fork still answers, and lists only the maintainer's pull request:
	// octocat's, on record as open, went the way a deleted fork's do.
	f := fixServer(t, fixAdvisory("triage", "other/repo-ghsa-fixx-aaaa-0001"))
	f.handle("/repos/other/repo-ghsa-fixx-aaaa-0001/pulls", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"number": 1, "title": "Maintainer's own", "state": "open", "user": {"login": "maintainer"},
		  "created_at": "2026-09-03T12:00:00Z", "head": {"sha": "aaa111"}, "base": {"ref": "main"}}]`))
	})
	f.handle("/repos/other/repo/compare/main...aaa333", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"behind"}`))
	})
	r := reportedOf()
	r.Known, r.Pending = []string{"other/repo"}, []PendingFix{pendingFix()}
	run := runReported(t, f, r)
	if p := fixesOf(run.Points)["3"]; p.Fields["fix_state"] != "merged" || p.Fields["read_from"] != "upstream" {
		t.Errorf("fix %v, want merged as upstream says", p.Fields)
	}
	if !slices.Equal(run.Settled, []string{"GHSA-FIXX-AAAA-0001#3"}) || len(run.Pending) != 0 {
		t.Errorf("settled %v, pending %v, want the fix settled", run.Settled, run.Pending)
	}
}

func TestAFixSettledUpstreamIsNewerThanItsLastOpenRow(t *testing.T) {
	t.Parallel()
	// Published on the 7th at 10:00, and a pass on the 8th still saw the fix
	// open in the fork, writing an open row at the 8th's midnight: the
	// settled row must come after it, or the panel's newest row says open.
	f := fixServer(t, fixAdvisory("published", ""))
	f.handle("/repos/other/repo/compare/main...aaa333", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"behind"}`))
	})
	seen := pendingFix()
	seen.Seen = time.Date(2026, 9, 8, 0, 20, 0, 0, time.UTC)
	r := reportedOf()
	r.Known, r.Pending = []string{"other/repo"}, []PendingFix{seen}
	run := runReported(t, f, r)
	p := fixesOf(run.Points)["3"]
	if want := seen.Seen.Add(time.Second); !p.Time.Equal(want) {
		t.Errorf("dated %v, want a second after the pass that last saw it open, %v", p.Time, want)
	}
}

func TestReportedLeavesAnotherAdvisorysFixAlone(t *testing.T) {
	t.Parallel()
	f := fixServer(t, fixAdvisory("published", ""))
	other := pendingFix()
	other.GHSA = "GHSA-else-aaaa-0009"
	r := reportedOf()
	r.Known, r.Pending = []string{"other/repo"}, []PendingFix{other}
	run := runReported(t, f, r)
	if len(fixesOf(run.Points)) != 0 || len(run.Settled) != 0 || len(f.calls("/repos/other/repo/compare/main...aaa333")) != 0 {
		t.Errorf("a fix of an advisory this run did not read was asked about or settled: %v", run.Settled)
	}
}
