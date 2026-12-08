package collect

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// keptAlert is the open alert of the fixture under another number, as the
// state file keeps it once a read saw it open: the alert a later read misses.
func keptAlert(t *testing.T, number int) DependabotAlert {
	t.Helper()
	var rows []DependabotAlert
	if err := json.Unmarshal(fixture(t, "dependabot_alerts.json"), &rows); err != nil {
		t.Fatal(err)
	}
	a := rows[0]
	if a.State != "open" {
		t.Fatalf("the fixture's first alert is %s, want the open one", a.State)
	}
	a.Number = number
	a.HTMLURL = "https://github.com/octocat/hello-world/security/dependabot/" + strconv.Itoa(number)
	return a
}

// byNumberPath is where one alert is asked for by number.
func byNumberPath(number int) string { return dependabotPath + "/" + strconv.Itoa(number) }

// sweepWithMemory reads the fixture's four alerts, three closed and number 3
// open, with the memory given.
func sweepWithMemory(t *testing.T, f *fixtureServer, kept ...DependabotAlert) ([]sink.Point, *AlertMemory, error) {
	t.Helper()
	f.file(dependabotPath, "dependabot_alerts.json")
	f.file(scanningPath, "code_scanning_alerts.json")
	memory := &AlertMemory{Alerts: kept}
	points, err := Security{Open: memory}.Collect(ctx(t), f.Client, testRepo, testNow)
	return points, memory, err
}

// numbers is the numbers of the alerts a memory keeps.
func numbers(alerts []DependabotAlert) []int {
	out := make([]int, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, a.Number)
	}
	return out
}

// TestAWithdrawnAlertIsWrittenAsWithdrawn is the alert GitHub withdrew: no
// list returns it, by number it answers 410, and its row, dated when it was
// raised and kept open for ever before this, is written again with every tag
// and created_at as they were and the state withdrawn. Measured on
// 2026-12-08: 15 stored alerts answered 410, 4 of them still open in the
// store.
func TestAWithdrawnAlertIsWrittenAsWithdrawn(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status(byNumberPath(51), http.StatusGone, "Alert number 51 has been withdrawn")
	kept := keptAlert(t, 51)
	points, memory, err := sweepWithMemory(t, f, kept)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	gone := find(t, points, "gh_dependabot_alert_item", map[string]string{"number": "51"})
	if gone.Fields["alert_state"] != "withdrawn" {
		t.Errorf("alert_state = %v, want withdrawn", gone.Fields["alert_state"])
	}
	// The same row the read that kept it wrote: one identity, one instant,
	// every field but the state.
	kept.State = "open"
	was := dependabotItems([]DependabotAlert{kept}, repoTags(testRepo.Owner, testRepo.Name))[0]
	if !maps.Equal(gone.Tags, was.Tags) || !gone.Time.Equal(was.Time) {
		t.Errorf("the withdrawn row is %v at %s, the row it rewrites %v at %s", gone.Tags, gone.Time, was.Tags, was.Time)
	}
	delete(gone.Fields, "alert_state")
	delete(was.Fields, "alert_state")
	if !maps.Equal(gone.Fields, was.Fields) {
		t.Errorf("the withdrawn row carries %v, the row it rewrites %v", gone.Fields, was.Fields)
	}
	if hasField(gone, "seconds_to_resolve") {
		t.Error("a withdrawn alert was not resolved, and has no time to resolve")
	}
	if !memory.Settled || !slices.Equal(numbers(memory.Alerts), []int{3}) {
		t.Errorf("memory %v settled %v, want the list's open alert alone", numbers(memory.Alerts), memory.Settled)
	}
	if n := len(f.calls(byNumberPath(51))); n != 1 {
		t.Errorf("the withdrawn alert was asked for %d times, want once", n)
	}
}

// TestAKeptAlertTheReadMetIsNotAskedFor: an alert the list returns in any
// state is written from the list, and the by-number read is for the ones it
// does not return at all. A fixed one is forgotten, an open one kept.
func TestAKeptAlertTheReadMetIsNotAskedFor(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	fixed, open := keptAlert(t, 2), keptAlert(t, 3)
	points, memory, err := sweepWithMemory(t, f, fixed, open)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{2, 3} {
		if calls := f.calls(byNumberPath(n)); len(calls) != 0 {
			t.Errorf("alert %d, which the list returned, was asked for by number", n)
		}
	}
	if got := find(t, points, "gh_dependabot_alert_item", map[string]string{"number": "2"}); got.Fields["alert_state"] != "fixed" {
		t.Errorf("alert 2 is %v, want the list's fixed", got.Fields["alert_state"])
	}
	if !memory.Settled || !slices.Equal(numbers(memory.Alerts), []int{3}) {
		t.Errorf("memory %v, want the open alert alone", numbers(memory.Alerts))
	}
}

// TestAnAlertClosedBehindThePageIsWrittenAsItIs: a repository past a hundred
// alerts is read a page a sweep, and one fixed behind that page used to stay
// open in the store until a backfill. Kept open, missed by the open alerts,
// it is asked for by number and written as GitHub has it now.
func TestAnAlertClosedBehindThePageIsWrittenAsItIs(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	alertsPastAHundred(t, f)
	closed := keptAlert(t, 40)
	f.handle(byNumberPath(40), func(w http.ResponseWriter, _ *http.Request) {
		now := closed
		now.State = "fixed"
		at := testNow.Add(-time.Hour)
		now.FixedAt = &at
		_ = json.NewEncoder(w).Encode(now)
	})
	memory := &AlertMemory{Alerts: []DependabotAlert{closed, keptAlert(t, 7)}}
	points, err := Security{Open: memory}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	got := find(t, points, "gh_dependabot_alert_item", map[string]string{"number": "40"})
	if got.Fields["alert_state"] != "fixed" || !hasField(got, "seconds_to_resolve") {
		t.Errorf("alert 40 is %v", got.Fields)
	}
	// 7 is the open alert behind the page, which the open walk returns.
	if !memory.Settled || !slices.Equal(numbers(memory.Alerts), []int{7}) {
		t.Errorf("memory %v, want the open alert behind the page alone", numbers(memory.Alerts))
	}
	if n := len(f.calls(byNumberPath(7))); n != 0 {
		t.Errorf("the open alert the open walk returned was asked for %d times", n)
	}
}

// TestAReadThatSaysNothingKeepsTheAlert: a 403 by number says nothing about
// the alert, and a failure says less, so each is kept to be asked again and
// writes nothing; the failure is handed up, with the rows of the read.
func TestAReadThatSaysNothingKeepsTheAlert(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		status int
		fails  bool
	}{
		{"refused", http.StatusForbidden, false},
		{"failed", http.StatusInternalServerError, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.status(byNumberPath(51), c.status, "no")
			points, memory, err := sweepWithMemory(t, f, keptAlert(t, 51))
			if (err != nil) != c.fails {
				t.Errorf("err = %v, want a failure %v", err, c.fails)
			}
			for _, p := range only(t, points, "gh_dependabot_alert_item") {
				if p.Tags["number"] == "51" {
					t.Errorf("a read that said nothing wrote %v", p.Fields)
				}
			}
			if len(only(t, points, "gh_dependabot_alert_item")) != 4 {
				t.Error("the rows of the list did not travel with the answer")
			}
			if !memory.Settled || !slices.Equal(numbers(memory.Alerts), []int{3, 51}) {
				t.Errorf("memory %v, want the list's open alert and the one asked about", numbers(memory.Alerts))
			}
			// One read about one alert failed, and the list answered:
			// code scanning is read all the same.
			if len(only(t, points, "gh_code_scanning_alert_item")) == 0 {
				t.Error("a by-number read that said nothing kept code scanning unread")
			}
		})
	}
}

// TestAnAlertThatIsNotThereIsForgotten: the list answered in the same pass,
// so a 404 by number is no alert of that number at all, a repository deleted
// and created again under its name. Kept, it would be asked for ever; it is
// forgotten and its row left as it was.
func TestAnAlertThatIsNotThereIsForgotten(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status(byNumberPath(51), http.StatusNotFound, "Not Found")
	points, memory, err := sweepWithMemory(t, f, keptAlert(t, 51))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, points, "gh_dependabot_alert_item") {
		if p.Tags["number"] == "51" {
			t.Errorf("an alert that is not there wrote %v", p.Fields)
		}
	}
	if !memory.Settled || !slices.Equal(numbers(memory.Alerts), []int{3}) {
		t.Errorf("memory %v, want the list's open alert alone", numbers(memory.Alerts))
	}
}

// TestARefusedAlertIsAskedOnceADay: a 403 carries no ETag, so a kept alert
// that answers one goes through the family's refusals and the next pass
// within the day is answered from them, still kept.
func TestARefusedAlertIsAskedOnceADay(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status(byNumberPath(51), http.StatusForbidden, "Resource not accessible")
	f.file(dependabotPath, "dependabot_alerts.json")
	f.file(scanningPath, "code_scanning_alerts.json")
	refusals := &Refusals{}
	memory := &AlertMemory{Alerts: []DependabotAlert{keptAlert(t, 51)}}
	for range 2 {
		memory.Settled = false
		if _, err := (Security{Refusals: refusals, Open: memory}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(numbers(memory.Alerts), []int{3, 51}) {
			t.Fatalf("memory %v, want the refused alert kept", numbers(memory.Alerts))
		}
	}
	if n := len(f.calls(byNumberPath(51))); n != 1 {
		t.Errorf("the refused alert was asked %d times in a day, want once", n)
	}
}

// TestAnAlertOpenOnThePageAndNotInTheOpenWalkIsKept: past a hundred alerts
// the first page and the open walk are two reads. An alert the page read open
// that the walk after it did not return closed or went in between; it is
// kept, so the next pass asks for it by number, rather than forgotten with its
// row saying open.
func TestAnAlertOpenOnThePageAndNotInTheOpenWalkIsKept(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	alertsPastAHundred(t, f)
	page := f.routes[dependabotPath]
	f.handle(dependabotPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") == "open" {
			page(w, r)
			return
		}
		w.Header().Set("Link", `<https://api.github.com/repositories/1/dependabot/alerts?per_page=100&after=cursor-2>; rel="next"`)
		_, _ = w.Write(repeat(t, "dependabot_alerts.json", "", 100, func(i int, row map[string]any) {
			row["number"] = 1000 - i
			row["created_at"] = testNow.Add(-time.Duration(i+1) * time.Hour).Format(time.RFC3339)
			if i != 0 {
				row["state"] = "fixed"
				row["fixed_at"] = testNow.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)
			}
		}))
	})
	memory := &AlertMemory{}
	if _, err := (Security{Open: memory}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if !memory.Settled || !slices.Equal(numbers(memory.Alerts), []int{7, 1000}) {
		t.Errorf("memory %v, want the open walk's 7 and the page's open 1000", numbers(memory.Alerts))
	}
}

// TestAnAlertIsNeverWithdrawnOnAListThatDidNotAnswer: the open alerts are
// known only when the list answered and they were read to their end. A list
// switched off, or its open walk refused past the first page, settles nothing
// and asks nothing by number, whatever the memory holds.
func TestAnAlertIsNeverWithdrawnOnAListThatDidNotAnswer(t *testing.T) {
	t.Parallel()
	t.Run("switched off", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.status(dependabotPath, http.StatusForbidden, "Dependabot alerts are disabled for this repository.")
		f.file(scanningPath, "code_scanning_alerts.json")
		memory := &AlertMemory{Alerts: []DependabotAlert{keptAlert(t, 51)}}
		if _, err := (Security{Open: memory}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
			t.Fatal(err)
		}
		if memory.Settled || len(f.calls(byNumberPath(51))) != 0 {
			t.Errorf("a list switched off settled %v and asked %d times", memory.Settled, len(f.calls(byNumberPath(51))))
		}
	})
	t.Run("open walk refused", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		alertsPastAHundred(t, f)
		list := f.routes[dependabotPath]
		f.handle(dependabotPath, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("state") == "open" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			list(w, r)
		})
		memory := &AlertMemory{Alerts: []DependabotAlert{keptAlert(t, 51)}}
		if _, err := (Security{Open: memory}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
			t.Fatal(err)
		}
		if memory.Settled || len(f.calls(byNumberPath(51))) != 0 {
			t.Errorf("an open walk refused settled %v and asked %d times", memory.Settled, len(f.calls(byNumberPath(51))))
		}
	})
}

// TestTheKeptAlertSurvivesTheStateFile: what the state file keeps is the
// alert as JSON, and the row written from it after a round trip is the row
// written from the answer, every field of its type included: a number that
// came back a float would be refused by InfluxDB as another type.
func TestTheKeptAlertSurvivesTheStateFile(t *testing.T) {
	t.Parallel()
	kept := keptAlert(t, 51)
	b, err := json.Marshal([]DependabotAlert{kept})
	if err != nil {
		t.Fatal(err)
	}
	var back []DependabotAlert
	if err = json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	base := repoTags(testRepo.Owner, testRepo.Name)
	if a, z := sink.LineProtocol(dependabotItems([]DependabotAlert{kept}, base)[0]),
		sink.LineProtocol(dependabotItems(back, base)[0]); a != z {
		t.Errorf("the row after the state file:\n%s\nbefore:\n%s", z, a)
	}
}

// TestACarriedAlertIsWithdrawnOnGitHubsWord: a migration carries over the
// rows of alerts no list returned. One the copy says is open is asked by
// number and written withdrawn on a 410; a 404 leaves it as it was; one that
// is closed, and any other measurement, is not asked about at all; and a
// failure is handed up for the carry to be tried again.
func TestACarriedAlertIsWithdrawnOnGitHubsWord(t *testing.T) {
	t.Parallel()
	row := func(measurement string, number int, state string) sink.Point {
		return sink.Point{
			Measurement: measurement,
			Tags:        map[string]string{"full_name": testRepo.FullName, "number": strconv.Itoa(number)},
			Fields:      map[string]any{"alert_state": state, "alerts": 1},
		}
	}
	f := newFixtureServer(t)
	f.status(byNumberPath(5), http.StatusGone, "Alert number 5 has been withdrawn")
	f.status(byNumberPath(6), http.StatusNotFound, "Not Found")
	carried := []sink.Point{
		row("gh_dependabot_alert_item", 5, "open"),
		row("gh_dependabot_alert_item", 6, "open"),
		row("gh_dependabot_alert_item", 8, "fixed"),
		row("gh_code_scanning_alert_item", 9, "open"),
	}
	got, err := SettleCarriedAlerts(ctx(t), f.Client, carried)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, p := range got {
		states = append(states, fmt.Sprint(p.Tags["number"], "=", p.Fields["alert_state"]))
	}
	if want := []string{"5=withdrawn", "6=open", "8=fixed", "9=open"}; !slices.Equal(states, want) {
		t.Errorf("states %v, want %v", states, want)
	}
	if carried[0].Fields["alert_state"] != "open" {
		t.Error("the rows handed in were changed in place")
	}
	if n := len(f.calls(byNumberPath(8))) + len(f.calls(scanningPath+"/9")); n != 0 {
		t.Errorf("%d rows that are not open alerts were asked about", n)
	}

	f.status(byNumberPath(5), http.StatusBadRequest, "no")
	if _, err = SettleCarriedAlerts(ctx(t), f.Client, carried); err == nil {
		t.Error("a failure was not handed up")
	}
}
