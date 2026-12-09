//go:build dockere2e

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// The copies a prune and a rename's removal set aside, in the real stores,
// under a state file that does not name them: a new one, as every run of the
// Action and a first start have. -migrate lists every copy of every store
// and changes nothing; a purge that asks the stores, a start on a new state
// file or -migrate -yes, purges each PostgreSQL and Elasticsearch copy a day
// old and records the one that is not, which the purges between sweeps, that
// ask nothing, then purge once its day is over. InfluxDB's copies are the
// server's, and nothing else of the namespace or of another is touched.
// Before, the plan listed only what the state file named, and a copy found
// before its day was over was forgotten.

const (
	foundNamespace = "migrate110found"
	foundOther     = "migrate110foundother"
)

// foundCopies is the stack, the configuration and the copies each store
// made, with what the namespaces held once they were made.
type foundCopies struct {
	ctx    context.Context
	s      *Stack
	cfg    *config.Config
	state  *run.State
	asides map[string][]teardown.Aside
	// pruned is what the namespace held once the copies were made, and
	// other what the other namespace holds.
	pruned, other string
}

func TestTheCopiesARewriteSetAsideAreListedAndPurgedWithoutTheStateFile(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	now := time.Now().UTC()
	points := prunable(now)
	seedRuns(ctx, t, s, foundNamespace, points)
	seedRuns(ctx, t, s, foundOther, points)
	c := &foundCopies{
		ctx: ctx, s: s, cfg: instantsConfig(t, s, foundNamespace, filepath.Join(t.TempDir(), "state.json")),
		other: foundHeld(ctx, t, s, foundOther),
	}
	// The column whatAFinderNames holds PostgreSQL's prune to.
	if _, err := s.Psql(ctx, "ALTER TABLE "+foundNamespace+".gh_workflow_run ADD COLUMN late_tag TEXT;"); err != nil {
		t.Fatal(err)
	}
	c.setAside(t, now)
	c.state = run.LoadState(c.cfg.StateFile)
	migrate.Stamp(c.state, c.cfg, "2.11.0")

	t.Run("listed by the dry run, which changes nothing", c.listed)
	t.Run("purged by its day, the one not due once recorded", c.purged)
}

// setAside prunes the runs a day and an hour ago and removes the rename's
// artifact now: each store keeps a copy of each table.
func (c *foundCopies) setAside(t *testing.T, now time.Time) {
	t.Helper()
	specs := map[string][]teardown.PruneSpec{}
	for name, f := range teardown.Finders(teardown.Clearers(c.cfg)) {
		specs[name] = whatAFinderNames(c.ctx, t, c.cfg, name, f)
	}
	c.asides = map[string][]teardown.Aside{}
	for name, p := range teardown.Pruners(teardown.Clearers(c.cfg)) {
		for _, spec := range specs[name] {
			at := now
			if spec.Measurement == "gh_workflow_run" {
				at = now.Add(-teardown.Grace - time.Hour)
			}
			aside, err := p.Prune(c.ctx, spec, at)
			if err != nil || aside.Name == "" {
				t.Fatalf("%s: Prune %s = %+v, %v", name, spec.Measurement, aside, err)
			}
			c.asides[name] = append(c.asides[name], aside)
		}
	}
	storeCall(c.ctx, t, "POST", c.s.ElasticsearchURL+"/"+foundNamespace+"-*/_refresh", "", "")
	t.Logf("set aside as %v", c.asides)
	c.pruned = foundHeld(c.ctx, t, c.s, foundNamespace)
}

// listed: -migrate lists every copy of every store as found there, and sends
// the stores nothing but questions and the state file nothing at all.
func (c *foundCopies) listed(t *testing.T) {
	recorded, err := json.Marshal(c.state)
	if err != nil {
		t.Fatal(err)
	}
	plan := migrate.Make(c.ctx, migrate.Input{
		Config: c.cfg, State: c.state, Release: "2.11.0", Now: time.Now(),
		Repos: []string{"o/r", "o/new"}, ReposKnown: true,
	})
	var out bytes.Buffer
	plan.Print(&out)
	for _, st := range plan.Stores {
		for _, a := range c.asides[st.Name] {
			k := slices.IndexFunc(st.Kept, func(r run.Aside) bool { return r.Name == a.Name })
			if k < 0 || !st.Unrecorded[a.Name] || st.Kept[k].ByServer != a.ByServer {
				t.Errorf("%s: the plan keeps %+v, want %s listed as found in the store", st.Name, st.Kept, a.Name)
			}
			if !strings.Contains(out.String(), "kept aside  "+a.Name+", set aside ") {
				t.Errorf("the plan does not list %s:\n%s", a.Name, out.String())
			}
		}
	}
	if got := foundHeld(c.ctx, t, c.s, foundNamespace); got != c.pruned {
		t.Errorf("the dry run changed the stores:\nbefore %s\nafter  %s", c.pruned, got)
	}
	after, err := json.Marshal(c.state)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, recorded) {
		t.Errorf("the dry run changed the state file:\nbefore %s\nafter  %s", recorded, after)
	}
}

// purged: a purge that asks takes the copies a day old and records the
// others as found; one between sweeps, which asks nothing, takes those once
// their day is over. Nothing else goes.
func (c *foundCopies) purged(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	migrate.Purging{Config: c.cfg, State: c.state, Ask: true, Now: time.Now(), Log: log}.Run(c.ctx)
	held := foundHeld(c.ctx, t, c.s, foundNamespace)
	for _, store := range []string{"postgres", "elasticsearch"} {
		fresh := asideOf(t, c.asides[store], "gh_artifact").Name
		if names := foundIn(c.state.Stores[store]); !slices.Equal(names, []string{fresh}) {
			t.Errorf("%s records %v as found, want %s", store, names, fresh)
		}
		if old := asideOf(t, c.asides[store], "gh_workflow_run").Name; strings.Contains(held, old) {
			t.Errorf("%s still holds %s, a day old:\n%s", store, old, held)
		}
		if !strings.Contains(held, fresh) {
			t.Errorf("%s lost %s, not yet a day old:\n%s", store, fresh, held)
		}
	}

	migrate.Purging{Config: c.cfg, State: c.state, Now: time.Now().Add(teardown.Grace + time.Minute), Log: log}.Run(c.ctx)
	want := c.pruned
	for _, store := range []string{"postgres", "elasticsearch"} {
		for _, a := range c.asides[store] {
			want = strings.ReplaceAll(want, a.Name+"\n", "")
		}
		if left := c.state.Stores[store].SetAside; len(left) != 0 {
			t.Errorf("%s still records %v", store, left)
		}
	}
	if got := foundHeld(c.ctx, t, c.s, foundNamespace); got != want {
		t.Errorf("after both purges the namespace holds\n%s\nwant\n%s", got, want)
	}
	if got := foundHeld(c.ctx, t, c.s, foundOther); got != c.other {
		t.Errorf("the purges changed the other namespace:\nbefore %s\nafter  %s", c.other, got)
	}
}

// foundIn is every copy a record names as found in its store.
func foundIn(rec *run.StoreRecord) []string {
	var out []string
	for _, a := range rec.SetAside {
		if a.Found {
			out = append(out, a.Name)
		}
	}
	return out
}

// asideOf is the copy of one measurement among a store's.
func asideOf(t *testing.T, asides []teardown.Aside, measurement string) teardown.Aside {
	t.Helper()
	k := slices.IndexFunc(asides, func(a teardown.Aside) bool { return a.Measurement == measurement })
	if k < 0 {
		t.Fatalf("no copy of %s among %v", measurement, asides)
	}
	return asides[k]
}

// foundHeld is what a namespace holds: the rows of its three tables, and
// every table and index of each store, a copy's name alone on a line, so a
// before and an after compare in one go.
func foundHeld(ctx context.Context, t *testing.T, s *Stack, ns string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(prunedHeld(ctx, t, s, ns))
	var influx []struct {
		Name string `json:"table_name"`
	}
	asideInfluxSQL(ctx, t, s, ns, "SELECT table_name FROM information_schema.tables WHERE table_schema = 'iox' "+
		"ORDER BY table_name", &influx)
	for _, r := range influx {
		fmt.Fprintf(&b, "%s\n", r.Name)
	}
	for _, name := range asidePsql(ctx, t, s, "SELECT tablename FROM pg_tables WHERE schemaname = '"+ns+"' ORDER BY 1") {
		fmt.Fprintf(&b, "%s\n", name)
	}
	indices := refillIndices(ctx, t, s, ns)
	slices.Sort(indices)
	for _, index := range indices {
		fmt.Fprintf(&b, "%s\n", index)
	}
	return b.String()
}
