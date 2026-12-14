package collect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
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
		_ = json.NewEncoder(w).Encode(alerts)
	})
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
		keys := slices.Sorted(func(yield func(string) bool) {
			for k := range p.Tags {
				if !yield(k) {
					return
				}
			}
		})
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

	bypassed := find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "4"})
	if !bypassed.Time.Equal(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("alert 4 dated %s, want when it was raised", bypassed.Time)
	}
	for k, want := range map[string]any{
		"alert_state": "open", "resolution": "open", "validity": "active",
		"push_protection_bypassed": true, "bypassed_by": "monalisa", "bypass_reviewer": "hubot",
		"assignee": "octocat", "publicly_leaked": false, "multi_repo": false,
		"first_location": "issue_body", "secret_name": "GitHub Personal Access Token", "provider": "GitHub",
	} {
		if bypassed.Fields[k] != want {
			t.Errorf("alert 4 %s = %v, want %v", k, bypassed.Fields[k], want)
		}
	}
	if fieldInt(t, bypassed, "locations") != 1 {
		t.Errorf("alert 4 locations = %v, want the one it was first found in", bypassed.Fields["locations"])
	}
	if _, ok := bypassed.Fields["seconds_to_resolve"]; ok {
		t.Error("an open alert carries a time to resolve")
	}

	resolved := find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "3"})
	for k, want := range map[string]any{
		"alert_state": "resolved", "resolution": "revoked", "validity": "inactive",
		"resolved_by": "octocat", "resolution_comment": "rotated the webhook",
		"push_protection_bypassed": false, "first_location": "commit",
	} {
		if resolved.Fields[k] != want {
			t.Errorf("alert 3 %s = %v, want %v", k, resolved.Fields[k], want)
		}
	}
	if fieldInt(t, resolved, "seconds_to_resolve") != 24*3600 {
		t.Errorf("alert 3 seconds_to_resolve = %v, want a day", resolved.Fields["seconds_to_resolve"])
	}
	for _, k := range []string{"bypassed_by", "bypass_reviewer", "assignee"} {
		if _, ok := resolved.Fields[k]; ok {
			t.Errorf("alert 3 carries %s, which GitHub sent null", k)
		}
	}
	if leaked := find(t, points, "gh_secret_scanning_alert_item", map[string]string{"number": "1"}); leaked.Fields["validity"] != "unknown" || leaked.Fields["publicly_leaked"] != true {
		t.Errorf("alert 1 = %v", leaked.Fields)
	}

	feature := find(t, points, "gh_security_feature", map[string]string{"feature": "secret_scanning"})
	if feature.Fields["enabled"] != true || fieldInt(t, feature, "open_alerts") != 2 || fieldInt(t, feature, "alerts") != 3 {
		t.Errorf("secret scanning feature = %v", feature.Fields)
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
	for i := range typ.NumField() {
		if name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ","); name == "secret" {
			t.Errorf("secretRow.%s decodes the secret", typ.Field(i).Name)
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
		if got := locationKind(loc); got != want {
			t.Errorf("locationKind(%v) = %q, want %q", loc, got, want)
		}
		row := secretRow{Number: 9, State: "open", FirstLocation: loc}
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
			_ = json.NewEncoder(w).Encode(secretPage(30, 3, "open", testNow.AddDate(0, -6, 0)))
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
					_ = json.NewEncoder(w).Encode(full)
				}
			})
			points, err := Security{}.Collect(ctx(t), f.Client, testRepo, testNow)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(only(t, points, "gh_secret_scanning_alert_item")); n != 100 {
				t.Errorf("got %d rows, want the hundred read", n)
			}
			var feature *sink.Point
			for i := range points {
				if points[i].Measurement == "gh_security_feature" && points[i].Tags["feature"] == "secret_scanning" {
					feature = &points[i]
				}
			}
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

// TestSecretScanningLocations counts an alert's places from its own list when
// it has more than one, asks nothing when it has one, and writes no row for an
// alert whose count could not be read, keeping the others and the feature.
func TestSecretScanningLocations(t *testing.T) {
	t.Parallel()
	t.Run("walked to a short page", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		dependabotAndCodeScanningOff(f)
		secretAlerts(f)
		var many []map[string]any
		for i := range 101 {
			many = append(many, map[string]any{"type": "commit", "details": map[string]any{"path": fmt.Sprintf("f%d", i)}})
		}
		f.handle(secretLocationsPath, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "1" {
				_ = json.NewEncoder(w).Encode(many[:100])
				return
			}
			_ = json.NewEncoder(w).Encode(many[100:])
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
	})
	t.Run("a failure writes no row for that alert", func(t *testing.T) {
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
		feature := find(t, points, "gh_security_feature", map[string]string{"feature": "secret_scanning"})
		if fieldInt(t, feature, "open_alerts") != 2 {
			t.Errorf("feature = %v, want the open count whatever the locations answered", feature.Fields)
		}
	})
}

// TestSecretScanningReadsByUpdate orders the list by update, so a sweep sees
// an old alert resolved, and stops a bounded walk on updated_at.
func TestSecretScanningReadsByUpdate(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	dependabotAndCodeScanningOff(f)
	f.handle(secretAlertsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") == "open" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		switch r.URL.Query().Get("page") {
		case "1":
			_ = json.NewEncoder(w).Encode(secretPage(300, 100, "resolved", testNow))
		case "2":
			// The second page reaches past the bound, which a third would not.
			_ = json.NewEncoder(w).Encode(secretPage(200, 100, "resolved", testNow.Add(-100*time.Hour)))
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
