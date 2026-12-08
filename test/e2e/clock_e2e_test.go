package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/pointset"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/racereport"
)

// clockVariable is the variable the containerised suite's collector reads its
// instant from, and the link that makes it read one.
const (
	clockVariable = "GHC_E2E_NOW"
	clockLink     = "-X main.clockFrom=" + clockVariable
)

// TestABinaryDatesEverythingByTheInstantItIsGiven is the containerised
// suite's clock, proved without Docker. That suite loads the stores it
// compares from three processes started seconds to minutes apart, and in
// 2.9.0's release a secret's days since rotation turned from 353 to 354
// between two of them, at the fixture's own time of day, 15:07:14 UTC. Now
// every process there is started with one instant, which only a binary linked
// with main.clockFrom reads, and the suite holds the three sweeps to the same
// rows and values with pointset.
//
// So here one linked binary runs either side of that time of day. Two sweeps
// at the instant one second before it, run more than a second apart, write
// the same rows with the same values; one second after it, the secret is a
// day older and every row stamped now is another row, which is what the
// suite's comparison of its sweeps would name. The linked binary refuses to
// run without its instant, and the binary every other test here runs, which
// is linked as a release is, stamps its rows by the wall clock whatever the
// environment says.
func TestABinaryDatesEverythingByTheInstantItIsGiven(t *testing.T) {
	t.Parallel()
	linked := buildLinked(t)

	rotated := fixtureSecret(t, "TOKEN_GITHUB")
	// The most recent past day on which the fixture's time of day has gone
	// by, a second after it included: a fake frozen in the future would date
	// every relative fixture after the wall clock.
	wall := time.Now().UTC()
	flip := time.Date(wall.Year(), wall.Month(), wall.Day(),
		rotated.Hour(), rotated.Minute(), rotated.Second(), 0, time.UTC)
	if !flip.Add(time.Second).Before(wall) {
		flip = flip.AddDate(0, 0, -1)
	}
	before, after := flip.Add(-time.Second), flip.Add(time.Second)
	days := int(before.Sub(rotated).Hours() / 24)

	first, stamped := twiceAtOneInstant(t, linked, before)

	later := frozenSweep(t, linked, after, clockVariable+"="+after.Format(time.RFC3339))
	d := pointset.Diff(first, later)
	t.Logf("%d rows at %s; a second either side of %s, the rows stamped now of %d measurements are other "+
		"rows, and these values moved: %v", len(first), before.Format(time.RFC3339), flip.Format(time.TimeOnly),
		len(d.OnlyFirst), d.Fields)
	if d.Fields["gh_secret.days_since_rotation"] == 0 {
		t.Errorf("a second either side of %s, the comparison does not name the secret's days since rotation:\n%s",
			flip.Format(time.TimeOnly), d)
	}
	if d.OnlyFirst["gh_collector_family"] != stamped || d.OnlySecond["gh_collector_family"] != stamped {
		t.Errorf("a second apart, the comparison does not name every row stamped now as another row:\n%s", d)
	}
	wantSecretDays(t, first, "before "+flip.Format(time.TimeOnly), days)
	wantSecretDays(t, later, "after "+flip.Format(time.TimeOnly), days+1)

	if out, code := runWith(t, linked, clockVariable+"=", "-version"); code != 2 || !strings.Contains(out, "main.clockFrom="+clockVariable) {
		t.Errorf("the linked binary with %s empty = %d, %q, want 2 and the link named", clockVariable, code, out)
	}
	if out, code := runWith(t, linked, clockVariable+"="+before.Format(time.RFC3339), "-version"); code != 0 ||
		!strings.HasSuffix(strings.TrimSpace(out), "; clock from "+clockVariable+" at "+before.Format(time.RFC3339)) {
		t.Errorf("the linked binary's -version = %d, %q, want it to say its clock is frozen", code, out)
	}

	unlinkedReadsTheWallClock(t, before)
}

// buildLinked builds the collector linked as the containerised suite links
// it.
func buildLinked(t *testing.T) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	linked := filepath.Join(t.TempDir(), "ghchronicle"+exeSuffix)
	ctx, cancel := context.WithTimeout(t.Context(), collectorBuildTimeout)
	defer cancel()
	build := exec.CommandContext(ctx, goTool, collectorBuildArgs(linked, clockLink)...)
	build.Dir = moduleRoot()
	if out, buildErr := build.CombinedOutput(); buildErr != nil {
		t.Fatalf("go build: %v\n%s", buildErr, out)
	}
	return linked
}

// twiceAtOneInstant runs two sweeps of linked at, more than a second of wall
// clock apart, so that a row stamped by the wall clock rather than by the
// instant is a different row, and fails unless they wrote the same rows. It
// returns the first sweep's rows and how many of them are stamped now.
func twiceAtOneInstant(t *testing.T, linked string, at time.Time) (pointset.Set, int) {
	t.Helper()
	first := frozenSweep(t, linked, at, clockVariable+"="+at.Format(time.RFC3339))
	time.Sleep(1100 * time.Millisecond)
	again := frozenSweep(t, linked, at, clockVariable+"="+at.Format(time.RFC3339))
	if d := pointset.Diff(first, again); !d.Empty() {
		t.Errorf("two sweeps at one instant, a second apart, wrote different rows:\n%s", d)
	}
	stamped := 0
	for id := range first {
		if id.Measurement == "gh_collector_family" {
			stamped++
			if id.Time != at.Format(time.RFC3339Nano) {
				t.Errorf("%s is not stamped at the instant %s", id, at.Format(time.RFC3339))
			}
		}
	}
	if stamped == 0 {
		t.Fatal("the sweep wrote no gh_collector_family row, so nothing here was stamped now")
	}
	return first, stamped
}

// wantSecretDays fails unless every TOKEN_GITHUB row of set says want days
// since rotation.
func wantSecretDays(t *testing.T, set pointset.Set, when string, want int) {
	t.Helper()
	got := secretDays(set, "TOKEN_GITHUB")
	if len(got) == 0 {
		t.Fatalf("%s: no actions secret TOKEN_GITHUB was written", when)
	}
	for _, n := range got {
		if n != want {
			t.Errorf("%s: TOKEN_GITHUB's days since rotation is %d, want %d", when, n, want)
		}
	}
}

// unlinkedReadsTheWallClock runs the binary every other test here runs, which
// is linked as a release is, with the variable set to at, and fails if it
// stamps a row now anywhere but inside its own run.
func unlinkedReadsTheWallClock(t *testing.T, at time.Time) {
	t.Helper()
	start := time.Now().UTC().Truncate(time.Second)
	plain := frozenSweep(t, binary, at, clockVariable+"="+at.Format(time.RFC3339))
	end := time.Now().UTC()
	plainStamped := 0
	for id := range plain {
		if id.Measurement != "gh_collector_family" {
			continue
		}
		plainStamped++
		when, parseErr := time.Parse(time.RFC3339Nano, id.Time)
		if parseErr != nil || when.Before(start) || when.After(end) {
			t.Errorf("the unlinked binary stamped %s outside its own run, [%s, %s]: it read %s",
				id, start.Format(time.RFC3339), end.Format(time.RFC3339), clockVariable)
		}
	}
	if plainStamped == 0 {
		t.Error("the unlinked binary wrote no gh_collector_family row")
	}
}

// frozenSweep runs one sweep of bin against a fake frozen at at, with env
// added to the environment, and reads back what its file sink wrote. Each
// sweep starts a fake of its own, as each process of the containerised suite
// does, so the fake's address is replaced before anything is compared.
func frozenSweep(t *testing.T, bin string, at time.Time, env string) pointset.Set {
	t.Helper()
	gh := fakegh.New(t, "testdata")
	gh.FreezeAt(at)
	dir := t.TempDir()
	cfg := writeConfig(t, dir, gh.URL(), "e2e-token", fakegh.Login, "")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-config", cfg, "-once")
	cmd.Env = append(collectorEnviron(), env)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	racereport.Check(t, out.String())
	if err != nil {
		t.Fatalf("sweep at %s: %v\n%s", at.Format(time.RFC3339), err, out.String())
	}
	set, err := pointset.Read(filepath.Join(dir, "points.jsonl"),
		map[string]string{strings.TrimPrefix(gh.URL(), "http://"): "FAKE"})
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// runWith runs bin with env added and returns what it printed and its status.
func runWith(t *testing.T, bin, env string, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(collectorEnviron(), env)
	out, err := cmd.CombinedOutput()
	racereport.Check(t, string(out))
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return string(out), exit.ExitCode()
		}
		t.Fatal(err)
	}
	return string(out), 0
}

// fixtureSecret is when the fixture says a repository's Actions secret was
// last rotated, read from the fixture rather than written here, so that the
// time of day this test stands either side of is the fixture's.
func fixtureSecret(t *testing.T, name string) time.Time {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "actions_secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Secrets []struct {
			Name      string `json:"name"`
			UpdatedAt string `json:"updated_at"`
		} `json:"secrets"`
	}
	if err = json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, s := range list.Secrets {
		if s.Name != name {
			continue
		}
		at, parseErr := time.Parse(time.RFC3339, s.UpdatedAt)
		if parseErr != nil {
			t.Fatalf("%s is rotated at %q, which is not a date this test can stand either side of: %v",
				name, s.UpdatedAt, parseErr)
		}
		return at
	}
	t.Fatalf("actions_secrets.json has no %s", name)
	return time.Time{}
}

// secretDays is the days since rotation of every Actions secret called name.
func secretDays(set pointset.Set, name string) []int {
	var out []int
	for id, fields := range set {
		tags := strings.Split(id.Tags, ",")
		if id.Measurement != "gh_secret" || !slices.Contains(tags, "kind=actions") || !slices.Contains(tags, "secret="+name) {
			continue
		}
		if n, err := strconv.Atoi(fields["days_since_rotation"]); err == nil {
			out = append(out, n)
		}
	}
	return out
}
