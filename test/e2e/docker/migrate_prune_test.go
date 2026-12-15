//go:build dockere2e

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/pointset"
)

// What -migrate -yes, the binary itself, does with the prune of 2.11.0 in the
// three stores that can be asked: of runs as 2.9.0 and 2.10.0 wrote them, at
// their own instants, it removes the row a run closed while waiting for
// approval left, the row of a request an approval answered with another
// attempt, and the second end GitHub moved months later, and keeps every
// other row: a run still waiting, a re-run's earlier attempt, a run with two
// final conclusions in one attempt, and the row of another measurement. The
// SQL file gets the rule as one DO block, which replayed after the rows as
// the SQL sink writes them removes the same three. Every store is held to
// every row and value it held, less exactly those three, through
// test/e2e/pointset. The dry run before changes nothing, the state file
// records the prune applied in each store, and a second -migrate -yes finds
// nothing to remove and writes no second block.

const pruneYesNamespace = "migrate15pruneyes"

const supersededID = "2.11.0/gh_workflow_run/superseded"

// supersededRows is one run of each shape, each row at its own instant, and
// a repository row beside them.
func supersededRows(at time.Time) []sink.Point {
	row := func(id, attempt int64, conclusion string, when time.Time, lasted int64) sink.Point {
		return sink.Point{
			Measurement: "gh_workflow_run", Time: sink.Within(when, id),
			Tags: map[string]string{
				"owner": "o", "repo": "r", "full_name": "o/r", "workflow": "ci", "event": "pull_request",
				"conclusion": conclusion, "actor": "o",
			},
			Fields: map[string]any{"run_id": id, "attempt": attempt, "duration_seconds": lasted},
		}
	}
	return []sink.Point{
		row(19500000101, 1, "action_required", at, 0),
		row(19500000101, 1, "failure", at.Add(13*time.Hour), 46800),
		row(19500000102, 1, "action_required", at, 0),
		row(19500000102, 2, "success", at.Add(2*time.Hour), 300),
		row(19500000103, 1, "success", at.Add(-90*24*time.Hour), 58),
		row(19500000103, 1, "success", at.Add(time.Hour), 7776058),
		row(19500000104, 1, "action_required", at, 0),
		row(19500000105, 1, "failure", at, 60),
		row(19500000105, 2, "success", at.Add(time.Hour), 61),
		row(19500000106, 1, "action_required", at, 0),
		row(19500000106, 1, "success", at.Add(time.Hour), 60),
		row(19500000106, 1, "failure", at.Add(2*time.Hour), 60),
		{Measurement: "gh_repo", Time: at, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

// pruneYesConfig is the configuration -migrate -yes reads: the three stores
// in the namespace, a SQL file nothing has written yet, the shared fake
// GitHub, and a state file of an older release, so that what the stores hold
// is not taken as this release's.
func pruneYesConfig(t *testing.T, s *Stack, dir, github string) string {
	t.Helper()
	return yesConfig(t, s, dir, github, pruneYesNamespace)
}

// yesConfig is pruneYesConfig for the namespace ns.
func yesConfig(t *testing.T, s *Stack, dir, github, ns string) string {
	t.Helper()
	state := filepath.Join(dir, "state.json")
	if err := os.WriteFile(state, []byte(`{"last_run":{"repo":"2026-09-27T10:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`github:
  token: e2e-token
  base_url: %s
  timeout: 30s
targets:
  user: %s
sinks:
  influxdb:
    url: %s
    token: %s
    bucket: %s
  postgres:
    dsn: %s
  elasticsearch:
    url: %s
    prefix: %s
  sql:
    dialect: postgres
    path: %s
state_file: %s
log:
  level: debug
`, github, sqlStoresLogin, s.InfluxURL, s.InfluxToken, ns,
		pgSinkDSN(s)+"&search_path="+ns, s.ElasticsearchURL, ns,
		filepath.Join(dir, "points.sql"), state)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// pruneYesReplay is the schema the SQL file is replayed into: the rows as the
// SQL sink wrote them, then what -migrate -yes wrote into the file.
const pruneYesReplay = "migrate15pruneyessql"

// supersededGone is whether a row of supersededRows is one the prune
// removes: run 101's wait, run 102's request, and run 103's second end.
func supersededGone(p sink.Point) bool {
	id, _ := p.Fields["run_id"].(int64)
	conclusion, lasted := p.Tags["conclusion"], p.Fields["duration_seconds"]
	return p.Measurement == "gh_workflow_run" && (id == 19500000101 && conclusion == "action_required" ||
		id == 19500000102 && conclusion == "action_required" || id == 19500000103 && lasted == int64(7776058))
}

// pointsAsSet is the rows a store keeps of the points, every identity and
// the JSON of each field, as test/e2e/pointset compares them.
// reshapedByMigrateYes is the points as the reshapes -migrate -yes applies
// leave them: each tag a Reshape entry carries is the field it became, a
// boolean where the entry says so, and a field the row already held kept.
func reshapedByMigrateYes(points []sink.Point) []sink.Point {
	out := make([]sink.Point, len(points))
	for i, p := range points {
		for _, m := range migrate.Registry {
			if m.Kind == migrate.Reshape && m.Measurement == p.Measurement {
				p = carriedToFields(p, m)
			}
		}
		out[i] = p
	}
	return out
}

// carriedToFields is p with each tag m carries moved to its field.
func carriedToFields(p sink.Point, m migrate.Migration) sink.Point {
	for tag, field := range m.Carry {
		value, ok := p.Tags[tag]
		if !ok {
			continue
		}
		p.Tags, p.Fields = maps.Clone(p.Tags), maps.Clone(p.Fields)
		if p.Fields == nil {
			p.Fields = map[string]any{}
		}
		delete(p.Tags, tag)
		if _, held := p.Fields[field]; held {
			continue
		}
		if slices.Contains(m.CarryBool, field) {
			p.Fields[field] = value == "true"
		} else {
			p.Fields[field] = value
		}
	}
	return p
}

func pointsAsSet(t *testing.T, points []sink.Point) pointset.Set {
	t.Helper()
	set := pointset.Set{}
	for _, p := range points {
		fields := map[string]string{}
		for k, v := range p.Fields {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			fields[k] = string(b)
		}
		set[identityOf(p.Measurement, p.Tags, p.Time)] = fields
	}
	return set
}

func identityOf(measurement string, tags map[string]string, at time.Time) pointset.Identity {
	pairs := make([]string, 0, len(tags))
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		pairs = append(pairs, k+"="+tags[k])
	}
	return pointset.Identity{
		Measurement: measurement, Tags: strings.Join(pairs, ","), Time: at.UTC().Format(time.RFC3339Nano),
	}
}

// tagKeysOf is the tag keys each measurement of the points carries: what
// tells a tag from a field in a store that answers with flat rows.
func tagKeysOf(points []sink.Point) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, p := range points {
		if out[p.Measurement] == nil {
			out[p.Measurement] = map[string]bool{}
		}
		for k := range p.Tags {
			out[p.Measurement][k] = true
		}
	}
	return out
}

// rowsAsSet is a store's flat rows of one measurement as a Set: the column
// timeKey is the instant, a tag key of the seed is a tag, a null is no value
// and any other column a field. A row read twice is an error: a Set would
// keep it once, and the store held it twice.
func rowsAsSet(t *testing.T, set pointset.Set, store, measurement, timeKey string, tagKeys map[string]bool,
	rows []map[string]json.RawMessage,
) {
	t.Helper()
	for _, row := range rows {
		at, err := rowInstant(row[timeKey])
		if err != nil {
			t.Fatalf("%s %s: the instant of %v: %v", store, measurement, row, err)
		}
		tags, fields, err := rowColumns(row, timeKey, tagKeys)
		if err != nil {
			t.Fatalf("%s %s: %v", store, measurement, err)
		}
		id := identityOf(measurement, tags, at)
		if _, twice := set[id]; twice {
			t.Errorf("%s holds %s twice", store, id)
		}
		set[id] = fields
	}
}

// rowInstant is a row's instant, in RFC 3339 or as InfluxDB 3 answers it, in
// UTC without a zone.
func rowInstant(raw json.RawMessage) (time.Time, error) {
	var stamp string
	if err := json.Unmarshal(raw, &stamp); err != nil {
		return time.Time{}, err
	}
	if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		return at, nil
	}
	return time.Parse("2006-01-02T15:04:05.999999999", stamp)
}

// rowColumns is a row's tags and the JSON of each field, every column but the
// instant, the measurement and a null.
func rowColumns(row map[string]json.RawMessage, timeKey string, tagKeys map[string]bool) (tags, fields map[string]string, err error) {
	tags, fields = map[string]string{}, map[string]string{}
	for k, raw := range row {
		switch {
		case k == timeKey || k == "measurement" || string(raw) == "null":
		case tagKeys[k]:
			var v string
			if err = json.Unmarshal(raw, &v); err != nil {
				return nil, nil, fmt.Errorf("the tag %s is %s", k, raw)
			}
			tags[k] = v
		default:
			var compact bytes.Buffer
			if err = json.Compact(&compact, raw); err != nil {
				return nil, nil, err
			}
			fields[k] = compact.String()
		}
	}
	return tags, fields, nil
}

// supersededSets is every row and value each store holds of the runs and the
// repository row, and the replay once it is loaded, by store.
func supersededSets(ctx context.Context, t *testing.T, s *Stack, points []sink.Point, replayed bool) map[string]pointset.Set {
	t.Helper()
	replay := ""
	if replayed {
		replay = pruneYesReplay
	}
	return heldSets(ctx, t, s, pruneYesNamespace, replay, points)
}

// heldSets is every row and value each store of the namespace holds of the
// measurements the points name, and the schema the SQL file was replayed
// into when one is named, by store.
func heldSets(ctx context.Context, t *testing.T, s *Stack, ns, replay string, points []sink.Point) map[string]pointset.Set {
	t.Helper()
	tagKeys := tagKeysOf(points)
	out := map[string]pointset.Set{}
	schemas := map[string]string{"postgres": ns}
	if replay != "" {
		schemas["sql"] = replay
	}
	for _, m := range slices.Sorted(maps.Keys(tagKeys)) {
		var influx []map[string]json.RawMessage
		asideInfluxSQL(ctx, t, s, ns, `SELECT * FROM "`+m+`"`, &influx)
		addTo(out, "influxdb", func(set pointset.Set) { rowsAsSet(t, set, "influxdb", m, "time", tagKeys[m], influx) })
		for store, schema := range schemas {
			text, err := s.Psql(ctx, "SELECT row_to_json(r) FROM "+schema+"."+m+" r")
			if err != nil {
				t.Fatalf("%s %s: %v\n%s", store, m, err, text)
			}
			var rows []map[string]json.RawMessage
			for line := range strings.Lines(strings.TrimSpace(text)) {
				var row map[string]json.RawMessage
				if err = json.Unmarshal([]byte(line), &row); err != nil {
					t.Fatalf("%s %s: %v: %s", store, m, err, line)
				}
				rows = append(rows, row)
			}
			addTo(out, store, func(set pointset.Set) { rowsAsSet(t, set, store, m, "time", tagKeys[m], rows) })
		}
		docs := esSources(ctx, t, s, ns+"-"+m)
		addTo(out, "elasticsearch", func(set pointset.Set) {
			rowsAsSet(t, set, "elasticsearch", m, "@timestamp", tagKeys[m], docs)
		})
	}
	return out
}

func addTo(sets map[string]pointset.Set, store string, fill func(pointset.Set)) {
	if sets[store] == nil {
		sets[store] = pointset.Set{}
	}
	fill(sets[store])
}

// esSources is the source of every document of one index, whatever its _id.
func esSources(ctx context.Context, t *testing.T, s *Stack, index string) []map[string]json.RawMessage {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.ElasticsearchURL+"/"+index+"/_search",
		strings.NewReader(`{"size":1000,"query":{"match_all":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := stackClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var found struct {
		Hits struct {
			Hits []struct {
				Source map[string]json.RawMessage `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s %s", index, res.Status, body)
	}
	if err = json.Unmarshal(body, &found); err != nil {
		t.Fatalf("%s: %v: %s", index, err, body)
	}
	out := make([]map[string]json.RawMessage, 0, len(found.Hits.Hits))
	for _, h := range found.Hits.Hits {
		out = append(out, h.Source)
	}
	return out
}

// holdExactly fails for every store whose rows or values differ from want.
func holdExactly(t *testing.T, when string, got map[string]pointset.Set, want pointset.Set, stores ...string) {
	t.Helper()
	for _, store := range stores {
		if d := pointset.Diff(want, got[store]); !d.Empty() {
			t.Errorf("%s, %s holds other rows or values than it should (first: what it should hold):\n%s",
				when, store, d)
		}
	}
}

// replayTheSQLFile loads, into a schema of its own, the rows as the SQL sink
// writes them and then the file -migrate -yes wrote, as a user replays both.
func replayTheSQLFile(ctx context.Context, t *testing.T, s *Stack, dir, schema string, points []sink.Point) {
	t.Helper()
	seed := filepath.Join(dir, "seed.sql")
	w := sink.NewSQL("postgres", seed, 0, 0)
	if _, err := w.Write(ctx, points); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	file.WriteString("DROP SCHEMA IF EXISTS " + schema + " CASCADE;\nCREATE SCHEMA " + schema +
		";\nSET search_path TO " + schema + ";\n")
	for _, path := range []string{seed, filepath.Join(dir, "points.sql")} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file.Write(b)
		file.WriteString("\n")
	}
	t.Cleanup(func() { _, _ = s.Psql(context.WithoutCancel(ctx), "DROP SCHEMA IF EXISTS "+schema+" CASCADE;") })
	if out, err := s.LoadSQL(ctx, &file); err != nil {
		t.Fatalf("replaying the SQL file: %v\n%s", err, out)
	}
}

func TestTheSupersededRowsAreRemovedByMigrateYesAndNothingElse(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	points := supersededRows(at)
	seedRuns(ctx, t, s, pruneYesNamespace, points)
	all := pointsAsSet(t, points)
	kept := pointsAsSet(t, slices.DeleteFunc(slices.Clone(points), supersededGone))
	if len(all)-len(kept) != 3 {
		t.Fatalf("the seed names %d rows the prune removes, want 3", len(all)-len(kept))
	}

	dir, err := sqlStoresWorkDir("migrate-prune")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	cfgPath := pruneYesConfig(t, s, dir, gh.URL())
	stores := []string{"influxdb", "postgres", "elasticsearch"}

	holdExactly(t, "as seeded", supersededSets(ctx, t, s, points, false), all, stores...)
	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	if n := strings.Count(stdout, "pending     "+supersededID); n != 4 ||
		!strings.Contains(stdout, "3 rows of gh_workflow_run are replaced by a row of the same run the store holds") {
		t.Errorf("the plan finds the prune pending in %d stores, want the three and the SQL file:\n%s", n, stdout)
	}
	holdExactly(t, "after the plan", supersededSets(ctx, t, s, points, false), all, stores...)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+pruneYesNamespace+"-*/_refresh", "", "")
	// The same -migrate -yes reshapes the runs too (2.12.0/gh_workflow_run/actor):
	// what is kept is the rows the prune leaves, each with its actor a field.
	reshaped := reshapedByMigrateYes(points)
	kept = pointsAsSet(t, slices.DeleteFunc(reshapedByMigrateYes(points), supersededGone))
	replayTheSQLFile(ctx, t, s, dir, pruneYesReplay, points)
	got := supersededSets(ctx, t, s, reshaped, true)
	holdExactly(t, "after -migrate -yes", got, kept, append(slices.Clone(stores), "sql")...)
	state := run.LoadState(filepath.Join(dir, "state.json"))
	for _, store := range append(slices.Clone(stores), "sql") {
		if rec := state.Stores[store]; rec == nil || rec.Applied[supersededID].IsZero() {
			t.Errorf("the state file does not record the prune applied in %s: %+v", store, rec)
		}
	}

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     "+supersededID) {
		t.Errorf("a second -migrate -yes still finds the prune pending:\n%s", stdout)
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+pruneYesNamespace+"-*/_refresh", "", "")
	holdExactly(t, "after a second -migrate -yes", supersededSets(ctx, t, s, reshaped, false), kept, stores...)
	file, err := os.ReadFile(filepath.Join(dir, "points.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(file), "DO $ghchronicle_prune$"); n != 1 {
		t.Errorf("the SQL file holds %d prunes after a second -migrate -yes, want the one", n)
	}
}
