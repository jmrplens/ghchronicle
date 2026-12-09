package collect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// TestFollowNamesReadsAroundANameThatLeadsNowhere: each name is asked with
// followRenames, a renamed one answers its new name and the same id, and a
// name GitHub does not serve is left out of the answer without an error. As
// GitHub answers, with the others' data and an error whose path is the alias,
// the batch is read whole: one query a batch. An answer whose error names no
// alias is not one name's, and the batch is halved around it instead of each
// name of it being asked alone.
func TestFollowNamesReadsAroundANameThatLeadsNowhere(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		path    bool
		queries int
	}{
		// Two batches of 25 and 8, each answered whole.
		{"errors that name their alias", true, 2},
		// The second batch, its two names leading nowhere last, halved to 4
		// and 4, the second of those to 2 and 2, and the last to 1 and 1:
		// eight queries, where one name at a time after the failed batch
		// took ten.
		{"errors that name no alias", false, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			var queries []string
			f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
				queries = append(queries, query)
				_ = json.NewEncoder(w).Encode(followAnswer(t, query, c.path))
			})
			names := []string{"octocat/old", "not a name"}
			for i := range 30 {
				names = append(names, fmt.Sprintf("octocat/r%02d", i))
			}
			names = append(names, "octocat/gone", "octocat/hidden")
			got, err := FollowNames(ctx(t), f.Client, names)
			if err != nil {
				t.Fatal(err)
			}
			if got["octocat/old"] != (Followed{Name: "octocat/new", ID: 7}) {
				t.Errorf("the renamed name answers %+v", got["octocat/old"])
			}
			if got["octocat/r29"] != (Followed{Name: "octocat/r29", ID: 3}) {
				t.Errorf("a name beside the gone ones answers %+v", got["octocat/r29"])
			}
			_, gone := got["octocat/gone"]
			_, hidden := got["octocat/hidden"]
			if gone || hidden || len(got) != 31 {
				t.Errorf("answered %d names, gone %v and hidden %v", len(got), gone, hidden)
			}
			if len(queries) != c.queries {
				t.Errorf("%d queries for 33 names and two leading nowhere, want %d", len(queries), c.queries)
			}
		})
	}
}

// TestFollowNamesHandsUpAnErrorAboutTheQuery: an error whose path is no alias
// of the batch, or whose type says it is not one name leading nowhere, is not
// read as a name gone, and a single name failing so is a failure.
func TestFollowNamesHandsUpAnErrorAboutTheQuery(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"r0": nil},
			"errors": []any{map[string]any{
				"type": "INTERNAL", "message": "boom", "path": []any{"r0"},
			}},
		})
	})
	got, err := FollowNames(ctx(t), f.Client, []string{"octocat/a"})
	if err == nil || len(got) != 0 {
		t.Errorf("an internal error answered %v and %v", got, err)
	}
	if aliasesLeadNowhere(&ghapi.PartialError{Errors: []ghapi.GraphQLError{
		{Type: "NOT_FOUND", Path: []any{"r5"}},
	}}, 5) {
		t.Error("an alias outside the batch was read as one of its names")
	}
	if aliasesLeadNowhere(&ghapi.PartialError{Errors: []ghapi.GraphQLError{
		{Type: "NOT_FOUND", Path: []any{"viewer"}},
	}}, 5) {
		t.Error("a path that is no alias was read as one")
	}
}

// followAnswer is what the fake answers one batch: octocat/gone is served
// nowhere and octocat/hidden is not shown to the token, each null with an
// error, whose path names the alias when path is set, as GitHub's does.
func followAnswer(t *testing.T, query string, path bool) map[string]any {
	t.Helper()
	data := map[string]any{}
	var errs []any
	for i := 0; strings.Contains(query, fmt.Sprintf(" r%d:", i)); i++ {
		alias := fmt.Sprintf("r%d", i)
		lost := func(kind, name string) {
			data[alias] = nil
			e := map[string]any{"type": kind, "message": "Could not resolve to a Repository with the name '" + name + "'."}
			if path {
				e["path"] = []any{alias}
			}
			errs = append(errs, e)
		}
		switch {
		case !strings.Contains(query, "followRenames: true"):
			t.Errorf("a name was asked without following renames: %s", query)
		case strings.Contains(query, alias+`: repository(owner: "octocat", name: "gone"`):
			lost("NOT_FOUND", "octocat/gone")
		case strings.Contains(query, alias+`: repository(owner: "octocat", name: "hidden"`):
			lost("FORBIDDEN", "octocat/hidden")
		case strings.Contains(query, alias+`: repository(owner: "octocat", name: "old"`):
			data[alias] = map[string]any{"nameWithOwner": "octocat/new", "databaseId": 7}
		default:
			prefix := alias + `: repository(owner: "octocat", name: "`
			name := query[strings.Index(query, prefix)+len(prefix):]
			name = name[:strings.Index(name, `"`)]
			data[alias] = map[string]any{"nameWithOwner": "octocat/" + name, "databaseId": len(name)}
		}
	}
	body := map[string]any{"data": data}
	if errs != nil {
		body["errors"] = errs
	}
	return body
}
