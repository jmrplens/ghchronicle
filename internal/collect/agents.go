package collect

import (
	"context"
	"net/url"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// agentTasksPath is the account's Copilot cloud agent tasks, a public preview.
// It is charged to a bucket of its own, mission_control, sixty an hour, which
// GET /rate_limit does not list; the brake knows it by this path.
const agentTasksPath = "/agents/tasks?per_page=100"

// agentTask is what a row is made of. The task's name and every session's
// prompt are deliberately not decoded: both are free text the account typed
// to the agent, private, and no store is the place for them. Measured on
// 2026-12-14, the names of seven tasks were a session title each, and the
// detail endpoint's sessions carry the prompt in full.
type agentTask struct {
	State        string     `json:"state"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	ArchivedAt   *time.Time `json:"archived_at"`
	SessionCount int        `json:"session_count"`
	Repository   struct {
		ID int64 `json:"id"`
	} `json:"repository"`
	Artifacts []struct {
		Type string `json:"type"`
	} `json:"artifacts"`
}

// agentTasks is one gh_agent_task row per task of Copilot's cloud agent,
// dated when the task was created, its own instant.
//
// Everything that moves after that instant is a field: the state above all,
// which a task changes for days after it was created (of the seven on
// record, five ended canceled, one idle and one completed). The list is
// ordered by update, newest first, and pages by a cursor in the Link header,
// not by page number: page=2 answered an empty list on 2026-12-14 where the
// cursor answered the next task. A sweep reads the first page of a hundred, which
// is every task this account has made, and a backfill every page.
//
// A 403 or 404 is taken as an account with nothing here: one without
// Copilot, or a GitHub Enterprise Server, which has no such API. Neither was
// measured, nor whether any scope matters: the one answer read, on
// 2026-12-14, named no scope it accepts (X-Accepted-Oauth-Scopes empty).
// Any other failure, a spent mission_control bucket included, is handed up
// with the rows already read.
func agentTasks(ctx context.Context, c *ghapi.Client, w Walk, base map[string]string) ([]sink.Point, error) {
	var points []sink.Point
	cursor := ""
	most := w.limit(1)
	for page := 1; page <= most; page++ {
		path := agentTasksPath
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var res struct {
			Tasks []agentTask `json:"tasks"`
		}
		link, _, err := c.GetJSON(ctx, path, &res, "")
		if err != nil {
			if isSkippable(err) {
				return points, nil
			}
			return points, err
		}
		for i := range res.Tasks {
			if p, ok := agentTaskPoint(&res.Tasks[i], base); ok {
				points = append(points, p)
			}
		}
		cursor = linkCursor(link, "cursor")
		if cursor == "" || len(res.Tasks) == 0 {
			break
		}
		if w.past(res.Tasks[len(res.Tasks)-1].UpdatedAt) {
			break
		}
	}
	return points, nil
}

// agentTaskPoint renders one task. A task with no creation date has no
// instant to be dated at and is left out rather than stamped now, where a
// later read would put it at another instant.
func agentTaskPoint(t *agentTask, base map[string]string) (sink.Point, bool) {
	if t.CreatedAt.IsZero() {
		return sink.Point{}, false
	}
	var pulls, branches int
	for _, a := range t.Artifacts {
		switch a.Type {
		case "pull":
			pulls++
		case "branch":
			branches++
		}
	}
	fields := map[string]any{
		"tasks":    1,
		"state":    t.State,
		"sessions": t.SessionCount,
		"pulls":    pulls,
		"branches": branches,
		"archived": t.ArchivedAt != nil,
		// A task started outside any repository names repository id 0: four
		// of the seven on record. The id is written only where there is one,
		// and no name is looked up for it, since a name is what a rename
		// changes and the id is what the repository rows already carry.
		"in_repository": t.Repository.ID != 0,
	}
	if t.Repository.ID != 0 {
		fields["repo_id"] = t.Repository.ID
	}
	return sink.Point{
		Measurement: "gh_agent_task",
		Tags:        merge(base),
		Fields:      fields,
		Time:        t.CreatedAt,
	}, true
}

// linkCursor is the value of one query parameter in the Link header's next
// address, or empty when there is no next page. The agent tasks list names
// its cursor `cursor`, where the Dependabot and advisory lists name theirs
// `after` (see afterCursor).
func linkCursor(link, param string) string {
	for _, part := range splitLinks(link) {
		if part.rel != "next" {
			continue
		}
		u, err := url.Parse(part.url)
		if err != nil {
			return ""
		}
		return u.Query().Get(param)
	}
	return ""
}
