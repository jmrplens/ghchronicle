package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// secretRow is one secret scanning alert as the list returns it.
//
// There is deliberately no field for `secret`: the value is never asked for
// (every list request carries hide_secret=true, which measured on 2026-12-14
// drops the key from the answer altogether) and, were GitHub to send it
// anyway, it would have nowhere to be decoded into. Nor is any part of the
// first location kept but the names of its keys (locationKeys), and this
// matters beyond the points: an answer with an ETag is kept in the cache file
// as the value it was decoded into, encoded again, and the Action keeps that
// file in the repository's Actions cache.
type secretRow struct {
	Number            int          `json:"number"`
	HTMLURL           string       `json:"html_url"`
	State             string       `json:"state"`
	CreatedAt         time.Time    `json:"created_at"`
	UpdatedAt         time.Time    `json:"updated_at"`
	ResolvedAt        *time.Time   `json:"resolved_at"`
	Resolution        string       `json:"resolution"`
	ResolutionComment string       `json:"resolution_comment"`
	ResolvedBy        *secretActor `json:"resolved_by"`
	SecretType        string       `json:"secret_type"`
	SecretName        string       `json:"secret_type_display_name"`
	Provider          string       `json:"provider"`
	Validity          string       `json:"validity"`
	PubliclyLeaked    bool         `json:"publicly_leaked"`
	MultiRepo         bool         `json:"multi_repo"`
	Bypassed          bool         `json:"push_protection_bypassed"`
	BypassedBy        *secretActor `json:"push_protection_bypassed_by"`
	BypassReviewer    *secretActor `json:"push_protection_bypass_request_reviewer"`
	AssignedTo        *secretActor `json:"assigned_to"`
	// Only the names of the keys are read, to tell the kind of the location
	// apart: GitHub sends no type here, unlike the locations endpoint. Nil
	// where GitHub sent none.
	FirstLocation *locationKeys `json:"first_location_detected"`
	MoreLocations bool          `json:"has_more_locations"`
}

// secretActor is whoever resolved, bypassed, reviewed or was assigned an
// alert. Only the login is kept.
type secretActor struct {
	Login string `json:"login"`
}

// locationKeys is an alert's first location reduced to the names of its keys,
// sorted, which is all locationKind needs. Its values, the path, the lines,
// the commit and the blob, are dropped as it is decoded, so nothing that holds
// the decoded answer, the client's kept answers above all, ever holds them.
type locationKeys []string

// UnmarshalJSON keeps the names of an object's keys and none of its values.
func (k *locationKeys) UnmarshalJSON(b []byte) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(b, &object); err != nil {
		return err
	}
	*k = slices.Sorted(maps.Keys(object))
	return nil
}

// MarshalJSON writes the keys back with null values, so a kept answer decodes
// to the same keys when it is replayed after a 304.
func (k locationKeys) MarshalJSON() ([]byte, error) {
	object := make(map[string]any, len(k))
	for _, name := range k {
		object[name] = nil
	}
	return json.Marshal(object)
}

func (a *secretActor) login() string {
	if a == nil {
		return ""
	}
	return a.Login
}

// The two alert lists that page by number, each walked newest first by the
// instant it is ordered by: code scanning by creation, which is the only order
// it offers, and secret scanning by update (see secretScanning). One walker for
// both, so a fix to one cannot leave the other behind.
var (
	codeScanningPages   = numberedAlertPages(func(a *scanRow) time.Time { return a.CreatedAt })
	secretScanningPages = numberedAlertPages(func(a *secretRow) time.Time { return a.UpdatedAt })
)

// numberedAlertPages walks an alert list that pages by number, newest first by
// the instant at says.
//
// It is written out rather than handed to pages() because pages() folds a
// switched-off feature into an empty result, and that is exactly the
// distinction wanted here: only the first page can mean "the feature is off",
// and a refusal deeper in the walk is about the walk, whose pages stay.
func numberedAlertPages[T any](at func(*T) time.Time) alertPages[T] {
	return func(ctx context.Context, c *ghapi.Client, memory *Refusals, w Walk, path string) (rows []T, answered, more bool, err error) {
		most := w.limit(1)
		for page := 1; page <= most; page++ {
			var batch []T
			if _, _, e := memory.GetJSON(ctx, c, fmt.Sprintf("%s&page=%d", path, page), &batch, ""); e != nil {
				if isSkippable(e) {
					return rows, page > 1, page > 1, nil
				}
				if isPaginationLimit(e) {
					return rows, true, false, nil
				}
				return nil, false, false, e
			}
			rows = append(rows, batch...)
			if len(batch) < 100 {
				return rows, true, false, nil
			}
			// Newest first, so a backfill bounded by date stops here rather
			// than paying for every page back to the first alert and
			// discarding what lies past the bound.
			if w.past(at(&batch[len(batch)-1])) {
				break
			}
		}
		return rows, true, true, nil
	}
}

// secretScanning renders the secret scanning alert list: a row per alert the
// walk read, and the feature with its open count.
//
// Ordered by update, unlike the other two lists, because GitHub offers it
// here: one page of a sweep then sees an old alert resolved behind a hundred
// newer ones, which the code scanning walk cannot. A backfill bounded by Since
// still reads every alert raised since, an alert's updated_at never being
// before its created_at. Every state, by leaving `state` off: `state=all`
// answers 400 "State needs to be either 'open' or 'resolved'" (measured
// 2026-12-14).
//
// A repository with the feature off answers 404 "Secret scanning is disabled
// on this repository.", and one the token does not administer a plain 404:
// measured on 2026-12-14, 38 and 1 of the 73 repositories collected in
// production, against 34 that answered a list. Neither carries an ETag, so
// both go through the family's refusals and are paid once a day.
func (sc Security) secretScanning(ctx context.Context, c *ghapi.Client, repo Repo,
	base map[string]string, now time.Time,
) ([]sink.Point, error) {
	path := fmt.Sprintf("/repos/%s/secret-scanning/alerts?per_page=100&hide_secret=true&sort=updated&direction=desc", repo.FullName)
	rows, enabled, more, err := secretScanningPages(ctx, c, sc.Refusals, sc.Walk, path)
	if err != nil {
		return nil, err
	}
	points, unlocated := secretScanningItems(ctx, c, repo, rows, base)
	open, looked, err := openAlerts(ctx, c, path, rows, more, secretScanningPages)
	if err != nil {
		return points, errors.Join(unlocated, err)
	}
	// The open count has no group to keep apart, so where openAlerts could
	// not read every open alert, the open walk refused or cut, the count would
	// be the open ones among the newest hundred, under the true one. No row
	// is written then, and the newest row stays the last count that was
	// whole.
	if more && looked == nil {
		return points, unlocated
	}
	n := 0
	for i := range open {
		if open[i].State == "open" {
			n++
		}
	}
	// A sweep reads one page of a hundred, so past it the total is the
	// list's own, read from its last page as code scanning's is; a total
	// that cannot be read is the hundred read, which says a hundred or more.
	total := len(rows)
	if more {
		path := fmt.Sprintf("/repos/%s/secret-scanning/alerts?per_page=1&hide_secret=true", repo.FullName)
		if total, err = alertTotal[secretRow](ctx, c, path, total); err != nil {
			return points, errors.Join(unlocated, err)
		}
	}
	return append(points, securityFeaturePoint(base, "secret_scanning",
		githubPage(repo.FullName, "security", "secret-scanning"), enabled, n, total, now)), unlocated
}

// secretScanningItems renders one point per alert, in whatever state, and
// counts the places each was found.
//
// The row is dated when the alert was raised, which never moves, so a re-read
// rewrites the same row. Every value that can change after that is a field:
// the state and resolution, the validity GitHub checks again, publicly_leaked,
// set when a public leak is found later, the count of locations and the
// assignee. `secret_type` is a tag because GitHub never changes it on an
// alert: an edited custom pattern resolves the alert as pattern_edited and
// raises a new one.
//
// Nothing that says where the secret is reaches a point: not the path, the
// line, the commit or the blob of any location. On every repository where
// this account has the feature the history is public, so a path and a commit
// in a store a dashboard may share are a map to a working credential; the
// row's url opens the alert, whose page shows the locations to whoever GitHub
// lets see them.
//
// An alert found in more than one place has its locations counted from their
// own list. A failure of that read writes no row for the alert in this pass,
// so every store keeps the row the last pass wrote rather than one without the
// count (Elasticsearch replaces a document whole), and the failure is handed
// back joined while the other alerts are written.
func secretScanningItems(ctx context.Context, c *ghapi.Client, repo Repo, rows []secretRow, base map[string]string) ([]sink.Point, error) {
	points := make([]sink.Point, 0, len(rows))
	var errs []error
	for i := range rows {
		a := &rows[i]
		locations := 0
		if a.FirstLocation != nil {
			locations = 1
		}
		if a.MoreLocations {
			n, err := secretLocations(ctx, c, repo, a.Number)
			if err != nil {
				errs = append(errs, fmt.Errorf("secret scanning alert %d locations: %w", a.Number, err))
				continue
			}
			locations = n
		}
		points = append(points, sink.Point{
			Measurement: "gh_secret_scanning_alert_item",
			Tags: merge(base, map[string]string{
				"number":      strconv.Itoa(a.Number),
				"secret_type": orNone(a.SecretType),
			}),
			Fields: secretAlertFields(a, locations),
			Time:   a.CreatedAt,
		})
	}
	return points, errors.Join(errs...)
}

// secretAlertFields renders what one alert says about itself. The fields read
// by a panel are always written, so their columns exist from the first row;
// the logins, the resolver's comment and the time to resolve only when there
// is something.
func secretAlertFields(a *secretRow, locations int) map[string]any {
	resolution := orNone(a.Resolution)
	if a.State == "open" {
		// Spelled as the code scanning item spells it, so the column holds a
		// word on an open alert too.
		resolution = "open"
	}
	f := withURL(map[string]any{
		"alerts":                   1,
		"alert_state":              a.State,
		"resolution":               resolution,
		"validity":                 orNone(a.Validity),
		"publicly_leaked":          a.PubliclyLeaked,
		"multi_repo":               a.MultiRepo,
		"push_protection_bypassed": a.Bypassed,
		"locations":                locations,
		"first_location":           locationKind(a.FirstLocation),
		"secret_name":              orNone(a.SecretName),
		"provider":                 orNone(a.Provider),
	}, a.HTMLURL)
	setNonEmpty(f, "resolved_by", a.ResolvedBy.login())
	setNonEmpty(f, "resolution_comment", a.ResolutionComment)
	setNonEmpty(f, "bypassed_by", a.BypassedBy.login())
	setNonEmpty(f, "bypass_reviewer", a.BypassReviewer.login())
	setNonEmpty(f, "assignee", a.AssignedTo.login())
	if a.State == "resolved" {
		// An alert reopened keeps no time to resolve: it is not resolved.
		addTimeToResolve(f, a.ResolvedAt, a.CreatedAt)
	}
	return f
}

// locationKind names the kind of an alert's first location from the keys it
// holds, which is all the list gives: its first_location_detected carries the
// details of the location and not the `type` its own endpoint names it by.
// The shapes are the REST description's secret-scanning-location-* schemas:
// a wiki commit has a page_url beside the blob and the commit, a commit the
// blob and the commit alone, an Actions log a path with no blob, and every
// other kind one url named after it ("issue_body_url" is issue_body), beside
// at most an html_url.
func locationKind(loc *locationKeys) string {
	if loc == nil || len(*loc) == 0 {
		return noneTag
	}
	has := func(k string) bool { return slices.Contains(*loc, k) }
	switch {
	case has("page_url"):
		return "wiki_commit"
	case has("blob_sha"):
		return "commit"
	case has("workflow_run_id"), has("job_id"):
		return "actions_log"
	}
	// Sorted as decoded, so an answer that ever named two such urls reads the
	// same kind on every pass.
	for _, k := range *loc {
		if kind, ok := strings.CutSuffix(k, "_url"); ok && k != "html_url" && k != "blob_url" && k != "commit_url" {
			return kind
		}
	}
	if has("path") {
		return "actions_log"
	}
	return "unknown"
}

// secretLocations counts the places one alert was found, walked to a short
// page. Asked conditionally like every page, and answered 304 at no charge
// while nothing moved (measured on 2026-12-14). Not through the refusals: the
// list has just answered, so a refusal here is about this alert and not the
// feature, and is a failure of this read.
func secretLocations(ctx context.Context, c *ghapi.Client, repo Repo, number int) (int, error) {
	n := 0
	for page := 1; ; page++ {
		// Only the kind is decoded: the rest of a location is where the
		// secret is, which nothing here keeps.
		var batch []struct {
			Type string `json:"type"`
		}
		path := fmt.Sprintf("/repos/%s/secret-scanning/alerts/%d/locations?per_page=100&page=%d", repo.FullName, number, page)
		if _, _, err := c.GetJSON(ctx, path, &batch, ""); err != nil {
			return 0, err
		}
		n += len(batch)
		if len(batch) < 100 {
			return n, nil
		}
	}
}
