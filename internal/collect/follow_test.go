package collect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestFollowNamesHalvesAroundANameThatLeadsNowhere: each name is asked with
// followRenames, a renamed one answers its new name and the same id, and a
// name GitHub does not serve is left out of the answer without an error,
// found by halving the batch around it rather than by asking each name of
// the batch alone.
func TestFollowNamesHalvesAroundANameThatLeadsNowhere(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var queries []string
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		queries = append(queries, query)
		data := map[string]any{}
		body := map[string]any{"data": data}
		for i := 0; strings.Contains(query, fmt.Sprintf(" r%d:", i)); i++ {
			alias := fmt.Sprintf("r%d", i)
			switch {
			case !strings.Contains(query, "followRenames: true"):
				t.Errorf("a name was asked without following renames: %s", query)
			case strings.Contains(query, alias+`: repository(owner: "octocat", name: "gone"`):
				data[alias] = nil
				body["errors"] = []any{map[string]string{
					"type": "NOT_FOUND", "message": "Could not resolve to a Repository with the name 'octocat/gone'.",
				}}
			case strings.Contains(query, alias+`: repository(owner: "octocat", name: "old"`):
				data[alias] = map[string]any{"nameWithOwner": "octocat/new", "databaseId": 7}
			default:
				name := query[strings.Index(query, alias+`: repository(owner: "octocat", name: "`)+len(alias)+34:]
				name = name[:strings.Index(name, `"`)]
				data[alias] = map[string]any{"nameWithOwner": "octocat/" + name, "databaseId": len(name)}
			}
		}
		_ = json.NewEncoder(w).Encode(body)
	})
	names := []string{"octocat/old", "not a name"}
	for i := range 30 {
		names = append(names, fmt.Sprintf("octocat/r%02d", i))
	}
	names = append(names, "octocat/gone")
	got, err := FollowNames(ctx(t), f.Client, names)
	if err != nil {
		t.Fatal(err)
	}
	if got["octocat/old"] != (Followed{Name: "octocat/new", ID: 7}) {
		t.Errorf("the renamed name answers %+v", got["octocat/old"])
	}
	if _, ok := got["octocat/gone"]; ok || len(got) != 31 {
		t.Errorf("answered %d names, gone as %+v", len(got), got["octocat/gone"])
	}
	// Two batches of 25 and 7, the second with the gone name last, halved
	// to 3 and 4, 2 and 2, and 1 and 1: eight queries, where one name at a
	// time after the failed batch took nine.
	if len(queries) > 8 {
		t.Errorf("%d queries for 31 names and one gone", len(queries))
	}
}
