package sink

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Graphite writes the plaintext protocol over TCP: one "path value timestamp"
// line per numeric field.
//
// Graphite keeps a point at the time it was given, so the raw dated points go
// out as they are and the traffic window lands on its own days. There is no
// idempotency to speak of: writing the same point twice overwrites the same
// slot of the same whisper file, which is what a rewrite of the window wants.
//
// The metric path is the dashboard's contract, so it is fixed:
//
//	<prefix>.<measurement without gh_>.<tag values, in key order>.<field>
//
// Every tag value is one node. They are ordered by tag key, never by the
// order a collector happened to set them, and an empty value is written as
// "none" so a measurement's depth never changes from one point to the next.
// A node keeps ASCII letters, digits, "_", "-" and ":"; everything else,
// the dot, the space and the slash in "owner/repo" included, becomes "_",
// because a dot would split the node and a slash would nest a directory.
type Graphite struct {
	Addr   string
	Prefix string
	Batch  int
	// Timeout bounds the dial and each write.
	Timeout time.Duration

	mu   sync.Mutex
	conn net.Conn
}

// NewGraphite returns a sink. A zero batch means 1000 lines per write.
func NewGraphite(addr, prefix string, batch int, timeout time.Duration) *Graphite {
	if prefix == "" {
		prefix = "github"
	}
	if batch <= 0 {
		batch = 1000
	}
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &Graphite{Addr: addr, Prefix: prefix, Batch: batch, Timeout: timeout}
}

func (g *Graphite) Name() string { return "graphite" }

func (g *Graphite) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == nil {
		return nil
	}
	err := g.conn.Close()
	g.conn = nil
	return err
}

// Write sends one metric per numeric field. A point whose fields are all
// strings, or all shadowed by a tag of the same name, produces no line at all
// and is not counted as written; the count is points, not lines, since a point
// here is several metrics.
func (g *Graphite) Write(ctx context.Context, points []Point) (int, error) {
	lines, ends := g.render(points)
	g.mu.Lock()
	defer g.mu.Unlock()
	for start := 0; start < len(lines); start += g.Batch {
		end := min(start+g.Batch, len(lines))
		if err := g.send(ctx, strings.Join(lines[start:end], "")); err != nil {
			// Every line before this batch went out, so what landed is every
			// point whose last line did. A point split across the failed
			// batch did not land whole and is not counted.
			return pointsSentBefore(ends, start), err
		}
	}
	return len(ends), nil
}

// render turns the batch into lines and says where each point's lines end,
// for the points that rendered any.
//
// The ends are what let a write that fails partway be counted in points. A
// point here is a variable number of lines, so the share of the lines that
// went out is not the share of the points: one point rendering a thousand
// lines and ninety nine rendering one apiece made that estimate answer ninety
// where a single point had landed.
func (g *Graphite) render(points []Point) (lines []string, ends []int) {
	for _, p := range points {
		stamp := stampOf(p).Unix()
		before := len(lines)
		for _, field := range sortedKeys(p.Fields) {
			if _, clash := p.Tags[field]; clash {
				continue // the same rule as the line protocol: the tag wins
			}
			v, ok := scalar(p.Fields[field])
			if !ok || Identifier(p.Measurement, field) {
				continue // a string is not a metric, and an id is no quantity
			}
			lines = append(lines, fmt.Sprintf("%s %s %d\n", graphitePath(g.Prefix, p, field), formatFloat(v), stamp))
		}
		if len(lines) > before {
			ends = append(ends, len(lines))
		}
	}
	return lines, ends
}

// pointsSentBefore counts the points whose lines all fall before line `start`,
// which is how many landed when the batch beginning there failed. `ends` rises,
// so it is the position where start+1 would be inserted.
func pointsSentBefore(ends []int, start int) int {
	return sort.SearchInts(ends, start+1)
}

// send writes one payload, reconnecting once if the socket has gone.
//
// A write to a socket the far side has already closed succeeds the first time
// and fails on the next, when the reset has come back. So one retry on a fresh
// connection is part of the protocol here, not optimism.
func (g *Graphite) send(ctx context.Context, payload string) error {
	var last error
	for range 2 {
		if err := g.dial(ctx); err != nil {
			return fmt.Errorf("graphite write: %w", err)
		}
		_ = g.conn.SetWriteDeadline(time.Now().Add(g.Timeout))
		_, err := io.WriteString(g.conn, payload)
		if err == nil {
			return nil
		}
		last = err
		_ = g.conn.Close()
		g.conn = nil
	}
	return fmt.Errorf("graphite write: %w", last)
}

func (g *Graphite) dial(ctx context.Context) error {
	if g.conn != nil {
		return nil
	}
	conn, err := (&net.Dialer{Timeout: g.Timeout}).DialContext(ctx, "tcp", g.Addr)
	if err != nil {
		return err
	}
	g.conn = conn
	return nil
}

func graphitePath(prefix string, p Point, field string) string {
	parts := make([]string, 0, len(p.Tags)+3)
	parts = append(parts, prefix, graphiteNode(strings.TrimPrefix(p.Measurement, "gh_")))
	for _, k := range sortedKeys2(p.Tags) {
		parts = append(parts, graphiteNode(p.Tags[k]))
	}
	parts = append(parts, graphiteNode(field))
	return strings.Join(parts, ".")
}

func graphiteNode(s string) string {
	if s == "" {
		return "none"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '_', r == '-', r == ':':
			return r
		}
		return '_'
	}, s)
}

// identifiers is the numeric fields Graphite does not write, by measurement,
// with "" for every measurement: an id is there to join one row to another,
// and a path holds one number a second with nothing to join it to, so its
// whisper file would be a series of meaningless values. Only the ids 2.10.0
// added are here, job_id and a step's run_id, which no path ever held: run_id
// on a run, a job or an artifact has been a path since the first release, and
// suite_id on a rule suite or failure since 2.9.0, and leaving either out now
// would end a series somebody may chart. Nor is repo_id under "": gh_repo and
// gh_repo_total have written it as a path since the first release, and only
// the five account-wide measurements 2.11.0 gave it leave it out.
//
// The ids of accounts and items 2.12.0 writes beside each login it moved out
// of the tags are here too, each under its measurement and not under "":
// actor_id on gh_rule_suite and gh_ruleset_version has been a path since
// 2.9.0 and stays one.
var identifiers = map[string][]string{
	"":                         {"job_id"},
	"gh_workflow_step":         {"run_id"},
	"gh_star_given":            {"repo_id"},
	"gh_external_contribution": {"repo_id"},
	"gh_upstream_repo":         {"repo_id"},
	"gh_discussion_comment":    {"repo_id", "author_id"},
	"gh_notification":          {"repo_id"},
	"gh_star":                  {"stargazer_id"},
	"gh_fork":                  {"fork_id", "forked_by_id"},
	"gh_issue":                 {"author_id"},
	"gh_pull_request":          {"author_id"},
	"gh_pull_request_review":   {"author_id", "reviewer_id", "review_id"},
	"gh_review_thread":         {"author_id"},
	"gh_discussion":            {"author_id"},
	"gh_issue_event":           {"actor_id", "mentioned_id", "requested_reviewer_id", "review_requester_id"},
	"gh_rule_failure":          {"actor_id"},
	"gh_sponsorship":           {"party_id"},
	// New in 2.12.0, so no path of them was ever written.
	"gh_sponsors_activity": {"party_id"},
	"gh_agent_task":        {"repo_id"},
	"gh_org_installation":  {"app_id"},
}

// Identifier says whether a field of a measurement is an id Graphite leaves
// out (see identifiers).
func Identifier(measurement, field string) bool {
	return slices.Contains(identifiers[""], field) || slices.Contains(identifiers[measurement], field)
}
