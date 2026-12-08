package collect

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// viewerZone is the time zone of the account the calendar fake draws for,
// production's: GitHub ends the default window on the viewer's local date.
var viewerZone = time.FixedZone("CET", 3600)

// calendarFake answers the account's two queries and History's from one table
// of counts by date, the way GitHub was measured to on 2026-12-08: an explicit
// range lists the UTC dates between its bounds, a day after the clock's UTC
// date as 0 and NONE; the default window ends on the viewer's local date and
// starts on the Sunday on or before a year earlier; and the shade of a day is
// a step of its count whose thresholds are set over the range asked, here
// fifths of the range's busiest day, so one day asked in two ranges really
// can come back in two shades with one count.
type calendarFake struct {
	f     *fixtureServer
	clock time.Time

	mu sync.Mutex
	// shades is the variables of every shades query asked, and parts how
	// many years each asked.
	shades []map[string]any
	parts  []int
	// history is the range of every history query asked, as "from to".
	history []string
}

// shadeAlias is one year of the shades query as the collector spells it.
var shadeAlias = regexp.MustCompile(`y(\d+): contributionsCollection\(from: \$(from\d+), to: \$(to\d+)\)`)

func newCalendarFake(t *testing.T, clock time.Time) *calendarFake {
	t.Helper()
	c := &calendarFake{f: newFixtureServer(t), clock: clock}
	c.f.graphQL(c.answer)
	c.f.file("/users/octocat", "user_profile.json")
	return c
}

// count is the table every answer reads: a few contributions most days, none
// on Saturdays, and a busy day in June 2026 that sets the thresholds of any
// range that holds it far above those of one that does not.
func (*calendarFake) count(day time.Time) int {
	if day.Format(dayLayout) == "2026-06-15" {
		return 120
	}
	if day.Weekday() == time.Saturday {
		return 0
	}
	return 1 + (day.YearDay()*7+day.Year())%9
}

// days is the calendar of from to to, both dates inclusive, shaded over that
// range, with the count only when the query selected it and the shade only
// when it selected that. An explicit range counts nothing after the UTC date;
// the default window, which ends on the viewer's local date, counts that day.
func (c *calendarFake) days(from, to time.Time, window, counts, levels bool) []map[string]any {
	today := c.clock.UTC().Format(dayLayout)
	type square struct {
		date  string
		count int
	}
	var squares []square
	busiest := 0
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		n := 0
		if window || day.Format(dayLayout) <= today {
			n = c.count(day)
		}
		squares = append(squares, square{day.Format(dayLayout), n})
		busiest = max(busiest, n)
	}
	out := make([]map[string]any, 0, len(squares))
	for _, s := range squares {
		d := map[string]any{"date": s.date}
		if counts {
			d["contributionCount"] = s.count
		}
		if levels {
			d["contributionLevel"] = fifths(s.count, busiest)
		}
		out = append(out, d)
	}
	return out
}

// fifths is the fake's shade: a step of the count against the busiest day of
// the range asked.
func fifths(n, busiest int) string {
	switch {
	case n == 0:
		return "NONE"
	case n*5 >= 3*busiest:
		return "FOURTH_QUARTILE"
	case n*5 >= 2*busiest:
		return "THIRD_QUARTILE"
	case n*5 >= busiest:
		return "SECOND_QUARTILE"
	}
	return "FIRST_QUARTILE"
}

// calendar is a contributionCalendar of days, in one week: nothing reads the
// weeks apart.
func calendar(days []map[string]any) map[string]any {
	total := 0
	for _, d := range days {
		if n, ok := d["contributionCount"].(int); ok {
			total += n
		}
	}
	return map[string]any{
		"totalContributions": total,
		"weeks":              []any{map[string]any{"contributionDays": days}},
	}
}

// dateOf is the UTC date of a bound the collector sent.
func dateOf(t *testing.T, v any) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, fmt.Sprint(v))
	if err != nil {
		t.Errorf("bound %v: %v", v, err)
	}
	return at.UTC().Truncate(24 * time.Hour)
}

func (c *calendarFake) answer(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
	t := c.f.t
	var user map[string]any
	switch {
	case isShadesQuery(query):
		user = map[string]any{}
		aliases := shadeAlias.FindAllStringSubmatch(query, -1)
		for _, m := range aliases {
			days := c.days(dateOf(t, vars[m[2]]), dateOf(t, vars[m[3]]), false, false, true)
			user["y"+m[1]] = map[string]any{"contributionCalendar": calendar(days)}
		}
		c.mu.Lock()
		c.shades = append(c.shades, maps.Clone(vars))
		c.parts = append(c.parts, len(aliases))
		c.mu.Unlock()
	case strings.Contains(query, "contributionsCollection(from:"):
		from, to := dateOf(t, vars["from"]), dateOf(t, vars["to"])
		cal := calendar(c.days(from, to, false, true, true))
		c.mu.Lock()
		c.history = append(c.history, fmt.Sprint(vars["from"], " ", vars["to"]))
		c.mu.Unlock()
		user = map[string]any{"contributionsCollection": map[string]any{
			"totalCommitContributions": cal["totalContributions"],
			"contributionCalendar":     cal,
		}}
	default:
		var page struct {
			Data struct {
				User map[string]any `json:"user"`
			} `json:"data"`
		}
		if err := json.Unmarshal(fixture(t, "graphql_account.json"), &page); err != nil {
			t.Fatal(err)
		}
		user = page.Data.User
		end := c.clock.In(viewerZone)
		end = time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
		start := end.AddDate(-1, 0, 0)
		start = start.AddDate(0, 0, -int(start.Weekday()))
		cc := user["contributionsCollection"].(map[string]any)
		cc["contributionCalendar"] = calendar(c.days(start, end, true, true,
			strings.Contains(query, "contributionCount contributionLevel")))
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"user": user}}); err != nil {
		t.Error(err)
	}
}

// dayRows is the gh_contribution_day rows of points by date, failing on a
// date written twice by one family.
func dayRows(t *testing.T, family string, points []sink.Point) map[string]sink.Point {
	t.Helper()
	out := map[string]sink.Point{}
	for _, p := range points {
		if p.Measurement != "gh_contribution_day" {
			continue
		}
		date := p.Time.Format(dayLayout)
		if _, twice := out[date]; twice {
			t.Errorf("%s wrote %s twice", family, date)
		}
		out[date] = p
	}
	return out
}

// calendarClocks are the instants the regression is run at, each in the zone
// of the runner's clock: a day in December, the first week of January, when
// the window spans three years, the last half hour of the year in UTC, the
// same instant on a clock east of UTC, already in the new year there, and the
// first instant of the new UTC year on a clock west of UTC, still in the old
// year there.
var calendarClocks = []time.Time{
	time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC),
	time.Date(2027, 1, 3, 10, 0, 0, 0, time.UTC),
	time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC),
	time.Date(2027, 1, 1, 0, 30, 0, 0, viewerZone),
	time.Date(2026, 12, 31, 19, 0, 0, 0, time.FixedZone("EST", -5*3600)),
}

// TestAccountAndHistoryWriteOneRow is the regression of 2.10.0: the account
// and History write a day both write as one row, level included, whatever
// the clock. Up to 2.9.0 the account wrote the trailing year's level and
// History the calendar year's, and GitHub sets the thresholds over the range
// asked, so a day the two shaded differently changed level at every pass of
// either: 14 of the trailing year's 367 days on 2026-12-08.
func TestAccountAndHistoryWriteOneRow(t *testing.T) {
	t.Parallel()
	for _, clock := range calendarClocks {
		t.Run(clock.Format(time.RFC3339), func(t *testing.T) {
			t.Parallel()
			fake := newCalendarFake(t, clock)
			account, err := Account{Login: "octocat"}.Collect(ctx(t), fake.f.Client, clock)
			if err != nil {
				t.Fatalf("account: %v", err)
			}
			history, err := History{Login: "octocat", From: 2025}.Collect(ctx(t), fake.f.Client, clock)
			if err != nil {
				t.Fatalf("history: %v", err)
			}
			wantOneRowADay(t, clock, dayRows(t, "the account", account), dayRows(t, "history", history))
		})
	}
}

// wantOneRowADay fails unless every day of the account has a level, history
// wrote no day after the UTC date of clock, and a day both wrote is one row.
func wantOneRowADay(t *testing.T, clock time.Time, byAccount, byHistory map[string]sink.Point) {
	t.Helper()
	for date, p := range byAccount {
		if !hasField(p, "level") {
			t.Errorf("the account wrote %s with no level: %v", date, p.Fields)
		}
	}
	today := clock.UTC().Format(dayLayout)
	shared := 0
	for _, date := range slices.Sorted(maps.Keys(byHistory)) {
		h := byHistory[date]
		if date > today {
			t.Errorf("history wrote %s, after the UTC date %s", date, today)
		}
		a, both := byAccount[date]
		if !both {
			continue
		}
		shared++
		if !reflect.DeepEqual(a.Tags, h.Tags) || !reflect.DeepEqual(a.Fields, h.Fields) {
			t.Errorf("%s: the account wrote %v %v, history %v %v", date, a.Tags, a.Fields, h.Tags, h.Fields)
		}
	}
	if shared < 300 {
		t.Errorf("the two families shared %d days, want most of a year", shared)
	}
}

// TestHistoryYearIsUTC: the year History asks and writes is the UTC year its
// bounds are in, whatever zone the runner's clock is in.
func TestHistoryYearIsUTC(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		clock   time.Time
		years   []string
		partial map[string]time.Time
		final   map[string]time.Time
	}{
		// Already 2027 on the runner's clock, still 2026 in UTC: 2026 is the
		// year in progress, and nothing of 2027 is asked or written.
		{
			name: "east of UTC on the 1st", clock: calendarClocks[3],
			years:   []string{"2026"},
			partial: map[string]time.Time{"2026": time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)},
		},
		// Still 2026 on the runner's clock, already 2027 in UTC: 2026 is
		// final, dated at its own end, and 2027 is the year in progress.
		{
			name: "west of UTC on the 31st", clock: calendarClocks[4],
			years:   []string{"2026", "2027"},
			partial: map[string]time.Time{"2027": time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
			final:   map[string]time.Time{"2026": time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := newCalendarFake(t, tc.clock)
			points, err := History{Login: "octocat", From: 2026}.Collect(ctx(t), fake.f.Client, tc.clock)
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, y := range tc.years {
				want = append(want, y+"-01-01T00:00:00Z "+y+"-12-31T23:59:59Z")
			}
			if !slices.Equal(fake.history, want) {
				t.Errorf("asked %q, want %q", fake.history, want)
			}
			rows := only(t, points, "gh_contribution_year")
			if len(rows) != len(tc.years) {
				t.Fatalf("got %d year rows, want %d", len(rows), len(tc.years))
			}
			for _, row := range rows {
				year := row.Tags["year"]
				stamp, partial := tc.partial[year]
				if !partial {
					stamp = tc.final[year]
				}
				if row.Fields["partial"] != partial || !row.Time.Equal(stamp) {
					t.Errorf("%s: partial %v at %s, want %v at %s", year, row.Fields["partial"], row.Time, partial, stamp)
				}
			}
		})
	}
}

// TestAccountAsksTheYearsItsCalendarSpans: the shades are asked for every
// year the calendar's dates fall in, read from the dates and not from the
// clock the collector is handed, here a September one while the calendar
// runs from 2025-12-28 to 2027-01-01.
func TestAccountAsksTheYearsItsCalendarSpans(t *testing.T) {
	t.Parallel()
	fake := newCalendarFake(t, calendarClocks[2])
	if _, err := (Account{Login: "octocat"}).Collect(ctx(t), fake.f.Client, testNow); err != nil {
		t.Fatal(err)
	}
	if len(fake.shades) != 1 || !slices.Equal(fake.parts, []int{3}) {
		t.Fatalf("asked %d shades queries of %v years, want one of three", len(fake.shades), fake.parts)
	}
	for i, year := range []string{"2025", "2026", "2027"} {
		from, to := fake.shades[0][fmt.Sprint("from", i)], fake.shades[0][fmt.Sprint("to", i)]
		if from != year+"-01-01T00:00:00Z" || to != year+"-12-31T23:59:59Z" {
			t.Errorf("part %d asked %v to %v, want the whole of %s", i, from, to, year)
		}
	}
	if fake.shades[0]["login"] != "octocat" {
		t.Errorf("variables %v", fake.shades[0])
	}
}

// TestAccountWritesTheCountWhenNoShadeCame: when the shades query fails, a
// day is still written with its count, without a level, and the family says
// which days those were.
func TestAccountWritesTheCountWhenNoShadeCame(t *testing.T) {
	t.Parallel()
	f := accountServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		if isShadesQuery(query) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"Server Error"}`))
			return
		}
		answerAccount(f, w, query)
	})
	points, err := Account{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err == nil || !strings.Contains(err.Error(), "no shade answered for 5 days, 2026-08-30 to 2026-09-07") {
		t.Errorf("err = %v, want the five days named", err)
	}
	days := only(t, points, "gh_contribution_day")
	if len(days) != 5 {
		t.Fatalf("got %d days, want every one", len(days))
	}
	for _, d := range days {
		if hasField(d, "level") || !hasField(d, "contributions") || !hasField(d, "url") {
			t.Errorf("%s = %v, want the count and the url without a level", d.Time, d.Fields)
		}
	}
	if len(only(t, points, "gh_account")) != 1 {
		t.Error("the rest of the account is written too")
	}
}

// TestAccountWritesTheCountWhenAYearsShadeIsMissing: an answer that lacks
// one of the years asked leaves that year's days without a level and the
// other's with theirs.
func TestAccountWritesTheCountWhenAYearsShadeIsMissing(t *testing.T) {
	t.Parallel()
	fake := newCalendarFake(t, calendarClocks[0])
	inner := fake.f.graphql
	fake.f.graphQL(func(w http.ResponseWriter, r *http.Request, query string, vars map[string]any) {
		if isShadesQuery(query) {
			// 2026 asked as the second part, and the answer has only 2025.
			query = strings.ReplaceAll(query, "y1: contributionsCollection", "")
		}
		inner(w, r, query, vars)
	})
	points, err := Account{Login: "octocat"}.Collect(ctx(t), fake.f.Client, calendarClocks[0])
	if err == nil || !strings.Contains(err.Error(), "no shade answered for 342 days, 2026-01-01 to 2026-12-08") {
		t.Errorf("err = %v, want 2026's days to today named", err)
	}
	for _, d := range only(t, points, "gh_contribution_day") {
		if got, want := hasField(d, "level"), d.Time.Year() == 2025; got != want {
			t.Errorf("%s has a level %v, want %v", d.Time.Format(dayLayout), got, want)
		}
	}
}

// partedShades runs the account family against the calendar fake at clock,
// with every query of more than one year of shades timed out when timeout is
// set.
func partedShades(clock time.Time, years []int) func(*testing.T, bool) ([]sink.Point, *partsAsked) {
	return func(t *testing.T, timeout bool) ([]sink.Point, *partsAsked) {
		t.Helper()
		fake := newCalendarFake(t, clock)
		var asked *partsAsked
		if timeout {
			q, _ := shadesQuery(years)
			asked = timeOutWhole(fake.f, q)
		}
		points, err := Account{Login: "octocat"}.Collect(ctx(t), fake.f.Client, clock)
		if err != nil {
			t.Fatalf("timed out %v: %v", timeout, err)
		}
		if timeout {
			for _, d := range only(t, points, "gh_contribution_day") {
				if !hasField(d, "level") {
					t.Errorf("%s has no level when the years were asked one by one", d.Time.Format(dayLayout))
				}
			}
		}
		return points, asked
	}
}

// TestContributionLevelIsTheStepNumbered holds the field to GraphQL's five
// values in their order, and an unknown one to 0: a value GitHub adds must
// not be written as some other step.
func TestContributionLevelIsTheStepNumbered(t *testing.T) {
	for level, want := range map[string]int{
		"NONE":            0,
		"FIRST_QUARTILE":  1,
		"SECOND_QUARTILE": 2,
		"THIRD_QUARTILE":  3,
		"FOURTH_QUARTILE": 4,
		"FIFTH_QUARTILE":  0,
		"":                0,
	} {
		if got := contributionLevel(level); got != want {
			t.Errorf("contributionLevel(%q) = %d, want %d", level, got, want)
		}
	}
}
