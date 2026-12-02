package ghapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	generatePath = "/repos/o/n/dependency-graph/sbom/generate-report"
	fetchPath    = "/repos/o/n/dependency-graph/sbom/fetch-report/85474f49"
)

// reportBody is the part of an answer these tests decode.
type reportBody struct {
	URL      string           `json:"sbom_url"`
	Packages []map[string]any `json:"packages"`
}

// TestGetFreshNeitherAsksConditionallyNorStores: the address a 201 names is
// one report's, and replaying it later would name a report GitHub has thrown
// away.
func TestGetFreshNeitherAsksConditionallyNorStores(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("If-None-Match") != "" {
			t.Error("asked conditionally for a report that is made by asking")
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		rateHeaders(w, "dependency_sbom", 100, 98, time.Now().Add(time.Minute))
		w.Header().Set("ETag", `"fresh"`)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sbom_url":"https://api.github.com/x"}`))
	})
	for range 2 {
		var out reportBody
		if err := c.GetFresh(context.Background(), generatePath, &out); err != nil {
			t.Fatal(err)
		}
		if out.URL != "https://api.github.com/x" {
			t.Errorf("decoded %+v", out)
		}
	}
	if calls.Load() != 2 || c.CacheStats().Entries != 0 {
		t.Errorf("%d requests and %d cached entries, want 2 and 0", calls.Load(), c.CacheStats().Entries)
	}
	if st, ok := c.RateFor("dependency_sbom"); !ok || st.Remaining != 98 {
		t.Errorf("the bucket the answer named was not read: %+v", st)
	}
}

// reportServer is an API that redirects a report to storage on another host.
func reportServer(t *testing.T, storage http.HandlerFunc) (c *Client, api, authorized *atomic.Int32) {
	t.Helper()
	api, authorized = &atomic.Int32{}, &atomic.Int32{}
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authorized.Add(1)
		}
		storage(w, r)
	}))
	t.Cleanup(blob.Close)
	c, _ = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		api.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("the API was asked without the token: %q", r.Header.Get("Authorization"))
		}
		rateHeaders(w, "core", 5000, 4000, time.Now().Add(time.Hour))
		http.Redirect(w, r, blob.URL+"/sbom.json?sig=signed", http.StatusFound)
	})
	c.SetRetryPause(0)
	return c, api, authorized
}

// TestGetReportLeavesTheTokenAtTheAPI: the signed URL is its own credential,
// and the storage host is not GitHub's API. Storage answered an Authorization
// header 401 when it was measured, and a retry must not bring one either.
func TestGetReportLeavesTheTokenAtTheAPI(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	c, api, authorized := reportServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sig") != "signed" {
			t.Errorf("the signature was lost: %s", r.URL.RawQuery)
		}
		if asked.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(`{"packages":[{"name":"left-pad"}]}`))
	})
	var out reportBody
	if err := c.GetReport(context.Background(), fetchPath, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Packages) != 1 {
		t.Errorf("decoded %+v, want the one package", out)
	}
	if api.Load() != 1 || asked.Load() != 2 || authorized.Load() != 0 {
		t.Errorf("%d API requests, %d storage requests, %d of them with the token; want 1, 2 and 0",
			api.Load(), asked.Load(), authorized.Load())
	}
	if c.CacheStats().Entries != 0 {
		t.Error("a report was cached under an address that is used once")
	}
}

// TestGetReportIsNotCutShort: a job log is cut at eight megabytes and a report
// cannot be, because half a JSON document is none.
func TestGetReportIsNotCutShort(t *testing.T) {
	t.Parallel()
	const size = 9 << 20
	c, _, _ := reportServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"packages":[{"name":"` + strings.Repeat("a", size) + `"}]}`))
	})
	var out reportBody
	if err := c.GetReport(context.Background(), fetchPath, &out); err != nil {
		t.Fatal(err)
	}
	if name, _ := out.Packages[0]["name"].(string); len(name) != size {
		t.Errorf("read %d bytes of the name, want %d", len(name), size)
	}
}

// TestGetReportSaysWhenItIsNotReady: a 202, and a 201 that carries no report,
// are GitHub still building it, with the wait it asked for.
func TestGetReportSaysWhenItIsNotReady(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		header string
		want   time.Duration
	}{
		{http.StatusAccepted, "1", time.Second},
		{http.StatusCreated, "30", 30 * time.Second},
		{http.StatusAccepted, "", 0},
		{http.StatusAccepted, "Wed, 02 Dec 2026 19:02:16 GMT", 0},
	} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{}`))
		})
		err := c.GetReport(context.Background(), fetchPath, &reportBody{})
		pending, ok := errors.AsType[*NotReadyError](err)
		if !ok || pending.RetryAfter != tc.want || pending.Path != fetchPath {
			t.Errorf("%d with Retry-After %q: err = %v (%+v), want not ready after %s", tc.status, tc.header, err, pending, tc.want)
		}
	}
}

// TestGetReportStatusMapping: what is not a report, from either host.
func TestGetReportStatusMapping(t *testing.T) {
	t.Parallel()
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"SBOM report not found or has expired."}`, http.StatusNotFound)
	})
	err := c.GetReport(context.Background(), fetchPath, &reportBody{})
	gone, ok := errors.AsType[*UnavailableError](err)
	if !ok || gone.Status != http.StatusNotFound || gone.Reason != "SBOM report not found or has expired." {
		t.Errorf("an expired report: %v", err)
	}

	denied, _, _ := reportServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "<Error/>", http.StatusUnauthorized)
	})
	err = denied.GetReport(context.Background(), fetchPath, &reportBody{})
	if e, isStatus := errors.AsType[*StatusError](err); !isStatus || e.Code != http.StatusUnauthorized {
		t.Errorf("a storage 401: %v", err)
	}

	text, _, _ := reportServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>"))
	})
	if err = text.GetReport(context.Background(), fetchPath, &reportBody{}); err == nil {
		t.Error("a page that is not JSON was taken for a report")
	}

	loop, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", fetchPath)
		w.WriteHeader(http.StatusFound)
	})
	if err = loop.GetReport(context.Background(), fetchPath, &reportBody{}); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Errorf("a redirect to itself: %v", err)
	}
}

// TestTheReportCallsAreBraked: both spend the budget, so a budget at its
// reserve stops both before they are sent.
func TestTheReportCallsAreBraked(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		rateHeaders(w, "core", 5000, 10, time.Now().Add(time.Hour))
		_, _ = w.Write([]byte(`{}`))
	})
	c.SetReserve(500, false)
	if err := c.GetFresh(context.Background(), generatePath, nil); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"GetFresh":  c.GetFresh(context.Background(), generatePath, nil),
		"GetReport": c.GetReport(context.Background(), fetchPath, nil),
	} {
		if _, ok := errors.AsType[*RateLimitedError](err); !ok {
			t.Errorf("%s at the reserve: %v, want the brake", name, err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d requests, want the one that read the budget", calls.Load())
	}
}

// TestEnterpriseServerIsToldByItsHeader: the header names the server whatever
// the status, and a base URL that is not github.com does not.
func TestEnterpriseServerIsToldByItsHeader(t *testing.T) {
	t.Parallel()
	version := ""
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if version != "" {
			w.Header().Set("X-GitHub-Enterprise-Version", version)
		}
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	_ = c.GetFresh(context.Background(), generatePath, nil)
	if c.EnterpriseServer() {
		t.Error("a proxy in front of github.com was taken for GitHub Enterprise Server")
	}
	version = "3.19.2"
	_ = c.GetFresh(context.Background(), generatePath, nil)
	if !c.EnterpriseServer() {
		t.Error("an answer naming its version was not taken for GitHub Enterprise Server")
	}
	version = ""
	_ = c.GetFresh(context.Background(), generatePath, nil)
	if !c.EnterpriseServer() {
		t.Error("an answer without the header unsaid what another had said")
	}
}

// renamed is an API under a path of its own, as GitHub Enterprise Server's is,
// that knows a repository by another name than it is asked for: every read
// under the old name is redirected to the repository's number, and the answer
// there comes from answer. Anything outside the API's path is storage on the
// same host. It keeps every request as "path: Authorization".
func renamed(t *testing.T, answer http.HandlerFunc) (c *Client, asked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+": "+r.Header.Get("Authorization"))
		mu.Unlock()
		if rest, old := strings.CutPrefix(r.URL.Path, "/api/v3/repos/o/old/"); old {
			rateHeaders(w, "core", 5000, 4000, time.Now().Add(time.Hour))
			w.Header().Set("Location", "/api/v3/repositories/401025/"+rest)
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	c = New("test-token", time.Second)
	c.SetBaseURL(srv.URL + "/api/v3")
	c.SetRetryPause(0)
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// TestARenamedRepositoryKeepsItsToken: GitHub answers a read under an old name
// with a 301 to the repository's number, on its own host, as measured on
// github/hub on 2026-12-02. Without the token there a private repository is a
// 404 and a public one is read from the anonymous budget of sixty an hour,
// which the client would then take for its own and stop at.
func TestARenamedRepositoryKeepsItsToken(t *testing.T) {
	t.Parallel()
	c, asked := renamed(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			rateHeaders(w, "core", 60, 0, time.Now().Add(time.Hour))
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		rateHeaders(w, "core", 5000, 3999, time.Now().Add(time.Hour))
		_, _ = w.Write([]byte(`{"packages":[{"name":"left-pad"}]}`))
	})
	var out reportBody
	if err := c.GetReport(context.Background(), "/repos/o/old/report", &out); err != nil || len(out.Packages) != 1 {
		t.Errorf("the report under the old name: %+v, %v", out, err)
	}
	if text, err := c.GetTextAs(context.Background(), "/repos/o/old/commits/HEAD", ""); err != nil || text == "" {
		t.Errorf("the text under the old name: %q, %v", text, err)
	}
	if st, _ := c.RateFor("core"); st.Limit != 5000 || st.Remaining != 3999 {
		t.Errorf("the budget is %+v, want the token's own", st)
	}
	for _, r := range asked() {
		if !strings.HasSuffix(r, ": Bearer test-token") {
			t.Errorf("%s, want the token on every request to the API", r)
		}
	}
}

// TestTheTokenStopsWhereTheAPIDoes: an Enterprise Server may keep its storage
// on its own host, outside the API's path, and a signed URL there is its own
// credential. What storage redirects to is not sent the token either, the API
// included: from there on somebody else is choosing the address.
func TestTheTokenStopsWhereTheAPIDoes(t *testing.T) {
	t.Parallel()
	c, asked := renamed(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/repositories/401025/report":
			http.Redirect(w, r, "/storage/sbom.json?sig=signed", http.StatusFound)
		case "/storage/sbom.json":
			http.Redirect(w, r, "/api/v3/elsewhere", http.StatusFound)
		default:
			_, _ = w.Write([]byte(`{"packages":[]}`))
		}
	})
	if err := c.GetReport(context.Background(), "/repos/o/old/report", &reportBody{}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/api/v3/repos/o/old/report: Bearer test-token",
		"/api/v3/repositories/401025/report: Bearer test-token",
		"/storage/sbom.json: ",
		"/api/v3/elsewhere: ",
	}
	if got := asked(); !slices.Equal(got, want) {
		t.Errorf("asked\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestARedirectInsideTheAPIIsBraked: the hop is charged like any request, so
// a redirect that took the budget to its reserve stops it.
func TestARedirectInsideTheAPIIsBraked(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		rateHeaders(w, "core", 5000, 10, time.Now().Add(time.Hour))
		http.Redirect(w, r, "/repositories/401025/report", http.StatusMovedPermanently)
	})
	c.SetReserve(500, false)
	err := c.GetReport(context.Background(), fetchPath, nil)
	if _, ok := errors.AsType[*RateLimitedError](err); !ok || calls.Load() != 1 {
		t.Errorf("%d requests, err = %v; want the brake before the second", calls.Load(), err)
	}
}
