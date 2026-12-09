package migrate

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// tagSink keeps the tag keys each measurement's points carried, every key a
// collector set, an empty value included: that is a node of a Graphite path
// all the same, and the golden file is what the planner counts those by.
type tagSink struct {
	mu   sync.Mutex
	tags map[string]map[string]bool
	// named is the measurements a point of which named a repository: a
	// full_name of an owner and a name, on a row the question -migrate asks
	// the stores (namesIn) does not leave out. A row about no repository, an
	// account family's own row in gh_collector_family, holds the sentinel of
	// an empty tag there, and a pinned gist is left out by its kind, so a
	// fixture whose only pin is a gist names no repository here either.
	named map[string]bool
}

func (s *tagSink) Name() string { return "tags" }
func (s *tagSink) Close() error { return nil }

func (s *tagSink) Write(_ context.Context, points []sink.Point) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range points {
		keys := s.tags[p.Measurement]
		if keys == nil {
			keys = map[string]bool{}
			s.tags[p.Measurement] = keys
		}
		for k := range p.Tags {
			keys[k] = true
		}
		if isRepoName(p.Tags["full_name"]) && !leftOut(p, namesIn(p.Measurement)) {
			if s.named == nil {
				s.named = map[string]bool{}
			}
			s.named[p.Measurement] = true
		}
	}
	return len(points), nil
}

// leftOut says whether a store asked the question d leaves the point's row
// out, reading ExceptTag as a tag or as a string field, the way the stores
// othersHeld asks read it.
func leftOut(p sink.Point, d teardown.Distinct) bool {
	if d.ExceptTag == "" || d.Except == "" {
		return false
	}
	v, ok := p.Tags[d.ExceptTag]
	if !ok {
		v, _ = p.Fields[d.ExceptTag].(string)
	}
	return strings.EqualFold(v, d.Except)
}

// namedIn is the measurements the sink kept a repository's name in, sorted.
func (s *tagSink) namedIn() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.named))
}

// shapes is what the sink kept, as the golden file spells it: each
// measurement's tag keys, sorted.
func (s *tagSink) shapes() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]string, len(s.tags))
	for m, keys := range s.tags {
		out[m] = slices.Sorted(maps.Keys(keys))
	}
	return out
}

// sweptFamilies is every family the fake answers: the ones the suites collect,
// and deps, which they leave out for what its tables would be in the stores
// (see fakegh.NotCollected). No store is written here, and a tag of its
// measurements that went away would be a new identity like any other.
func sweptFamilies() []string {
	return append(fakegh.Families(), "deps")
}

// sweepFake runs one sweep of the fake GitHub the end-to-end suites collect
// from, in this process, with the named families on and every other family
// off, and returns the tag keys of every measurement the sweep wrote.
//
// Under fakegh.EveryMeasurement, which adds to the account what the suites'
// own account lacks, so that every measurement a collector writes is written
// once: identity.json is what a rename is looked for in, and a measurement it
// lacks is one no rename is ever looked for in.
// TestIdentityHoldsEveryMeasurementACollectorWrites holds it to that.
//
// In process rather than through the binary: the per-family gate is one sweep
// per family, and a sweep here is a fraction of a second where a process is
// a build and a start.
func sweepFake(t *testing.T, families []string) map[string][]string {
	t.Helper()
	return sweepInto(t, families, &tagSink{tags: map[string]map[string]bool{}}).shapes()
}

// sweepInto runs the sweep sweepFake runs, into the sink given.
func sweepInto[S sink.Sink](t *testing.T, families []string, kept S) S {
	t.Helper()
	const fixtures = "../../test/e2e/testdata"
	fake := fakegh.New(t, fixtures, fakegh.EveryMeasurement(t, fixtures)...)
	api := ghapi.New("test-token", 10*time.Second)
	api.SetBaseURL(fake.URL())
	api.SetRetryPause(0)
	every := config.Every{Default: "0", Families: map[string]string{}}
	for _, f := range families {
		every.Families[f] = "1m"
	}
	cfg := &config.Config{
		GitHub:       config.GitHub{Token: "test-token"},
		Targets:      config.Targets{User: fakegh.Login, Orgs: []string{fakegh.Org}},
		Every:        every,
		AllowNoSinks: true,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r := &run.Runner{
		Cfg: cfg, API: api, Sinks: []sink.Sink{kept},
		State: run.LoadState(filepath.Join(t.TempDir(), "state.json")),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Prime: true,
	}
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("sweeping the fake with %v: %v", families, err)
	}
	return kept
}
