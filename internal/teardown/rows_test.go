package teardown

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// alertsCopy is a copy of the Dependabot alerts as Clear names it.
const alertsCopy = "gh_dependabot_alert_item-20261208T091004"

// TestInfluxDBRowsReadsTheItemsFromTheCopyTypedByItsCatalog: the copy is asked
// for its columns and their types, then for the rows of the items named and
// no others, which is all it is ever sent, a query per repository with its
// numbers in IN and never an OR of ANDs, which InfluxDB 3 Enterprise answered
// short; a number is an integer where the catalog says so, and the time is
// the zoneless UTC the JSON format writes.
func TestInfluxDBRowsReadsTheItemsFromTheCopyTypedByItsCatalog(t *testing.T) {
	t.Parallel()
	a := &asked{}
	const where = `SELECT * FROM "` + alertsCopy + `" WHERE "full_name" = 'o/r' AND "number" IN ('7', '9')`
	const other = `SELECT * FROM "` + alertsCopy + `" WHERE "full_name" = 'o/s' AND "number" IN ('1')`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.note(r, "")
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/ping":
			_, _ = io.WriteString(w, `{"product_name":"InfluxDB 3 Core","version":"3.11.2"}`)
		case strings.HasPrefix(q, "SELECT column_name, data_type FROM information_schema.columns") &&
			strings.HasSuffix(q, "'"+alertsCopy+"'"):
			_, _ = io.WriteString(w, `[{"column_name":"full_name","data_type":"Dictionary(Int32, Utf8)"},`+
				`{"column_name":"number","data_type":"Dictionary(Int32, Utf8)"},`+
				`{"column_name":"severity","data_type":"Dictionary(Int32, Utf8)"},`+
				`{"column_name":"alerts","data_type":"Int64"},{"column_name":"cvss","data_type":"Float64"},`+
				`{"column_name":"alert_state","data_type":"Utf8"},{"column_name":"time","data_type":"Timestamp(Nanosecond, None)"}]`)
		case q == where:
			_, _ = io.WriteString(w, `[{"full_name":"o/r","number":"7","severity":"high","alerts":1,"cvss":7,`+
				`"alert_state":"open","time":"2025-02-19T21:20:00.5"}]`)
		case q == other:
			_, _ = io.WriteString(w, `[]`)
		default:
			t.Errorf("an unexpected question: %s", q)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	store := &influx{sink: &config.InfluxSink{URL: srv.URL, Token: "t", Bucket: "github"}}

	rows, err := store.Rows(t.Context(), alertsCopy, []string{"full_name", "number"}, []string{"o/r 7", "o/s 1", "o/r 9"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v, %v", rows, err)
	}
	r := rows[0]
	if !r.Time.Equal(time.Date(2025, 2, 19, 21, 20, 0, 5e8, time.UTC)) || r.Columns["alerts"] != int64(1) ||
		r.Columns["cvss"] != float64(7) || r.Columns["severity"] != "high" || r.Columns["number"] != "7" {
		t.Errorf("row %+v", r)
	}
	for _, bad := range []struct{ table, item string }{
		{"gh_dependabot_alert_item", "o/r 7"}, {`gh_x-20261208T091004" ; DROP`, "o/r 7"}, {alertsCopy, "o/r 7 8"},
	} {
		if _, err = store.Rows(t.Context(), bad.table, []string{"full_name", "number"}, []string{bad.item}); err == nil {
			t.Errorf("%q %q was read", bad.table, bad.item)
		}
	}
	a.onlyRead(t)
}

// checkESRow holds the one document the clone answers, typed.
func checkESRow(t *testing.T, r Row) {
	t.Helper()
	if _, has := r.Columns["measurement"]; has || r.Columns["alerts"] != int64(1) || r.Columns["cvss"] != float64(7) ||
		!r.Time.Equal(time.Date(2025, 2, 19, 21, 20, 0, 0, time.UTC)) {
		t.Errorf("row %+v", r)
	}
	// A float field whose first document was whole is mapped long by the
	// dynamic mapping, and keeps 8.2 in the source: the text decides.
	if r.Columns["cvss_v4"] != 8.2 || r.Columns["epss"] != int64(7) {
		t.Errorf("a clone mapped long holding 8.2 and 7 read as %v and %v (%T and %T)", r.Columns["cvss_v4"],
			r.Columns["epss"], r.Columns["cvss_v4"], r.Columns["epss"])
	}
}

// TestElasticsearchRowsSearchesTheCloneForTheItems: the clone is searched for
// the documents of the items named, by their keyword fields, and nothing is
// sent but reads; a number is a float when its text says so or the mapping
// does, @timestamp is the row's time and the measurement is left out; and a search whose documents do
// not fit in its page is an error, never part of an item.
func TestElasticsearchRowsSearchesTheCloneForTheItems(t *testing.T) {
	t.Parallel()
	clone := "ghchronicle-" + strings.ToLower(alertsCopy)
	for _, total := range []int{1, 20000} {
		a := &asked{}
		var searched string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			a.note(r, "")
			switch r.URL.Path {
			case "/" + clone + "/_mapping/field/full_name,number":
				_, _ = io.WriteString(w, `{"`+clone+`":{"mappings":{`+
					`"full_name":{"mapping":{"full_name":{"type":"keyword"}}},`+
					`"number":{"mapping":{"number":{"type":"keyword"}}}}}}`)
			case "/" + clone + "/_mapping":
				_, _ = io.WriteString(w, `{"`+clone+`":{"mappings":{"properties":{"alerts":{"type":"long"},`+
					`"cvss":{"type":"float"},"cvss_v4":{"type":"long"},"epss":{"type":"long"},`+
					`"full_name":{"type":"keyword"},"number":{"type":"keyword"}}}}}`)
			case "/" + clone + "/_search":
				searched = string(body)
				_, _ = io.WriteString(w, `{"hits":{"total":{"value":`+strconv.Itoa(total)+`},"hits":[{"_source":{"@timestamp":"2025-02-19T21:20:00Z","measurement":"gh_dependabot_alert_item",`+
					`"full_name":"o/r","number":"7","severity":"high","alerts":1,"cvss":7,"cvss_v4":8.2,"epss":7,`+
					`"alert_state":"open"}}]}}`)
			default:
				t.Errorf("an unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		store := &elastic{sink: &config.ElasticsearchSink{URL: srv.URL, Prefix: "ghchronicle"}}
		rows, err := store.Rows(t.Context(), clone, []string{"full_name", "number"}, []string{"o/r 7"})
		srv.Close()
		if total > 1 {
			if err == nil || !strings.Contains(err.Error(), "more than one search answers") {
				t.Errorf("%d documents read as %v, %v", total, rows, err)
			}
			continue
		}
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows %v, %v", rows, err)
		}
		checkESRow(t, rows[0])
		if !strings.Contains(searched, `{"term":{"full_name":"o/r"}},{"term":{"number":"7"}}`) {
			t.Errorf("the search asked %s", searched)
		}
		a.mu.Lock()
		for _, s := range a.seen {
			if !strings.HasPrefix(s, http.MethodGet) {
				t.Errorf("reading the rows sent %s", s)
			}
		}
		a.mu.Unlock()
		if _, err = store.Rows(t.Context(), "ghchronicle-gh_dependabot_alert_item", []string{"full_name", "number"},
			[]string{"o/r 7"}); err == nil {
			t.Error("the live index was read as a copy")
		}
	}
}

// TestInfluxDBItemsAreAskedPerGroupWithNoOr: every item is in exactly one
// query, an empty value is IS NULL rather than a match on the empty string,
// and a group longer than one query takes is cut.
func TestInfluxDBItemsAreAskedPerGroupWithNoOr(t *testing.T) {
	t.Parallel()
	items := [][]string{{"o/r", "1"}, {"o/s", "2"}, {"o/r", ""}, {"", "4"}}
	for n := range rowsAsked + 1 {
		items = append(items, []string{"o/big", strconv.Itoa(n)})
	}
	got := influxItemsWhere([]string{"full_name", "number"}, items)
	want := []string{
		`"full_name" = 'o/r' AND "number" IN ('1')`,
		`"full_name" = 'o/s' AND "number" IN ('2')`,
		`"full_name" = 'o/r' AND "number" IS NULL`,
		`"full_name" IS NULL AND "number" IN ('4')`,
	}
	if len(got) != len(want)+2 || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("queries %q", got)
	}
	for _, q := range got {
		if strings.Contains(q, " OR ") {
			t.Errorf("%s asks with OR", q)
		}
	}
	if strings.Count(got[len(want)], "', '")+1 != rowsAsked || strings.Count(got[len(want)+1], "'") != 4 {
		t.Errorf("the large group was cut as %q and %q", got[len(want)], got[len(want)+1])
	}
}
