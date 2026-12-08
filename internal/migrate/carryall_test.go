package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// starStore is a store that keeps tables of rows and does what a migration
// asks of one: a clear renames gh_star_given to a copy named after the
// instant, Items and Rows read any table, a carry or a walk writes into
// gh_star_given at a point's identity, and a purge drops a copy. It is what
// lets a test follow every row a migration of a CarryAll change touches.
type starStore struct {
	mu     sync.Mutex
	name   string
	tables map[string][]teardown.Row
	// failRows is what Rows answers, for a store whose copy cannot be read.
	failRows error
	rowsRead int
	cleared  int
}

func newStarStore(name string, rows ...teardown.Row) *starStore {
	return &starStore{name: name, tables: map[string][]teardown.Row{"gh_star_given": rows}}
}

func (s *starStore) Name() string { return s.name }

func (s *starStore) Items(_ context.Context, table string, tags []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, ok := s.tables[table]
	if !ok {
		return nil, fmt.Errorf("%s is %w", table, teardown.ErrNotThere)
	}
	var out []string
	for _, r := range rows {
		out = append(out, itemOfRow(r, tags))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (s *starStore) Rows(_ context.Context, aside string, tags, items []string) ([]teardown.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rowsRead++
	if s.failRows != nil {
		return nil, s.failRows
	}
	rows, ok := s.tables[aside]
	if !ok {
		return nil, fmt.Errorf("%s is %w", aside, teardown.ErrNotThere)
	}
	var out []teardown.Row
	for _, r := range rows {
		if slices.Contains(items, itemOfRow(r, tags)) {
			out = append(out, r)
		}
	}
	return out, nil
}

// Apply is the clear: the table goes to a copy named as Clear names one.
func (s *starStore) Apply(_ context.Context, it Item) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleared++
	at := starClock.Add(time.Duration(s.cleared) * time.Hour)
	name := it.Migration.Measurement + "-" + at.Format("20060102T150405")
	s.tables[name] = s.tables[it.Migration.Measurement]
	delete(s.tables, it.Migration.Measurement)
	return Outcome{Did: "set aside", Aside: name, Kept: &run.Aside{
		Name: name, Measurement: it.Migration.Measurement, Migration: it.Migration.ID, At: at,
	}}, nil
}

// write puts points into gh_star_given, each replacing the row at its
// identity, as every store that keeps rows does.
func (s *starStore) write(points []sink.Point) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tags, _ := Tags("gh_star_given")
	for _, p := range points {
		cols := map[string]any{}
		for k, v := range p.Tags {
			cols[k] = v
		}
		maps.Copy(cols, p.Fields)
		row := teardown.Row{Time: p.Time, Columns: cols}
		table := s.tables["gh_star_given"]
		i := slices.IndexFunc(table, func(r teardown.Row) bool {
			return r.Time.Equal(row.Time) && itemOfRow(r, tags) == itemOfRow(row, tags)
		})
		if i >= 0 {
			table[i] = row
		} else {
			table = append(table, row)
		}
		s.tables["gh_star_given"] = table
	}
}

// Purge drops a copy.
func (s *starStore) Purge(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tables, name)
	return nil
}

func (s *starStore) Asides(context.Context, []string) ([]teardown.Aside, error) { return nil, nil }

// table is a copy of one table's rows.
func (s *starStore) table(name string) []teardown.Row {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tables[name])
}

func itemOfRow(r teardown.Row, tags []string) string {
	values := make([]string, len(tags))
	for i, t := range tags {
		values[i], _ = r.Columns[t].(string)
	}
	return strings.Join(values, " ")
}

var starClock = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

// oldStar is a star as 2.9.0 wrote it, the language a tag.
func oldStar(full, language string, at time.Time, repoStars int64) teardown.Row {
	owner, repo, _ := strings.Cut(full, "/")
	return teardown.Row{Time: at, Columns: map[string]any{
		"user": "octocat", "full_name": full, "owner": owner, "repo": repo, "language": language,
		"stars": int64(1), "repo_stars": repoStars, "url": "https://github.com/" + full,
	}}
}

// servedStar is a star as 2.10.0 writes it.
func servedStar(full, language string, at time.Time, repoStars int64) sink.Point {
	owner, repo, _ := strings.Cut(full, "/")
	return sink.Point{
		Measurement: "gh_star_given", Time: at,
		Tags: map[string]string{"user": "octocat", "full_name": full, "owner": owner, "repo": repo},
		Fields: map[string]any{
			"stars": int64(1), "repo_stars": repoStars, "repo_language": language, "url": "https://github.com/" + full,
		},
	}
}

var (
	starredGitbutler = time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	starredTakenBack = time.Date(2024, 6, 2, 11, 0, 0, 0, time.UTC)
	starredFirst     = time.Date(2023, 1, 5, 12, 0, 0, 0, time.UTC)
	starredAgain     = time.Date(2026, 2, 7, 13, 0, 0, 0, time.UTC)
)

// seededStars is production's three cases in 2.9.0's shape: a star written
// twice at one instant under two languages, a star taken back since, and a
// repository starred, taken back and starred again, both stars stored.
func seededStars() []teardown.Row {
	return []teardown.Row{
		oldStar("gitbutlerapp/gitbutler", "(none)", starredGitbutler, 10),
		oldStar("gitbutlerapp/gitbutler", "Rust", starredGitbutler, 12),
		oldStar("gone-owner/taken-back", "Go", starredTakenBack, 300),
		oldStar("octo/again", "Python", starredFirst, 40),
		oldStar("octo/again", "Python", starredAgain, 55),
	}
}

// walkServes is what the outbound walk writes back: GitHub lists only the
// stars still given, and of a repository starred again only the newest.
func walkServes() []sink.Point {
	return []sink.Point{
		servedStar("gitbutlerapp/gitbutler", "Rust", starredGitbutler, 13),
		servedStar("octo/again", "Python", starredAgain, 56),
	}
}

// starsApplying is an Applying whose stores are star stores, owing nothing
// yet: the chosen items clear them, and the refill writes walkServes into
// every store the walk keeps.
func starsApplying(t *testing.T, log *bytes.Buffer, stores ...*starStore) (Input, Applying, *int) {
	t.Helper()
	in := upgradeInput(t, nil, nil, nil)
	Stamp(in.State, in.Config, in.Release)
	walks := 0
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{}, Readers: map[string]teardown.ItemReader{},
		Rows: map[string]teardown.RowReader{},
		Refill: func(_ context.Context, w RefillWalk) error {
			walks++
			for _, s := range stores {
				if slices.Contains(w.Keep[s.name], "gh_star_given") {
					s.write(walkServes())
				}
			}
			return nil
		},
		Carry: func(_ context.Context, store string, points []sink.Point) error {
			for _, s := range stores {
				if s.name == store {
					s.write(points)
				}
			}
			return nil
		},
		Now: func() time.Time { return starClock.Add(2 * time.Hour) }, Log: slog.New(slog.NewTextHandler(log, nil)),
		Resume: "run it again",
	}
	for _, s := range stores {
		a.Appliers[s.name], a.Readers[s.name], a.Rows[s.name] = s, s, s
	}
	return in, a, &walks
}

// chosenStars is the star migration picked in each store named.
func chosenStars(t *testing.T, in Input, stores ...string) []Chosen {
	t.Helper()
	m, _ := registered(stars)
	var out []Chosen
	for _, s := range stores {
		out = append(out, Chosen{Store: s, Destination: in.State.Stores[s].Destination, Item: Item{
			Migration: m, Status: Pending, Action: "set aside", Refill: []string{"outbound"},
		}})
	}
	return out
}

// starsIn is a table's rows by star, each "full_name@date=language", sorted.
func starsIn(rows []teardown.Row) []string {
	var out []string
	for _, r := range rows {
		lang, _ := r.Columns["repo_language"].(string)
		if _, old := r.Columns["language"]; old {
			lang += "+tag"
		}
		out = append(out, fmt.Sprintf("%s@%s=%s", r.Columns["full_name"], r.Time.Format(time.DateOnly), lang))
	}
	slices.Sort(out)
	return out
}

// everySeededStar is the table a store loses nothing in: one row per star,
// each with its language as a field, the doubled one once.
var everySeededStar = []string{
	"gitbutlerapp/gitbutler@2025-03-01=Rust", "gone-owner/taken-back@2024-06-02=Go",
	"octo/again@2023-01-05=Python", "octo/again@2026-02-07=Python",
}

// TestACarryAllCopyIsWrittenWholeBeforeTheWalk: every row of the copy is
// back in the table in the new shape before the walk reads anything, the
// star written twice at one instant once, so the star taken back and the
// earlier star of a repository starred again, which GitHub lists in no
// state, are kept. The walk then rewrites what it serves at the same
// identity: the newest repo_stars wins.
func TestACarryAllCopyIsWrittenWholeBeforeTheWalk(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	pg := newStarStore("postgres", seededStars()...)
	// A second store holding the star taken back alone: each copy goes
	// back into the store it is in and no other.
	influx := newStarStore("influxdb", oldStar("gone-owner/taken-back", "Go", starredTakenBack, 300))
	in, a, _ := starsApplying(t, &log, pg, influx)
	var atWalk []string
	walk := a.Refill
	a.Refill = func(ctx context.Context, w RefillWalk) error {
		atWalk = starsIn(pg.table("gh_star_given"))
		return walk(ctx, w)
	}
	done, err := a.Apply(t.Context(), chosenStars(t, in, "postgres", "influxdb"))
	if err != nil {
		t.Fatal(err)
	}
	wantInflux := []string{
		"gitbutlerapp/gitbutler@2025-03-01=Rust", "gone-owner/taken-back@2024-06-02=Go", "octo/again@2026-02-07=Python",
	}
	if got := starsIn(influx.table("gh_star_given")); !slices.Equal(got, wantInflux) {
		t.Errorf("the other store holds %v, want its own copy and the walk's %v", got, wantInflux)
	}
	if !slices.Equal(atWalk, everySeededStar) {
		t.Errorf("when the walk began the table held %v, want %v", atWalk, everySeededStar)
	}
	table := pg.table("gh_star_given")
	if got := starsIn(table); !slices.Equal(got, everySeededStar) {
		t.Errorf("after the walk the table holds %v, want %v", got, everySeededStar)
	}
	for _, r := range table {
		if r.Columns["full_name"] == "gitbutlerapp/gitbutler" && r.Columns["repo_stars"] != int64(13) {
			t.Errorf("the walk did not rewrite what it serves: %v", r.Columns)
		}
	}
	if in.State.Stores["postgres"].Refill != nil || in.State.Stores["influxdb"].Refill != nil || done.Refill.owed() {
		t.Error("the refill is still owed after the carry and the walk")
	}
	if len(done.Refill.Reconciled) != 0 {
		t.Errorf("a CarryAll change was reconciled: %+v", done.Refill.Reconciled)
	}
	if !strings.Contains(log.String(), `level=INFO msg="carried over whole" sink=postgres measurement=gh_star_given `+
		`aside=gh_star_given-20261208T100000 items=3 rows=4`) {
		t.Errorf("the log does not say what was carried:\n%s", log.String())
	}
}

// TestACarriedCopyIsRecordedBeforeTheWalkAndNotCarriedAgain: the copy's name
// is in the state file before the walk begins, so a walk cut short and
// resumed by the next run does not write the copy again over rows it had
// already rewritten, and the refill, paid, takes the record with it.
func TestACarriedCopyIsRecordedBeforeTheWalkAndNotCarriedAgain(t *testing.T) {
	t.Parallel()
	pg := newStarStore("postgres", seededStars()...)
	in, a, walks := starsApplying(t, &bytes.Buffer{}, pg)
	var savedCarried [][]string
	a.Save = func() error {
		if rec := in.State.Stores["postgres"]; rec.Refill != nil {
			savedCarried = append(savedCarried, slices.Clone(rec.Refill.Carried))
		}
		return nil
	}
	walk := a.Refill
	var atWalk []string
	a.Refill = func(context.Context, RefillWalk) error {
		atWalk = savedCarried[len(savedCarried)-1]
		return errors.New("stopped")
	}
	if _, err := a.Apply(t.Context(), chosenStars(t, in, "postgres")); err == nil {
		t.Fatal("a walk that stopped reads as finished")
	}
	if !slices.Equal(atWalk, []string{"gh_star_given-20261208T100000"}) {
		t.Errorf("when the walk began the state file said %v was carried", atWalk)
	}
	read := pg.rowsRead
	a.Refill = walk
	done, err := a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if pg.rowsRead != read {
		t.Errorf("the resumed refill read the copy again: %d reads, then %d", read, pg.rowsRead)
	}
	if *walks != 1 || done.Refill.owed() || in.State.Stores["postgres"].Refill != nil {
		t.Errorf("walked %d times, owed %v, record %+v", *walks, done.Refill.owed(), in.State.Stores["postgres"].Refill)
	}
}

// TestACopyNothingCanCarryIsSaidRecordedAndWalked: a copy the store no
// longer holds, one the server purged at its day, and a store this build
// has no way to read back cannot be carried by any later run, so each is
// said with what is lost, recorded, and the store walks and is paid.
func TestACopyNothingCanCarryIsSaidRecordedAndWalked(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		spoil func(*Applying, *starStore, *run.StoreRecord)
	}{
		{"the copy is gone", func(_ *Applying, s *starStore, _ *run.StoreRecord) {
			s.tables = map[string][]teardown.Row{}
		}},
		{"the server purged it at its day", func(a *Applying, _ *starStore, rec *run.StoreRecord) {
			rec.SetAside[0].ByServer = true
			a.Now = func() time.Time { return rec.SetAside[0].At.Add(73 * time.Hour) }
		}},
		{"no way to read it", func(a *Applying, _ *starStore, _ *run.StoreRecord) {
			delete(a.Readers, "postgres")
		}},
		{"no way to write it", func(a *Applying, _ *starStore, _ *run.StoreRecord) {
			a.Carry = nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			pg := newStarStore("postgres", seededStars()...)
			in, a, walks := starsApplying(t, &log, pg)
			walk := a.Refill
			a.Refill = func(context.Context, RefillWalk) error { return errors.New("stopped") }
			if _, err := a.Apply(t.Context(), chosenStars(t, in, "postgres")); err == nil {
				t.Fatal("a walk that stopped reads as finished")
			}
			rec := in.State.Stores["postgres"]
			rec.Refill.Carried = nil
			c.spoil(&a, pg, rec)
			a.Refill = walk
			log.Reset()
			done, err := a.Apply(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if *walks != 1 || done.Refill.owed() || rec.Refill != nil {
				t.Errorf("walked %d times, owed %v, still owed %+v", *walks, done.Refill.owed(), rec.Refill)
			}
			if !strings.Contains(log.String(), `level=WARN msg="nothing carried over from the copy" sink=postgres`) ||
				!strings.Contains(log.String(), `lost="stars taken back, and the earlier star of a repository starred again"`) {
				t.Errorf("the log does not say what is lost:\n%s", log.String())
			}
		})
	}
}

// TestACarryThatFailsHoldsBackOnlyItsStore: one store whose copy did not
// answer keeps its refill owed and its copy, whatever its age, while the
// other walks, is paid and purges its own.
func TestACarryThatFailsHoldsBackOnlyItsStore(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	pg := newStarStore("postgres", seededStars()...)
	influx := newStarStore("influxdb", seededStars()...)
	in, a, _ := starsApplying(t, &log, influx, pg)
	pg.failRows = errors.New("connection refused")
	var walked RefillWalk
	walk := a.Refill
	a.Refill = func(ctx context.Context, w RefillWalk) error {
		walked = w
		return walk(ctx, w)
	}
	done, err := a.Apply(t.Context(), chosenStars(t, in, "influxdb", "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if got := walked.stores(); !slices.Equal(got, []string{"influxdb"}) {
		t.Errorf("the walk wrote to %v, want influxdb alone", got)
	}
	if in.State.Stores["influxdb"].Refill != nil || in.State.Stores["postgres"].Refill == nil {
		t.Errorf("owed after: influxdb %+v, postgres %+v", in.State.Stores["influxdb"].Refill, in.State.Stores["postgres"].Refill)
	}
	if !done.Refill.owed() || len(done.Refill.NotCarried) != 1 || done.Refill.NotCarried[0].Store != "postgres" {
		t.Errorf("not carried: %+v", done.Refill.NotCarried)
	}
	if !strings.Contains(log.String(), `level=ERROR msg="refill held back: the copy could not be carried over first" sink=postgres`) {
		t.Errorf("the log does not say postgres was held back:\n%s", log.String())
	}
	var out bytes.Buffer
	done.Refill.print(&out)
	if !strings.Contains(out.String(), "gh_star_given in postgres: gh_star_given-20261208T100000 was not carried over "+
		"before the walk, so this store's refill is still owed and the copy is kept") {
		t.Errorf("the outcome reads:\n%s", out.String())
	}

	influxPurger, pgPurger := &fakePurger{name: "influxdb"}, &fakePurger{name: "postgres"}
	p := Purging{
		Config: in.Config, State: in.State, Purgers: []teardown.Purger{influxPurger, pgPurger},
		Now: starClock.Add(30 * 24 * time.Hour), Log: slog.New(slog.DiscardHandler),
	}
	p.Run(t.Context())
	if len(pgPurger.calls) != 0 || len(in.State.Stores["postgres"].SetAside) != 1 {
		t.Errorf("the copy whose carry failed was purged: %v", pgPurger.calls)
	}
	if !slices.Equal(influxPurger.calls, []string{"purge gh_star_given-20261208T100000"}) {
		t.Errorf("the store that was paid purged %v", influxPurger.calls)
	}
}

// TestACarryNotRecordedWalksNothing: a state file that could not record what
// was carried would let a resumed refill carry again over rows the walk had
// rewritten, so nothing walks.
func TestACarryNotRecordedWalksNothing(t *testing.T) {
	t.Parallel()
	pg := newStarStore("postgres", seededStars()...)
	in, a, walks := starsApplying(t, &bytes.Buffer{}, pg)
	chosen := chosenStars(t, in, "postgres")
	saves := 0
	a.Save = func() error {
		saves++
		// The two saves of the item itself go through; the carry's does not.
		if saves > 2 {
			return errors.New("disk full")
		}
		return nil
	}
	done, err := a.Apply(t.Context(), chosen)
	if err == nil || !strings.Contains(err.Error(), "what was carried over could not be recorded: disk full") {
		t.Fatalf("err = %v", err)
	}
	if *walks != 0 || !done.Refill.owed() || in.State.Stores["postgres"].Refill == nil {
		t.Errorf("walked %d times with the carry not recorded", *walks)
	}
}

// TestAStoreClearedAgainCarriesItsSecondCopy: a refill stopped after the
// carry, then a store an older build wrote again in the old shape and
// cleared a second time, carries the second copy, which holds what the
// first carried; and once both copies are purged every seeded row is
// still in the table, one row per star.
func TestAStoreClearedAgainCarriesItsSecondCopy(t *testing.T) {
	t.Parallel()
	pg := newStarStore("postgres", seededStars()...)
	in, a, _ := starsApplying(t, &bytes.Buffer{}, pg)
	walk := a.Refill
	a.Refill = func(context.Context, RefillWalk) error { return errors.New("stopped") }
	if _, err := a.Apply(t.Context(), chosenStars(t, in, "postgres")); err == nil {
		t.Fatal("a walk that stopped reads as finished")
	}
	late := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	pg.tables["gh_star_given"] = append(pg.tables["gh_star_given"], oldStar("octo/late", "Zig", late, 7))
	a.Refill = walk
	a.Now = func() time.Time { return starClock.Add(4 * time.Hour) }
	done, err := a.Apply(t.Context(), chosenStars(t, in, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if done.Refill.owed() {
		t.Fatalf("still owed: %+v", done.Refill)
	}
	rec := in.State.Stores["postgres"]
	if len(rec.SetAside) != 2 {
		t.Fatalf("set aside %+v, want both copies", rec.SetAside)
	}
	p := Purging{
		Config: in.Config, State: in.State, Purgers: []teardown.Purger{pg},
		Now: starClock.Add(30 * 24 * time.Hour), Log: slog.New(slog.DiscardHandler),
	}
	p.Run(t.Context())
	if len(pg.tables) != 1 {
		t.Errorf("tables left %v, want gh_star_given alone", slices.Sorted(maps.Keys(pg.tables)))
	}
	want := append(slices.Clone(everySeededStar), "octo/late@2026-11-30=Zig")
	slices.Sort(want)
	if got := starsIn(pg.table("gh_star_given")); !slices.Equal(got, want) {
		t.Errorf("after both purges the table holds %v, want %v", got, want)
	}
}

// TestAPlanOfACarryAllChangeSaysWhatItCarriesAndWhatItLoses: where a copy is
// kept the plan says the whole copy is written back before the walk and
// gives the CarryAll change its own reason to be safe, since GitHub does not
// serve the stars taken back; where no copy is kept it names what is lost.
func TestAPlanOfACarryAllChangeSaysWhatItCarriesAndWhatItLoses(t *testing.T) {
	t.Parallel()
	shapes := map[string]teardown.Shape{
		"gh_star_given": {Exists: true, Old: []string{"language"}, Rows: 101, Oldest: time.Date(2022, 12, 5, 13, 45, 55, 0, time.UTC)},
	}
	in := upgradeInput(t, shapes, nil, nil)
	in.Inspectors[0].(*fakeStore).rows["gh_star_given"] = []map[string]string{{"user": "octocat"}}
	p := Make(t.Context(), in)
	if it := itemOf(t, p, "influxdb", stars); it.Status != Pending || !it.Safe {
		t.Fatalf("influxdb plans the stars as %s, safe %v: %v", it.Status, it.Safe, it.Unsafe)
	}
	var out bytes.Buffer
	p.Print(&out)
	for _, want := range []string{
		"carried over: every row of the copy, before the history is read again, with language as repo_language; " +
			"the walk then rewrites what GitHub still serves",
		"safe to apply unattended: every row is written back from the copy before GitHub's history is read again, " +
			"the old rows are set aside for at least 24 hours, and every row is this configuration's",
		"read again: outbound, since 2022-12-05, writing gh_star_given only",
		"not coming back: stars taken back, and the earlier star of a repository starred again, which only a store " +
			"that keeps a copy carries over",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan does not say %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "the rows of what GitHub no longer serves, from the copy, with language") {
		t.Errorf("the plan says only what GitHub no longer serves is carried:\n%s", out.String())
	}
	// Every store that keeps no copy is told, Telegraf too, whose operator
	// reads the stars again by hand and so is handed no refill.
	for _, store := range []string{"telegraf", "graphite", "sql"} {
		_, section, _ := strings.Cut(out.String(), "\n"+store+"  ")
		section, _, _ = strings.Cut(section, "\n\n")
		_, star, _ := strings.Cut(section, stars+"\n")
		var lines []string
		for line := range strings.Lines(star) {
			if !strings.HasPrefix(line, indent) {
				break
			}
			lines = append(lines, line)
		}
		star = strings.Join(lines, "")
		if !strings.Contains(star, "not coming back: stars taken back") {
			t.Errorf("%s is not told which stars do not come back:\n%s", store, star)
		}
	}
}

// TestACarriedRowKeepsTheFieldItAlreadyHad: a copy of a table a later release
// also wrote holds the field as a column of its own beside the old tag, and
// the column wins, whichever order the columns come in.
func TestACarriedRowKeepsTheFieldItAlreadyHad(t *testing.T) {
	t.Parallel()
	m, _ := registered(stars)
	r := oldStar("gitbutlerapp/gitbutler", "(none)", starredGitbutler, 12)
	r.Columns["repo_language"] = "Rust"
	for range 20 {
		points, err := carried(m, []teardown.Row{r})
		if err != nil {
			t.Fatal(err)
		}
		if len(points) != 1 || points[0].Fields["repo_language"] != "Rust" {
			t.Fatalf("carried as %v, want the column's Rust", points)
		}
		if _, tagged := points[0].Tags["language"]; tagged {
			t.Fatalf("the old tag came back as a tag: %v", points[0].Tags)
		}
	}
}

// TestARowAlreadyInTheNewShapeWinsOverTheOldOne: a store 2.10.0 swept before
// it was brought along holds a star in both shapes at one instant, the old
// row with the language and count of its day and the new one with today's.
// The new one is the later read, whatever the old one's fields sort as: kept
// by the sort, Rust over Go here, a star taken back in between would keep the
// stale row for good, since the walk never reaches it again. The old tag
// comes back from PostgreSQL as an empty string in the key and from the
// others as no column at all.
func TestARowAlreadyInTheNewShapeWinsOverTheOldOne(t *testing.T) {
	t.Parallel()
	m, _ := registered(stars)
	for _, emptyTag := range []bool{false, true} {
		old := oldStar("gone-owner/taken-back", "Rust", starredTakenBack, 100)
		current := oldStar("gone-owner/taken-back", "", starredTakenBack, 500)
		if !emptyTag {
			delete(current.Columns, "language")
		}
		current.Columns["repo_language"] = "Go"
		for _, rows := range [][]teardown.Row{{old, current}, {current, old}} {
			points, err := carried(m, rows)
			if err != nil {
				t.Fatal(err)
			}
			if len(points) != 1 {
				t.Fatalf("carried %d rows, want the one star", len(points))
			}
			if got := points[0].Fields; got["repo_language"] != "Go" || got["repo_stars"] != int64(500) {
				t.Fatalf("empty tag %v: kept %v, want the row 2.10.0 wrote", emptyTag, got)
			}
		}
	}
}
