//go:build dockere2e

package docker

import (
	"io"
	"net"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestTheGraphiteOracleNamesThePathTheSinkWrites holds the oracle the suite
// asks the store with to the sink itself, without a container: the same point
// goes through sink.Graphite into a local socket, and the first line it writes
// is the path the oracle must name. Each field here is an id the sink leaves
// out of some measurement and writes in another, so a rule of the sink the
// oracle does not follow names a path no store holds, as repo_id did on
// gh_star_given when 2.11.0 left it out there.
func TestTheGraphiteOracleNamesThePathTheSinkWrites(t *testing.T) {
	measurements := []string{
		"gh_star_given", "gh_external_contribution", "gh_upstream_repo",
		"gh_discussion_comment", "gh_notification",
		"gh_repo", "gh_workflow_job", "gh_workflow_step", "gh_workflow_run",
	}
	at := time.Date(2026, 8, 28, 18, 8, 29, 0, time.UTC)
	for _, measurement := range measurements {
		t.Run(measurement, func(t *testing.T) {
			// Decoded from the file sink, every number is a float64.
			p := sqlStoresPoint{
				Measurement: measurement,
				Tags:        map[string]string{"repo": "octocat/hello-world", "user": "octocat"},
				Fields: map[string]any{
					"job_id": 7.0, "repo_id": 1296269.0, "repo_language": "Go",
					"run_id": 9.0, "stars": 1.0,
				},
			}
			tags := make([]string, 0, len(p.Tags))
			for k := range p.Tags {
				tags = append(tags, k)
			}
			sort.Strings(tags) // the sink writes the tag values in key order
			want, ok := graphitePathOf([]sqlStoresPoint{p}, tags)
			if !ok {
				t.Fatal("the oracle finds no number in a point that carries stars")
			}
			if got := graphiteFirstPathWritten(t, sink.Point{
				Measurement: p.Measurement, Tags: p.Tags, Fields: p.Fields, Time: at,
			}); got != want {
				t.Errorf("the oracle asks for %s, and the sink writes %s", want, got)
			}
		})
	}
}

// graphiteFirstPathWritten is the path of the first line sink.Graphite sends
// for one point.
func graphiteFirstPathWritten(t *testing.T, p sink.Point) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	received := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			received <- ""
			return
		}
		defer conn.Close()
		body, _ := io.ReadAll(conn)
		received <- string(body)
	}()
	g := sink.NewGraphite(ln.Addr().String(), graphitePrefix, 0, 5*time.Second)
	if _, err = g.Write(t.Context(), []sink.Point{p}); err != nil {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	body := <-received
	line, _, _ := strings.Cut(body, "\n")
	path, _, found := strings.Cut(line, " ")
	if !found {
		t.Fatalf("the sink wrote no line: %q", body)
	}
	return path
}
