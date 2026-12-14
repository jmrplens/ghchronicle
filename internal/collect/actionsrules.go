package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// ActionsRules writes a repository's Actions policies as rulesets of target
// actions: which events and which actors may start which workflows.
//
// GitHub keeps them apart from every other ruleset. Their node id decodes to
// ActionsRuleset, yet the ruleset listing answers `targets=actions` with a 422
// "Invalid target found" and GraphQL's `repository.rulesets` lists the branch
// and tag rulesets alone (both measured on gitlab-mcp-server on 2026-12-14,
// which holds one policy beside three rulesets), so neither gh_ruleset's
// GraphQL page nor RulesetHistory's REST list ever sees one. Of the Actions
// settings it is the one that varies from repository to repository: the
// permissions, retention, fork approval and cache limits under
// /actions/permissions were measured constant or a 422 (see RepoInventory).
//
// The rows are gh_ruleset and gh_ruleset_rule with the tag keys the GraphQL
// rows carry, so one table reads both, and the same daily instant. Those two
// measurements are therefore written by two families, `repo` and `rulesets`,
// and a registry entry that ever names either of them names both families,
// which TestEveryMigrationNamesEveryFamilyThatWritesIt holds.
//
// Cost: the list, one conditional request per repository a day, and one more
// per policy for its conditions and rules. Every one answers 304 until a
// policy is edited, which is not charged: of 75 repositories of the account
// asked on 2026-12-14, 74 held none and one held one. GitHub serves no history
// of a policy (`.../history` answers 404), so an edit shows only as the day
// its row changed.
type ActionsRules struct {
	// Refusals remembers a repository that refused the list, a 404 for a
	// token without admin on it (measured on a conda-forge feedstock the
	// account maintains), so it is charged once a day rather than on every
	// pass. Nil asks every time.
	Refusals *Refusals
}

// actionsPolicies is GET /repos/{r}/actions/policies, which wraps its list
// in an object, unlike the ruleset listing.
type actionsPolicies struct {
	TotalCount int             `json:"total_count"`
	Policies   []actionsPolicy `json:"policies"`
}

// actionsPolicy is one entry of the list, which already carries everything
// the gh_ruleset row needs; only the rules want the second read.
type actionsPolicy struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	SourceType  string    `json:"source_type"`
	Enforcement string    `json:"enforcement"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// actionsPolicyDetail is GET /repos/{r}/actions/policies/{id}: the
// workflows the policy applies to and what it allows them.
type actionsPolicyDetail struct {
	Conditions struct {
		WorkflowPath *struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"workflow_path"`
	} `json:"conditions"`
	Rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			AllowedEvents []string `json:"allowed_events"`
			// Each actor is an id and a type, an id per person or app
			// that may start a workflow: unbounded, so only counted.
			AllowedActors []json.RawMessage `json:"allowed_actors"`
		} `json:"parameters"`
	} `json:"rules"`
}

// Collect reads one repository's policies. A refused list writes nothing and
// is no failure; a policy whose detail fails keeps its gh_ruleset row, which
// the list alone gives, and the failure is handed up beside the others' rows.
func (ar ActionsRules) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	prefix := repoPathPrefix + repo.FullName + "/actions/policies"
	policies, err := ar.list(ctx, c, prefix)
	if err != nil && len(policies) == 0 {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	base := repoTags(repo.Owner, repo.Name)
	day := now.UTC().Truncate(24 * time.Hour)
	var points []sink.Point
	// A list that failed part way still writes the pages it read, and says
	// so.
	failed := []error{err}
	for _, p := range policies {
		id := strconv.FormatInt(p.ID, 10)
		enforcement := strings.ToLower(p.Enforcement)
		fields := withURL(map[string]any{
			"rulesets": 1, "active": enforcement == "active",
			"days_since_change": int(now.Sub(p.UpdatedAt).Hours() / 24),
		}, githubPage(repo.FullName, "settings", "actions", "rules", id))
		// Whether the policy is the repository's own or inherited from its
		// organization or enterprise, which only these rows can say: the
		// GraphQL ruleset carries no such value.
		setNonEmpty(fields, "source_type", p.SourceType)
		points = append(points, sink.Point{
			Measurement: "gh_ruleset",
			// Lowercased like the GraphQL rows, whose enum is upper case, so
			// a policy and a branch ruleset share the vocabulary of both tags.
			Tags: merge(base, map[string]string{
				"ruleset": orNone(p.Name), "target": "actions", "enforcement": orNone(enforcement),
			}),
			Fields: fields,
			Time:   day,
		})

		var detail actionsPolicyDetail
		if _, _, readErr := ar.Refusals.GetJSON(ctx, c, prefix+"/"+id, &detail, ""); readErr != nil {
			// A policy deleted between the two reads, or one this endpoint
			// does not serve, is a ruleset without rules today, not a
			// failure. Anything else is, and the ruleset row still stands.
			if !isSkippable(readErr) {
				failed = append(failed, fmt.Errorf("actions policy %s: %w", id, readErr))
			}
			continue
		}
		points = append(points, detail.rulePoints(base, p.Name, day)...)
	}
	return points, errors.Join(failed...)
}

// list reads every page of the policies, a hundred a page, which is one
// page on every repository measured. A refusal past the first page is not
// "nothing here" any more: the policies already read are returned with it.
func (ar ActionsRules) list(ctx context.Context, c *ghapi.Client, prefix string) ([]actionsPolicy, error) {
	var policies []actionsPolicy
	for page := 1; ; page++ {
		path := prefix + "?per_page=100"
		if page > 1 {
			path += "&page=" + strconv.Itoa(page)
		}
		var listed actionsPolicies
		if _, _, err := ar.Refusals.GetJSON(ctx, c, path, &listed, ""); err != nil {
			if page > 1 {
				err = fmt.Errorf("actions policies page %d: %w", page, err)
			}
			return policies, err
		}
		policies = append(policies, listed.Policies...)
		if len(listed.Policies) < 100 || len(policies) >= listed.TotalCount {
			return policies, nil
		}
	}
}

// rulePoints is one gh_ruleset_rule row per rule, keyed as the GraphQL
// rulesets' rules are. No bypass field: a policy has no bypass actors in
// GitHub's answer, and a 0 would claim one was read.
func (d *actionsPolicyDetail) rulePoints(base map[string]string, name string, day time.Time) []sink.Point {
	// The workflow files a policy applies to are the difference between one
	// labeler and every workflow of the repository, so the patterns are kept,
	// joined by a space as a ruleset's refs are; a workflow path GitHub
	// accepts holds none.
	include, exclude := "", ""
	if wp := d.Conditions.WorkflowPath; wp != nil {
		include = strings.Join(wp.Include, " ")
		exclude = strings.Join(wp.Exclude, " ")
	}
	points := make([]sink.Point, 0, len(d.Rules))
	for _, rule := range d.Rules {
		fields := map[string]any{
			"rules": 1, "workflow_include": include, "workflow_exclude": exclude,
		}
		// Only restrict_action_events names events, and only
		// restrict_actions_actors actors. Each is written on its own rule
		// alone rather than empty on the others, which would read as a rule
		// that allows nothing, and on its own rule even empty, since that is
		// what that rule says.
		switch strings.ToLower(rule.Type) {
		case "restrict_action_events":
			fields["allowed_events"] = strings.Join(rule.Parameters.AllowedEvents, " ")
		case "restrict_actions_actors":
			fields["allowed_actors"] = len(rule.Parameters.AllowedActors)
		}
		points = append(points, sink.Point{
			Measurement: "gh_ruleset_rule",
			Tags: merge(base, map[string]string{
				"ruleset": orNone(name), "rule": strings.ToLower(orNone(rule.Type)),
			}),
			Fields: fields,
			Time:   day,
		})
	}
	return points
}
