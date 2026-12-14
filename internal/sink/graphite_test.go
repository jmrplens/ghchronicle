package sink

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// graphiteServer accepts connections and keeps what each one sent.
type graphiteServer struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []string
	wg    sync.WaitGroup
}

func newGraphiteServer(t *testing.T) *graphiteServer {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &graphiteServer{ln: ln}
	// One goroutine, connections read one after another: the tests write
	// serially and close each socket before the next, and a serial reader
	// keeps the wait group free of a concurrent Add.
	s.wg.Go(s.accept)
	return s
}

// accept records every connection until the listener is closed.
func (s *graphiteServer) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		raw, _ := io.ReadAll(c)
		// The far side has already finished; a close error here says
		// nothing the recorded payload does not.
		_ = c.Close()
		s.mu.Lock()
		s.conns = append(s.conns, string(raw))
		s.mu.Unlock()
	}
}

// received waits for want connections to arrive, then closes the listener and
// returns what each one carried.
//
// Waiting first is the whole point. Closing the listener discards anything
// still in the accept backlog, so a sink that had already dialed could have
// its connection thrown away before the accept loop ever saw it. That is what
// made this test fail about one run in three.
func (s *graphiteServer) received(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		n := len(s.conns)
		s.mu.Unlock()
		if n >= want || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Closing the listener is how the accept loop is told to stop, so its
	// error is the signal rather than a failure.
	_ = s.ln.Close()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

func TestGraphitePathIsTheContract(t *testing.T) {
	p := Point{
		Measurement: "gh_repo", Tags: map[string]string{
			"repo": "ghchronicle", "full_name": "jmrplens/ghchronicle",
			"language": "Jupyter Notebook", "license": "",
		},
		Fields: map[string]any{"stars": 3},
	}
	// Nodes in tag key order, whatever order the map came in: full_name,
	// language, license, repo. The slash and the space become underscores,
	// the empty license is "none" so the depth is stable.
	want := "github.repo.jmrplens_ghchronicle.Jupyter_Notebook.none.ghchronicle.stars"
	if got := graphitePath("github", p, "stars"); got != want {
		t.Errorf("path = %q\nwant %q", got, want)
	}
	if got := graphiteNode("Cloudflare, Inc."); got != "Cloudflare__Inc_" {
		t.Errorf("node = %q", got)
	}
}

func TestGraphiteWritesPlaintextLines(t *testing.T) {
	srv := newGraphiteServer(t)
	g := NewGraphite(srv.ln.Addr().String(), "", 0, 0)
	_, err := g.Write(context.Background(), []Point{{
		Measurement: "gh_traffic", Tags: map[string]string{"repo": "a", "kind": "views"},
		Fields: map[string]any{"count": 10, "uniques": 2.5, "note": "a string", "kind": 99},
		Time:   time.Unix(1700000000, 0),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	got := srv.received(t, 1)
	if len(got) != 1 {
		t.Fatalf("connections = %d, want 1", len(got))
	}
	// One line per numeric field, the string skipped, and the field that
	// shares its name with a tag skipped too: the tag wins, as everywhere.
	want := "github.traffic.views.a.count 10 1700000000\n" +
		"github.traffic.views.a.uniques 2.5 1700000000\n"
	if got[0] != want {
		t.Errorf("wire = %q\nwant %q", got[0], want)
	}
}

func TestGraphiteReconnectsWhenTheSocketIsGone(t *testing.T) {
	srv := newGraphiteServer(t)
	g := NewGraphite(srv.ln.Addr().String(), "", 0, 0)
	p := Point{
		Measurement: "gh_repo", Tags: map[string]string{"repo": "a"},
		Fields: map[string]any{"stars": 1}, Time: time.Unix(1700000000, 0),
	}
	if _, err := g.Write(context.Background(), []Point{p}); err != nil {
		t.Fatal(err)
	}
	// The connection dies underneath the sink. The next write must notice
	// and dial again rather than fail for the rest of the process's life.
	g.mu.Lock()
	// Killing the socket is the point of the test; whether the close itself
	// succeeded says nothing about what the next write must do.
	_ = g.conn.Close()
	g.mu.Unlock()
	if _, err := g.Write(context.Background(), []Point{p}); err != nil {
		t.Fatalf("write after a dead socket: %v", err)
	}
	if err := g.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	got := srv.received(t, 2)
	if len(got) != 2 {
		t.Fatalf("connections = %d, want 2 (one before the drop, one after)", len(got))
	}
	for i, body := range got {
		if !strings.HasPrefix(body, "github.repo.a.stars 1 1700000000") {
			t.Errorf("connection %d carried %q", i, body)
		}
	}
}

func TestGraphiteNamesItselfWhenUnreachable(t *testing.T) {
	// Bind a port and give it straight back, so the address is one nothing is
	// listening on rather than one that might be in use.
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err = ln.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = NewGraphite(addr, "", 0, time.Second).Write(context.Background(), []Point{{
		Measurement: "m", Fields: map[string]any{"v": 1}, Time: time.Now(),
	}})
	if err == nil || !strings.HasPrefix(err.Error(), "graphite write:") {
		t.Errorf("err = %v", err)
	}
}

// TestGraphiteNodeKeepsExactlyTheCharactersAPathAllows checks every edge of
// the allowed ranges and the character just outside each one, since a range
// off by one either splits a node or renames a series.
func TestGraphiteNodeKeepsExactlyTheCharactersAPathAllows(t *testing.T) {
	if got := graphiteNode("azAZ09_-:"); got != "azAZ09_-:" {
		t.Errorf("node = %q, want every allowed character kept", got)
	}
	// Just before and after a-z, A-Z and 0-9 (the colon after 9 is allowed on
	// its own), then a dot, a slash, a space and a letter outside ASCII.
	if got := graphiteNode("`{@[/;. é"); got != "_________" {
		t.Errorf("node = %q, want every other character replaced", got)
	}
}

// TestGraphiteKeepsAnEnvironmentSecretInOneNode is why an environment's
// secret is named `<environment>:<NAME>` and not with a slash: the colon stays
// in the node, so the two environments of kleidos that hold one name are two
// paths a reader can still read the environment off, where a slash would have
// become an underscore that a secret name may hold as well.
func TestGraphiteKeepsAnEnvironmentSecretInOneNode(t *testing.T) {
	p := Point{
		Measurement: "gh_secret", Tags: map[string]string{
			"owner": "jmrplens", "repo": "kleidos", "full_name": "jmrplens/kleidos",
			"kind": "environment", "secret": "kleidos-dev:CLOUDFLARE_API_TOKEN",
		},
		Fields: map[string]any{"days_since_rotation": 15},
	}
	want := "github.secret.jmrplens_kleidos.environment.jmrplens.kleidos.kleidos-dev:CLOUDFLARE_API_TOKEN.days_since_rotation"
	if got := graphitePath("github", p, "days_since_rotation"); got != want {
		t.Errorf("path = %q\nwant %q", got, want)
	}
}

// TestGraphiteKeepsAGitTagInOneNode: a tag's name carries dots and slashes,
// which would otherwise split it into nodes and give each tag of a repository
// a path of its own depth.
func TestGraphiteKeepsAGitTagInOneNode(t *testing.T) {
	for tag, node := range map[string]string{"v2.6.2": "v2_6_2", "release/1.0": "release_1_0"} {
		p := Point{
			Measurement: "gh_tag", Tags: map[string]string{
				"owner": "jmrplens", "repo": "ghchronicle", "full_name": "jmrplens/ghchronicle", "tag": tag,
			},
			Fields: map[string]any{"tags": 1},
		}
		want := "github.tag.jmrplens_ghchronicle.jmrplens.ghchronicle." + node + ".tags"
		if got := graphitePath("github", p, "tags"); got != want {
			t.Errorf("path = %q\nwant %q", got, want)
		}
	}
}

// TestNewGraphiteFillsInOnlyWhatWasLeftOut gives a zero prefix, batch and
// timeout their documented values and keeps the ones that were set.
func TestNewGraphiteFillsInOnlyWhatWasLeftOut(t *testing.T) {
	g := NewGraphite("graphite:2003", "", 0, 0)
	if g.Prefix != "github" || g.Batch != 1000 || g.Timeout != 30*time.Second || g.Name() != "graphite" {
		t.Errorf("defaults = prefix %q, batch %d, timeout %v, name %q", g.Prefix, g.Batch, g.Timeout, g.Name())
	}
	g = NewGraphite("graphite:2003", "gh", 2, time.Second)
	if g.Prefix != "gh" || g.Batch != 2 || g.Timeout != time.Second {
		t.Errorf("given = prefix %q, batch %d, timeout %v, want gh, 2 and 1s kept", g.Prefix, g.Batch, g.Timeout)
	}
	if err := g.Close(); err != nil {
		t.Errorf("Close before any write = %v, want nil", err)
	}
}

// TestGraphiteDoesNotDialForABatchWithNoNumber sends nothing when no field is
// a number, so a batch of text does not even need the server to be up.
func TestGraphiteDoesNotDialForABatchWithNoNumber(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err = ln.Close(); err != nil {
		t.Fatal(err)
	}
	g := NewGraphite(addr, "", 0, time.Second)
	if _, err = g.Write(context.Background(), []Point{{
		Measurement: "m", Fields: map[string]any{"note": "text"}, Time: time.Unix(1, 0),
	}}); err != nil {
		t.Errorf("Write = %v, want nothing to send and so nothing to fail", err)
	}
}

// TestGraphiteWritesADateAsSecondsAndSkipsAnUnsetOne sends a time field as its
// Unix seconds, the one number the line protocol also writes for it, and
// leaves out a time that was never set.
func TestGraphiteWritesADateAsSecondsAndSkipsAnUnsetOne(t *testing.T) {
	srv := newGraphiteServer(t)
	g := NewGraphite(srv.ln.Addr().String(), "", 1, 0)
	_, err := g.Write(context.Background(), []Point{{
		Measurement: "gh_repo",
		Fields:      map[string]any{"pushed_at": time.Unix(1600000000, 0), "never": time.Time{}, "stars": 2},
		Time:        time.Unix(1700000000, 0),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	got := srv.received(t, 1)
	// Carbon parses a value as a float, so the exponent form is a number to it.
	want := "github.repo.pushed_at 1.6e+09 1700000000\ngithub.repo.stars 2 1700000000\n"
	if len(got) != 1 || got[0] != want {
		t.Errorf("wire = %q, want %q in batches of one over one connection", got, want)
	}
}

// TestGraphiteCountsAPartialFailureInPointsAndNotInLines pins the arithmetic
// of a write that dies between batches.
//
// A point is one line per numeric field, so lines and points are not in
// proportion, and the count this sink returns is points: the interface says
// accepted is how much of the batch landed. The worked case is the one that
// makes the difference visible: a hundred points where the first renders a
// thousand lines and the other ninety nine render one apiece. With a batch of
// a thousand, the first batch is exactly that point and the second fails, so
// one point landed. Estimated as the share of the lines that went out, the
// answer was ninety.
func TestGraphiteCountsAPartialFailureInPointsAndNotInLines(t *testing.T) {
	t.Parallel()
	wide := Point{
		Measurement: "gh_wide", Tags: map[string]string{"repo": "a"},
		Fields: make(map[string]any, 1000), Time: time.Unix(1700000000, 0),
	}
	for i := range 1000 {
		wide.Fields["f"+strconv.Itoa(i)] = i
	}
	points := []Point{wide}
	for i := range 99 {
		points = append(points, Point{
			Measurement: "gh_narrow", Tags: map[string]string{"repo": strconv.Itoa(i)},
			Fields: map[string]any{"v": 1}, Time: time.Unix(1700000000, 0),
		})
	}
	g := NewGraphite("127.0.0.1:1", "github", 1000, time.Second)
	lines, ends := g.render(points)
	if len(lines) != 1099 || len(ends) != 100 {
		t.Fatalf("%d lines over %d points, want 1099 over 100", len(lines), len(ends))
	}
	if got := pointsSentBefore(ends, 1000); got != 1 {
		t.Errorf("a failure at line 1000 counted %d points landed, want the one whose lines all went", got)
	}
	// The edges: nothing sent, and everything but the last line.
	if got := pointsSentBefore(ends, 0); got != 0 {
		t.Errorf("a failure on the first batch counted %d points landed", got)
	}
	if got := pointsSentBefore(ends, len(lines)-1); got != 99 {
		t.Errorf("a failure on the last line counted %d points landed, want every point but that one", got)
	}
}

// TestGraphiteLeavesOutOnlyTheIdsNoPathEverHeld: job_id, and a step's run_id,
// first written by 2.10.0, and repo_id on the five account-wide measurements
// 2.11.0 gave it, are no quantity and get no path; run_id on a run, suite_id
// on a rule suite and repo_id on gh_repo, paths since the first release and
// 2.9.0, keep theirs, or a series somebody charts would end.
func TestGraphiteLeavesOutOnlyTheIdsNoPathEverHeld(t *testing.T) {
	t.Parallel()
	at := time.Unix(1700000000, 0)
	g := NewGraphite("127.0.0.1:1", "github", 1000, time.Second)
	points := []Point{
		{
			Measurement: "gh_workflow_run", Tags: map[string]string{"workflow": "ci"},
			Fields: map[string]any{"run_id": int64(7), "duration_s": 3}, Time: at,
		},
		{
			Measurement: "gh_workflow_job", Tags: map[string]string{"job_name": "test"},
			Fields: map[string]any{"run_id": int64(7), "job_id": int64(8), "duration_s": 2}, Time: at,
		},
		{
			Measurement: "gh_workflow_step", Tags: map[string]string{"step": "build"},
			Fields: map[string]any{"run_id": int64(7), "job_id": int64(8), "duration_s": 1}, Time: at,
		},
		{
			Measurement: "gh_rule_suite", Tags: map[string]string{"result": "fail"},
			Fields: map[string]any{"suite_id": int64(9), "suites": 1}, Time: at,
		},
		{
			Measurement: "gh_repo", Tags: map[string]string{"full_name": "a/b"},
			Fields: map[string]any{"repo_id": int64(10), "stars": 1}, Time: at,
		},
	}
	for _, m := range []string{
		"gh_star_given", "gh_external_contribution", "gh_upstream_repo",
		"gh_discussion_comment", "gh_notification",
	} {
		points = append(points, Point{
			Measurement: m, Tags: map[string]string{"full_name": "c/d"},
			Fields: map[string]any{"repo_id": int64(11), "stars": 1}, Time: at,
		})
	}
	lines, _ := g.render(points)
	joined := strings.Join(lines, "")
	for _, want := range []string{
		"workflow_run.ci.run_id ", "workflow_job.test.run_id ", "rule_suite.fail.suite_id ",
		"workflow_step.build.duration_s ", "repo.a_b.repo_id ",
		"star_given.c_d.stars ", "notification.c_d.stars ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("Graphite no longer writes %q:\n%s", want, joined)
		}
	}
	for _, unwanted := range []string{".job_id ", "workflow_step.build.run_id ", ".c_d.repo_id "} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("Graphite writes the id %q as a series:\n%s", unwanted, joined)
		}
	}
}
