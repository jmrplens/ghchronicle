package collect

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// RulesetHistory records every version of every ruleset a repository has,
// dated when that version was saved.
//
// gh_ruleset says what a ruleset enforces today and how many days ago it last
// changed. That number only summarizes: a ruleset switched off on a Tuesday
// and back on the Friday after reads as "changed three days ago" and nothing
// collected says a protection was ever absent. The history endpoint is the
// changelog itself, one entry per saved version with the actor that saved it,
// and it is the only record GitHub keeps of the moment a protection was turned
// off. Measured on 2026-09-11 against the ruleset guarding this account's
// busiest repository: 20 versions between 2026-05-06 and 2026-09-07, 3 KB, one
// core request, with an ETag so an unchanged history is a 304 on every sweep
// after the first.
//
// One list per repository, one history per ruleset, and one read per version
// GitHub still serves. The list is the REST one rather than the GraphQL page
// RepoDetail already reads: that page carries no database id, the history
// endpoint is addressed by nothing else, and a REST list is conditional where
// a GraphQL point never is. Every request carries an ETag, so a version is
// charged once and answers 304 after that, which is not charged (measured
// 2026-12-08): a day on which nobody edited a protection costs nothing from
// the budget at all.
//
// GitHub keeps a ruleset's history for about 180 days: measured kept at 142
// days and gone at 190 on 2026-12-08, and the enterprise-cloud documentation
// says 180. A version older than that exists only in a store that collected
// it while it was served.
//
// The list and the history answer 404 for a ruleset that has been deleted
// between the list and the read, and for a repository whose rulesets this
// token cannot see. Neither is a failure of the sweep. A version the history
// has just listed is another matter: its read failing, a 404 included, is a
// failure, and that version is not written.
type RulesetHistory struct {
	// Walk bounds how far back the history is read. A sweep reads the newest
	// page of a hundred versions, which is every version any ruleset on the
	// measured account has; a backfill keeps paging.
	Walk Walk
}

// rulesetSummary is the part of GET /repos/{r}/rulesets a version needs:
// the id the history is addressed by. The name and target a version row
// carries come from that version's own state, never from the list, which
// says what the ruleset is called today: a ruleset renamed or retargeted
// would otherwise write its whole history again under the new value, each
// version two rows at one instant.
type rulesetSummary struct {
	ID int64 `json:"id"`
}

// rulesetAt is GET .../rulesets/{id}/history/{version_id}: the ruleset as
// it stood when that version was saved. Only the two values a version row is
// tagged with are decoded; the rules themselves are not collected here.
type rulesetAt struct {
	State struct {
		Name   string `json:"name"`
		Target string `json:"target"`
	} `json:"state"`
}

// rulesetVersion is one entry of the changelog. GitHub names the actor by id
// and type only; the login is not in the response.
type rulesetVersion struct {
	VersionID int64     `json:"version_id"`
	UpdatedAt time.Time `json:"updated_at"`
	Actor     struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"actor"`
}

// Collect takes the sweep time like every per-repository collector and does
// not use it: every row carries the date GitHub saved that version, which is
// the whole point of the measurement.
func (rh RulesetHistory) Collect(ctx context.Context, c *ghapi.Client, repo Repo, _ time.Time) ([]sink.Point, error) {
	var rulesets []rulesetSummary
	if _, _, err := c.GetJSON(ctx, "/repos/"+repo.FullName+"/rulesets?per_page=100", &rulesets, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	base := repoTags(repo.Owner, repo.Name)
	var points []sink.Point
	var failed error
	for _, rs := range rulesets {
		// One ruleset GitHub refuses never ends a walk whose other rulesets
		// are in hand.
		pts, err := rh.versions(ctx, c, repo, base, rs)
		points = append(points, pts...)
		failed = errors.Join(failed, err)
	}
	return points, failed
}

// versions reads one ruleset's changelog, newest first, and stops at the
// walk's bound. Each version inside it is read on its own for the name and
// target it was saved with; a version whose read fails is not written, and
// the others are.
func (rh RulesetHistory) versions(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, rs rulesetSummary) ([]sink.Point, error) {
	id := strconv.FormatInt(rs.ID, 10)
	prefix := "/repos/" + repo.FullName + "/rulesets/" + id + "/history"
	url := githubPage(repo.FullName, "rules", id)
	var listed []rulesetVersion
	err := pages(ctx, c, rh.Walk, 1, func(page int) string {
		return prefix + "?per_page=100&page=" + strconv.Itoa(page)
	}, func(rows []rulesetVersion) bool {
		for _, v := range rows {
			if rh.Walk.past(v.UpdatedAt) {
				return false
			}
			listed = append(listed, v)
		}
		return true
	})
	var points []sink.Point
	var unread []error
	for _, v := range listed {
		var at rulesetAt
		vid := strconv.FormatInt(v.VersionID, 10)
		if _, _, readErr := c.GetJSON(ctx, prefix+"/"+vid, &at, ""); readErr != nil {
			// Never today's name in its place: that is the double this read
			// exists to avoid, and it would hide a version GitHub refused.
			unread = append(unread, fmt.Errorf("ruleset %s version %s: %w", id, vid, readErr))
			continue
		}
		// The actor type is closed (User, Integration, Bot) and the id is
		// not: a series per actor id would be a series per person who ever
		// edited a rule, so the id rides as a field.
		points = append(points, sink.Point{
			Measurement: "gh_ruleset_version",
			Tags: merge(base, map[string]string{
				// Lowercased like the target tag on the gh_ruleset row, so
				// one dashboard reads both. The REST answer is already in
				// lowercase; this keeps the tag the same if that ever
				// changes.
				"ruleset": orNone(at.State.Name), "target": strings.ToLower(orNone(at.State.Target)),
				"actor_type": strings.ToLower(orNone(v.Actor.Type)),
			}),
			Fields: withURL(map[string]any{
				"versions": 1, "version_id": v.VersionID,
				"ruleset_id": rs.ID, "actor_id": v.Actor.ID,
			}, url),
			Time: v.UpdatedAt,
		})
	}
	return points, errors.Join(append([]error{err}, unread...)...)
}
