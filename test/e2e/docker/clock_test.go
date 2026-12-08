//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// ── One instant for every process ───────────────────────────────────────────

// The stores this suite compares are loaded by three processes started
// seconds to minutes apart: the SQL stores' sweep, the push stores' and the
// exporter. Each dated itself by its own wall clock against fixtures that
// carry a time of day, and each read a fake of its own that resolved those
// fixtures by the wall clock too. So a value the collector computes from its
// clock (a secret's days since rotation, an open item's seconds open, every
// row stamped now) differed between two stores whenever a fixture's time of
// day fell between two starts, and 2.9.0's release stopped once on Secret
// rotation at 15:07 UTC, where TOKEN_GITHUB turned 354 days old between the
// first sweep and the second.
//
// Now the suite fixes one instant, freezes every fake it starts at it, and
// starts every process with clockVariable set to it, which only a binary
// linked with clockLink reads. TestTheSweepsBehindTheStoresAgree holds the
// three sweeps to the same rows and values, so a clock the suite does not
// hold still is one failure that names the field.
//
// What it does not freeze is Grafana: every dashboard is asked over a range
// that ends at the wall clock, and so are the stores' own "since" questions.
// The fixtures and that range share a day only while the wall clock is on the
// instant's UTC day, so a run that crosses midnight after the instant fails by
// name (requireTheSuiteDay) instead of drawing a day apart.

// clockVariable is what the collector reads its instant from, and clockLink
// the link that makes it read one. A release build has neither.
const (
	clockVariable = "GHC_E2E_NOW"
	clockLink     = "-X main.clockFrom=" + clockVariable
)

var (
	suiteOnce sync.Once
	suiteAt   time.Time
)

// suiteNow is the instant every process of this run dates itself by, fixed
// the first time anything asks, once the collector has been built: a cold
// race build takes up to fifteen minutes, and an instant fixed before it
// would have the whole build between it and the first sweep, for midnight to
// fall in. Never exactly 00:00:00, where a daily snapshot is stamped, so that
// a row stamped at the instant cannot be mistaken for one of those.
func suiteNow() time.Time {
	suiteOnce.Do(func() {
		warmCollectorBuild()
		suiteAt = time.Now().UTC().Truncate(time.Second)
		if suiteAt.Equal(suiteAt.Truncate(24 * time.Hour)) {
			suiteAt = suiteAt.Add(time.Second)
		}
		// On stderr, so that the log of a run in CI dates the next flake by
		// itself.
		fmt.Fprintf(os.Stderr, "docker: suite clock frozen at %s\n", suiteAt.Format(time.RFC3339))
	})
	return suiteAt
}

// warmCollectorBuild builds the collector once, linked as every sweep links
// it, so that the builds each sweep makes afterwards come from the cache. A
// build that fails here fails again in sqlStoresBuild, which is where it is
// reported, with the test that needed it.
func warmCollectorBuild() {
	goTool, err := exec.LookPath("go")
	if err != nil {
		return
	}
	dir, err := filepath.Abs(filepath.Join("out", "build"))
	if err != nil || os.MkdirAll(dir, 0o750) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), collectorBuildTimeout)
	defer cancel()
	build := exec.CommandContext(ctx, goTool, collectorBuildArgs(filepath.Join(dir, "ghchronicle"), clockLink)...)
	build.Dir = filepath.Join("..", "..", "..")
	_ = build.Run()
}

// buildArgs ends a `go build` command line with the collector's package,
// after -ldflags when there are any: go build reads an argument after the
// package as another package.
func buildArgs(prefix, ldflags []string) []string {
	if len(ldflags) > 0 {
		prefix = append(prefix, "-ldflags", strings.Join(ldflags, " "))
	}
	return append(prefix, "github.com/jmrplens/ghchronicle/v2/cmd/ghchronicle")
}

// newSuiteGitHub starts the shared fake on the fixture set, with overlays,
// frozen at the suite's instant. It is the only place in this package a fake
// is started or frozen (TestEveryFakeOfTheSuiteIsFrozenAtItsInstant).
func newSuiteGitHub(tb testing.TB, overlays ...string) *fakegh.Server {
	tb.Helper()
	at := suiteNow()
	gh := fakegh.New(tb, sqlStoresFixtures, overlays...)
	gh.FreezeAt(at)
	return gh
}

// collectorEnviron is the environment every run of the collector gets: no
// proxy from the environment, no real token anywhere near this, the suite's
// instant, and under -race the detector's settings (harness_race_test.go),
// last so that they win over a GORACE of the caller's shell: one naming a
// log_path would send the report to a file that racereport.Check never reads.
func collectorEnviron() []string {
	return collectorEnvironAt(suiteNow())
}

// collectorEnvironAt is that environment with another instant, for the one
// sweep that has to be dated after the others.
func collectorEnvironAt(at time.Time) []string {
	return slices.Concat(os.Environ(),
		[]string{
			"HTTPS_PROXY=", "HTTP_PROXY=", "NO_PROXY=*", "GITHUB_TOKEN=",
			clockVariable + "=" + at.UTC().Format(time.RFC3339),
		},
		raceEnviron())
}

// suiteDayError says the wall clock has left the instant's UTC day. The
// fixtures are resolved as of the instant and every range a store or a
// dashboard is asked ends at the wall clock, so past midnight the two are a
// day apart, and every relative date of a fixture is on the wrong side of
// some edge: rare, and loud rather than a panel drawing a day off.
func suiteDayError(what string) error {
	at := suiteNow()
	if wall := time.Now().UTC(); wall.Truncate(24 * time.Hour).Equal(at.Truncate(24 * time.Hour)) {
		return nil
	}
	return fmt.Errorf("the run crossed UTC midnight after it froze its clock at %s, so the fixtures and %s "+
		"are a day apart; run it again", at.Format(time.RFC3339), what)
}

// requireTheSuiteDay is suiteDayError as a test's failure.
func requireTheSuiteDay(tb testing.TB, what string) {
	tb.Helper()
	if err := suiteDayError(what); err != nil {
		tb.Fatal(err)
	}
}
