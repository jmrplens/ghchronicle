package ghapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestTheAgentTasksAreBrakedOnTheirOwnBucket: Copilot's agent tasks API is
// charged to mission_control, sixty an hour, and the brake has to read that
// bucket for it. A spent mission_control stops the next /agents request
// before it is sent, also when the request is the absolute address a Link
// header named, and leaves core alone; a spent core does not stop /agents.
func TestTheAgentTasksAreBrakedOnTheirOwnBucket(t *testing.T) {
	t.Parallel()
	reset := time.Now().Add(time.Hour)
	var agents, core atomic.Int32
	c, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/agents/") {
			agents.Add(1)
			rateHeaders(w, "mission_control", 60, 3, reset)
			_, _ = w.Write([]byte(`{"tasks":[]}`))
			return
		}
		core.Add(1)
		rateHeaders(w, "core", 5000, 4999, reset)
		_, _ = w.Write([]byte(`{}`))
	})
	c.SetReserve(100, false)
	if _, _, err := c.GetJSON(context.Background(), "/agents/tasks?per_page=100", &struct{}{}, ""); err != nil {
		t.Fatal(err)
	}
	// Three left of sixty is under a fifth of the bucket, the reserve
	// scaled to it.
	for _, path := range []string{"/agents/tasks?per_page=100&cursor=x", srv.URL + "/agents/tasks?cursor=y"} {
		_, _, err := c.GetJSON(context.Background(), path, &struct{}{}, "")
		limited, ok := errors.AsType[*RateLimitedError](err)
		if !ok || limited.Resource != "mission_control" {
			t.Errorf("%s with mission_control spent: err = %v, want a RateLimitedError on mission_control", path, err)
		}
	}
	if n := agents.Load(); n != 1 {
		t.Errorf("the server saw %d agent task requests, want the brake to stop the second and third", n)
	}
	if _, _, err := c.GetJSON(context.Background(), "/user", &struct{}{}, ""); err != nil {
		t.Errorf("core is not mission_control: %v", err)
	}

	spent, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/agents/") {
			rateHeaders(w, "mission_control", 60, 59, reset)
			_, _ = w.Write([]byte(`{"tasks":[]}`))
			return
		}
		rateHeaders(w, "core", 5000, 10, reset)
		_, _ = w.Write([]byte(`{}`))
	})
	spent.SetReserve(100, false)
	if _, _, err := spent.GetJSON(context.Background(), "/user", &struct{}{}, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := spent.GetJSON(context.Background(), "/agents/tasks?per_page=100", &struct{}{}, ""); err != nil {
		t.Errorf("a spent core stopped the agent tasks, which it does not pay for: %v", err)
	}
}

// TestBucketOf pins which paths charge which bucket.
func TestBucketOf(t *testing.T) {
	t.Parallel()
	c := New("t", 0)
	for path, want := range map[string]string{
		"/agents/tasks?per_page=100":             "mission_control",
		"/agents?x=1":                            "mission_control",
		defaultBase + "/agents/tasks?cursor=abc": "mission_control",
		"/agentsx/tasks":                         "core",
		"/search/issues?q=a":                     "search",
		defaultBase + "/search/commits?q=a":      "search",
		"/graphql":                               "graphql",
		"/user/packages?package_type=container":  "core",
		"/repos/o/r/agents/tasks":                "core",
	} {
		if got := c.bucketOf(path); got != want {
			t.Errorf("bucketOf(%q) = %q, want %q", path, got, want)
		}
	}
}
