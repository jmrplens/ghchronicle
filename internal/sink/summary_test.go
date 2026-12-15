package sink

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSummarizeCountsAndAverages(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	points := []Point{
		{
			Measurement: "gh_pull_request", Tags: map[string]string{"repo": "a", "state": "MERGED", "author": "x"},
			Fields: map[string]any{"seconds_to_merge": 100}, Time: base,
		},
		{
			Measurement: "gh_pull_request", Tags: map[string]string{"repo": "a", "state": "MERGED", "author": "y"},
			Fields: map[string]any{"seconds_to_merge": 300}, Time: base.Add(time.Hour),
		},
	}
	out := Summarize(points)
	if len(out) != 1 {
		t.Fatalf("two pull requests of one repository and state must reduce to one series, got %d", len(out))
	}
	p := out[0]
	if p.Measurement != "gh_pull_requests" {
		t.Errorf("counting pull requests is a different metric: got %s", p.Measurement)
	}
	if _, ok := p.Tags["author"]; ok {
		t.Error("author is not in the keep list and would multiply the series")
	}
	if p.Fields["count"] != 2 {
		t.Errorf("count = %v, want 2", p.Fields["count"])
	}
	if p.Fields["seconds_to_merge_mean"] != 200.0 {
		t.Errorf("mean = %v, want 200", p.Fields["seconds_to_merge_mean"])
	}
}

// TestAMeanIsOverTheItemsThatCarriedTheField pins the divisor of every mean the
// count reduction publishes.
//
// A collector leaves a field out when it has no honest value for it, and every
// case here is a series in which some items did. Divided by the count, those
// items weighed in as zeros: 2.5.0 stopped writing `steps` on a job GitHub no
// longer serves steps for, so that the mean would not fall, and the exporter
// pulled it down all the same.
func TestAMeanIsOverTheItemsThatCarriedTheField(t *testing.T) {
	at := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		measurement string
		reduced     string
		tags        map[string]string
		// items is the fields of each point, all of which land in one series.
		items []map[string]any
		// want is every mean the series must publish, and absent the means
		// it must not.
		want   map[string]float64
		absent []string
	}{
		{
			// A job old enough to have lost its step list, and one GitHub
			// gave no start time, beside two that have both.
			name:        "workflow jobs",
			measurement: "gh_workflow_job",
			reduced:     "gh_workflow_jobs",
			tags:        map[string]string{"repo": "a", "job_name": "build", "conclusion": "success"},
			items: []map[string]any{
				{"duration_seconds": 100, "success": true, "steps": 4, "queued_seconds": 10},
				{"duration_seconds": 100, "success": true, "steps": 6, "queued_seconds": 30},
				{"duration_seconds": 100, "success": true, "queued_seconds": 20},
				{"duration_seconds": 100, "success": true},
			},
			want: map[string]float64{
				"duration_seconds_mean": 100, "success_mean": 1, "steps_mean": 5, "queued_seconds_mean": 20,
			},
		},
		{
			// A first attempt carries its queue time and a re-run does not,
			// because a re-run's created_at is the first attempt's.
			name:        "workflow runs",
			measurement: "gh_workflow_run",
			reduced:     "gh_workflow_runs",
			tags:        map[string]string{"repo": "a", "workflow": ".github/workflows/ci.yml", "conclusion": "success"},
			items: []map[string]any{
				{"duration_seconds": 60, "queued_seconds": 4},
				{"duration_seconds": 120},
			},
			want: map[string]float64{"duration_seconds_mean": 90, "queued_seconds_mean": 4},
		},
		{
			// ACTIVE and INACTIVE are one outcome, and each writes the other
			// duration: a deployment still live has no seconds_live yet.
			name:        "deployments",
			measurement: "gh_deployment",
			reduced:     "gh_deployments",
			tags:        map[string]string{"repo": "a", "environment": "production"},
			items: []map[string]any{
				{"deployments": 1, "outcome": "success", "seconds_to_status": 110},
				{"deployments": 1, "outcome": "success", "seconds_live": 8041},
			},
			want:   map[string]float64{"seconds_to_status_mean": 110, "seconds_live_mean": 8041},
			absent: []string{"deployments_mean"},
		},
		{
			// GitHub has no v3 vector for an advisory published with v4 only,
			// and a score it does not have is left out rather than written 0.
			name:        "dependabot alerts",
			measurement: "gh_dependabot_alert_item",
			reduced:     "gh_dependabot_alerts",
			tags:        map[string]string{"repo": "a"},
			items: []map[string]any{
				{"alerts": 1, "alert_state": "fixed", "cvss": 7.5, "seconds_to_resolve": 100},
				{"alerts": 1, "alert_state": "fixed", "cvss_v4": 8.7, "seconds_to_resolve": 300},
			},
			want: map[string]float64{"cvss_mean": 7.5, "cvss_v4_mean": 8.7, "seconds_to_resolve_mean": 200},
		},
		{
			// Nobody but a bot reviewed the second pull request, so it has a
			// first review and no first human one.
			name:        "pull requests",
			measurement: "gh_pull_request",
			reduced:     "gh_pull_requests",
			tags:        map[string]string{"repo": "a", "state": "OPEN"},
			items: []map[string]any{
				{"churn": 10, "seconds_to_first_review": 5, "seconds_to_first_human_review": 7200},
				{"churn": 30, "seconds_to_first_review": 7},
			},
			want: map[string]float64{
				"churn_mean": 20, "seconds_to_first_review_mean": 6, "seconds_to_first_human_review_mean": 7200,
			},
		},
		{
			// A hidden tier leaves the amount unknown, not zero.
			name:        "sponsorships",
			measurement: "gh_sponsorship",
			reduced:     "gh_sponsorships",
			tags:        map[string]string{"user": "u", "direction": "sponsor"},
			items: []map[string]any{
				{"sponsorship": 1, "active": true, "one_time": false, "amount_cents": 500},
				{"sponsorship": 1, "active": false, "one_time": false},
			},
			want:   map[string]float64{"amount_cents_mean": 500, "active_mean": 0.5, "one_time_mean": 0},
			absent: []string{"sponsorship_mean"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			points := make([]Point, 0, len(c.items))
			for i, fields := range c.items {
				tags := maps.Clone(c.tags)
				tags["item"] = strconv.Itoa(i)
				points = append(points, Point{
					Measurement: c.measurement, Tags: tags, Fields: fields,
					Time: at.Add(time.Duration(i) * time.Minute),
				})
			}
			out := Summarize(points)
			if len(out) != 1 || out[0].Measurement != c.reduced {
				t.Fatalf("%d items of one series reduce to one %s, got %+v", len(c.items), c.reduced, out)
			}
			if out[0].Fields["count"] != len(c.items) {
				t.Errorf("count = %v, want %d: every item is counted whatever it carries",
					out[0].Fields["count"], len(c.items))
			}
			for _, f := range slices.Sorted(maps.Keys(c.want)) {
				if got := out[0].Fields[f]; got != c.want[f] {
					t.Errorf("%s = %v, want %v", f, got, c.want[f])
				}
			}
			for _, f := range c.absent {
				if got, published := out[0].Fields[f]; published {
					t.Errorf("%s = %v is published, and must not be", f, got)
				}
			}
		})
	}
}

// TestAFieldWhoseAbsenceSaysNoIsAveragedOverEveryItem pins the exception: a
// field a collector writes only when the answer is yes is a share over every
// item, and averaged over the items that carried it, it would read 1 wherever
// anything said yes. The dashboards show these three as shares.
func TestAFieldWhoseAbsenceSaysNoIsAveragedOverEveryItem(t *testing.T) {
	at := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		measurement string
		reduced     string
		tags        map[string]string
		items       []map[string]any
		want        map[string]float64
	}{
		{
			// One of four merged. seconds_to_merge beside it is a duration
			// of the merged ones only, and stays one.
			"gh_external_contribution", "gh_external_contributions",
			map[string]string{"user": "u", "owner": "o", "repo": "r", "full_name": "o/r"},
			[]map[string]any{
				{"contributions": 1, "comments": 2, "merged": 1, "seconds_to_merge": 3600},
				{"contributions": 1, "comments": 0},
				{"contributions": 1, "comments": 4},
				{"contributions": 1, "comments": 2},
			},
			map[string]float64{"merged_mean": 0.25, "seconds_to_merge_mean": 3600, "comments_mean": 2},
		},
		{
			// A fork with no push date was never pushed to, so it did not
			// advance; how long after the fork a push came is known only
			// for the forks that have one.
			"gh_fork", "gh_forks_seen",
			map[string]string{"repo": "a"},
			[]map[string]any{
				{"forks": 1, "stars": 0, "advanced": true, "seconds_to_push": 600},
				{"forks": 1, "stars": 0, "advanced": false, "seconds_to_push": -200},
				{"forks": 1, "stars": 0},
				{"forks": 1, "stars": 0},
			},
			map[string]float64{"advanced_mean": 0.25, "seconds_to_push_mean": 200},
		},
		{
			// A run lists its pull requests only when it has any.
			"gh_workflow_run", "gh_workflow_runs",
			map[string]string{"repo": "a", "workflow": ".github/workflows/ci.yml", "conclusion": "success"},
			[]map[string]any{
				{"duration_seconds": 60, "pull_requests": 1, "pull_request": 7},
				{"duration_seconds": 60},
			},
			map[string]float64{"pull_requests_mean": 0.5, "duration_seconds_mean": 60},
		},
	}

	for _, c := range cases {
		t.Run(c.measurement, func(t *testing.T) {
			points := make([]Point, 0, len(c.items))
			for i, fields := range c.items {
				tags := maps.Clone(c.tags)
				tags["item"] = strconv.Itoa(i)
				points = append(points, Point{
					Measurement: c.measurement, Tags: tags, Fields: fields,
					Time: at.Add(time.Duration(i) * time.Minute),
				})
			}
			out := Summarize(points)
			if len(out) != 1 || out[0].Measurement != c.reduced {
				t.Fatalf("%d items of one series reduce to one %s, got %+v", len(c.items), c.reduced, out)
			}
			for _, f := range slices.Sorted(maps.Keys(c.want)) {
				if got := out[0].Fields[f]; got != c.want[f] {
					t.Errorf("%s = %v, want %v", f, got, c.want[f])
				}
			}
		})
	}
}

// TestEveryFieldWhoseAbsenceSaysNoIsStillWritten holds absentIsZero to the
// collectors. A field renamed in internal/collect would leave its entry here
// naming nothing, and the new name would quietly be averaged over the items
// that carried it, which for a marker written only on yes is 1 for ever.
func TestEveryFieldWhoseAbsenceSaysNoIsStillWritten(t *testing.T) {
	written := map[string]bool{}
	for _, f := range fieldNamesInCollectors(t) {
		written[f.name] = true
	}
	for _, m := range slices.Sorted(maps.Keys(promRules)) {
		r := promRules[m]
		for _, f := range r.absentIsZero {
			if r.mode != count {
				t.Errorf("%s lists %q in absentIsZero, which only a count reduction reads", m, f)
			}
			if notAveraged[f] {
				t.Errorf("%s lists %q in absentIsZero, and notAveraged publishes no mean of it at all", m, f)
			}
			if !written[f] {
				t.Errorf("%s lists %q in absentIsZero, and no collector writes a field of that name", m, f)
			}
		}
	}
}

func TestSummarizeKeepsTheNewestSnapshot(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	tags := map[string]string{"repo": "a", "owner": "o"}
	out := Summarize([]Point{
		{Measurement: "gh_repo", Tags: tags, Fields: map[string]any{"stars": 5}, Time: base},
		{Measurement: "gh_repo", Tags: tags, Fields: map[string]any{"stars": 9}, Time: base.Add(time.Hour)},
	})
	if len(out) != 1 || out[0].Fields["stars"] != 9 {
		t.Fatalf("a snapshot must keep the newest value, got %+v", out)
	}
}

// TestAPointReadTwiceIsOneRow holds every rule kind to what the row stores
// keep: one row per measurement, tag set and time, holding the later point's
// value of a field both carry. The billing collector reads two months, and
// a report that answers both with the same rows hands the sinks each row
// twice; InfluxDB, PostgreSQL, Graphite and Elasticsearch each kept one and
// the exporter added up two, so the Prometheus Spend panel read exactly double
// the other four. A count read the same pull request as two items and
// averaged it twice, and a snapshot kept the first of two readings stamped at
// the same instant where every store keeps the last.
func TestAPointReadTwiceIsOneRow(t *testing.T) {
	day := time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC)
	repo := map[string]string{"owner": "octocat", "repo": "hello-world", "full_name": "octocat/hello-world"}
	with := func(extra map[string]string) map[string]string {
		tags := maps.Clone(repo)
		maps.Copy(tags, extra)
		return tags
	}
	minutes := Point{
		Measurement: "gh_billing_usage",
		Tags:        with(map[string]string{"user": "octocat", "product": "Actions", "sku": "Actions Linux", "unit": "Minutes"}),
		Fields:      map[string]any{"quantity": 214.0, "gross": 1.712, "net": 0.0},
		Time:        day,
	}
	// The same row, its tags spelled with an empty one: the line protocol,
	// PostgreSQL and Elasticsearch write no tag for an empty value, so it is
	// the same row there too. Graphite writes the node `none` for it and
	// would hold two paths.
	again := minutes
	again.Tags = with(map[string]string{"user": "octocat", "product": "Actions", "sku": "Actions Linux", "unit": "Minutes", "org": ""})
	merged := func(n int, seconds float64) Point {
		return Point{
			Measurement: "gh_pull_request",
			Tags:        with(map[string]string{"state": "MERGED", "author": "octocat"}),
			Fields:      map[string]any{"number": n, "seconds_to_merge": seconds},
			Time:        day.Add(time.Duration(n) * time.Hour),
		}
	}
	reading := func(stars int) Point {
		return Point{Measurement: "gh_repo", Tags: maps.Clone(repo), Fields: map[string]any{"stars": stars}, Time: day}
	}
	batch := []Point{
		minutes, again,
		merged(1, 100), merged(2, 300), merged(1, 100),
		reading(5), reading(9),
	}

	rd := NewReducer()
	for sweep := 1; sweep <= 2; sweep++ {
		out, taken := rd.Reduce(batch)
		if taken != len(batch) {
			// A point that rewrites a row the batch already had is taken,
			// the way a store accepts it, and not reported as filtered.
			t.Errorf("sweep %d: took %d of %d points", sweep, taken, len(batch))
		}
		got := map[string]map[string]any{}
		for _, p := range out {
			got[p.Measurement] = p.Fields
		}
		if bill := got["gh_billing_usage"]; bill["quantity"] != 214.0 || bill["gross"] != 1.712 {
			t.Errorf("sweep %d: the same billing row twice summed to %v, want the one row's 214 minutes and 1.712",
				sweep, bill)
		}
		prs := got["gh_pull_requests"]
		if prs["count"] != 2 || prs["total"] != 2 || prs["seconds_to_merge_mean"] != 200.0 {
			t.Errorf("sweep %d: two pull requests, one read twice, reduced to count %v total %v mean %v; want 2, 2 and 200",
				sweep, prs["count"], prs["total"], prs["seconds_to_merge_mean"])
		}
		if stars := got["gh_repo"]["stars"]; stars != 9 {
			t.Errorf("sweep %d: two readings at one instant kept %v stars, want the later 9", sweep, stars)
		}
	}
}

// TestAPointReadTwiceKeepsTheFieldsOfBoth: the row a repeated point makes
// takes a field both carry from the later one and keeps a field only one of
// them carried, whichever it was, into a map of its own, so the batch the
// caller still holds is not changed under it.
func TestAPointReadTwiceKeepsTheFieldsOfBoth(t *testing.T) {
	day := time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC)
	tags := map[string]string{"user": "octocat", "product": "Actions", "sku": "Actions Linux", "unit": "Minutes"}
	first := Point{
		Measurement: "gh_billing_usage", Tags: tags, Time: day,
		Fields: map[string]any{"quantity": 200.0, "gross": 1.6},
	}
	later := Point{
		Measurement: "gh_billing_usage", Tags: tags, Time: day,
		Fields: map[string]any{"quantity": 214.0, "net": 0.0},
	}
	out, taken := rows([]Point{first, later})
	if taken != 2 || len(out) != 1 {
		t.Fatalf("two readings of one row made %d rows of %d taken, want 1 of 2", len(out), taken)
	}
	want := map[string]any{"quantity": 214.0, "gross": 1.6, "net": 0.0}
	if !maps.Equal(out[0].Fields, want) {
		t.Errorf("the row holds %v, want %v", out[0].Fields, want)
	}
	if len(first.Fields) != 2 || first.Fields["quantity"] != 200.0 {
		t.Errorf("the first reading was changed under its caller: %v", first.Fields)
	}
}

// TestAnUpstreamRepositoryIsItsNewestReading: the repositories the account
// contributed to are read on every outbound sweep, and the exporter serves
// each one's newest star count, visibility and forks, one series per
// repository whatever the number of sweeps that saw it.
func TestAnUpstreamRepositoryIsItsNewestReading(t *testing.T) {
	base := time.Date(2026, 9, 26, 10, 0, 0, 0, time.UTC)
	goSDK := map[string]string{"full_name": "modelcontextprotocol/go-sdk", "owner": "modelcontextprotocol", "repo": "go-sdk"}
	beszel := map[string]string{"full_name": "henrygd/beszel", "owner": "henrygd", "repo": "beszel"}
	out := Summarize([]Point{
		{Measurement: "gh_upstream_repo", Tags: goSDK, Fields: map[string]any{"stars": 5152, "private": false, "language": "Go"}, Time: base},
		{Measurement: "gh_upstream_repo", Tags: goSDK, Fields: map[string]any{"stars": 5153, "private": false, "language": "Go"}, Time: base.Add(time.Hour)},
		{Measurement: "gh_upstream_repo", Tags: beszel, Fields: map[string]any{"stars": 25771, "forks": 1047, "private": false}, Time: base},
	})
	if len(out) != 2 {
		t.Fatalf("got %d series, want one per repository: %+v", len(out), out)
	}
	for _, g := range out {
		if g.Measurement != "gh_upstream_repo" || len(g.Tags) != 3 {
			t.Errorf("gauge = %s %v, want gh_upstream_repo by the repository's three tags", g.Measurement, g.Tags)
		}
		if g.Tags["repo"] == "go-sdk" && g.Fields["stars"] != 5153 {
			t.Errorf("go-sdk stars = %v, want the newest reading, 5153", g.Fields["stars"])
		}
	}
}

// TestTheSnapshotsTheDashboardsAddUpKeepTwoOwnersApart: the dashboards add
// the cache and artifact bytes, the downloads and the open alerts up across
// repositories, and the exporter kept each of the five measurements by `repo`
// alone. Two owners' repositories of one name were then one series, the newer
// reading replaced the other's, and every sum lost it, before any query ran.
// #97 found it beside the same fault in the SQL and Elasticsearch queries.
func TestTheSnapshotsTheDashboardsAddUpKeepTwoOwnersApart(t *testing.T) {
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	for m, field := range map[string]string{
		"gh_actions_cache": "size_bytes", "gh_artifact_total": "live_bytes", "gh_release": "downloads",
		"gh_dependabot_alert": "open", "gh_code_scanning_alert": "open",
	} {
		var points []Point
		for i, owner := range []string{"alice", "acme"} {
			points = append(points, Point{
				Measurement: m,
				Tags: map[string]string{
					"owner": owner, "repo": "dotfiles", "full_name": owner + "/dotfiles",
					"severity": "high", "ecosystem": "npm", "tool": "CodeQL", "tag": "v1.0.0",
				},
				Fields: map[string]any{field: float64(i + 1)}, Time: base.Add(time.Duration(i) * time.Hour),
			})
		}
		var total float64
		names := map[string]bool{}
		for _, g := range Summarize(points) {
			v, _ := g.Fields[field].(float64)
			total += v
			names[g.Tags["full_name"]] = true
		}
		if total != 3 || !names["alice/dotfiles"] || !names["acme/dotfiles"] {
			t.Errorf("%s: the exporter holds %v in all over %v, want alice/dotfiles and "+
				"acme/dotfiles apart, 3 in all", m, total, names)
		}
	}
}

// TestEveryRuleThatNamesARepositoryNamesItInFull: a rule that keeps one of the
// three tags that name a repository keeps all three, so that no reduction
// makes two owners' repositories of one name one series. Forty-six rules
// kept `repo` alone until 2.6.1, the #97 class the five above were the first
// of: the traffic, the pull requests, the workflow runs and every
// configuration table merged alice/x and acme/x before any query ran, and a
// snapshot kept the newer reading of the two. The two comment counts kept no
// repository at all, where the dashboards list them per repository, so they
// are held to naming one.
func TestEveryRuleThatNamesARepositoryNamesItInFull(t *testing.T) {
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	listedPerRepository := []string{"gh_issue_comment", "gh_discussion_comment"}
	checked := 0
	for m, r := range promRules {
		named := slices.Contains(listedPerRepository, m) || slices.ContainsFunc(r.keep, func(k string) bool {
			return k == "owner" || k == "repo" || k == "full_name"
		})
		if !named || m == "gh_repo_archived" {
			// gh_repo_archived keeps the owner and no repository on purpose: a
			// count of the repositories ever archived, one gauge per owner.
			continue
		}
		for _, k := range []string{"owner", "repo", "full_name"} {
			if !slices.Contains(r.keep, k) {
				t.Errorf("%s keeps %v, not %s: the three tags that name a repository travel together",
					m, r.keep, k)
			}
		}
		if names := twoOwnersReduced(m, r.keep, base); !names["alice/dotfiles"] || !names["acme/dotfiles"] {
			t.Errorf("%s: the exporter holds %v for alice/dotfiles and acme/dotfiles, want the two apart", m, names)
		}
		checked++
	}
	if checked < 50 {
		t.Errorf("checked %d rules that name a repository, fewer than the fifty there are", checked)
	}
}

// twoOwnersReduced is the full names the reduction of measurement m keeps
// over a point of alice/dotfiles and one of acme/dotfiles an hour later,
// every other kept tag the same.
func twoOwnersReduced(m string, keep []string, base time.Time) map[string]bool {
	var points []Point
	for i, owner := range []string{"alice", "acme"} {
		tags := map[string]string{"owner": owner, "repo": "dotfiles", "full_name": owner + "/dotfiles"}
		for _, k := range keep {
			if tags[k] == "" {
				tags[k] = "t"
			}
		}
		points = append(points, Point{
			Measurement: m, Tags: tags, Fields: map[string]any{"v": float64(i + 1)},
			Time: base.Add(time.Duration(i) * time.Hour),
		})
	}
	names := map[string]bool{}
	for _, g := range Summarize(points) {
		names[g.Tags["full_name"]] = true
	}
	return names
}

func TestSummarizeSumsAWindow(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	var pts []Point
	for i := range 14 {
		pts = append(pts, Point{
			Measurement: "gh_traffic",
			Tags:        map[string]string{"repo": "a", "kind": "views"},
			Fields:      map[string]any{"count": 10}, Time: base.AddDate(0, 0, i),
		})
	}
	out := Summarize(pts)
	if len(out) != 1 || out[0].Fields["count"] != 140.0 {
		t.Fatalf("the traffic window is only meaningful added up, got %+v", out)
	}
}

func TestSummarizeSkipsHistory(t *testing.T) {
	out := Summarize([]Point{{
		Measurement: "gh_contribution_day",
		Tags:        map[string]string{"user": "u"}, Fields: map[string]any{"contributions": 3},
		Time: time.Now(),
	}})
	if len(out) != 0 {
		t.Fatalf("the contribution calendar has no current value; got %+v", out)
	}
}

// TestTheDailyStarHistoryIsNotAGauge: a day of the star history is a number of
// stars that an unstar can lower after the fact, so neither a current value
// nor a distinct-item count of it means anything, and it reaches neither the
// exporter nor OTLP. The current count is gh_repo's.
func TestTheDailyStarHistoryIsNotAGauge(t *testing.T) {
	day := time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)
	var pts []Point
	for i, stars := range []int{2, 0, 1} {
		pts = append(pts, Point{
			Measurement: "gh_star_day",
			Tags:        map[string]string{"full_name": "o/a", "owner": "o", "repo": "a"},
			Fields:      map[string]any{"stars": stars}, Time: day.AddDate(0, 0, i),
		})
	}
	if out := Summarize(pts); len(out) != 0 {
		t.Fatalf("the daily star history was reduced to %+v, want nothing", out)
	}
	if star := promRules["gh_star_day"]; star.mode != skip {
		t.Errorf("gh_star_day reduces with mode %v, want skip", star.mode)
	}
}

// TestAGitTagIsNotAGauge: a tag's row is where it was set and when, and a tag
// moved is a second row, so there is no current value to reduce the history
// to. The count of tags per repository is gh_repo_total's.
func TestAGitTagIsNotAGauge(t *testing.T) {
	at := time.Date(2026, 9, 1, 7, 47, 51, 0, time.UTC)
	pts := []Point{
		{
			Measurement: "gh_tag",
			Tags:        map[string]string{"full_name": "o/a", "owner": "o", "repo": "a", "tag": "v2"},
			Fields:      map[string]any{"tags": 1, "annotated": true, "commit": "aaaa"}, Time: at,
		},
		{
			Measurement: "gh_tag",
			Tags:        map[string]string{"full_name": "o/a", "owner": "o", "repo": "a", "tag": "v2"},
			Fields:      map[string]any{"tags": 1, "annotated": true, "commit": "bbbb"}, Time: at.AddDate(0, 1, 0),
		},
	}
	if out := Summarize(pts); len(out) != 0 {
		t.Fatalf("the tags were reduced to %+v, want nothing", out)
	}
	if tag := promRules["gh_tag"]; tag.mode != skip {
		t.Errorf("gh_tag reduces with mode %v, want skip", tag.mode)
	}
}

func TestSummarizeIgnoresUnknownMeasurements(t *testing.T) {
	out := Summarize([]Point{{
		Measurement: "gh_something_new",
		Fields:      map[string]any{"x": 1}, Time: time.Now(),
	}})
	if len(out) != 0 {
		t.Fatal("an unruled measurement must be skipped, not guessed at")
	}
}

func TestSponsorshipsCountAndTiersDoNot(t *testing.T) {
	// The two look alike and reduce in opposite ways. A sponsorship is a
	// payment, dated when it was made, so re-reading it twice must not make it
	// two. A tier is inventory the collector re-stamps at the start of every
	// UTC day, so counting it would add the same tier again every day.
	day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	paid := Point{
		Measurement: "gh_sponsorship",
		Tags:        map[string]string{"user": "u", "direction": "maintainer", "sponsorable": "someone"},
		Fields:      map[string]any{"sponsorship": 1, "amount_cents": 1000, "active": false},
		Time:        time.Date(2021, 8, 31, 6, 42, 50, 0, time.UTC),
	}
	tier := func(at time.Time) Point {
		return Point{
			Measurement: "gh_sponsors_tier",
			Tags:        map[string]string{"user": "u", "tier": "$30 a month"},
			Fields:      map[string]any{"tiers": 1, "price_cents": 3000, "age_days": 1980},
			Time:        at,
		}
	}

	rd := NewReducer()
	first, _ := rd.Reduce([]Point{paid, tier(day)})
	second, _ := rd.Reduce([]Point{paid, tier(day.AddDate(0, 0, 1))})

	var money, tiers *Point
	for i := range second {
		switch second[i].Measurement {
		case "gh_sponsorships":
			money = &second[i]
		case "gh_sponsors_tier":
			tiers = &second[i]
		}
	}
	if money == nil || tiers == nil {
		t.Fatalf("both must survive the reduction, got %+v (first batch %+v)", second, first)
	}
	if money.Fields["total"] != 1 {
		t.Errorf("the same sponsorship read twice is still one payment: total = %v", money.Fields["total"])
	}
	if _, ok := money.Tags["sponsorable"]; ok {
		t.Error("the other party is not in the keep list; a series per sponsor is what the count avoids")
	}
	if _, ok := money.Fields["sponsorship_mean"]; ok {
		t.Error("the marker field averages to a constant 1 and says nothing count does not")
	}
	if tiers.Measurement != "gh_sponsors_tier" || tiers.Fields["price_cents"] != 3000 {
		t.Errorf("a tier keeps its newest reading rather than being counted: %+v", tiers)
	}
	if _, ok := tiers.Fields["total"]; ok {
		t.Error("a running total of standing inventory grows by the whole catalog every day")
	}
}

func TestReducerPublishesARunningTotal(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	rd := NewReducer()
	pr := func(n int, at time.Time) Point {
		return Point{
			Measurement: "gh_pull_request",
			Tags:        map[string]string{"repo": "a", "state": "MERGED", "number": strconv.Itoa(n)},
			Fields:      map[string]any{"churn": 1}, Time: at,
		}
	}
	first, _ := rd.Reduce([]Point{pr(1, base), pr(2, base.Add(time.Hour))})
	if first[0].Fields["total"] != 2 {
		t.Fatalf("total after the first batch = %v, want 2", first[0].Fields["total"])
	}
	// The next sweep sees one of the same items again and one new one. The
	// window count is two; the total is three, because an item seen twice is
	// still one item.
	second, _ := rd.Reduce([]Point{pr(2, base.Add(time.Hour)), pr(3, base.Add(2*time.Hour))})
	if second[0].Fields["count"] != 2 || second[0].Fields["total"] != 3 {
		t.Errorf("count = %v total = %v, want 2 and 3", second[0].Fields["count"], second[0].Fields["total"])
	}
}

// TestReducerCountsTheEventsAFoldedRowStandsFor pins the weight: a
// gh_repo_activity row that folds the three branches one push moved in one
// second carries events 3, and the total counts three activities, not one
// row. Seen again with a different count, the same row corrects the total
// rather than adding to it; a row with no events field is still one item.
func TestReducerCountsTheEventsAFoldedRowStandsFor(t *testing.T) {
	at := time.Date(2026, 9, 12, 7, 23, 54, 0, time.UTC)
	rd := NewReducer()
	push := func(events int, at time.Time) Point {
		return Point{
			Measurement: "gh_repo_activity",
			Tags:        map[string]string{"repo": "a", "activity": "force_push", "actor": "octocat"},
			Fields:      map[string]any{"events": events, "ref_name": "x"}, Time: at,
		}
	}
	first, _ := rd.Reduce([]Point{push(3, at), push(1, at.Add(time.Hour))})
	if first[0].Fields["count"] != 2 || first[0].Fields["total"] != 4 {
		t.Errorf("count = %v total = %v, want 2 rows standing for 4 pushes", first[0].Fields["count"], first[0].Fields["total"])
	}
	second, _ := rd.Reduce([]Point{push(5, at)})
	if second[0].Fields["total"] != 6 {
		t.Errorf("total = %v after the same row came back counting 5, want 6", second[0].Fields["total"])
	}
	star := Point{
		Measurement: "gh_star", Tags: map[string]string{"repo": "a", "user": "u"},
		Fields: map[string]any{"stars": 1}, Time: at,
	}
	if got, _ := rd.Reduce([]Point{star}); got[0].Fields["total"] != 1 {
		t.Errorf("a row without events is one item, total = %v", got[0].Fields["total"])
	}
}

// measurementsInCollectors reads every measurement name the collectors write
// out of their own source.
//
// The alternative list, the tags table in internal/dashboards, is a copy
// and not a source: it is written by hand after the collector is, and it does
// not even claim to name every measurement (gh_event is excluded on purpose,
// its own comment says so, and gh_job_log is simply not in it), so a rule
// missing for either would sail past a test built on it. internal/collect is
// the thing that decides what exists, so it is the thing to ask.
func measurementsInCollectors(t *testing.T) map[string]string {
	t.Helper()
	const dir = "../collect"
	found := map[string]string{}
	fset := token.NewFileSet()
	// Every .go file under the tree, not just the top level: a collector moved
	// into a sub-package would otherwise go unread, and an unread collector is
	// the hole this test exists to close rather than a file it may skip.
	walkErr := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		recordMeasurements(t, fset, file, name, found)
		return nil
	})
	if walkErr != nil {
		// Skipping here would restore exactly the hole this test closes.
		t.Fatalf("cannot read the collectors: %v", walkErr)
	}
	if len(found) == 0 {
		t.Fatal("no measurement found in internal/collect, so this test proves nothing")
	}
	return found
}

// recordMeasurements adds every measurement name one collector file writes to
// found, against the file's name.
func recordMeasurements(t *testing.T, fset *token.FileSet, file *ast.File, name string, found map[string]string) {
	t.Helper()
	ast.Inspect(file, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok || !isMeasurementKey(kv) {
			return true
		}
		lit, ok := kv.Value.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			// A name assembled at run time would make this test blind
			// without failing, which is the failure mode it exists to
			// prevent. Every one is a literal today.
			t.Errorf("%s:%d writes a measurement whose name is not a literal, "+
				"so no rule can be checked against it", name, fset.Position(kv.Pos()).Line)
			return true
		}
		value, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Errorf("%s: cannot read measurement name %s: %v", name, lit.Value, err)
			return true
		}
		found[value] = name
		return true
	})
}

// isMeasurementKey reports whether a key-value pair sets a Measurement field.
func isMeasurementKey(kv *ast.KeyValueExpr) bool {
	key, ok := kv.Key.(*ast.Ident)
	return ok && key.Name == "Measurement"
}

func TestEveryMeasurementHasAReductionRule(t *testing.T) {
	written := measurementsInCollectors(t)
	for _, m := range sortedKeys2(written) {
		if _, ok := promRules[m]; !ok {
			t.Errorf("%s is written by internal/collect/%s and has no rule in promRules, "+
				"so Reduce drops it: it reaches InfluxDB and never reaches Prometheus or OTLP. "+
				"Give it a rule, mode skip included. Skip is a decision, absence is an accident.",
				m, written[m])
		}
	}
}

func TestNoReductionRuleOutlivesItsCollector(t *testing.T) {
	written := measurementsInCollectors(t)
	ruled := make([]string, 0, len(promRules))
	for m := range promRules {
		ruled = append(ruled, m)
	}
	sort.Strings(ruled)
	for _, m := range ruled {
		if _, ok := written[m]; !ok {
			t.Errorf("promRules reduces %s, which no collector writes any more", m)
		}
	}
}

// TestIdentifiersAreNeverAveraged pins the reduction that produced the two
// worst gauges this exporter has published.
//
// Each of these fields joins one row to another: a deployment to the workflow
// run that performed it, a job to its run, a commit to the pull request that
// carried it. Averaged over a count they become a number shaped exactly like
// the identifier they are made of, which is the failure that hides: 3.61K
// looks like a run id, so nothing about the tile says it belongs to no run.
func TestIdentifiersAreNeverAveraged(t *testing.T) {
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		measurement string
		reduced     string
		tags        map[string]string
		identifier  string
		values      [2]any
		quantity    string
	}{
		{
			"gh_deployment", "gh_deployments",
			map[string]string{"repo": "a", "environment": "prod", "state": "success"},
			"run_id",
			[2]any{int64(17_600_000_001), int64(17_600_000_003)},
			"seconds_to_status",
		},
		{
			"gh_workflow_run", "gh_workflow_runs",
			map[string]string{"repo": "a", "workflow": ".github/workflows/ci.yml", "conclusion": "success"},
			"run_id",
			[2]any{int64(9_001), int64(9_003)},
			"duration_seconds",
		},
		{
			"gh_workflow_run", "gh_workflow_runs",
			map[string]string{"repo": "a", "workflow": ".github/workflows/ci.yml", "conclusion": "success"},
			"workflow_id",
			[2]any{int64(41), int64(43)},
			"duration_seconds",
		},
		{
			"gh_workflow_run", "gh_workflow_runs",
			map[string]string{"repo": "a", "workflow": ".github/workflows/ci.yml", "conclusion": "success"},
			"run_number",
			[2]any{1481, 1483},
			"duration_seconds",
		},
		{
			"gh_workflow_job", "gh_workflow_jobs",
			map[string]string{"repo": "a", "job_name": "build", "conclusion": "success"},
			"run_id",
			[2]any{int64(9_001), int64(9_003)},
			"duration_seconds",
		},
		{
			"gh_repo_activity", "gh_repo_activities",
			map[string]string{"repo": "a", "activity": "push"},
			"id",
			[2]any{int64(700_001), int64(700_003)},
			"",
		},
		{
			"gh_issue_event", "gh_issue_events",
			map[string]string{"repo": "a", "event": "closed", "kind": "issue", "bot": "false"},
			"number",
			[2]any{11, 13},
			"",
		},
		{
			"gh_issue", "gh_issues",
			map[string]string{"repo": "a", "state": "CLOSED"},
			"pull_request",
			[2]any{494, 496},
			"seconds_to_close",
		},
		{
			"gh_issue", "gh_issues",
			map[string]string{"repo": "a", "state": "OPEN"},
			"parent_issue",
			[2]any{365, 367},
			"seconds_open",
		},
		{
			"gh_commit", "gh_commits",
			map[string]string{"repo": "a", "signature": "VALID"},
			"pull_request",
			[2]any{494, 496},
			"additions",
		},
		{
			"gh_pull_request", "gh_pull_requests",
			map[string]string{"repo": "a", "state": "MERGED"},
			"stack",
			[2]any{693, 695},
			"churn",
		},
	}

	for _, c := range cases {
		t.Run(c.measurement+"."+c.identifier, func(t *testing.T) {
			point := func(id, quantity any, at time.Time) Point {
				fields := map[string]any{c.identifier: id}
				if c.quantity != "" {
					fields[c.quantity] = quantity
				}
				return Point{Measurement: c.measurement, Tags: c.tags, Fields: fields, Time: at}
			}
			out := Summarize([]Point{
				point(c.values[0], 10, at),
				point(c.values[1], 30, at.Add(time.Hour)),
			})
			if len(out) != 1 {
				t.Fatalf("two items of one series reduce to one point, got %d", len(out))
			}
			if got, published := out[0].Fields[c.identifier+"_mean"]; published {
				t.Errorf("%s reduces to %s_mean = %v, which is shaped like an identifier and names nothing",
					c.measurement, c.identifier, got)
			}
			if out[0].Fields["count"] != 2 {
				t.Errorf("the items are still counted: count = %v, want 2", out[0].Fields["count"])
			}
			// A measurement whose only other number is its marker has nothing
			// left to average, and the count above is the whole answer.
			if c.quantity == "" {
				return
			}
			if out[0].Fields[c.quantity+"_mean"] != 20.0 {
				t.Errorf("the quantity beside it still averages: %s_mean = %v, want 20",
					c.quantity, out[0].Fields[c.quantity+"_mean"])
			}
		})
	}
}

// TestEveryIdentifierFieldIsNamed reads the collectors and fails when one
// writes a field whose name says it is an identifier and notAveraged does not
// carry it.
//
// The shape is the mechanical half of the rule: `id` and anything ending in
// `_id` is an identity by name, wherever it is written and whatever its
// measurement reduces to today. A measurement that is keepLast now can become
// count later, and the mean would arrive with it silently.
func TestEveryIdentifierFieldIsNamed(t *testing.T) {
	for _, f := range fieldNamesInCollectors(t) {
		if f.name != "id" && !strings.HasSuffix(f.name, "_id") {
			continue
		}
		if !notAveraged[f.name] {
			t.Errorf("internal/collect/%s writes the field %q, which names an identity, "+
				"and notAveraged does not carry it: a measurement counted rather than kept "+
				"publishes the arithmetic mean of it", f.where, f.name)
		}
	}
}

// collectorField is one field name a collector writes, and the file it is in.
type collectorField struct{ name, where string }

// fieldNamesInCollectors reads every field name the collectors write, in the
// two shapes they write them: the keys of a map[string]any literal, which is
// what a Point's Fields is built from, and an index assignment into one for
// the values that are only written sometimes.
//
// The tag maps are map[string]string and are left out by their own type, which
// is what keeps a tag called `number` from being read as a field of the same
// name.
func fieldNamesInCollectors(t *testing.T) []collectorField {
	t.Helper()
	const dir = "../collect"
	var found []collectorField
	seen := map[string]bool{}
	fset := token.NewFileSet()

	walkErr := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, f := range fieldNamesInFile(file, name) {
			if key := f.name + "|" + f.where; !seen[key] {
				seen[key] = true
				found = append(found, f)
			}
		}
		return nil
	})
	if walkErr != nil {
		// Skipping here would restore exactly the hole this test closes.
		t.Fatalf("cannot read the collectors: %v", walkErr)
	}
	if len(found) == 0 {
		t.Fatal("no field found in internal/collect, so this test proves nothing")
	}
	return found
}

// fieldNamesInFile reads one collector's field names, in the order it writes
// them.
func fieldNamesInFile(file *ast.File, where string) []collectorField {
	var out []collectorField
	add := func(lit *ast.BasicLit) {
		if lit == nil || lit.Kind != token.STRING {
			return
		}
		if name, err := strconv.Unquote(lit.Value); err == nil {
			out = append(out, collectorField{name, where})
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if isAnyValuedMap(node.Type) {
				for _, elt := range node.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						key, _ := kv.Key.(*ast.BasicLit)
						add(key)
					}
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				add(fieldMapKey(lhs))
			}
		}
		return true
	})
	return out
}

// fieldMapKey reads the key out of an assignment into a field map, which is
// the shape the collectors use for a value they write only sometimes.
//
// The map is named rather than typed at this point, so the name is what tells
// a field map from a tag map. Both spellings the collectors use are here; a
// third would go unread, which is why the map literals are the main reading
// and this is the supplement.
func fieldMapKey(lhs ast.Expr) *ast.BasicLit {
	index, ok := lhs.(*ast.IndexExpr)
	if !ok {
		return nil
	}
	target, ok := index.X.(*ast.Ident)
	if !ok || (target.Name != "fields" && target.Name != "f") {
		return nil
	}
	key, _ := index.Index.(*ast.BasicLit)
	return key
}

// isAnyValuedMap reports whether a composite literal is a map[string]any,
// which is the type every Fields map in the collectors has.
func isAnyValuedMap(expr ast.Expr) bool {
	m, ok := expr.(*ast.MapType)
	if !ok {
		return false
	}
	key, ok := m.Key.(*ast.Ident)
	if !ok || key.Name != "string" {
		return false
	}
	value, ok := m.Value.(*ast.Ident)
	return ok && value.Name == "any"
}

// TestPromotedFieldsBecomeLabels pins the one place a moving state is still a
// label.
//
// TestAStarredRepositorysLanguageIsTheLabelOfItsField: the language is a
// field since 2.10.0, and "Languages starred" still groups the stars given
// by it, so the exporter reads it back as the label of the same name; the
// repository is no label, since that is a series per star.
func TestAStarredRepositorysLanguageIsTheLabelOfItsField(t *testing.T) {
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	star := func(full, language string) Point {
		return Point{
			Measurement: "gh_star_given",
			Tags:        map[string]string{"user": "octocat", "full_name": full},
			Fields:      map[string]any{"stars": 1, "repo_stars": 10, "repo_language": language}, Time: at,
		}
	}
	byLanguage := map[string]Point{}
	for _, p := range Summarize([]Point{star("a/go1", "Go"), star("a/go2", "Go"), star("a/rs", "Rust")}) {
		if p.Measurement == "gh_stars_given" {
			byLanguage[p.Tags["repo_language"]] = p
		}
	}
	if len(byLanguage) != 2 || byLanguage["Go"].Fields["count"] != 2 || byLanguage["Rust"].Fields["count"] != 1 {
		t.Fatalf("three stars in two languages reduce to %v", byLanguage)
	}
	if _, kept := byLanguage["Go"].Tags["full_name"]; kept {
		t.Errorf("the repository is a label: %v", byLanguage["Go"].Tags)
	}
}

// An alert's state, an issue's resolution and whether a discussion has its
// answer are fields in every store that keys a row by its tags and its time,
// because as tags they doubled the row the moment they changed. The exporter
// stamps every gauge at the sweep, so it reads them back as labels: without
// that, "alerts by state" could not be asked of Prometheus at all, and the mean
// time to resolve would mix the alerts fixed with the alerts dismissed. An
// alert still open carries no time to resolve, so it no longer weighs in
// either way: a mean is over the items that carried the field.
func TestPromotedFieldsBecomeLabels(t *testing.T) {
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	alert := func(number, state string, resolve any) Point {
		fields := map[string]any{"alerts": 1, "alert_state": state, "alert_severity": "high"}
		if resolve != nil {
			fields["seconds_to_resolve"] = resolve
		}
		return Point{
			Measurement: "gh_dependabot_alert_item",
			Tags:        map[string]string{"repo": "a", "number": number},
			Fields:      fields, Time: at,
		}
	}
	out := Summarize([]Point{
		alert("1", "open", nil),
		alert("2", "fixed", 100),
		alert("3", "fixed", 300),
		{
			Measurement: "gh_discussion",
			Tags:        map[string]string{"repo": "a", "category": "Q&A", "number": "7"},
			Fields:      map[string]any{"comments": 2, "has_answer": true}, Time: at,
		},
		{
			Measurement: "gh_deployment",
			Tags:        map[string]string{"repo": "a", "environment": "production", "deployment": "9"},
			Fields:      map[string]any{"deployments": 1, "outcome": "pending", "success": false}, Time: at,
		},
	})
	byState := map[string]Point{}
	var discussion, deployment Point
	for _, p := range out {
		switch p.Measurement {
		case "gh_dependabot_alerts":
			byState[p.Tags["alert_state"]] = p
		case "gh_discussions":
			discussion = p
		case "gh_deployments":
			deployment = p
		}
	}
	// The dashboard's pending column selects on it, and a deployment is
	// pending before it is anything else.
	if deployment.Tags["outcome"] != "pending" {
		t.Errorf("a deployment's outcome is read as a label, got %v", deployment.Tags)
	}
	if len(byState) != 2 {
		t.Fatalf("one open and two fixed alerts reduce to two series by state, got %v", byState)
	}
	if byState["fixed"].Fields["count"] != 2 || byState["open"].Fields["count"] != 1 {
		t.Errorf("counts by state: fixed = %v, open = %v", byState["fixed"].Fields["count"], byState["open"].Fields["count"])
	}
	// The severity moved to the fields in 2.9.0, and the panels that count
	// resolved alerts by it read it here as the label of the same name.
	if byState["fixed"].Tags["alert_severity"] != "high" {
		t.Errorf("the alert's severity is not a label: %v", byState["fixed"].Tags)
	}
	if byState["fixed"].Fields["seconds_to_resolve_mean"] != 200.0 {
		t.Errorf("the mean time to resolve is over the resolved alerts only: got %v, want 200",
			byState["fixed"].Fields["seconds_to_resolve_mean"])
	}
	if _, published := byState["open"].Fields["alert_state_mean"]; published {
		t.Error("a string field has no mean to publish")
	}
	if discussion.Tags["has_answer"] != "true" {
		t.Errorf("a boolean field is read as the label true or false, got %q", discussion.Tags["has_answer"])
	}
	if discussion.Fields["has_answer_mean"] != 1.0 {
		t.Errorf("the boolean still averages into the share answered: got %v", discussion.Fields["has_answer_mean"])
	}
}

// TestSummarizeKeepsTheNewestSnapshotWhateverTheOrder keeps the newest reading
// when it comes first in the batch, and keeps a reading that carries no time
// rather than losing the series.
func TestSummarizeKeepsTheNewestSnapshotWhateverTheOrder(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	tags := map[string]string{"repo": "a"}
	out := Summarize([]Point{
		{Measurement: "gh_repo", Tags: tags, Fields: map[string]any{"stars": 9}, Time: base.Add(time.Hour)},
		{Measurement: "gh_repo", Tags: tags, Fields: map[string]any{"stars": 5}, Time: base},
	})
	if len(out) != 1 || out[0].Fields["stars"] != 9 {
		t.Errorf("an older reading after the newest replaced it: %+v", out)
	}
	out = Summarize([]Point{{Measurement: "gh_repo", Tags: tags, Fields: map[string]any{"stars": 4}}})
	if len(out) != 1 || out[0].Fields["stars"] != 4 {
		t.Errorf("a reading with no time was lost: %+v", out)
	}
}

// TestKeptTagsLeavesOutAnEmptyValue treats an empty tag the way the line
// protocol does, as no tag, so it does not open a series of its own.
func TestKeptTagsLeavesOutAnEmptyValue(t *testing.T) {
	got := keptTags(map[string]string{"repo": "a", "language": "", "owner": "o"}, []string{"repo", "language", "license"})
	if len(got) != 1 || got["repo"] != "a" {
		t.Errorf("keptTags = %v, want repo alone", got)
	}
}

// TestPromoteWritesEachKindOfFieldAsItsText writes a number in full decimal,
// never rounded to one digit, and adds no label for an empty string, a missing
// field or a value that is not a number, and a field labelAs names under that
// label.
func TestPromoteWritesEachKindOfFieldAsItsText(t *testing.T) {
	tags := map[string]string{}
	promote(tags, map[string]any{
		"parent": 12345, "share": 0.25, "answered": false, "state": "open",
		"empty": "", "when": time.Unix(1, 0),
	}, []string{"parent", "share", "answered", "state", "empty", "when", "absent"}, map[string]string{"state": "status"})
	want := map[string]string{"parent": "12345", "share": "0.25", "answered": "false", "status": "open"}
	if !maps.Equal(tags, want) {
		t.Errorf("labels = %v, want %v", tags, want)
	}
}

// TestACommitsAuthorKeepsItsLabel: commit_author is a field of gh_commit
// since 2.12.0, where author was a tag, and the exporter still labels each
// series author, so no series changes name at the upgrade. A commit whose
// author GitHub stops matching moves from one series to the other, counted
// once in each over a range that holds the move, which is the exporter's
// limit and not a row.
func TestACommitsAuthorKeepsItsLabel(t *testing.T) {
	at := time.Date(2026, 11, 9, 0, 6, 59, 0, time.UTC)
	out := Summarize([]Point{{
		Measurement: "gh_commit",
		Tags:        map[string]string{"owner": "o", "repo": "r", "full_name": "o/r", "sha": "3fa2df962b9d", "signature": "VALID"},
		Fields:      map[string]any{"commit_author": "zgy", "default_branch": "main", "gate": "SUCCESS", "additions": 3},
		Time:        at,
	}})
	if len(out) != 1 {
		t.Fatalf("one commit reduces to %d points", len(out))
	}
	want := map[string]string{
		"owner": "o", "repo": "r", "full_name": "o/r", "signature": "VALID", "gate": "SUCCESS", "author": "zgy",
	}
	if !maps.Equal(out[0].Tags, want) {
		t.Errorf("labels = %v, want %v", out[0].Tags, want)
	}
}

// TestReducerCountsARowWithoutAPositiveEventCountAsOne treats events of zero
// or less as the collector saying nothing, which is one item, since a weight
// of zero would make a counted item vanish from the total.
func TestReducerCountsARowWithoutAPositiveEventCountAsOne(t *testing.T) {
	at := time.Date(2026, 9, 12, 7, 23, 54, 0, time.UTC)
	for _, events := range []any{0, -2} {
		out, _ := NewReducer().Reduce([]Point{{
			Measurement: "gh_repo_activity",
			Tags:        map[string]string{"repo": "a", "activity": "push"},
			Fields:      map[string]any{"events": events}, Time: at,
		}})
		if len(out) != 1 || out[0].Fields["total"] != 1 {
			t.Errorf("events %v: %+v, want a total of one", events, out)
		}
	}
}

// TestReducerCountsARowWhoseEventCountNoIntHoldsAsOne weighs a row whose
// events is a number no int holds as one item, as it weighs a row that says
// nothing. Converted as it was, 1e19 or an infinity came out as whatever the
// platform makes of it, the most negative int on amd64, and the running total
// carried that into every later reading of the series.
func TestReducerCountsARowWhoseEventCountNoIntHoldsAsOne(t *testing.T) {
	at := time.Date(2026, 9, 12, 7, 23, 54, 0, time.UTC)
	for _, events := range []any{1e19, math.Inf(1), math.Inf(-1), math.NaN()} {
		out, _ := NewReducer().Reduce([]Point{{
			Measurement: "gh_repo_activity",
			Tags:        map[string]string{"repo": "a", "activity": "push"},
			Fields:      map[string]any{"events": events}, Time: at,
		}})
		if len(out) != 1 || out[0].Fields["total"] != 1 {
			t.Errorf("events %v: %+v, want a total of one", events, out)
		}
	}
}

// TestSummarizeLeavesOutAWindowWithNothingToAdd publishes no gauge for a summed
// measurement whose points carry no number.
func TestSummarizeLeavesOutAWindowWithNothingToAdd(t *testing.T) {
	out := Summarize([]Point{{
		Measurement: "gh_traffic", Tags: map[string]string{"repo": "a", "kind": "views"},
		Fields: map[string]any{"note": "text"}, Time: time.Unix(1, 0),
	}})
	if len(out) != 0 {
		t.Errorf("a window with no number became %+v", out)
	}
}

// TestAPriceIsNotAddedUpAcrossTheDaysItWasBilled: the billing report writes a
// row per repository, SKU and day, and each row carries the SKU's price
// beside the minutes and the money. Minutes and money add up over the days;
// a price does not, and the exporter read three days of Linux minutes at
// 0.008 as a price of 0.024, where the row stores' MAX(price_per_unit) and
// Elasticsearch's max read 0.008.
func TestAPriceIsNotAddedUpAcrossTheDaysItWasBilled(t *testing.T) {
	day := time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC)
	billed := func(days int) Point {
		return Point{
			Measurement: "gh_billing_usage",
			Tags: map[string]string{
				"user": "octocat", "product": "Actions", "sku": "Actions Linux", "unit": "Minutes",
				"owner": "octocat", "repo": "hello-world", "full_name": "octocat/hello-world",
			},
			Fields: map[string]any{"quantity": 10.0, "price_per_unit": 0.008, "gross": 0.08, "net": 0.0},
			Time:   day.AddDate(0, 0, days),
		}
	}
	out := Summarize([]Point{billed(0), billed(1), billed(2)})
	if len(out) != 1 {
		t.Fatalf("three days of one SKU reduced to %d series, want one: %+v", len(out), out)
	}
	got := out[0].Fields
	if got["price_per_unit"] != 0.008 {
		t.Errorf("three days billed at 0.008 read a price of %v", got["price_per_unit"])
	}
	if got["quantity"] != 30.0 || math.Abs(got["gross"].(float64)-0.24) > 1e-9 {
		t.Errorf("three days of 10 minutes and 0.08 added up to %v minutes and %v, want 30 and 0.24",
			got["quantity"], got["gross"])
	}
}

// TestOnlyASumTakesTheHighest: highest is read by the sum reduction alone,
// so a rule of another kind naming it would have its fields averaged or kept
// as they are without a word.
func TestOnlyASumTakesTheHighest(t *testing.T) {
	for name, r := range promRules {
		if len(r.highest) > 0 && r.mode != sum {
			t.Errorf("%s names %v as highest, and only a sum reads that", name, r.highest)
		}
	}
}

// TestAPastRowIsNeitherCountedNorAveraged: history read again is for the
// stores that keep rows. Counted, a month of commits read back by a process
// that had just started raised github_commits_total by all of them.
func TestAPastRowIsNeitherCountedNorAveraged(t *testing.T) {
	t.Parallel()
	commit := func(sha string, additions int, past bool) Point {
		return Point{
			Measurement: "gh_commit", Time: time.Unix(1, 0), Past: past,
			Tags:   map[string]string{"full_name": "o/r", "sha": sha, "author": "o"},
			Fields: map[string]any{"additions": additions, "gate": "SUCCESS"},
		}
	}
	rd := NewReducer()
	gauges, taken := rd.Reduce([]Point{commit("a", 900, true), commit("b", 5, false), commit("c", 700, true)})
	if taken != 1 || len(gauges) != 1 {
		t.Fatalf("%d points taken into %d series, want the one that is not past", taken, len(gauges))
	}
	if f := gauges[0].Fields; f["total"] != 1 || f["count"] != 1 || f["additions_mean"] != 5.0 {
		t.Errorf("published %v, want a total and a count of one and its five lines", f)
	}
	if gauges, taken = rd.Reduce([]Point{commit("a", 900, true)}); taken != 0 || len(gauges) != 0 {
		t.Errorf("a batch of history alone published %v", gauges)
	}
}

// TestAnOrganizationsAppsCountAndItsSnapshotsKeepTheNewest: an installation is
// dated when it was made and re-read every hour, so it is counted, once
// however often it is read, with no mean of its marker or of the app's
// number; the app, the policy and the secrets are daily snapshots, kept at
// their newest reading, keyed by what names them and nothing that moves.
func TestAnOrganizationsAppsCountAndItsSnapshotsKeepTheNewest(t *testing.T) {
	day := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	installed := Point{
		Measurement: "gh_org_installation",
		Tags:        map[string]string{"org": "acme", "installation": "184747537"},
		Fields:      map[string]any{"installed": 1, "app": "greptile-apps", "app_id": 867647, "url": "https://github.com/x"},
		Time:        time.Date(2026, 11, 22, 18, 27, 20, 0, time.UTC),
	}
	app := Point{
		Measurement: "gh_org_app",
		Tags:        map[string]string{"org": "acme", "app": "greptile-apps"},
		Fields:      map[string]any{"selection": "selected", "permissions_held": 14, "permissions_write": 6, "webhook_events": 7},
		Time:        day,
	}
	policy := Point{
		Measurement: "gh_org_policy",
		Tags:        map[string]string{"org": "acme"},
		Fields:      map[string]any{"allowed_actions": "selected", "retention_days": 90, "sha_pinning_required": 0},
		Time:        day,
	}
	secret := Point{
		Measurement: "gh_org_secret",
		Tags:        map[string]string{"org": "acme", "kind": "actions", "secret": "KLEIDOS_DENY_EXTRA"},
		Fields:      map[string]any{"secrets": 1, "age_days": 24, "days_since_rotation": 24, "visibility": "all"},
		Time:        day,
	}
	rd := NewReducer()
	rd.Reduce([]Point{installed, app, policy, secret})
	gauges, _ := rd.Reduce([]Point{installed, app, policy, secret})
	got := map[string]Point{}
	for _, g := range gauges {
		got[g.Measurement] = g
	}
	count, ok := got["gh_org_installations"]
	if !ok {
		t.Fatalf("no gh_org_installations among %v", gauges)
	}
	if count.Fields["total"] != 1 || len(count.Tags) != 1 || count.Tags["org"] != "acme" {
		t.Errorf("installations = %v %v, want one installation of acme however often it is read", count.Tags, count.Fields)
	}
	for _, f := range []string{"installed_mean", "app_id_mean"} {
		if _, published := count.Fields[f]; published {
			t.Errorf("installations publish %s, the mean of a marker or of an app's number", f)
		}
	}
	if a := got["gh_org_app"]; len(a.Tags) != 2 || a.Fields["permissions_write"] != 6 {
		t.Errorf("app = %v %v, want its newest reading under its organization and app alone", a.Tags, a.Fields)
	}
	if p := got["gh_org_policy"]; p.Fields["retention_days"] != 90 {
		t.Errorf("policy = %v", p.Fields)
	}
	if s := got["gh_org_secret"]; s.Tags["secret"] != "KLEIDOS_DENY_EXTRA" || s.Fields["days_since_rotation"] != 24 {
		t.Errorf("secret = %v %v", s.Tags, s.Fields)
	}
}

// TestAReadingKeptCarriesNoLabelThatMoves: a keepLast rule publishes the
// newest reading of a series. A field read as a label there, which an owner
// can change in place, is a value of the series and not its key (currentKey),
// so the OTLP sink and the exporter replace the series when it moves; up to
// 2.11.0 they kept the series of the old value beside the new one with its
// numbers frozen, and gh_org_app with its selection of repositories as a
// label drew the app twice once it moved from selected to all. A range query
// over Prometheus's own history still sees both series across the change,
// so a reading kept takes a label only where its panel reads the newest
// value alone. A count may carry one, since its running total is the
// history.
//
// gh_contributor and gh_milestone are the exceptions, and their labels are
// what their panels name: the login names the person beside the id the
// series is keyed by, and bot and own leave GitHub's apps and the account
// out; a milestone's state is the State column of a table of the newest
// readings, and was a tag until 2.12.0.
func TestAReadingKeptCarriesNoLabelThatMoves(t *testing.T) {
	named := map[string]bool{"gh_contributor": true, "gh_milestone": true}
	for m, r := range promRules {
		if r.mode == keepLast && !named[m] && (len(r.labels) > 0 || len(r.flags) > 0) {
			t.Errorf("%s keeps its newest reading and reads %v %v as labels", m, r.labels, r.flags)
		}
	}
}
