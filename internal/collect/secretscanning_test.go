package collect

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

const (
	secretAlertsPath    = "/repos/octocat/hello-world/secret-scanning/alerts"
	secretLocationsPath = "/repos/octocat/hello-world/secret-scanning/alerts/1/locations"
)

// fakeSecret is what the fake hands back as an alert's secret to a request
// that does not hide it. Nothing a point carries may contain it.
const fakeSecret = "ghp_THIS1S4F4K3S3CR3TV4LU3N0B0DYM4YST0R3"

// secretAlerts serves the secret scanning fixture the way GitHub does: with
// each alert's secret unless the request carries hide_secret=true.
func secretAlerts(f *fixtureServer) {
	f.handle(secretAlertsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") == "open" {
			http.Error(w, "the open walk is only asked after a full page", http.StatusTeapot)
			return
		}
		var alerts []map[string]any
		if err := json.Unmarshal(fixture(f.t, "secret_scanning_alerts.json"), &alerts); err != nil {
			f.t.Fatal(err)
		}
		if r.URL.Query().Get("hide_secret") != "true" {
			for _, a := range alerts {
				a["secret"] = fakeSecret
			}
		}
		encodeJSON(w, alerts)
	})
}

// encodeJSON writes v as an answer, or a 500 where it cannot be encoded.
func encodeJSON(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// dependabotAndCodeScanningOff answers the other two lists the way a
// repository with both switched off does.
func dependabotAndCodeScanningOff(f *fixtureServer) {
	f.status("/repos/octocat/hello-world/dependabot/alerts", http.StatusForbidden, "Dependabot alerts are disabled for this repository.")
	f.status("/repos/octocat/hello-world/code-scanning/alerts", http.StatusNotFound, "no analysis found")
}

func TestSecretScanningRows(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	secretAlerts(f)
	f.file(secretLocationsPath, "secret_scanning_locations.json")

	points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	items := only(t, points, "gh_secret_scanning_alert_item")
	if len(items) != 3 {
		t.Fatalf("got %d alert rows, want one per alert in any state", len(items))
	}
	for _, p := range items {
		checkSecretRowShape(t, p)
	}

	bypassed := find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "4"})
	if !bypassed.Time.Equal(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("alert 4 dated %s, want when it was raised", bypassed.Time)
	}
	wantSecretFields(t, bypassed, map[string]any{
		"alert_state": "open", "resolution": "open", "validity": "active",
		"push_protection_bypassed": true, "bypassed_by": "monalisa", "bypass_reviewer": "hubot",
		"assignee": "octocat", "publicly_leaked": false, "multi_repo": false,
		"first_location": "issue_body", "secret_name": "GitHub Personal Access Token", "provider": "GitHub",
	}, "seconds_to_resolve")
	if fieldInt(t, bypassed, "locations") != 1 {
		t.Errorf("alert 4 locations = %v, want the one it was first found in", bypassed.Fields["locations"])
	}

	resolved := find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "3"})
	wantSecretFields(t, resolved, map[string]any{
		"alert_state": "resolved", "resolution": "revoked", "validity": "inactive",
		"resolved_by": "octocat", "resolution_comment": "rotated the webhook",
		"push_protection_bypassed": false, "first_location": "commit",
	}, "bypassed_by", "bypass_reviewer", "assignee")
	if fieldInt(t, resolved, "seconds_to_resolve") != 24*3600 {
		t.Errorf("alert 3 seconds_to_resolve = %v, want a day", resolved.Fields["seconds_to_resolve"])
	}
	wantSecretFields(t, find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "1"}),
		map[string]any{"validity": "unknown", "publicly_leaked": true})

	checkSecretFeature(t, find(t, points, "gh_security_feature", map[string]string{"feature": "secret_scanning"}), 2, 3)
}

// checkSecretRowShape holds one alert row to its five tags, its own page and
// its count of one.
func checkSecretRowShape(t *testing.T, p sink.Point) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(p.Tags))
	if !slices.Equal(keys, []string{"full_name", "number", "owner", "repo", "secret_type"}) {
		t.Errorf("alert %s tagged %v, want exactly the five", p.Tags["number"], keys)
	}
	if u, _ := p.Fields["url"].(string); !strings.HasPrefix(u, "https://github.com/octocat/hello-world/security/secret-scanning/") {
		t.Errorf("alert %s url = %v, want the alert's own page", p.Tags["number"], p.Fields["url"])
	}
	if fieldInt(t, p, "alerts") != 1 {
		t.Errorf("alert %s alerts = %v", p.Tags["number"], p.Fields["alerts"])
	}
}

// wantSecretFields holds an alert row to the fields given and to carrying
// none of the ones absent names.
func wantSecretFields(t *testing.T, p sink.Point, want map[string]any, absent ...string) {
	t.Helper()
	for k, v := range want {
		if p.Fields[k] != v {
			t.Errorf("alert %s %s = %v, want %v", p.Tags["number"], k, p.Fields[k], v)
		}
	}
	for _, k := range absent {
		if _, ok := p.Fields[k]; ok {
			t.Errorf("alert %s carries %s, which GitHub had nothing for", p.Tags["number"], k)
		}
	}
}

// checkSecretFeature holds the secret scanning feature row to its counts, its
// page and the sweep's instant.
func checkSecretFeature(t *testing.T, feature sink.Point, open, read int64) {
	t.Helper()
	if feature.Fields["enabled"] != true || fieldInt(t, feature, "open_alerts") != open || fieldInt(t, feature, "alerts") != read {
		t.Errorf("secret scanning feature = %v, want %d open of %d read", feature.Fields, open, read)
	}
	if feature.Fields["url"] != "https://github.com/octocat/hello-world/security/secret-scanning" {
		t.Errorf("feature url = %v", feature.Fields["url"])
	}
	if !feature.Time.Equal(testNow) {
		t.Errorf("the feature is current state and is stamped now, got %s", feature.Time)
	}
}

// TestSecretScanningNeverAsksForTheSecret holds every list request to
// hide_secret=true, with a fake that sends the secret otherwise, and the row
// type to having nowhere a secret could be decoded into.
func TestSecretScanningNeverAsksForTheSecret(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[secretRow]()
	for field := range typ.Fields() {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name == "secret" {
			t.Errorf("secretRow.%s decodes the secret", field.Name)
		}
	}

	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	secretAlerts(f)
	f.file(secretLocationsPath, "secret_scanning_locations.json")
	points, err := Security{Walk: Unbounded}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	calls := f.calls(secretAlertsPath)
	if len(calls) == 0 {
		t.Fatal("the secret scanning list was never asked")
	}
	for _, r := range calls {
		if r.Query["hide_secret"] != "true" {
			t.Errorf("a list request asked without hide_secret=true: %v", r.Query)
		}
	}
	for _, p := range points {
		if strings.Contains(sink.LineProtocol(p), fakeSecret) {
			t.Errorf("%s carries the secret: %s", p.Measurement, sink.LineProtocol(p))
		}
	}
}

// TestSecretScanningWritesNoLocation holds every kind of location to reaching
// a point as its kind alone: no path, line, column, commit or blob.
func TestSecretScanningWritesNoLocation(t *testing.T) {
	t.Parallel()
	for want, loc := range map[string]map[string]any{
		"commit": {
			"path": "a/b.go", "start_line": 1, "end_line": 1, "start_column": 2, "end_column": 3,
			"blob_sha": "b10b", "blob_url": "https://api.github.com/b", "commit_sha": "c0ff33",
			"commit_url": "https://api.github.com/c", "html_url": "https://github.com/h",
		},
		"wiki_commit": {
			"path": "Home.md", "start_line": 1, "end_line": 1, "start_column": 2, "end_column": 3,
			"blob_sha": "b10b", "page_url": "https://github.com/o/r/wiki/Home", "commit_sha": "c0ff33",
			"commit_url": "https://github.com/o/r/wiki/Home/c0ff33",
		},
		"actions_log": {
			"path": "build/3_test.txt", "start_line": 1, "end_line": 1, "start_column": 2, "end_column": 3,
			"workflow_run_id": 12, "job_id": 34, "commit_sha": "c0ff33", "html_url": "https://github.com/h",
		},
		"issue_title":                 {"issue_title_url": "https://api.github.com/i", "html_url": "https://github.com/h"},
		"issue_body":                  {"issue_body_url": "https://api.github.com/i"},
		"issue_comment":               {"issue_comment_url": "https://api.github.com/i"},
		"discussion_title":            {"discussion_title_url": "https://github.com/d"},
		"discussion_body":             {"discussion_body_url": "https://github.com/d"},
		"discussion_comment":          {"discussion_comment_url": "https://github.com/d"},
		"pull_request_title":          {"pull_request_title_url": "https://api.github.com/p"},
		"pull_request_body":           {"pull_request_body_url": "https://api.github.com/p"},
		"pull_request_comment":        {"pull_request_comment_url": "https://api.github.com/p"},
		"pull_request_review":         {"pull_request_review_url": "https://api.github.com/p"},
		"pull_request_review_comment": {"pull_request_review_comment_url": "https://api.github.com/p"},
		noneTag:                       nil,
	} {
		var row secretRow
		answer, err := json.Marshal(map[string]any{"number": 9, "state": "open", "first_location_detected": loc})
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(answer, &row); err != nil {
			t.Fatal(err)
		}
		if got := locationKind(row.FirstLocation); got != want {
			t.Errorf("locationKind(%v) = %q, want %q", loc, got, want)
		}
		if (loc == nil) != (row.FirstLocation == nil) {
			t.Errorf("a location %v decoded as %v", loc, row.FirstLocation)
		}
		for k, v := range secretAlertFields(&row, 1) {
			text := fmt.Sprint(v)
			for _, leak := range []string{"a/b.go", "Home.md", "build/3_test.txt", "b10b", "c0ff33", "/wiki/", "api.github.com"} {
				if strings.Contains(text, leak) {
					t.Errorf("a %s location leaks %q into %s = %v", want, leak, k, v)
				}
			}
		}
	}

	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	secretAlerts(f)
	f.file(secretLocationsPath, "secret_scanning_locations.json")
	points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, points, "gh_secret_scanning_alert_item") {
		line := sink.LineProtocol(p)
		for _, leak := range []string{"notify.yml", ".env.example", "README.md", "af5626b4", "f14d7deb", "0d1c2b3a", "1a2b3c4d", "9f8e7d6c"} {
			if strings.Contains(line, leak) {
				t.Errorf("alert %s leaks %q: %s", p.Tags["number"], leak, line)
			}
		}
	}
}

// TestSecretScanningKeepsNoLocationInTheCache holds the client's kept answers,
// which the cache file writes to disk and the Action keeps in the repository's
// Actions cache, to holding no part of a location but the names of its keys,
// and a list answered 304 to rendering the same rows from what was kept.
func TestSecretScanningKeepsNoLocationInTheCache(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	const etag = `"secret-list"`
	var replayed atomic.Int32
	f.handle(secretAlertsPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			replayed.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		f.write(w, "secret_scanning_alerts.json")
	})
	f.file(secretLocationsPath, "secret_scanning_locations.json")

	first, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for _, a := range f.Client.Answers() {
		if !strings.Contains(a.URL, "/secret-scanning/alerts?") {
			continue
		}
		kept++
		for _, leak := range []string{"notify.yml", ".env.example", "af5626b4", "f14d7deb", "0d1c2b3a", "1a2b3c4d", "/git/blobs/", "/git/commits/"} {
			if strings.Contains(string(a.Body), leak) {
				t.Errorf("the kept answer of %s holds %q", a.URL, leak)
			}
		}
	}
	if kept == 0 {
		t.Fatal("the list was not kept, so the test proves nothing")
	}

	second, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Load() == 0 {
		t.Fatal("the second pass was not answered from the kept list")
	}
	want := only(t, first, "gh_secret_scanning_alert_item")
	got := only(t, second, "gh_secret_scanning_alert_item")
	if len(got) != len(want) {
		t.Fatalf("the replayed list wrote %d alerts, the first %d", len(got), len(want))
	}
	for i := range want {
		if sink.LineProtocol(got[i]) != sink.LineProtocol(want[i]) {
			t.Errorf("replayed %s\nfirst    %s", sink.LineProtocol(got[i]), sink.LineProtocol(want[i]))
		}
	}
}

// TestSecretScanningRefusedIsOff reads the two refusals measured on
// 2026-12-14 as the feature off, with no error, and pays each once a day.
func TestSecretScanningRefusedIsOff(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"Secret scanning is disabled on this repository.", "Not Found"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			dependabotAndCodeScanningOff(f)
			f.status(secretAlertsPath, http.StatusNotFound, reason)
			sc := Security{Refusals: &Refusals{For: 24 * time.Hour, now: func() time.Time { return testNow }}}
			for range 2 {
				points, err := sc.Collect(ctx(t), f.Client, testRepo, testNow)
				if err != nil {
					t.Fatalf("a refused list must not fail the sweep: %v", err)
				}
				feature := find(t, points, "gh_security_feature", map[string]string{"feature": "secret_scanning"})
				if feature.Fields["enabled"] != false || fieldInt(t, feature, "open_alerts") != 0 || fieldInt(t, feature, "alerts") != 0 {
					t.Errorf("refused feature = %v, want off and zero", feature.Fields)
				}
			}
			if n := len(f.calls(secretAlertsPath)); n != 1 {
				t.Errorf("the refused list was asked %d times in two passes, want once a day", n)
			}
		})
	}
}

// secretPage is a page of n made-up alerts, the newest updated first from
// start, numbered from first down.
func secretPage(first, n int, state string, start time.Time) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		at := start.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)
		out = append(out, map[string]any{
			"number": first - i, "state": state, "secret_type": "generic_secret",
			"created_at": at, "updated_at": at,
			"html_url": fmt.Sprintf("https://github.com/octocat/hello-world/security/secret-scanning/%d", first-i),
		})
	}
	return out
}

// TestSecretScanningOpenCount reads the open alerts to their end when the
// first page is full, and writes no count when that walk cannot finish: the
// open ones among the newest hundred would be written under the true count.
func TestSecretScanningOpenCount(t *testing.T) {
	t.Parallel()
	full := secretPage(200, 100, "resolved", testNow)
	for _, tc := range []struct {
		name string
		open func(w http.ResponseWriter)
		want int
	}{
		{"read to its end", func(w http.ResponseWriter) {
			encodeJSON(w, secretPage(30, 3, "open", testNow.AddDate(0, -6, 0)))
		}, 3},
		{"refused", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible"}`))
		}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			dependabotAndCodeScanningOff(f)
			f.handle(secretAlertsPath, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Query().Get("state") == "open" && r.URL.Query().Get("page") == "1":
					tc.open(w)
				case r.URL.Query().Get("state") == "open":
					_, _ = w.Write([]byte("[]"))
				default:
					encodeJSON(w, full)
				}
			})
			points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(only(t, points, "gh_secret_scanning_alert_item")); n != 100 {
				t.Errorf("got %d rows, want the hundred read", n)
			}
			feature := secretFeatureOf(points)
			switch {
			case tc.want < 0 && feature != nil:
				t.Errorf("a count the open walk could not finish was written: %v", feature.Fields)
			case tc.want >= 0 && feature == nil:
				t.Error("no feature row")
			case tc.want >= 0 && fieldInt(t, *feature, "open_alerts") != int64(tc.want):
				t.Errorf("open_alerts = %v, want %d, the open alerts behind the newest hundred", feature.Fields["open_alerts"], tc.want)
			}
		})
	}
}

// TestSecretScanningTotalIsTheLists: a sweep reads one page of a hundred, so
// a list longer than that is counted from its last page at per_page=1, as
// code scanning's is, and not written as the hundred read; a list that names
// no last page leaves the hundred, which says a hundred or more.
func TestSecretScanningTotalIsTheLists(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		last string
		want int64
	}{
		{"named", `<https://api.github.com/repositories/1/secret-scanning/alerts?per_page=1&hide_secret=true&page=2>; ` +
			`rel="next", <https://api.github.com/repositories/1/secret-scanning/alerts?per_page=1&hide_secret=true&page=250>; ` +
			`rel="last"`, 250},
		{"not named", "", 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			dependabotAndCodeScanningOff(f)
			asked := secretListOf250(t, f, tc.last)
			points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
			if err != nil {
				t.Fatal(err)
			}
			feature := secretFeatureOf(points)
			if feature == nil {
				t.Fatal("no feature row")
			}
			if got := fieldInt(t, *feature, "alerts"); got != tc.want || asked.Load() != 1 {
				t.Errorf("alerts = %d after %d total reads, want %d after one", got, asked.Load(), tc.want)
			}
			if got := fieldInt(t, *feature, "open_alerts"); got != 2 {
				t.Errorf("open_alerts = %d, want the two the open walk read", got)
			}
		})
	}
}

// secretListOf250 serves a secret scanning list of 250 alerts, two of them
// open, a full first page of a hundred and, at per_page=1, the Link last
// given, counting how often the total is asked.
func secretListOf250(t *testing.T, f *fixtureServer, last string) *atomic.Int32 {
	t.Helper()
	var asked atomic.Int32
	f.handle(secretAlertsPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("state") == "open":
			encodeJSON(w, secretPage(250, 2, "open", testNow))
		case q.Get("per_page") == "1":
			asked.Add(1)
			if q.Get("hide_secret") != "true" {
				t.Error("the total was asked without hide_secret=true")
			}
			if last != "" {
				w.Header().Set("Link", last)
			}
			encodeJSON(w, secretPage(250, 1, "open", testNow))
		default:
			w.Header().Set("Link", `<https://api.github.com/repositories/1/secret-scanning/alerts?per_page=100&page=2>; rel="next"`)
			encodeJSON(w, secretPage(250, 100, "resolved", testNow))
		}
	})
	return &asked
}

// secretFeatureOf is the secret scanning feature row among points, or nil.
func secretFeatureOf(points []sink.Point) *sink.Point {
	for i := range points {
		if points[i].Measurement == "gh_security_feature" && points[i].Tags["feature"] == "secret_scanning" {
			return &points[i]
		}
	}
	return nil
}

// TestSecretScanningLocations counts an alert's places from its own list when
// it has more than one, walked to a short page, and asks nothing when it has
// one.
func TestSecretScanningLocations(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	secretAlerts(f)
	many := make([]map[string]any, 0, 101)
	for i := range 101 {
		many = append(many, map[string]any{"type": "commit", "details": map[string]any{"path": fmt.Sprintf("f%d", i)}})
	}
	f.handle(secretLocationsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			encodeJSON(w, many[:100])
			return
		}
		encodeJSON(w, many[100:])
	})
	points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := fieldInt(t, find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "1"}), "locations"); n != 101 {
		t.Errorf("alert 1 locations = %d, want 101", n)
	}
	if n := len(f.calls(secretLocationsPath)); n != 2 {
		t.Errorf("the locations were asked %d times, want two pages", n)
	}
	for _, other := range []string{"3", "4"} {
		if n := len(f.calls("/repos/octocat/hello-world/secret-scanning/alerts/" + other + "/locations")); n != 0 {
			t.Errorf("alert %s, in one place, had its locations asked %d times", other, n)
		}
	}
}

// TestSecretScanningLocationsFailedWritesNoRowForThatAlert writes no row for
// an alert whose count could not be read, and keeps the others and the
// feature.
func TestSecretScanningLocationsFailedWritesNoRowForThatAlert(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	secretAlerts(f)
	f.status(secretLocationsPath, http.StatusBadRequest, "Bad Request")
	points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("a failed read of the locations must be returned")
	}
	items := only(t, points, "gh_secret_scanning_alert_item")
	if len(items) != 2 {
		t.Fatalf("got %d rows, want the two alerts whose count is known", len(items))
	}
	for _, p := range items {
		if p.Tags["number"] == "1" {
			t.Error("the alert whose locations failed has a row")
		}
	}
	checkSecretFeature(t, find(t, points, "gh_security_feature", map[string]string{"feature": "secret_scanning"}), 2, 3)
}

// TestSecretScanningReadsByUpdate orders the list by update, so a sweep sees
// an old alert resolved, and stops a bounded walk on updated_at.
func TestSecretScanningReadsByUpdate(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	f.handle(secretAlertsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") == "open" || r.URL.Query().Get("per_page") == "1" {
			// The open walk, and the total a walk that stopped early asks.
			_, _ = w.Write([]byte("[]"))
			return
		}
		switch r.URL.Query().Get("page") {
		case "1":
			encodeJSON(w, secretPage(300, 100, "resolved", testNow))
		case "2":
			// The second page reaches past the bound, which a third would not.
			encodeJSON(w, secretPage(200, 100, "resolved", testNow.Add(-100*time.Hour)))
		default:
			t.Errorf("page %s asked, past the bound", r.URL.Query().Get("page"))
			_, _ = w.Write([]byte("[]"))
		}
	})
	since := testNow.Add(-150 * time.Hour)
	if _, err := (Security{Walk: Walk{Pages: -1, Since: since}}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.calls(secretAlertsPath) {
		if r.Query["per_page"] == "1" {
			continue
		}
		if r.Query["sort"] != "updated" || r.Query["direction"] != "desc" {
			t.Errorf("asked %v, want the list newest updated first", r.Query)
		}
		if _, ok := r.Query["state"]; ok && r.Query["state"] != "open" {
			t.Errorf("asked state=%s: every state is asked by leaving it off", r.Query["state"])
		}
	}
}

// TestSecurityReadsSecretScanningWhenTheOthersFail: a Dependabot failure says
// nothing about the secret scanning list, which is read and travels with it.
func TestSecurityReadsSecretScanningWhenTheOthersFail(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status("/repos/octocat/hello-world/dependabot/alerts", http.StatusBadRequest, "Bad Request")
	secretAlerts(f)
	f.file(secretLocationsPath, "secret_scanning_locations.json")
	points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("the Dependabot failure must be returned")
	}
	if n := len(byMeasurement(points)["gh_secret_scanning_alert_item"]); n != 3 {
		t.Errorf("got %d secret scanning rows beside the failure, want 3", n)
	}
	find(t, points, "gh_security_feature", map[string]string{"feature": "secret_scanning"})
}
