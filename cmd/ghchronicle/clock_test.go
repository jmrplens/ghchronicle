package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// freezeFor stands in for a build linked with -X main.clockFrom=name, started
// with name holding at, or with err when the variable could not be read. It
// sets package state, so a test calling it never runs in parallel.
func freezeFor(t *testing.T, name string, at time.Time, err error) {
	t.Helper()
	previousName, previous := clockFrom, frozen
	clockFrom, frozen.at, frozen.err = name, at, err
	t.Cleanup(func() { clockFrom, frozen = previousName, previous })
}

func TestResolveClockReadsOnlyTheVariableTheLinkNamed(t *testing.T) {
	t.Parallel()
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	at, err := resolveClock("", env(map[string]string{"GHC_E2E_NOW": "2026-12-08T15:07:13Z"}))
	if err != nil || !at.IsZero() {
		t.Errorf("an unlinked build = %v, %v, want the wall clock: the environment must freeze nothing there", at, err)
	}
	at, err = resolveClock("GHC_E2E_NOW", env(map[string]string{"GHC_E2E_NOW": "2026-12-08T16:07:13.900+01:00"}))
	if want := time.Date(2026, 12, 8, 15, 7, 13, 0, time.UTC); err != nil || !at.Equal(want) || at.Location() != time.UTC {
		t.Errorf("a linked build = %v, %v, want %v in UTC", at, err, want)
	}
	for _, value := range []string{"", "2026-12-08", "yesterday"} {
		if _, err = resolveClock("GHC_E2E_NOW", env(map[string]string{"GHC_E2E_NOW": value})); err == nil ||
			!strings.Contains(err.Error(), "main.clockFrom=GHC_E2E_NOW") {
			t.Errorf("GHC_E2E_NOW=%q = %v, want an error naming the link and the variable", value, err)
		}
	}
}

// TestAFrozenBuildRefusesAClockItCannotRead: a linked build whose variable is
// unset or malformed exits 2 for every command, before anything else, rather
// than falling back to the wall clock.
func TestAFrozenBuildRefusesAClockItCannotRead(t *testing.T) {
	_, why := resolveClock("GHC_E2E_NOW", func(string) string { return "" })
	freezeFor(t, "GHC_E2E_NOW", time.Time{}, why)
	dir := t.TempDir()
	cfg := writeConfig(t, dir, "http://127.0.0.1:1", "sinks:\n  stdout: true\n")
	for _, args := range [][]string{{"-version"}, {"-config", cfg, "-once"}, {"-config", cfg, "-list"}} {
		got := runCommand(t, args...)
		if got.status != 2 || !strings.Contains(got.stderr, "main.clockFrom=GHC_E2E_NOW") || got.stdout != "" {
			t.Errorf("%v = %d, %q, %q, want 2 and the reason on stderr alone", args, got.status, got.stdout, got.stderr)
		}
	}
}

// TestTheVersionLineSaysTheClockIsFrozen: the line the suite reads to know
// the link took, and the one a bug report would carry from a build that
// should never have left a test.
func TestTheVersionLineSaysTheClockIsFrozen(t *testing.T) {
	plain := buildLine()
	if strings.Contains(plain, "clock") {
		t.Fatalf("an unlinked build's -version mentions a clock: %q", plain)
	}
	freezeFor(t, "GHC_E2E_NOW", time.Date(2026, 12, 8, 15, 7, 13, 0, time.UTC), nil)
	got := runCommand(t, "-version")
	if want := plain + "; clock from GHC_E2E_NOW at 2026-12-08T15:07:13Z\n"; got.status != notExited || got.stdout != want {
		t.Errorf("-version of a frozen build = %d, %q, want %q", got.status, got.stdout, want)
	}
}

// TestAFrozenBuildHandsEveryRunnerItsInstant: the sweep's runner and the
// refill's, and the checkpoints and the backfill bound compared with them,
// read the instant; and a sweep stamps every row it stamps now, and every mark,
// at it. An unlinked build hands every runner the wall clock.
func TestAFrozenBuildHandsEveryRunnerItsInstant(t *testing.T) {
	dir := t.TempDir()
	gh := fakegh.New(t, fixtures)
	at := time.Date(2026, 12, 8, 15, 7, 13, 0, time.UTC)
	gh.FreezeAt(at)
	points := filepath.Join(dir, "points.jsonl")
	path := writeConfig(t, dir, gh.URL(), fmt.Sprintf("sinks:\n  file:\n    path: %s\n    format: json\n", points))
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := migration{cfg: cfg, state: run.LoadState(cfg.StateFile), log: quiet}
	if newRunner(cfg, nil, nil, quiet, &options{}).Now != nil || refillRunner(m, migrate.RefillWalk{}, quiet).Now != nil {
		t.Error("an unlinked build hands a runner a clock other than the wall clock")
	}

	freezeFor(t, "GHC_E2E_NOW", at, nil)
	for name, r := range map[string]*run.Runner{
		"the sweep's":  newRunner(cfg, nil, nil, quiet, &options{once: true}),
		"the refill's": refillRunner(m, migrate.RefillWalk{}, quiet),
	} {
		if r.Now == nil || !r.Now().Equal(at) {
			t.Errorf("%s runner is not handed the instant", name)
		}
	}
	if !now().Equal(at) {
		t.Errorf("now() = %v, want the instant the backfill bound and the checkpoints are compared at", now())
	}

	got := runCommand(t, "-config", path, "-once")
	if got.status != notExited {
		t.Fatalf("-once = %d:\n%s", got.status, got.stderr)
	}
	if !strings.Contains(got.stderr, "this build dates every sweep at one instant") {
		t.Errorf("a frozen run does not say so in its log:\n%.600s", got.stderr)
	}
	stamped := map[string]int{}
	for _, p := range readPoints(t, points) {
		if p.Measurement != "gh_collector_family" && p.Measurement != "gh_rate_limit" {
			continue
		}
		if when, _ := time.Parse(time.RFC3339Nano, p.Time); !when.Equal(at) {
			t.Errorf("%s is stamped %s, not at the instant %s", p.Measurement, p.Time, at.Format(time.RFC3339))
		}
		stamped[p.Measurement]++
	}
	if stamped["gh_collector_family"] == 0 || stamped["gh_rate_limit"] == 0 {
		t.Errorf("the sweep stamped %v, which asks nothing of the rows stamped now", stamped)
	}
	wantLastRunAt(t, filepath.Join(dir, "state.json"), at)
}

// wantLastRunAt fails unless every family the state file at path marks was
// marked at at.
func wantLastRunAt(t *testing.T, path string, at time.Time) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		LastRun map[string]time.Time `json:"last_run"`
	}
	if err = json.Unmarshal(raw, &state); err != nil || len(state.LastRun) == 0 {
		t.Fatalf("the state file holds no last_run: %v", err)
	}
	for family, when := range state.LastRun {
		if !when.Equal(at) {
			t.Errorf("last_run[%s] = %v, want the instant", family, when)
		}
	}
}

type filePoint struct {
	Measurement string `json:"measurement"`
	Time        string `json:"time"`
}

func readPoints(t *testing.T, path string) []filePoint {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []filePoint
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 0, 1<<16), 1<<24)
	for scan.Scan() {
		var p filePoint
		if decodeErr := json.Unmarshal(scan.Bytes(), &p); decodeErr != nil {
			t.Fatalf("a line of %s is not a point: %v", path, decodeErr)
		}
		out = append(out, p)
	}
	if err = scan.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestNoReleaseBuildFreezesTheClock: what builds a release never links
// main.clockFrom and never sets the variable a test build reads. The release
// workflow asks each binary and image once more after it is built.
func TestNoReleaseBuildFreezesTheClock(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	paths := []string{"Makefile", ".goreleaser.yaml", "Dockerfile", filepath.Join("docker", "Dockerfile.goreleaser"), "action.yml"}
	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("no workflow found to read: %v", err)
	}
	for _, w := range workflows {
		rel, _ := filepath.Rel(root, w)
		paths = append(paths, rel)
	}
	// The release workflow names the link and the version line to refuse
	// them, in exactly these lines and no others: a marker that excused any
	// line carrying it would excuse a link that carried it too. Every one is
	// required as well, so a refusal removed fails here and not after a
	// release is published.
	refusals := map[string]bool{
		`if grep -F 'main.clockFrom' <<<"${info}"; then`: false,
		`*"clock from"*)`: false,
	}
	mention := regexp.MustCompile(`clock from|clockFrom|GHC_E2E_NOW`)
	for _, p := range paths {
		raw, readErr := os.ReadFile(filepath.Join(root, p))
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			// A comment links nothing, in any of these files.
			if !mention.MatchString(line) || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if _, isRefusal := refusals[trimmed]; isRefusal && filepath.Base(p) == "release.yml" {
				refusals[trimmed] = true
				continue
			}
			t.Errorf("%s:%d names the test builds' frozen clock: %s", p, i+1, trimmed)
		}
	}
	for line, seen := range refusals {
		if !seen {
			t.Errorf("release.yml no longer refuses a frozen build with: %s", line)
		}
	}
}
