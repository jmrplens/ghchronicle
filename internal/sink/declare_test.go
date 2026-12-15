package sink

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// declareServer is an InfluxDB 3 that lists the tables named and records each
// table it is asked to create.
type declareServer struct {
	mu      sync.Mutex
	created []map[string]any
	auth    []string
}

func newDeclareServer(t *testing.T, list func(w http.ResponseWriter)) (*declareServer, string) {
	t.Helper()
	s := &declareServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/v3/query_sql":
			var q map[string]any
			if err := json.Unmarshal(body, &q); err != nil || q["db"] != "gh" ||
				!strings.Contains(q["q"].(string), "information_schema.tables") {
				http.Error(w, "unexpected query "+string(body), http.StatusBadRequest)
				return
			}
			list(w)
		case "/api/v3/configure/table":
			var table map[string]any
			if err := json.Unmarshal(body, &table); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.created = append(s.created, table)
			s.mu.Unlock()
			if table["table"] == "gh_tag" {
				http.Error(w, "attempted to create a resource that already exists", http.StatusConflict)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func (s *declareServer) tables() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.created {
		out = append(out, c["table"].(string))
	}
	return out
}

// TestInfluxDeclaresEveryTableTheDatabaseLacks: the tables listed are left
// alone, a measurement the sink excludes is never declared, and every other
// one is created with its tags and its fields typed as the line protocol
// writes them, the credential the writes carry on every call.
func TestInfluxDeclaresEveryTableTheDatabaseLacks(t *testing.T) {
	t.Parallel()
	s, url := newDeclareServer(t, func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `[{"table_name":"gh_repo"},{"table_name":"gh_star"}]`)
	})
	i := NewInflux(url, "tok", "", "gh", 0, time.Second)
	i.Exclude = map[string]bool{"gh_commit": true}
	declared, ok, err := Declare(t.Context(), Settle(OnlyChanged(i, nil), Moved))
	if err != nil || !ok {
		t.Fatalf("Declare: %v, %v", ok, err)
	}
	asked := s.tables()
	want := missingTables([]string{"gh_repo", "gh_star", "gh_commit"}, func(string) bool { return false })
	if !slices.Equal(asked, want) {
		t.Fatalf("asked to create %d tables, want %d: every one but the two listed and the excluded", len(asked), len(want))
	}
	if slices.Contains(declared, "gh_tag") || len(declared) != len(want)-1 {
		t.Errorf("declared %d, want every table asked for but gh_tag, which the server already had", len(declared))
	}
	for _, auth := range s.auth {
		if auth != "Token tok" {
			t.Errorf("a call carried %q, want the sink's token", auth)
		}
	}
	var tag map[string]any
	for _, c := range s.created {
		if c["table"] == "gh_tag" {
			tag = c
		}
	}
	table := Tables()["gh_tag"]
	if tag["db"] != "gh" || !reflect.DeepEqual(tag["tags"], toAny(table.Tags)) {
		t.Errorf("gh_tag was declared as %v, want the database gh and the tags %v", tag, table.Tags)
	}
	fields, _ := tag["fields"].([]any)
	if len(fields) != len(table.Fields) {
		t.Fatalf("gh_tag declared %d fields, want %d", len(fields), len(table.Fields))
	}
	for _, raw := range fields {
		f, _ := raw.(map[string]any)
		name, _ := f["name"].(string)
		if want := influxType[table.Fields[name]]; f["type"] != want {
			t.Errorf("gh_tag's %s is declared %v, want %s", name, f["type"], want)
		}
	}
}

// TestInfluxDeclaresTablesInADatabaseNotWrittenYet: InfluxDB 3 answers a
// query of a database nothing wrote with a 404 naming it, and creating a table
// creates the database.
func TestInfluxDeclaresTablesInADatabaseNotWrittenYet(t *testing.T) {
	t.Parallel()
	s, url := newDeclareServer(t, func(w http.ResponseWriter) {
		http.Error(w, `{"error":"query error: database not found: gh"}`, http.StatusNotFound)
	})
	if _, err := NewInflux(url, "", "", "gh", 0, time.Second).Declare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := len(s.tables()); got != len(Tables()) {
		t.Errorf("asked to create %d tables, want all %d", got, len(Tables()))
	}
}

// TestInfluxDeclaresNothingInInfluxDB2: InfluxDB 2 has no SQL and no table
// API, and answers the listing with a 404 of its own.
func TestInfluxDeclaresNothingInInfluxDB2(t *testing.T) {
	t.Parallel()
	s, url := newDeclareServer(t, func(w http.ResponseWriter) {
		http.Error(w, `{"code":"not found","message":"path not found"}`, http.StatusNotFound)
	})
	declared, err := NewInflux(url, "", "", "gh", 0, time.Second).Declare(t.Context())
	if err != nil || len(declared) > 0 || len(s.tables()) > 0 {
		t.Errorf("declared %v, asked %v, %v: want nothing asked of InfluxDB 2", declared, s.tables(), err)
	}
}

// TestInfluxDeclareReportsARefusal: a listing the server refuses is an error,
// and nothing is created.
func TestInfluxDeclareReportsARefusal(t *testing.T) {
	t.Parallel()
	s, url := newDeclareServer(t, func(w http.ResponseWriter) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	if _, err := NewInflux(url, "", "", "gh", 0, time.Second).Declare(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want the refusal", err)
	}
	if len(s.tables()) > 0 {
		t.Errorf("created %v after a refused listing", s.tables())
	}
}

// TestADeclaredTableIsTheOneItsRowsMake: what PostgreSQL is sent for a table
// declared ahead of its rows is what a batch carrying every tag and field of
// it would declare, key and column types included.
func TestADeclaredTableIsTheOneItsRowsMake(t *testing.T) {
	t.Parallel()
	for _, m := range slices.Sorted(maps.Keys(Tables())) {
		table := Tables()[m]
		p := Point{Measurement: m, Tags: map[string]string{}, Fields: map[string]any{}, Time: time.Unix(1, 0)}
		for _, tag := range table.Tags {
			p.Tags[tag] = "x"
		}
		for f, kind := range table.Fields {
			p.Fields[f] = kindValue[kind]
		}
		want := newSQLSchema().declare(m, sqlShapes([]Point{p})[m])
		if got := declaredStatements(m, table); !slices.Equal(got, want) {
			t.Errorf("%s is declared as\n%s\nwant\n%s", m, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// TestEveryDeclaredFieldHasAType: a kind neither store can type would be a
// table declaration either refuses.
func TestEveryDeclaredFieldHasAType(t *testing.T) {
	t.Parallel()
	if len(Tables()) < 100 {
		t.Fatalf("tables.json declares %d tables, too few to be every measurement", len(Tables()))
	}
	for m, table := range Tables() {
		if len(table.Tags) == 0 {
			t.Errorf("%s declares no tag", m)
		}
		for f, kind := range table.Fields {
			if influxType[kind] == "" || sqlType(kindValue[kind]) == "" {
				t.Errorf("%s.%s is of kind %q, which no store types", m, f, kind)
			}
		}
	}
}

func toAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
