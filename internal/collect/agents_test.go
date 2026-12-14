package collect

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// TestAgentTasksAreDatedWhenCreatedAndNeverNamed: one gh_agent_task row per
// task at its created_at, nanoseconds kept, with what moves after it as
// fields; the task's name and its sessions' prompts and names are in no tag
// and no field of any row.
func TestAgentTasksAreDatedWhenCreatedAndNeverNamed(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/agents/tasks", "agent_tasks.json")
	points, err := agentTasks(ctx(t), f.Client, Walk{}, map[string]string{"user": "octocat"})
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if len(points) != 2 {
		t.Fatalf("got %d rows, want one per task", len(points))
	}
	for _, p := range points {
		if p.Measurement != "gh_agent_task" || len(p.Tags) != 1 || p.Tags["user"] != "octocat" {
			t.Errorf("row %s %v, want gh_agent_task tagged by user alone", p.Measurement, p.Tags)
		}
		raw, marshalErr := json.Marshal(p)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if strings.Contains(string(raw), "PRIVATE") {
			t.Errorf("a row carries the task's name or a session's prompt: %s", raw)
		}
	}
	first := points[0]
	if want := time.Date(2026, 7, 1, 6, 37, 11, 872556995, time.UTC); !first.Time.Equal(want) {
		t.Errorf("first task dated %s, want its created_at %s", first.Time, want)
	}
	want := map[string]any{
		"tasks": 1, "state": "completed", "sessions": 2, "pulls": 1, "branches": 1,
		"archived": true, "in_repository": true, "repo_id": int64(1296269),
	}
	if fmt.Sprint(first.Fields) != fmt.Sprint(want) {
		t.Errorf("first task fields %v, want %v", first.Fields, want)
	}
	second := points[1]
	if second.Fields["in_repository"] != false || second.Fields["archived"] != false {
		t.Errorf("a task outside any repository and not archived: %v", second.Fields)
	}
	if _, named := second.Fields["repo_id"]; named {
		t.Errorf("repository id 0 is no repository, and got repo_id %v", second.Fields["repo_id"])
	}
	if q := f.calls("/agents/tasks")[0].Query; q["per_page"] != "100" {
		t.Errorf("asked %v, want a page of a hundred", q)
	}
}

// TestAgentTasksRefusedWriteNothing: a 404 or 403, an account without
// Copilot or a token without its scope, writes nothing and fails nothing.
func TestAgentTasksRefusedWriteNothing(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden} {
		f := newFixtureServer(t)
		f.status("/agents/tasks", code, "Not Found")
		points, err := agentTasks(ctx(t), f.Client, Walk{}, map[string]string{"user": "octocat"})
		if err != nil || len(points) != 0 {
			t.Errorf("%d: %d rows, err %v, want nothing and no failure", code, len(points), err)
		}
	}
}

// TestAgentTasksPageByCursor: the list pages by a cursor in the Link header,
// and page=2 answers an empty list, so a backfill follows the cursor and a
// sweep reads the first page alone.
func TestAgentTasksPageByCursor(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/agents/tasks", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			w.Header().Set("Link", `<https://api.github.com/agents/tasks?page=1&per_page=100>; rel="first", `+
				`<https://api.github.com/agents/tasks?cursor=d1.t2.abc%2Bdef&per_page=100>; rel="next"`)
		}
		f.write(w, "agent_tasks.json")
	})
	sweep, err := agentTasks(ctx(t), f.Client, Walk{}, map[string]string{"user": "octocat"})
	if err != nil || len(sweep) != 2 || len(f.calls("/agents/tasks")) != 1 {
		t.Fatalf("a sweep read %d rows in %d requests, err %v, want the first page alone",
			len(sweep), len(f.calls("/agents/tasks")), err)
	}
	all, err := agentTasks(ctx(t), f.Client, Walk{Pages: -1}, map[string]string{"user": "octocat"})
	if err != nil || len(all) != 4 {
		t.Fatalf("a backfill read %d rows, err %v, want both pages", len(all), err)
	}
	calls := f.calls("/agents/tasks")
	if len(calls) != 3 || calls[2].Query["cursor"] != "d1.t2.abc+def" {
		t.Errorf("calls %+v, want the second page asked by its cursor", calls)
	}
}

// TestASpentMissionControlKeepsTheProfilesOtherRows: the agent tasks are
// asked last and on a bucket of their own, so a refusal there hands up the
// error with every other row the pass read.
func TestASpentMissionControlKeepsTheProfilesOtherRows(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/gists", "gists.json")
	f.handle("/agents/tasks", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-ratelimit-resource", "mission_control")
		w.Header().Set("x-ratelimit-remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	})
	points, err := Profile{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if limited, ok := errors.AsType[*ghapi.RateLimitedError](err); !ok || limited.Resource != "mission_control" {
		t.Fatalf("err = %v, want mission_control's rate limit handed up", err)
	}
	if len(only(t, points, "gh_gist")) == 0 {
		t.Errorf("the gists were dropped with the agent tasks' refusal")
	}
}
