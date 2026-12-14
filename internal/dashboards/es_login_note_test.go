package dashboards

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestEveryElasticsearchPanelOfALoginSaysWhatItLacksBeforeTheReshape: an
// Elasticsearch panel reads one field, and a store -migrate -yes has not
// reshaped holds a login written before 2.12.0 only under the tag's name, so
// every panel that groups or lists a measurement 2.12.0 moved a login out of
// says so; "Recent stars" did not. A measurement new in 2.12.0, whose login
// was a field from the start, owes nothing.
func TestEveryElasticsearchPanelOfALoginSaysWhatItLacksBeforeTheReshape(t *testing.T) {
	t.Parallel()
	logins := regexp.MustCompile(`"(stargazer|forked_by|author_login|reviewer_login|actor_login|mentioned_login|` +
		`requested_reviewer_login|review_requester_login|party)(\.keyword)?"`)
	index := regexp.MustCompile(`_index:ghchronicle-(gh_\w+)`)
	bornFields := []string{"gh_sponsors_activity"}
	noted := 0
	for title, p := range rendered(t, "elasticsearch") {
		raw, err := json.Marshal(map[string]any{"targets": p["targets"], "transformations": p["transformations"]})
		if err != nil {
			t.Fatal(err)
		}
		if !logins.Match(raw) {
			continue
		}
		indices := index.FindAllStringSubmatch(string(raw), -1)
		if len(indices) > 0 && !slices.ContainsFunc(indices, func(m []string) bool {
			return !slices.Contains(bornFields, m[1])
		}) {
			continue
		}
		desc, _ := p["description"].(string)
		if !strings.Contains(desc, esLoginNote) {
			t.Errorf("%q reads a login in Elasticsearch and does not say what a store not yet reshaped shows", title)
			continue
		}
		noted++
	}
	if noted < 10 {
		t.Errorf("only %d Elasticsearch panels read a login: the panels have moved", noted)
	}
}
