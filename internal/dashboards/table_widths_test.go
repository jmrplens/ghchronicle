package dashboards

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The widths a desktop draws a table at, measured on the captures of the
// 2.12.0 review (2026-12-15): at 1,600 pixels a panel of the full 24 columns is
// 1,568 wide, 780 at 12 and 516 at 8, and a table draws inside eight pixels of
// padding, a border and a scroll bar. That is the width the documentation's
// images are taken at, and the narrowest of the common desktop ones but 1,366.
const (
	desktopGrid    = 1576
	desktopPadding = 26
)

// tableInside is how many pixels a table of grid width w has for its columns.
func tableInside(w int) int { return w*desktopGrid/24 - desktopPadding }

// sortedColumns is every column a rendered table opens sorted by.
func sortedColumns(p map[string]any) map[string]bool {
	out := map[string]bool{}
	opts, _ := p["options"].(map[string]any)
	by, _ := opts["sortBy"].([]any)
	for _, raw := range by {
		s, _ := raw.(map[string]any)
		if name, ok := s["displayName"].(string); ok {
			out[name] = true
		}
	}
	return out
}

// drawnWidths is the width Grafana gives each column a SQL table draws, the
// way it lays a table out: a column with a width takes it, and the others
// share what is left equally, each at least its minimum, which is the
// table's, or its own where an override sets one. What a minimum takes past
// the share is not taken back from the others, so the table is then wider
// than its panel and scrolls, the column at the far edge cut. Measured on
// "Discussion answers" (2.12.0 review): 120 fixed and three columns sharing
// 379 drew Repository at its minimum of 160, the other two at 126, and
// Upvotes cut past the edge.
func drawnWidths(p map[string]any) (cols []string, widths map[string]int, free []string) {
	cols = visibleSelected(p)
	widths = map[string]int{}
	gp, _ := p["gridPos"].(map[string]any)
	w, _ := gp["w"].(int)
	left := tableInside(w)
	for _, c := range cols {
		if v, ok := overrideProperty(p, c, panelWidthField).(int); ok {
			widths[c] = v
			left -= v
		} else {
			free = append(free, c)
		}
	}
	if len(free) == 0 {
		return cols, widths, nil
	}
	share := left / len(free)
	for _, c := range free {
		least := tableMinWidth
		if v, ok := overrideProperty(p, c, "custom.minWidth").(int); ok {
			least = v
		}
		widths[c] = max(share, least)
	}
	return cols, widths, free
}

// TestEveryTableFitsItsPanel holds every SQL table of the dashboard to three
// things at the documentation's desktop width, the defects of the 2.12.0
// review.
//
// A column is left to take what the others leave: Tags and Outside
// contributors fixed the width of every column, and drew 615 and 440 pixels
// of 1,530 with Repository cut at 110.
//
// The columns fit the panel: "Organizations: policy" asked for 1,570 pixels of
// fixed columns in 1,530, which squeezed Organization to its minimum and drew
// Security default past the edge.
//
// Every column has room for its heading: "Discussions" drew "ments each" and
// "pvotes", "Discussion answers" "pted answers", "Community profile"
// "Community prof".
func TestEveryTableFitsItsPanel(t *testing.T) {
	t.Parallel()
	held := 0
	for _, p := range renderedPanels(t, "influxdb") {
		// A table its transformations reshape, "Contribution totals" turned
		// into a column of names, draws columns its statement does not name.
		if p["type"] != "table" || len(panelTargets(p)) == 0 || p["transformations"] != nil {
			continue
		}
		held++
		cols, widths, free := drawnWidths(p)
		gp, _ := p["gridPos"].(map[string]any)
		inside := tableInside(gp["w"].(int))
		if len(free) == 0 {
			t.Errorf("%q fixes the width of every column, so it draws %d of its %d pixels: leave the one "+
				"that names the row free to take the rest", p["title"], sum(widths), inside)
			continue
		}
		if total := sum(widths); total > inside {
			t.Errorf("%q draws its columns %d pixels wide in %d, and cuts the last: %s",
				p["title"], total, inside, describe(cols, widths, free))
		}
		sorted := sortedColumns(p)
		for _, c := range cols {
			if need := headingWidth(c, sorted[c]); widths[c] < need {
				t.Errorf("%q draws %s %d pixels wide, and its heading needs %d: %s",
					p["title"], c, widths[c], need, describe(cols, widths, free))
			}
		}
	}
	if held < 80 {
		t.Fatalf("only %d tables were held, too few for this to have held the dashboard", held)
	}
}

func sum(widths map[string]int) int {
	n := 0
	for _, w := range widths {
		n += w
	}
	return n
}

// describe is each column and its width, the free ones marked.
func describe(cols []string, widths map[string]int, free []string) string {
	var out strings.Builder
	for i, c := range cols {
		if i > 0 {
			out.WriteString(", ")
		}
		mark := ""
		if slices.Contains(free, c) {
			mark = " (free)"
		}
		fmt.Fprintf(&out, "%s %d%s", c, widths[c], mark)
	}
	return out.String()
}

// TestTheRetentionReadsInDays: an organization keeps its logs for a number of
// days it set, and Grafana's unit of days wrote 90 as "12.9 weeks" (2.12.0
// review), a number nobody set.
func TestTheRetentionReadsInDays(t *testing.T) {
	t.Parallel()
	p := rendered(t, "influxdb")["Organizations: policy"]
	if p == nil {
		t.Fatal("there is no Organizations: policy panel")
	}
	if unit := overrideProperty(p, "Retention", "unit"); unit != "suffix: days" {
		t.Errorf("Retention is drawn in unit %v, want the count of days as set", unit)
	}
}

// TestAHeadingIsNeverNarrowerThanItsWords holds roomForHeadings to widening a
// width below its heading, the arrow of a sorted column counted, and to
// leaving alone a width that is enough and the list it was handed.
func TestAHeadingIsNeverNarrowerThanItsWords(t *testing.T) {
	t.Parallel()
	given := []any{width("Number", 60), width("Title", 400), width("Lines changed", 120)}
	got := roomForHeadings(given, Opts{"sort": "Lines changed"})
	want := map[string]int{
		"Number": headingWidth("Number", false), "Title": 400,
		"Lines changed": headingWidth("Lines changed", true),
	}
	for _, raw := range got {
		o, _ := raw.(map[string]any)
		name := matcherName(raw)
		props, _ := o["properties"].([]any)
		prop, _ := props[0].(map[string]any)
		if prop["value"] != want[name] {
			t.Errorf("%s is %v pixels wide, want %d", name, prop["value"], want[name])
		}
	}
	if headingWidth("Number", false) != 68 || headingWidth("Lines changed", true) <= 120 {
		t.Errorf("Number needs %d and Lines changed sorted %d, measured cut at 60 and 120",
			headingWidth("Number", false), headingWidth("Lines changed", true))
	}
	first, _ := given[0].(map[string]any)["properties"].([]any)
	if v := first[0].(map[string]any)["value"]; v != 60 {
		t.Errorf("the list handed in was changed: Number is %v there", v)
	}
}
