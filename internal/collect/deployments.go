package collect

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// defaultAliasBatch is how many repositories go into one alias query.
//
// Five, not ten. The gateway gives up on a query it cannot finish in about ten
// seconds, and these two collectors ask for connections rather than scalars:
// measured on 2026-09-10, ten repositories of deployments took 5.3 s and a
// comparable ten-alias query took 8.4 s. Halving on the way down costs an
// extra round trip; a batch of five leaves the headroom to not need it.
const defaultAliasBatch = 5

// aliasBatch asks GitHub about several repositories in one GraphQL query.
//
// One alias per repository against a shared fragment is what makes a whole
// sweep cost one point instead of one per repository. Every collector in this
// package that reads repositories in batches is that same shape (Deployments,
// PolicyFiles, Totals and RepoDetail), so the skeleton lives here once: build
// the query, ask for less when the gateway refuses the group, decode by alias.
// aliasRetry says which of the two refusals happened and what to do about it.
//
// emit is called per repository that answered, so a caller can accumulate
// points and cursors at once; a repository whose alias came back null is
// skipped without failing the rest.
//
// A failure that still asked some repositories successfully comes back as a
// PartialError carrying how many, which is the difference between "no chunk
// answered" and "the chunks that answered had nothing to say". Those two are
// the same number of points and they are not the same event: see PartialError.
func aliasBatch[T any](ctx context.Context, c *ghapi.Client, repos []Repo, size int, build func(batch []Repo) string, emit func(repo Repo, node T)) error {
	asked, failed := aliasBatchAsked(ctx, c, repos, size, build, emit)
	if failed != nil && asked > 0 {
		return &PartialError{Asked: asked, Err: failed}
	}
	return failed
}

// PartialError is a batched read that failed for some of the repositories it
// covered and answered for the rest.
//
// Asked is how many repositories were in the chunks that answered, not how
// many rows came back, and the difference is the whole reason this type
// exists. A family whose collector legitimately writes nothing for a
// repository with nothing to report, deployments on an account that has never
// deployed, produces zero points from chunks that all answered perfectly; read
// as "the batch brought back nothing" that leaves the family unmarked and due
// again on the next tick, which at the built-in cadences is every fifteen
// minutes, twice as often as deployments runs, for as long as one repository
// keeps failing.
type PartialError struct {
	Asked int
	Err   error
}

func (e *PartialError) Error() string {
	return fmt.Sprintf("%s (%d repositories were asked successfully)", e.Err, e.Asked)
}

// Unwrap keeps the failure underneath reachable, so a rate limit or a canceled
// sweep is still found by errors.As through this wrapper.
func (e *PartialError) Unwrap() error { return e.Err }

// aliasBatchAsked is aliasBatch with the count carried through the halvings.
func aliasBatchAsked[T any](ctx context.Context, c *ghapi.Client, repos []Repo, size int, build func(batch []Repo) string, emit func(repo Repo, node T)) (int, error) {
	if size <= 0 {
		size = defaultAliasBatch
	}
	asked := 0
	var failed error
	for start := 0; start < len(repos); start += size {
		end := min(start+size, len(repos))
		batch := repos[start:end]

		var res map[string]json.RawMessage
		err := c.GraphQL(ctx, build(batch), nil, &res)
		if err != nil {
			retryAt, recoverable := aliasRetry(err, len(batch))
			switch {
			case !recoverable:
				failed = errors.Join(failed, err)
			case retryAt > 0:
				smaller, retryErr := aliasBatchAsked(ctx, c, batch, retryAt, build, emit)
				asked += smaller
				failed = errors.Join(failed, retryErr)
			}
			continue
		}
		decodeAliases(batch, res, emit)
		// The chunk, not the aliases it filled: an alias that came back null
		// is a repository that is gone, which is an answer.
		asked += len(batch)
	}
	return asked, failed
}

// aliasRetry decides what to do with a batch the gateway refused: the size to
// ask again at, and whether the refusal is recoverable at all. A recoverable
// refusal with a size of zero is a batch to drop.
//
// Two different refusals reach here as one error and they want opposite
// things.
//
// A query the gateway gave up on is too large. Halving it is the only recovery
// there is, and one repository that is still too large is a real failure. A
// query GitHub answers with RESOURCE_LIMITS_EXCEEDED is the same refusal
// without the wait: HTTP 200, an error for each field it gave up on and those
// fields null. Measured on 2026-12-14, five repositories of a hundred
// deployments each with their statuses answered so in two tries of three,
// 1,483 errors with state, latestStatus and creator null on every node, while
// three answered in 5.3 s at cost 3 every time; asked again the same day with
// statuses(last: 10), the five answered in three tries of three in 8.0 to
// 9.4 s, so the limit comes and goes with GitHub's load. Read as a failure,
// as it was up to 2.11.0, it failed the whole family for one batch.
//
// A NOT_FOUND or FORBIDDEN is one repository of the batch that was renamed
// away or is no longer visible to this token, and it costs the rest of the
// batch.
// Measured on 2026-09-10 against a batch of three aliases with one made-up
// name: HTTP 200, cost 1, the data for the two that exist, r1 null, and an
// errors array naming r1. internal/ghapi returns that errors array as the
// error and drops the body with it, so the only way to keep the repositories
// that did answer is to ask for them one at a time. A batch that is already
// one repository is the one that is gone, and dropping it is what every other
// GraphQL collector in this package does with the same error. Asking one at a
// time costs one point per repository, and only for the sweep that discovers
// it: the alternative is losing the rest of the batch on every sweep for as
// long as that repository stays in the list.
func aliasRetry(err error, batch int) (int, bool) {
	if askedTooMuch(err) {
		if batch > 1 {
			return batch / 2, true
		}
		return 0, false
	}
	// A spent budget and a canceled sweep arrive here too, and neither gets
	// smaller by being asked again: isSkippableGraphQL is what separates them
	// from a repository that is not there.
	if !isSkippableGraphQL(err) {
		return 0, false
	}
	if batch > 1 {
		return 1, true
	}
	return 0, true
}

// askedTooMuch says whether GitHub refused a query for its size, by its
// timeout or by RESOURCE_LIMITS_EXCEEDED, which an aliased batch answers by
// asking again in halves. Before isSkippableGraphQL wherever both are asked,
// since an answer can carry a NOT_FOUND for one alias beside the limit for
// the rest, and its first error is the one its text names.
func askedTooMuch(err error) bool {
	_, tooLarge := errors.AsType[*ghapi.TooLargeError](err)
	return tooLarge || ghapi.ResourceLimited(err)
}

// decodeAliases hands each repository the node its own alias came back under.
func decodeAliases[T any](batch []Repo, res map[string]json.RawMessage, emit func(repo Repo, node T)) {
	for i, repo := range batch {
		raw, ok := res["r"+strconv.Itoa(i)]
		if !ok || string(raw) == "null" {
			continue
		}
		var node T
		if err := json.Unmarshal(raw, &node); err != nil {
			continue
		}
		emit(repo, node)
	}
}

// aliasQuery writes `query { r0: repository(...) { <selection> } ... }` and
// appends the fragment the selections refer to.
func aliasQuery(batch []Repo, selection func(i int) string, fragment string) string {
	var b strings.Builder
	b.WriteString("query {")
	for i, repo := range batch {
		fmt.Fprintf(&b, " r%d: repository(owner: %q, name: %q) { %s }", i, repo.Owner, repo.Name, selection(i))
	}
	b.WriteString(" }")
	b.WriteString(fragment)
	return b.String()
}

// Deployments records every deployment GitHub has kept, dated when it was
// created, with the state of its latest status.
//
// This is the highest-volume dated fact the account has: 1,423 of them across
// ten repositories, against 24 releases. It is what turns deployment frequency
// from a guess based on releases into a measurement, and crossing commit with
// gh_commit gives the lead time from a commit to the deployment that carried
// it.
//
// REST cannot answer it. Measured: GET /repos/{r}/deployments returns objects
// whose keys are created_at, creator, description, environment, id, node_id,
// original_environment, payload, performed_via_github_app, ref,
// repository_url, sha, statuses_url, task, transient_environment, updated_at
// and url. There is no state anywhere in that object, so whether a deployment
// worked costs one more call per deployment: 433 on phonometry alone. In
// GraphQL latestStatus rides along, and ten repositories of a hundred
// deployments each cost one point.
//
// Two things about the shape of this data, both measured rather than assumed:
//
// Both measured on 2026-09-10 over the same reading: the ten repositories of
// this account that have deployments, newest hundred each, one query, HTTP
// 200, cost 1, nodeCount 1000, 5.0 s, 680 nodes.
//
//   - state mutates. A deployment that succeeded becomes INACTIVE when the
//     next one replaces it: 583 of those 680, and the status history says what
//     INACTIVE means (a superseded deployment carries SUCCESS at 10:44 and
//     INACTIVE at 12:56, when its replacement went live). INACTIVE means
//     "succeeded and was superseded", never failed, which is why the state tag
//     carries the outcome and the raw enum is a field: the outcome does not
//     move, so re-reading the same deployment rewrites its row instead of
//     adding a second one under a new tag value. A tag that moved would not
//     converge, it would open a second series at the same timestamp.
//   - a deployment needs its own identity tag. Two deployments of the same
//     environment can share a second: 14 of those 680 collide on environment,
//     task, outcome and createdAt, and without the id the second silently
//     replaces the first, exactly as a pull request would without its
//     number.
type Deployments struct {
	Repos []Repo
	// Batch is how many repositories asked without their statuses go into
	// one query. Zero means five.
	Batch int
	// StatusBatch is how many repositories asked with their statuses go into
	// one query. Zero means three: measured on 2026-12-14, five repositories
	// of a hundred deployments each with their statuses answered
	// RESOURCE_LIMITS_EXCEEDED in two tries of three, four once in 6.0 s,
	// and three in 5.3 s every time; the walk of every list here, nineteen
	// queries of three, took 0.7 to 5.2 s each with no error. The statuses
	// cost one point per repository page whatever the batch, so a smaller
	// batch costs only round trips.
	StatusBatch int
	// First bounds the deployments asked for per repository per page. Zero
	// means a hundred, which is the API's own maximum.
	First int
	// Walk pages further back. A sweep wants the newest page; a backfill walks
	// until the deployments are older than its bound. The CREATED_AT ordering
	// makes that one cursor per repository.
	Walk Walk
	// Bare says which repositories to ask without their statuses: those whose
	// last answer said they have never deployed, which is 56 of the 73 this
	// account collects. Their statuses would cost a point each to say nothing,
	// and five of them share one point without. A repository that deploys for
	// the first time is read bare once, its row getting its time to status
	// from the latest status as before 2.12.0, and with its statuses from the
	// next pass, which rewrites the row. Nil asks every repository with its
	// statuses.
	Bare func(full string) bool
	// Whole says which repositories to walk to the end of their list on a
	// sweep too, whatever Walk says: those the stores do not yet hold every
	// deployment's statuses of. Only a repository asked with its statuses is
	// walked whole, since a bare walk would have to be walked again.
	Whole func(full string) bool
}

// DeploymentLists is what a pass learned of each repository's list beside
// its rows.
type DeploymentLists struct {
	// Read is the repositories whose list this pass walked with its statuses
	// to the end, every page of it answered: the ones whose every deployment
	// now has a row carrying what its statuses say. A walk a Since bound or a
	// page bound stopped is not here, and nor is one whose batch failed.
	Read []string
	// Deployed is, for every repository that answered, whether its list
	// holds any deployment at all.
	Deployed map[string]bool
}

// deploymentFields is what both fragments ask of each deployment.
const deploymentFields = `
    databaseId createdAt environment state task
    latestStatus { state createdAt logUrl environmentUrl }
    creator { login } commit { oid } ref { name }`

// deploymentsFragment is on the connection rather than on Repository, so each
// repository in a batch can carry its own cursor.
//
// statuses(last: 10) and not first: the connection lists a deployment's
// statuses newest first, inside last as well, so last is the oldest ten,
// which hold the start of the chain: WAITING, QUEUED, IN_PROGRESS and the
// status that concluded it. Its end, INACTIVE, is latestStatus. Measured on
// 2026-12-14 over every deployment of this account, 3,532 in 17 repositories:
// none carried more than six statuses.
const deploymentsFragment = `
fragment deploypage on DeploymentConnection {
  totalCount
  pageInfo { hasNextPage endCursor }
  nodes {` + deploymentFields + `
    statuses(last: 10) { nodes { state createdAt } }
  }
}`

// bareDeploymentsFragment is the same without the statuses, for the
// repositories that have never deployed. A fragment of its own, and each
// query carries only the one its batch uses, because GraphQL refuses a
// fragment that is defined and not used.
const bareDeploymentsFragment = `
fragment deploypagebare on DeploymentConnection {
  totalCount
  pageInfo { hasNextPage endCursor }
  nodes {` + deploymentFields + `
  }
}`

type deploymentPage struct {
	Deployments struct {
		TotalCount int              `json:"totalCount"`
		PageInfo   pageInfo         `json:"pageInfo"`
		Nodes      []deploymentNode `json:"nodes"`
	} `json:"deployments"`
}

type deploymentNode struct {
	DatabaseID  int64     `json:"databaseId"`
	CreatedAt   time.Time `json:"createdAt"`
	Environment string    `json:"environment"`
	State       string    `json:"state"`
	Task        string    `json:"task"`
	// LatestStatus is nullable in the schema: a deployment nobody ever
	// reported a status for carries none. None of the 680 read on 2026-09-10
	// was in that state, so the guard is the schema's word rather than a
	// measured case, and the fields it feeds are simply left out when it is
	// absent.
	LatestStatus *struct {
		State          string    `json:"state"`
		CreatedAt      time.Time `json:"createdAt"`
		LogURL         string    `json:"logUrl"`
		EnvironmentURL string    `json:"environmentUrl"`
	} `json:"latestStatus"`
	// Statuses is the oldest ten, newest first, as GitHub lists them. Empty
	// for a repository asked bare.
	Statuses struct {
		Nodes []statusNode `json:"nodes"`
	} `json:"statuses"`
	Creator *struct {
		Login string `json:"login"`
	} `json:"creator"`
	Commit *struct {
		OID string `json:"oid"`
	} `json:"commit"`
	// Ref is null once the branch or tag it named is gone: 41 of the 680 nodes
	// read on 2026-09-10, spread across all three environments rather than
	// belonging to one kind of deployment.
	Ref *struct {
		Name string `json:"name"`
	} `json:"ref"`
}

// statusNode is one status of a deployment.
type statusNode struct {
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
}

func (d Deployments) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	points, _, err := d.Walked(ctx, c, now)
	return points, err
}

// Walked is Collect that also says which lists it walked to the end and
// which repositories have deployed at all, which the runner keeps so the
// next pass asks each repository the cheapest way that loses nothing.
func (d Deployments) Walked(ctx context.Context, c *ghapi.Client, _ time.Time) ([]sink.Point, DeploymentLists, error) {
	if len(d.Repos) == 0 {
		return nil, DeploymentLists{Deployed: map[string]bool{}}, nil
	}
	w := d.walker()
	todo := d.Repos
	var failed error
	for w.page = 1; len(todo) > 0; w.page++ {
		var rich, plain []Repo
		for _, repo := range todo {
			if w.bare[repo.FullName] {
				plain = append(plain, repo)
			} else {
				rich = append(rich, repo)
			}
		}
		w.next = nil
		// The two shapes are two calls and one page: what one of them asked
		// successfully says the page answered, as one call's chunks would.
		askedRich, richErr := aliasBatchAsked(ctx, c, rich, w.statusBatch, w.query("deploypage", deploymentsFragment), w.take)
		askedPlain, plainErr := aliasBatchAsked(ctx, c, plain, d.Batch, w.query("deploypagebare", bareDeploymentsFragment), w.take)
		if err := errors.Join(richErr, plainErr); err != nil {
			if asked := askedRich + askedPlain; asked > 0 {
				err = &PartialError{Asked: asked, Err: err}
			}
			failed = errors.Join(failed, err)
		}
		todo = w.next
	}
	// A batch that lost one repository to a rename is not in failed at all:
	// aliasBatch drops that case after asking one at a time. What is left is
	// worth reporting, and the rows that did arrive are worth keeping, so
	// both travel back together.
	return w.points, w.lists, failed
}

// deploymentWalk is one pass over the repositories' deployment lists: where
// each one's cursor is, what was read, and which go on to the next page.
type deploymentWalk struct {
	d           Deployments
	first       int
	statusBatch int
	// bare is decided once, before the first page, so a repository keeps the
	// shape it was first asked in for the whole walk: one that turns out to
	// have deployed is walked with its statuses by the next pass, not halfway
	// through this one.
	bare map[string]bool
	// after is one cursor per repository, so a batch can carry repositories
	// that are on different pages of their own history.
	after  map[string]string
	page   int
	next   []Repo
	points []sink.Point
	lists  DeploymentLists
}

func (d Deployments) walker() *deploymentWalk {
	w := &deploymentWalk{
		d: d, first: d.First, statusBatch: d.StatusBatch,
		bare:  make(map[string]bool, len(d.Repos)),
		after: make(map[string]string, len(d.Repos)),
		lists: DeploymentLists{Deployed: map[string]bool{}},
	}
	if w.first <= 0 {
		w.first = 100
	}
	if w.statusBatch <= 0 {
		w.statusBatch = 3
	}
	for _, repo := range d.Repos {
		w.bare[repo.FullName] = d.Bare != nil && d.Bare(repo.FullName)
	}
	return w
}

// query builds a batch's query on one of the two fragments.
func (w *deploymentWalk) query(spread, fragment string) func(batch []Repo) string {
	return func(batch []Repo) string {
		return aliasQuery(batch, func(i int) string {
			return "deployments(" + w.d.args(w.first, w.after[batch[i].FullName]) + ") { ..." + spread + " }"
		}, fragment)
	}
}

// take keeps one repository's page and decides whether its walk goes on.
func (w *deploymentWalk) take(repo Repo, node deploymentPage) {
	conn := &node.Deployments
	bare := w.bare[repo.FullName]
	if bare {
		// Nothing asked for them, so nothing may come from them, whatever an
		// answer carries.
		for i := range conn.Nodes {
			conn.Nodes[i].Statuses.Nodes = nil
		}
	}
	w.points = append(w.points, w.d.points(repo, conn.Nodes)...)
	w.lists.Deployed[repo.FullName] = conn.TotalCount > 0
	nodes, info := conn.Nodes, conn.PageInfo
	most := w.d.Walk.limit(1)
	if !bare && w.d.Whole != nil && w.d.Whole(repo.FullName) {
		// Past Walk's own bound, and not past the ceiling every unbounded
		// walk keeps.
		most = max(most, Unbounded.limit(1))
	}
	switch {
	case !info.HasNextPage:
		if !bare {
			w.lists.Read = append(w.lists.Read, repo.FullName)
		}
	case len(nodes) == 0, w.d.Walk.past(nodes[len(nodes)-1].CreatedAt):
	case w.page < most:
		w.after[repo.FullName] = info.EndCursor
		w.next = append(w.next, repo)
	}
}

// args writes the connection arguments, newest first so a walk can stop at a
// date rather than at a page.
func (Deployments) args(first int, cursor string) string {
	args := "first: " + strconv.Itoa(first) + ", orderBy: {field: CREATED_AT, direction: DESC}"
	if cursor != "" {
		args += ", after: " + strconv.Quote(cursor)
	}
	return args
}

func (Deployments) points(repo Repo, nodes []deploymentNode) []sink.Point {
	base := repoTags(repo.Owner, repo.Name)
	points := make([]sink.Point, 0, len(nodes))
	for i := range nodes {
		points = append(points, nodes[i].point(repo, base))
	}
	return points
}

func (n *deploymentNode) point(repo Repo, base map[string]string) sink.Point {
	// The deployment's own state, which is the authoritative one. The status
	// only speaks when the deployment carries no state of its own.
	state := n.State
	statusAt := time.Time{}
	fields := map[string]any{
		"deployments": 1,
		"creator":     login(n.Creator),
	}
	// The environment's own page, which is where a reader goes to see what is
	// live now.
	setNonEmpty(fields, "url", githubPage(repo.FullName, "deployments"))
	if s := n.LatestStatus; s != nil {
		statusAt = s.CreatedAt
		if state == "" {
			state = s.State
		}
		setNonEmpty(fields, "log_url", s.LogURL)
		setNonEmpty(fields, "environment_url", s.EnvironmentURL)
		if id := runID(s.LogURL); id > 0 {
			// The workflow run that performed the deployment, so a row here
			// joins gh_workflow_run without taking the URL apart in a panel.
			fields["run_id"] = id
		}
	}
	if n.Commit != nil {
		setNonEmpty(fields, "commit", n.Commit.OID)
	}
	if n.Ref != nil {
		setNonEmpty(fields, "ref", n.Ref.Name)
	}
	// The raw enum as a field, because it is the one thing here that moves:
	// ACTIVE becomes INACTIVE the moment the next deployment replaces this
	// one. Re-reading it rewrites this value in place rather than opening a
	// second series next to the first.
	fields["deployment_state"] = strings.ToLower(state)
	outcome := deploymentOutcome(state)
	// The outcome too: a deployment is pending before it is anything else,
	// and one held at an approval stays pending for weeks (seventy four days
	// on this account) before it succeeds, so as the tag `state` a sweep that
	// saw it pending and the next that saw it succeed were two rows at the
	// deployment's own instant for ever. Under a new name so a database that
	// already holds the tag column keeps accepting writes.
	fields["outcome"] = outcome
	fields["success"] = outcome == "success"
	fields["superseded"] = strings.EqualFold(state, "INACTIVE")
	n.phases(fields, state, statusAt)

	return sink.Point{
		Measurement: "gh_deployment",
		Tags: merge(base, map[string]string{
			// The identity of the deployment. Two of them can share a second
			// in the same environment, and without this the second overwrites
			// the first.
			"deployment":  strconv.FormatInt(n.DatabaseID, 10),
			"environment": orNone(n.Environment),
			"task":        orNone(n.Task),
		}),
		Fields: fields,
		// Dated when the deployment was created. The status moves for years
		// afterwards; the deployment happened once.
		Time: n.CreatedAt,
	}
}

// phases records how long the deployment took, where the time went, and how
// long it stayed live.
//
// How long it took and how long it stayed live are the same subtraction
// against different meanings, which is the trap in this data: for a
// superseded deployment latestStatus.createdAt is the moment its replacement
// went live, not the moment it finished. Measured: a deployment created at
// 10:42:33 finished at 10:44:23 and was marked INACTIVE at 12:56:34. Writing
// those 8,041 seconds as "seconds to status" would be wrong, so each meaning
// gets its own field and neither is ever written over the other.
//
// The time to status comes from the deployment's own statuses, the first
// that concluded it, and not from the latest: up to 2.11.0 only a sweep that
// saw a deployment before it was superseded wrote one, and of the 3,386
// successful deployments stored here on 2026-12-14, 1,428 had none and four
// kept a value a sweep wrote while they were still waiting or running (3 s
// where they took 283 to 596). The chain gave the stored value for every one
// of the other 2,006 deployments it could be checked against, and has one for
// 127 of the 1,428. The other 1,301 are older than 90 days, and GitHub serves
// a superseded deployment of that age with its INACTIVE status alone. Where
// the statuses say nothing, the latest status speaks as it did before.
//
// The phases split that time: how long the environment's rules held it,
// reviewers or a wait timer (WAITING until the next status), how long it then
// waited for a runner (QUEUED or PENDING until IN_PROGRESS), and how long it
// ran (IN_PROGRESS until the status that concluded it). Once it concluded a
// phase it never went through is 0, which is what happened and keeps the
// columns present from the first pass; before that, only a phase that ended
// is written.
func (n *deploymentNode) phases(fields map[string]any, state string, statusAt time.Time) {
	if n.CreatedAt.IsZero() {
		return
	}
	// INACTIVE is what a newer deployment did to this one, not a step of its
	// own progress: auto_inactive marks one still held at an approval or in
	// the queue too, and as the status after a WAITING it would close a wait
	// that never ended. latestStatus answers for it below.
	chain := slices.DeleteFunc(n.chain(), func(s statusNode) bool { return s.State == "INACTIVE" })
	end := slices.IndexFunc(chain, func(s statusNode) bool { return concludes(s.State) })
	if end >= 0 {
		fields["seconds_to_status"] = seconds(n.CreatedAt, chain[end].CreatedAt)
		chain = chain[:end+1]
	}
	waited := slices.IndexFunc(chain, func(s statusNode) bool { return s.State == "WAITING" })
	if waited >= 0 {
		if next := firstFrom(chain, waited, func(s string) bool { return s != "WAITING" }); next >= 0 {
			fields["seconds_waiting"] = seconds(chain[waited].CreatedAt, chain[next].CreatedAt)
		}
	}
	queued := slices.IndexFunc(chain, func(s statusNode) bool { return s.State == "QUEUED" || s.State == "PENDING" })
	if queued >= 0 {
		next := firstFrom(chain, queued, func(s string) bool { return s == "IN_PROGRESS" })
		if next < 0 && end >= 0 {
			// Concluded without ever running, as a deployment a reviewer
			// rejected does: the queue lasted until it concluded.
			next = len(chain) - 1
		}
		if next >= 0 {
			fields["seconds_queued"] = seconds(chain[queued].CreatedAt, chain[next].CreatedAt)
		}
	}
	running := slices.IndexFunc(chain, func(s statusNode) bool { return s.State == "IN_PROGRESS" })
	if end >= 0 {
		fields["seconds_running"] = 0
		if running >= 0 {
			fields["seconds_running"] = seconds(chain[running].CreatedAt, chain[end].CreatedAt)
		}
		for _, phase := range []string{"seconds_waiting", "seconds_queued"} {
			if _, ok := fields[phase]; !ok {
				fields[phase] = 0
			}
		}
	}
	if statusAt.IsZero() {
		return
	}
	if strings.EqualFold(state, "INACTIVE") {
		fields["seconds_live"] = seconds(n.CreatedAt, statusAt)
		return
	}
	if end < 0 {
		// Still pending, or a deployment whose statuses GitHub no longer
		// serves: the latest status is all there is.
		fields["seconds_to_status"] = seconds(n.CreatedAt, statusAt)
	}
}

// chain is the deployment's statuses oldest first. Statuses of one second are
// put in the order a deployment goes through them whatever order GitHub lists
// them in, since it dates them to the second: the walk of every deployment
// here on 2026-12-14 found 264 pairs of one second, a QUEUED twice or a
// WAITING and a QUEUED, all listed in that order, where one chain read earlier
// that day was listed with QUEUED after IN_PROGRESS, which the walk did not
// find again. Ordered by phase, neither rests on GitHub's listing.
func (n *deploymentNode) chain() []statusNode {
	chain := slices.Clone(n.Statuses.Nodes)
	for i := range chain {
		chain[i].State = strings.ToUpper(chain[i].State)
	}
	slices.Reverse(chain)
	slices.SortStableFunc(chain, func(a, b statusNode) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(phaseOrder(a.State), phaseOrder(b.State))
	})
	return chain
}

// phaseOrder is where a status comes in a deployment's life.
func phaseOrder(state string) int {
	switch state {
	case "WAITING":
		return 0
	case "QUEUED", "PENDING":
		return 1
	case "IN_PROGRESS":
		return 2
	case "SUCCESS", "FAILURE", "ERROR":
		return 3
	case "INACTIVE":
		return 4
	}
	return 5
}

// concludes reports whether a status ends a deployment's run.
func concludes(state string) bool {
	switch state {
	case "SUCCESS", "FAILURE", "ERROR":
		return true
	}
	return false
}

// firstFrom is the index of the first status after from whose state is, or -1.
func firstFrom(chain []statusNode, from int, is func(state string) bool) int {
	for i := from + 1; i < len(chain); i++ {
		if is(chain[i].State) {
			return i
		}
	}
	return -1
}

// seconds is the whole seconds from one instant to a later one, as GitHub
// dates both.
func seconds(from, to time.Time) int {
	return int(to.Sub(from).Seconds())
}

// deploymentOutcome collapses GitHub's DeploymentState into the part of it
// that does not move, so the tag is stable across re-reads.
//
// ACTIVE and INACTIVE are the same outcome seen before and after a
// replacement, and a status of SUCCESS is the same fact reported from the
// status rather than from the deployment. A deployment caught in flight is the
// one case that still moves: its `pending` row stays behind when the next
// sweep writes the same deployment as `success`.
//
// Skipping an in-flight deployment, the way Actions skips a run that has not
// finished, would remove that stale row and was measured before being
// rejected. Across the 680 deployments of this account on 2026-09-10, none was
// in flight at read time and one has been QUEUED since 2026-06-28, 74 days:
// a deployment held at an approval never reaches a terminal state, so skipping
// would not defer that row, it would delete it. A stale `pending` row for the
// few deployments a sweep catches inside their own first minutes is the
// cheaper of the two errors, and it is visible for what it is.
func deploymentOutcome(state string) string {
	switch strings.ToUpper(state) {
	case "ACTIVE", "INACTIVE", "SUCCESS":
		return "success"
	case "FAILURE":
		return "failure"
	case "ERROR":
		return "error"
	case "PENDING", "QUEUED", "IN_PROGRESS", "WAITING":
		return "pending"
	case "":
		return noneTag
	default:
		// DESTROYED and ABANDONED, and whatever GitHub adds next.
		return strings.ToLower(state)
	}
}

// runID pulls the workflow run out of a status log URL, which looks like
// https://github.com/{owner}/{repo}/actions/runs/{run}/job/{job}. A status
// posted by anything that is not Actions has no run in it, and says so by
// returning zero.
func runID(logURL string) int64 {
	const marker = "/actions/runs/"
	i := indexOf(logURL, marker)
	if i < 0 {
		return 0
	}
	rest := logURL[i+len(marker):]
	if j := indexOf(rest, "/"); j >= 0 {
		rest = rest[:j]
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// setNonEmpty keeps a field out of the point rather than writing an empty
// string, so a store that types a column on first write is not taught that
// this one is sometimes blank.
func setNonEmpty(fields map[string]any, name, value string) {
	if value != "" {
		fields[name] = value
	}
}
