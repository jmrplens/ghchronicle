# CLAUDE.md

Context for AI agents working in this repository.

## What this is

`ghchronicle` collects every metric GitHub exposes about an account and writes
each observation as a point dated when the thing happened. Go, single static
binary. Its direct dependencies are `go.yaml.in/yaml/v3`, the PostgreSQL driver
`github.com/jackc/pgx/v5`, `golang.org/x/term` so that `-setup` can read a
secret without echoing it, and `golang.org/x/sys`, which `x/term` builds on and
which takes the lock beside the state file (`flock` on Unix, `LockFileEx` on
Windows); `go.mod` is the list.

The reason it exists: GitHub keeps almost nothing. Traffic is a rolling
fourteen days, the event feed is the last three hundred events of the past
thirty days, inbox notifications go after three months unless saved, job logs
after the repository's retention period (ninety days by default), and from
1 October 2026 workflow runs follow that same retention. GitHub announced
that a Dependabot alert closed two years before leaves the API from
25 September 2026 (not seen yet: one fixed in November 2022 was still listed
and read on 2026-12-14), and from 1 January 2027 the billing usage report
serves the past 24 months only. If it is not collected while it is there, it
is gone.

## Layout

```text
cmd/ghchronicle     the binary: flags, sinks, runner, the one-shot card, -setup, -uninstall
cmd/probe           development aid, runs collectors and prints line protocol, writes nothing
internal/ghapi      REST and GraphQL client, ETag cache, per-bucket rate state, typed
                    errors, and the one retry of a REST 500, 502, 503 or 504,
                    of a GraphQL failure that is not GitHub's timeout, and of
                    a job log's or an SBOM report's storage
internal/collect    one file per family of metrics, Walk (the pagination bound),
                    Refusals (the memory of 403 and 404), Movements (the gate)
internal/sink       Point, line protocol, twelve sink types, the Unchanged wrapper
                    that holds the write ledger, Settle (the fold, one point per
                    identity, and each item's own instant once a store is
                    moved), the tables InfluxDB 3 and PostgreSQL are told of
                    before their first row (tables.json, Declare), and the
                    Reducer that makes gauges. The published count is eleven: stdout in two formats
                    is one destination to configure, which is what
                    site/scripts/gen-stats.mjs counts
internal/render     the SVG card: thirteen layouts in two families, and the accumulator sink
internal/config     YAML, ${VAR} in credentials and addresses and ~ as well in
                    path settings, per-family cadences, backfill bound
internal/run        the sweep scheduler, its state file, the cache file that
                    makes a restart cheap, the turns the slow families take,
                    the backfill cooldown, and the checkpoint that makes a
                    backfill resumable
internal/grafana    the little Grafana client, and the panel run both the
                    dashboard checker and the containerised suite use
internal/httpx      a connection pool per client, never http.DefaultTransport's,
                    and Handshake, the Pages certificate's own connection,
                    which never carries a token and goes straight or through
                    a CONNECT or SOCKS5 tunnel of the proxy the environment
                    names, as the API's requests do
internal/teardown   what -uninstall drops from each store, what a migration
                    asks it and sets aside there, found by asking the store,
                    the Movers that move runs and jobs to their own instants,
                    the Finders that read the rows a prune or a rename names,
                    the Pruners that remove them, the Reshapers that rewrite
                    each row with tags made fields, and InfluxDB 3's rewrite
                    engine all three share. Destructive by design, and the caller confirms
internal/migrate    the registry of every change to what a stored row is keyed
                    by, the prune rules, the renames found in the stores and
                    on GitHub, the plan -migrate prints, what a start applies
                    on its own, the refill, and the purge of what was set aside
test/e2e            builds the binary and runs it against a fake GitHub
test/e2e/docker     the same binary against the real stores in Docker, every
                    process at one instant, and the five dashboards against
                    those; behind the dockere2e tag
test/e2e/pointset   two file sinks compared as the rows a store keeps: each
                    identity and each value
test/live           a few points pushed at a real Loki or OTLP endpoint named in
                    GHC_LIVE_LOKI or GHC_LIVE_OTLP; skipped without them
cmd/                the development utilities: gen_dashboards and its checkers
                    (check_dashboards, check_prometheus, check_postgres),
                    publish_dashboard, gen_config (the configuration page's
                    data), gen_compose (the Docker page's compose files),
                    gen_layouts, gen_brand and release_notes (a release
                    page's body: the version's summary under
                    .github/release-notes/, required from 2.12.0 on, then its
                    CHANGELOG section with each paragraph on one line, since
                    GitHub draws every newline of a release body)
internal/dashboards the dashboard specification, built in memory: what the
                    generators write out and what the binary publishes
dashboards/         one specification rendered into a Grafana dashboard per store
site/               the documentation site: the English pages and their Spanish
                    twins, and the scripts that generate what is derived from them
docs/               those English pages as plain Markdown, written by
                    site/scripts/gen-docs.mjs. Output, never edited by hand
action.yml          the composite Action that wraps all of it
plan/               working notes, NOT versioned
```

## The rules that are not obvious

**A point carries the date the thing happened, not the date it was collected.**
A workflow run is stamped when it finished, a star when it was given, a
traffic day at that day's own date, a closed pull request when it closed. This
is what makes re-collection idempotent: InfluxDB keys a point by measurement,
tag set and timestamp, so rewriting the same fourteen-day window every six
hours converges instead of accumulating. Anything that is genuinely a current
state (cache size, open alerts, inventory) is stamped now, deliberately.
Between the two sits a third: what has no date of its own and must not become a
row per sweep is a daily snapshot, stamped at 00:00 UTC and rewritten through
the day (an open pull request, issue or outbound item until it closes,
`gh_actions_cache_entry`, a branch). A current state never sits on a row dated
in the past, where each move would rewrite history: the stars of the
repository an outbound item went to are `gh_upstream_repo`, stamped now, beside
`gh_external_contribution`, dated when the item closed; a release's downloads
are `gh_release`, stamped now, and its publication `gh_release_published`.
Three exceptions are deliberate, and the rule that decides them is that a panel
must combine an item's own date with its current state, which no store but SQL
could do by joining a row stamped now onto the dated one. A starred
repository's language and stars ride on the star's row as the fields
`repo_language` and `repo_stars`, only as fresh as the last read of that star,
which each pass makes of the newest 500. A fork's `stars`, `listed`, `hidden`
and `forks` ride on `gh_fork`, dated when the fork was made, because the forks
curve counts each fork at its date only while GitHub still counts it.
`listed` is true on every fork either list returned in the pass that wrote the
row, and false, written once, on a fork the state file remembers that a read of
the REST list to its end no longer holds; `hidden` is true when REST lists the
fork and GraphQL's list, which GitHub's count follows, does not; `forks` is 1
only for a fork listed and not hidden, and 0 since 2.12.0 for the rest, a
`Value` entry (`2.12.0/gh_fork/forks`). A container version's `version_tags`
and `tag_count` ride on `gh_package_version`, dated when it was published,
because Container tags published lists each version with the tags it carries
now; `package_visibility` rides with them as read. A version whose tags all
leave it, or that is deleted, alone or with its package, is written once more
with `tag_count` 0 by a state file that remembers it tagged (`package_tags`,
which keeps the package's repository for a package deleted whole), and only
once its own element answers 404: the version list pages by offset, so a
version deleted during a walk moves the next one past it. A panel that asks only
what is true now reads a snapshot and gets no exception.

**Prometheus cannot hold that.** Measured, not assumed: against Prometheus 3.14
with `--web.enable-otlp-receiver` and `out_of_order_time_window: 30m`, a sample
dated two days back is rejected with HTTP 400. That is why `sink.Summarize`
exists and why the exporter reduces per-item rows to current values. Do not
"fix" the exporter by giving it timestamps.

**A tag is a series, a field is a value.** Anything unbounded goes in a field.
The Actions runner name looks like a good tag until you notice a hosted runner
is named uniquely per run ("GitHub Actions 1000163135"), which would create a
series per job ever run. It is a field.

A login is a value: GitHub frees a renamed login, keeps no redirect from it,
and gives it to whoever asks (AntFi03, a stargazer here, names another account
since 2026-11-06), so a row about somebody else carries their login as a field,
written on every row with the word the tag had where GitHub names nobody
(`(none)`, `(ghost)`, `private`), their GitHub id beside it where the answer
carries one, and is told apart by the item's number or id, its own instant, or
a fold of its second. Only the account's own login and its organizations' are
tags, the Account tag. Up to 2.11.0 fourteen measurements tagged another
account's login, and six renamed accounts left eight doubled rows (four stars,
three forks, an issue); since 2.12.0 they are `stargazer`, `forked_by`,
`author_login`, `reviewer_login`, `actor_login`, `mentioned_login`,
`requested_reviewer_login`, `review_requester_login` and `party`, each
reshaped in place (`2.12.0/gh_*/...`), and every panel that names one reads it
in either shape until a store is reshaped (`loginsRead`, `loginOf`).

A value that can change after the row's own date is a field too, never a tag:
as a tag the change opens a second series at the same instant and the stale
row stays for ever. `state` on the alert rows became the field `alert_state`,
`prerelease` is a field on `gh_release_published` because a pre-release is
promoted in place, and since 2.6.1 whether a discussion comment is the
accepted answer is only the `answers` field, where `is_answer` was also a
tag. `tag` on `gh_package_version` became the list `version_tags` in 2.12.0,
since `latest` moves to each new version and stayed on every version it had
named (57 of 64 `latest` rows in production). A daily snapshot is no exception: its row is rewritten all day, so a tag
that changes within the day doubles that day; `gh_milestone.state` did on 7
days of 9 closes and is the field `milestone_state` since 2.12.0. A tag moved
to a field takes a new name or an existing field that says the same, because a
store that holds the tag column refuses a field of that name: since 2.12.0
`gh_commit`'s `author`, the account GitHub matched the commit's email to or the
name git recorded, is `commit_author`, since GitHub changes the match after the
commit (one commit of jmrplens/gitlab-mcp-server was stored as `bfs2021` and
again as `zgy`), and `branch` is `default_branch`. The exporter can keep the
old name as the label, a rule's `labelAs`, so a series does not change name at
the upgrade: `commit_author` is the label `author` and `milestone_state` the
label `state`. Until `-migrate -yes` reshapes a store, its rows from before the
upgrade hold the old tag alone and the table may lack the new field, so a SQL
panel reads the two together (`commitsRead` and `commitAuthor`, as `runsRead`
does for `jobless`, and Milestones `milestone_state` beside `state` through
`loginsRead` and `loginOf`), and Elasticsearch's terms, which read one field, leave
those rows out. And an existing measurement gains fields, not tags: a tag
changes every row's identity, and PostgreSQL keys each table on the tags it was
created with. A tag a later release adds to a table an earlier release made gets no
column from either PostgreSQL sink, so every insert of that measurement is
refused until the table is dropped or altered by hand; only a tag first seen
within one process or one file becomes a plain column outside the key. A tag
dropped stays in the key, holding ''. Dropping `is_answer` left the stores with
`gh_discussion_comment` in two shapes until they are brought along (the next
rule); the planning panels read one row per comment across both, for a store
nobody has brought along yet.

**A change to what a row is keyed by is a migration.** A point's identity is
its measurement, its tags and its time, so a release that removes a tag, or
moves one into the fields, leaves every row already stored beside the new ones
for ever, in every store that keeps rows. A tag renamed, or added, is refused
outright: the registry can name a tag that went away and has no way yet to find
the rows that lack one. A removal owes, in the same change, a new entry
in `migrate.Registry` (`internal/migrate/registry.go`): an ID
`<release>/<measurement>/<what>`, which state files keep and which is never
renamed or reused; the first release that writes the new shape; the tags only
the old shape carries (`OldTags`, what a store is asked about and what makes
Graphite's old paths one node deeper); every family that writes the
measurement; the tag that says whose rows they are; the tag that says who wrote
a row (`Author`) where an account-wide family writes the measurement beside a
per-repository one; the tags that name one item; and whether GitHub still
serves the whole history (`Whole`, which lets a
store be cleared and read again) or today's state only (`Current`, a note that
changes nothing). A value that changed with the identity kept is `Value`, a
note too. Three tests hold it. `TestEveryChangeOfIdentityIsRegistered` sweeps
the fake GitHub and compares every measurement's tag keys with
`internal/migrate/identity.json`: a tag that went away with no entry fails, and
`-update` refuses to rewrite the file until there is one; a tag added to an
existing measurement fails outright. Only an entry not yet pinned in
`internal/migrate/testdata/registry.json` explains a removal, and a pinned one
never changes: a state file that recorded its ID settled it for good, so a
second tag added to a shipped entry's `OldTags` would never be asked about.
`-update` pins every entry it accepts. `TestEveryMigrationNamesEveryFamilyThatWritesIt`
sweeps it one family at a time and fails on an entry whose families are not
exactly the writers, which is what the manual refill of 2.6.1 got wrong: it
read `outbound` and not `discussions`; `TestEveryFamilyWritesAMeasurementInOneShape`
fails when two families write one measurement with different tag keys, which
the union in `identity.json` cannot see. `TestTheRegistryHoldsTogether` holds
each entry to its own rules. The sweep runs under `fakegh.EveryMeasurement`,
which adds to the suites' own account what it lacks (a repository created, one
archived, commit days by repository, an issue transition, keys), so the file
holds every measurement a collector writes: `TestIdentityHoldsEveryMeasurementACollectorWrites`
reads the collectors' source and fails on one the file lacks, and
`TestTheTagTableIsWhatTheSweepWrites` holds the dashboards' tag table to the
file. Up to 2.11.0's release the file lacked five, four with `full_name`.
Nothing else is owed: `-migrate` plans every entry against every store and
changes nothing, `-migrate -yes` applies it, and a start under `migrate: auto`,
the default, applies on its own only what loses nothing, which is GitHub
serving the whole history, the old rows set aside for at least 24 hours
(InfluxDB 3's own soft delete, 72 hours by default, a rename in PostgreSQL, a
clone in Elasticsearch) and every row in the store this configuration's, which
the store is asked, repositories as well as accounts whenever a family reads
per repository. A one-shot run on a new state file
applies nothing on its own: the Action's state file goes with its runner, and
only the state file says a refill is still owed. The refill is recorded as owed
before a store is touched, and taken back only when the store says a failure
left it as it was. Whole is about what GitHub lists, and GitHub lists no
item it withdrew: a Dependabot alert whose advisory was withdrawn is in no list
in any state, and once GitHub's announced archiving reaches an account,
neither is one closed two years before, which then goes to an archive the API
does not serve. So an entry whose items GitHub can withdraw names in `Carry`
the field each old tag became, and after the refill every row of an item it
did not write again is read from the copy the clear set aside
(`teardown.RowReader`, which reads only a copy named the way the clear names
one) and written in the new shape through that store's sink alone. A carry
that fails leaves the refill owed, and no copy is purged while its store owes the refill it backs. An entry
whose items GitHub stops listing in the ordinary course, a star taken back,
sets `CarryAll` as well: every row of the copy is written back before the walk,
each copy recorded in the refill's `carried` once written, so a resumed refill
does not carry it again, and a carry that fails holds back that store's walk
alone. `Unserved` names what such an entry loses in a store that keeps no
copy, which the plan prints there. A store that
can be asked decides whether it holds the old shape, and the state file's
`stores` record decides for the SQL file, Graphite and Telegraf. Every
destructive step names exactly one measurement, or the copy it made, in the
database, bucket, schema or prefix the sink writes to, never a pattern, and
has a test that it touches nothing else, one that the dry run changes nothing,
and a run against the real store in the containerised suite.

A move is the third kind of entry, `Instant`: no tag changes, and each row
goes to an instant of its own inside its second (2.10.0, runs and jobs). It
names `Moved`, the field the id is read from, and `MovedFrom`, the url a row
older than that field ends in the id (`teardown.IDOf`, which
`TestAnInstantIsTheItemsOwn` holds every collector's `Own` to). A move reads
nothing again, so GitHub's reach is no bound on it, and it is never applied on
its own, whatever `migrate: auto` says: the store's rows are the only copy of
the runs GitHub no longer serves. Only a `teardown.Mover` applies one,
PostgreSQL in place in one transaction after a copy, Elasticsearch writing each
document with create before it deletes the one it came from, InfluxDB 3 through
the rewrite engine below, whose spool for a move is still
`<state>-move-<measurement>.lp.gz`, so one 2.10.0 left resumes unchanged, and
the SQL file one DO block; InfluxDB
2 is a note. A row 2.10.0 already wrote at an item's own instant wins over the
row moved onto it, in every store. A store receives each item at its own
instant only once the plan finds no row of it on the second, or its record says
the move was applied or a start found it not needed (`migrate.Instants`, handed
to each `sink.Settled` after the start's plan); the SQL file and Telegraf, which
cannot be asked, only once the move is recorded applied there, whatever wrote
them first, since what they feed may be a store 2.9.0 wrote. Until then a store
gets the second, as before. The 2.0.0
renaming of the repository tags is not in the registry, on purpose: a 1.x
store is recreated, and the registry starts at what a 2.x store can hold.

A prune is the fourth kind, `Prune` (2.11.0, `2.11.0/gh_workflow_run/superseded`):
rows a release no longer writes, each removed only where the same store holds
the row that replaces it, by the rule the entry names in `Rule`, written once
in Go (`pruneRules`, `internal/migrate/prune.go`) and once as the SQL the file
and Telegraf are handed, the two held to agree part by part. No tag changes and
nothing is read again, so its `Reach` is `Current`, and `decide` and
`Start.decideOne` take the kind before `Reach`, which would make it a note. It
is never applied on its own, whatever `migrate: auto` says, nor by the Action's
ordinary runs; only `-migrate -yes`, which the Action runs in `mode: migrate`.
A start asks only bounded questions (the candidate read, and of Elasticsearch
`teardown.Waiter`, GET alone), records it not needed only when the answer kept
nothing that can become removable, and `-migrate` asks again in a store it was
applied to: a row kept because its run still waited is replaced once the run
ends. `-migrate -yes` applies prunes after every other item, moves included,
reads the rows again from the live store, never from the printed plan, and
gathers every reason it has to remove rows of one measurement in one store into
one drop set (`Applying.dropSets`, `setFor`), so a table is set aside once. A
`teardown.Pruner` applies it: InfluxDB 3 through the rewrite engine, PostgreSQL
by a copy and one transaction that deletes each row by its instant and every
key column with `IS NOT DISTINCT FROM` (a tag first seen in one process is a
plain column that can be NULL), Elasticsearch by a clone and a delete by the
`_id` each document was read with (`Row.ID`), never one computed again; the
SQL file gets `teardown.PruneBlock`, one DO block per measurement whose guard
tokenizes the statement and refuses any table but that measurement, Telegraf's
operator the same SQL, recorded applied on that word, and InfluxDB 2 and
Graphite a note.
Every store refuses an identity that names two rows before it changes anything.
`storesOf` says for each store whether a Pruner, the record or a note removes
them, which `TestEverySinkIsAStoreThePlannerKnows` holds.

A reshape is the fifth kind, `Reshape` (2.12.0): tags became fields. No tag is
added and nothing is read from GitHub; each row is rewritten where it is, each
old tag written as the field `Carry` names (a boolean where `CarryBool` says),
and the rows the new identity makes one are folded by one rule, written once in
Go (`teardown.reshapeFold`) and once in SQL (`reshapeStatements`), held to
agree against a PostgreSQL whose collation is not "C" by
`TestTheReshapeFoldAgreesInGoAndSQL`, which needs `GHC_TEST_POSTGRES` and which
the containerised suite runs: the row already in the new shape wins, otherwise
the row whose old tags sort last, or, where the entry names an `Order`, rank
last; a measurement `Settle` folds (`sink.FoldRuleOf`) is summed and its
`joined` fields joined, sorted bytewise, and its `concat` fields kept whole in
the order of the rows' `concatBy` (`gh_repo_activity`'s branches, by actor).
No collector folds a measurement a reshape folds before `Settle` sees it: the
old shape is put back before the fold, and a collector's fold would hand a
store still in the old shape a row naming two actors beside the two it holds.
Every comparison of an old tag or a joined value in SQL says
`COLLATE "C"`. An entry keeps two items apart in exactly one way, `Item`, the
fold, or `After`, a move of the same measurement it waits for, which
`TestTheRegistryHoldsTogether` holds; one that did none would fold distinct
items into one row with nothing to count them. Its `Reach` is `Current`, and
like a move and a prune it is never applied on its own nor by the Action's
ordinary runs, only by `-migrate -yes`, after the clears and the moves and
before the prunes and renames, whose `dropSets` then read the new shape; the
refill follows them, and the run's sinks are first told the shape each store
holds once they are recorded (`Applying.Settled`), a row carried back from a
copy put in that shape (`migrate.InShape`), so a table cleared and reshaped in
one run is refilled in the new shape. A
`teardown.Reshaper` applies it: InfluxDB 3 through the rewrite engine with a
spool of its own, `<state>-reshape-<measurement>.lp.gz` (`config.ReshapeFile`),
whose state records its kind, so a move or a prune never finishes it; PostgreSQL
in one transaction after a copy, held to one row per new identity of the copy;
Elasticsearch writing each identity's one document before it deletes the ones
it came from; the SQL file one guarded `teardown.ReshapeBlock`, and Telegraf
`teardown.TelegrafReshapeBlock`, which fits the table Telegraf's
`outputs.postgresql` makes: no key, nullable tags, every write appended. It
keeps the last row appended of each old identity before the fold, so an item
written twice is counted once, keeps one of any tie left by `ctid`, and adds no
key, since a key on the new identity failed on two appended rows of one and,
where it held, refused Telegraf's next write of any stored identity (measured
on PostgreSQL 17). It refuses a table with `tag_id`, whose tags
`tags_as_foreign_keys` keeps apart.
InfluxDB 2 and Graphite keep the old shape for good, a note. Until a store is
reshaped it holds the old shape, and `sink.Settled.Shape` hands it each old tag
back from its field, before the fold, so two items of one second stay two rows
there and a binary run before `-migrate -yes` doubles nothing:
`migrate.Shapes`, decided per store at each start as `migrate.Instants` is,
from the store's answer or the record, the new shape only once the store holds
no old tag or the record says the reshape was applied or found not needed there,
never while its `After` move is not; the SQL file and Telegraf only once the
reshape is recorded applied there, whoever first wrote them, as for a move
(`recallReshape`); a store that neither answered nor has a
record is held back (`Undecided`, `AskInstants`). Every store that keeps rows
is built in the old shape (`oldShaped`), the dumps in the new. A pinned entry
naming a tag a reshape made a field is asked of the field where that reshape is
settled (`askedAs`), which is only done for its `Author` and which
`TestTheRegistryHoldsTogether` takes from a later release's reshape
(`reshapedLater`), and the tag table of Graphite keeps the reshaped tags.

InfluxDB 3's rewrite engine (`internal/teardown/move_influx.go`) is the one way
rows leave or move there: every kept row of the table is spooled as gzipped
line protocol beside the state file, read a day at a time against the server's
count of each day, from the oldest row the server names (unnamed, it is
refused, never floored) to the newest whatever its date, written and synced
before the table is set aside, written back newest first, held day by day to
the lines spooled, and removed only once every day is back; then the rows
removed are asked for again. A prune's spool is `<state>-rewrite-<measurement>.lp.gz`
(`config.RewriteFile`), its state records the steps it applies, so a resumed
rewrite records exactly those whatever is pending now, and a table holding none
of the rows named is never spooled. A move, a prune and a reshape of one table
refuse each other while another's spool waits (`teardown.Unfinished`). The table is
short until it is written back, so nothing is decided on what it answers, and
the next `-migrate -yes` writes back every table a rewrite left set aside,
whether or not anything pending still names it (`StorePlan.Unwritten`, chosen
as `Chosen.Rewrite`, a pass naming nothing), since a rename found by a table
short of its rows is found no more; every start warns of each. Until then the
plan keeps a prune pending while either spool waits, a rename while either
spool of any table with `full_name` waits (`RenameItem.Waiting`, which puts the
rename in that table's pass and asks the table again at apply: after a move's
spool, written back by the move applied before it, it is counted from the whole
table; with a rewrite's it fails with the write-back and is counted again by the
next `-migrate -yes`), and a move while the rewrite of its table waits, applied
after the pass that writes it back and never recorded not needed by a start; a
change of the tag key there is unreachable until then.

A renamed repository's rows are not a registry entry: a rename changes a tag
value, not a key, and happens to any repository at any time, so the registry
and its tests are not involved. `identity.json` is: every measurement it gives
a `full_name` tag (`migrate.Named`, 89) is where a rename is looked for, and its
tags are what two rows are compared by. Builds of 2.11.0 before its release
looked in 81, and in production recorded a rename removed with 9 of its rows
still under both names in `gh_repo_created` and `gh_contribution_day_repo`.
Each rename is a `run.Rename`. The state file's `renames` keeps the ones the listing found, which
carry the per-repository marks to the new name; one `-migrate` finds in a store
or on GitHub lives only in that plan. Each store's record keeps
`Renames[key]` once it is applied there, or `-migrate` found nothing doubled
there (`SettleRenames`), and `RenamedIn[key]`, the measurements it was settled
in, which move with the sink's destination as every record does. A record
that lacks any of the four those builds missed (`relisted`), as each of theirs
does, is not settled in them (`RenameItem.Unsettled`): a start warns naming
them, `-migrate` counts every measurement in a store it asks whatever the
record says, the SQL file and Telegraf get blocks only for those (`RenameItem.In`),
and a removal, or a count that finds nothing, names them all. A measurement a
later release adds is not in `relisted` and reopens nothing, since its rows
carry the name GitHub answers with when read; one found missing from the list
after removals were recorded goes there. A store asked for its copies is asked
about every measurement a rewrite sets aside (`copied`), not only the
registry's, since a rename's removal sets aside tables of no migration.
`-migrate` finds them in the state file, in each store that can be asked
(`Finder.Renamed`: one id under two names in `gh_repo_total` or in the
`repo_id` of the five account-wide measurements, the newest name the new one,
GitHub deciding when the newest rows tie) and on GitHub (`collect.FollowNames`,
asked about every name the measurements of `accountWide` in
`internal/migrate/renames.go` hold of a repository the configuration does not
collect, since an account family names whatever GitHub answered it with; a row
whose `full_name` names no repository, the billing report's sentinel or a
pinned gist, left out by its `kind`, is never one of them),
and checks with GitHub, again at `-migrate -yes`, that the old name still leads
to the same id: a name another id holds now, one GitHub knows nothing at, and
one GitHub still serves exactly as itself are refused. Of the old name's rows
it removes only those whose instant and every other tag the new name holds,
never one carrying another `repo_id` and never a folded row that counts more
than the new one, through the same drop set and Pruner as a prune, and records
the rename once every table carrying it is done. In a store whose refill
carries a copy of a table with `full_name` back, which writes the old name's
rows with the rest, its prunes and renames follow the refill, the carried
tables read too, and while that refill is still owed the renames there remove
nothing (`afterCarry`). Such a rename is pending even with nothing doubled, and
so never recorded not needed by `SettleRenames` (`RenameItem.Carries`, the
carrying changes owed there or pending in the same plan), and one whose
carrying change was not applied, held back or refused, is held back with it
(`carryToCome`). A start reads each
store's last thirty days, asks GitHub nothing, applies nothing and warns. The
duties of every destructive step hold here too, and `migrate_rename_test.go` is
its run against the real stores.

**Unavailable is not a failure.** `ghapi.UnavailableError` (403/404: the
feature is switched off) and `ghapi.NotReadyError` (202: GitHub is still
computing) mean "there is nothing here". `collect.isSkippable` recognises both.
The SBOM is the exception: a 202 from its calls, and a 403 or 404 for a report
GitHub has just named, are failures, because the head stored beside the
photograph is what says it was taken. Only generate-report's 403 or 404 means
there is no graph. A repository with Dependabot switched off must not stop the
sweep for the other forty. A 403 or 404 carries no ETag, so an endpoint that
refuses by design is charged in full every time it is asked: it goes through
`collect.Refusals`, handed out by `r.refusalsFor(family)`, which answers a path
refused within the day without asking, keeps each refusal across restarts in the
cache file, and is nil in a backfill, which asks everything. A fork's community
profile is the newest case.

**A redirect keeps the token only while it stays on the API.** GitHub answers a
read under a repository's old name with a 301 to `/repositories/<id>/...` on its
own host, and without the token a private repository there is a 404 and a public
one is charged to the anonymous sixty an hour, whose headers the client would
keep as its own budget. `ghapi.follow` keeps the token under the base URL, not
the whole host, since an Enterprise Server may serve storage beside its API, and
never sends it again once a hop has left the API. A fake's storage is therefore
on a second server.

**A repository is known by its id.** Discovery reads each repository's GitHub
id from the listings and from `GET /repos/{name}`, and tells repositories apart
by it; the state file keeps `repo_ids` at every discovery, archived ones set
aside included. A listing that answers a known id under another name is a
rename or a transfer: `(*Runner).followRenames` carries every mark kept by name
to the new name at once, keeping one the new name already has, records a
`run.Rename` and warns. A name another id held has its marks forgotten, and
renamed repositories are taken aside first, so a swap keeps each one's own.
Only a rename the listing finds carries marks; one `-migrate` finds in a store
or on GitHub feeds the removal of doubled rows alone, and the old name's marks
are inert, since nothing is discovered under it. A name in `targets.repos` that
GitHub serves under another, through the 301 to `/repositories/{id}`, is
collected once, under GitHub's name, with its marks carried from the configured
name (`Discovery.Configured`), and is left out of the searches for work
elsewhere under both names; an `exclude` entry naming a former name
(`Filter.Former`) still excludes that repository and no other.
`TestEveryRepositoryKeyOfTheStateIsCarried` walks `State` by reflection and
fails on a map keyed by name that a rename neither carries nor lists in
`notByName` with its reason. The cache file is not carried: an answer kept
under the old name's URL misses once.

**An account is known by its id.** The first sweep of every process asks, in
one GraphQL query of aliases (`Runner.CheckAccounts`, one point, which also
gives the node id a fork's commits are filtered by), which account each
configured login is, and holds the answer to the state file's `account_ids`:
no id on record is recorded; another id than the one on record refuses the run
(`AccountRefusedError`, which ends `Serve` too), since the login is somebody
else's now; a login GitHub answers NOT_FOUND for, with an id on record, is
followed through `GET /user/{id}` or `/organizations/{id}`, collected under
GitHub's login with a warning at every start, and recorded as a
`run.AccountRename`, whose `Key` is `account/<id>/<from>`, beside and never
colliding with a repository's `rename/<id>/<from>`; with no id on record it
refuses, naming the lookup. An answer that names neither, or a failure, refuses
nothing. A start that is about to apply a migration or a refill on its own asks
the same question first (`CheckAccountsOnce`, `migration.accounts`), so a
refused login stops it before a table is set aside, never after, when the
refill's own sweep would refuse to read it back. Every other account a row names is remembered by the id beside its
login (`accounts_seen`, forgotten after 180 days unseen): `learnAccounts`, run
on the points `emit` hands the sinks, before `Settle`, warns once a process of
a known id under another login, and two spellings that differ by a trailing
`[bot]` are one. `collect.LoginFields` names every login field and its id
field, or why it has none (runs and repository activity), and
`TestEveryLoginFieldCarriesItsID`, `TestOneIDIsOneLoginInTheSweep` and
`TestEveryNewIDIsAGraphiteIdentifier` hold the sweep to it. `-migrate` plans
each recorded account rename as a repository rename is planned, looked for in
every measurement with an Account tag (`migrate.Owned`), the owner and the
full name's owner read under the new login too (`teardown.AccountNaming`),
checked with GitHub by the id (`Input.Accounts`), and removed through the same
drop sets and Pruners, or `accountSQL` for the SQL file and Telegraf; a doubled
row of the old login dated after the rename was recorded refuses it in that
store, since only another configuration could have written it. Every tag of
`identity.json` is on `tagLogins` (`internal/migrate/logins_test.go`) with what
it holds: `TestEveryTagIsALoginOrSaysWhyNot` fails on one missing, and
`TestNoTagHoldsAnotherAccountsLogin` sweeps the fake and fails on a tag value
that is another account's login.

**The activity feeds end with a 422.** Past their ceiling GitHub answers 422
"pagination is limited for this resource". `isPaginationLimit` treats that as
the end of the data, not a failure. Measured: the event feed serves three pages
of 100 and refuses the fourth.

**A sweep is an increment; a backfill is a walk.** Every collector takes a
`collect.Walk{Pages, Since}`: zero pages means its own small default, a
negative count means until the API runs out, and `Since` stops the walk once
a newest-first list has gone past it. The runner hands `Walk{}` to a sweep and
`Walk{Pages: -1, Since: BackfillSince}` to a backfill. `commits` is the
exception: a head not yet on record is walked whole back to its thirty days, on
a sweep too, and of that month it writes only what `commit_head` does not list
as delivered and what is inside its ordinary window. The month goes out whole
when no head is on record, marked `Past`, a flag on the point and no part of the
row: the Reducer leaves such a point out, because its running total cannot date
history. Three endpoints needed their own handling, found by running it:
Dependabot refuses `page=` and pages by cursor, and the GraphQL gateway answers
a hundred pull requests with their reviews, and fifty commits of a busy
repository with their checks, with an HTML 502 after ten seconds
(`ghapi.TooLargeError`), so `Pulls` and `Commits` halve their page and retry on
the same cursor; `Commits` counts what it may read in commits, so a sweep's one
page of fifty is two of twenty-five. A walk the timeout stops is a failure,
never the end of the data: it returns the rows it read with the error, and a
backfill leaves that repository out of its checkpoint. The star history is
handed `collect.Unbounded` instead until the state file records `history_read`
for the repository, which only a walk that reached the end of the history sets
(`StarHistory.Read` says whether it did), so the first sweep after upgrading and
any walk cut short, by an error or by a 403 or 404 past page one, read the whole
history once. A 404 on page one, which is every repository on GitHub Enterprise
Server, leaves it unset too.

**A gateway error means one thing in REST and another in GraphQL.** A REST 502
or 504 is the gateway giving up after about ten seconds, intermittently and
whatever the page size, a 500 the application giving up on the same slow
listing a step further in, and a 503 a server that could not take the request
just then, so `ghapi` asks a GET once more two seconds later, through the brake
and with the same `If-None-Match`, and a `collector failed` naming one has
already failed twice. The object storage of a job log or an SBOM report
answering one of the four is asked again on its own, without the brake, since it
spends no budget. A 4xx, a 501 or 505, and a request that got no answer at all
are never asked again. A collector must not add a retry of its own.
A failed request's error never carries an address a redirect named, because
storage's is a credential and an error's text reaches every store:
`ghapi.withoutAddress` puts the path in its place and drops what net/http quotes
of an answer it could not parse, and `GetReport` drops the body of a refusal by
storage. In GraphQL
only a 502 or 504 that took GitHub's documented ten seconds
(`ghapi.GraphQLTimeoutWindow`; all 201 in the production proxy's log to
2026-12-09 came after 10.38 to 11.75 s), or an answer of any status whose body
stops arriving, empty or broken off, once that window has passed
(`cutAtTimeout`: ten 200s after 11.13 to 11.19 s, which the service had logged
as `graphql: EOF` and `graphql: unexpected EOF` failures), is the query being
too large (`TooLargeError`, `Cut` for the second), which the same
query would only time out on again, so `Pulls`, `Commits`, the co-authored walk
and every other paged walk (through `collect.smallerPage`, since 2.7.1) halve
their page on the same cursor while it is larger than ten (fifty is asked again
at 25, 12 and 6), and an aliased batch (`aliasBatch`, `Branches`' own, the
co-authored commits and `collect.FollowNames`) halves the batch down to one.
An aliased batch halves the same way on `RESOURCE_LIMITS_EXCEEDED`
(`ghapi.ResourceLimited`, `collect.askedTooMuch`), which GitHub sends with HTTP
200, the fields it gave up on null and an error for each, about a query and not
about any one repository in it; one repository that still meets it alone is a
failure. It is read off the errors' `Type`, never their text: a query's errors
come back as `ghapi.QueryError` (or `PartialError`), whose text is the first
error's as it always was, and a refusal by the schema, which names no type, is
`ghapi.UndefinedField` from its extensions. `FollowNames` reads an alias's
NOT_FOUND or FORBIDDEN beside the others' data (`ghapi.GraphQLPartial`, whose `PartialError` keeps each error's path), since
most of its names are somebody else's and a few of each batch can be gone, and
halves only on an error that names no alias, where `aliasBatch` asks such a
batch again one name at a time. The accepted answers taken back
(`collect.AcceptedAnswers`) take the same shape without aliases: one
`nodes(ids:)` query of 25, whose NOT_FOUND or FORBIDDEN at a comment's index
is read beside the others' data, halved down to one on `collect.askedTooMuch`
or on a NOT_FOUND or FORBIDDEN at no index of its own. A query that pages nothing
and is made of parts that answer on their own (`collect.partedQuery`: the
account's, its calendar years' shades, a year of history, the achievement
counts) asks each half of its parts on its own, down to a part a query,
decoding every answer into one value; the totals' counts are asked one by one.
A new query takes one of these shapes.
What still times out at the smallest hands `TooLargeError` up with what it read:
a failure the runner writes, reports as `query too large` and keeps out of a
backfill's checkpoint. Up to 2.6.3 `collect.isSkippableGraphQL` read it as
"nothing here", and twelve commit walks in production ended at it as though the
history had run out and reported success; that function is for NOT_FOUND,
FORBIDDEN, 403, 404 and 202 alone. Any other 500, 502, 503 or 504 to a query is
asked once more like a GET, on the same page: the log's three 503s came after
0.70 to 1.08 s, and each, read as too large, ended a commit walk as though the
history had run out and reported success. A query that fails twice, or an answer
that is not JSON and not that timeout, is a `StatusError`, a failure. That
shape is what the recording proxy hands on, not necessarily what GitHub sends:
the proxy drops the error of its own read and ends a 200 cleanly with whatever
bytes came, so a reset stream reaches it as the same EOF, and a client talking
to GitHub directly would read a stream error. So `ranOut` takes any way a body
stops arriving, a reset or a broken connection as well, and not a body that
arrived whole as bad JSON, nor this client's own deadline or its caller gone,
which did not happen at GitHub's end. A body that runs out under the window
stays the decoder's error, a failure asked once: none did in the log. The
window is timed from the attempt's send to where its body ran out, not to its
headers, since an answer whose headers come at once would otherwise be timed
short of it. Do not port either remedy to the other.

**Three families read only what moved, and the gate is exact, not a guess.**
`commits`, `issueevents` and the incremental pass of `issues` leave unread a
repository that `collect.Movements`, one aliased query per 25 repositories
asked once a sweep, says has not moved since the family's window
(`stayedPut`). That loses no row only because the gate asks the condition that
empties the read: the default branch head's `committedDate` is what
`history(since:)` filters on (`commits` first compares the head's id with
`commit_head` in the state file: the same id is asked against two cadences,
another or none against thirty days, because a commit is dated when it was made
and not when it was pushed, and up to 2.8.0 a commit pushed two hours late was
never read), and the newest `updatedAt` of issues and pull requests is what the
other two order by and stop at. Change a collector's window or filter and change
the gate with it. Never gated: a backfill, the day's read of every open item of
`issues`, and a repository the query did not answer for.

**The slow families take turns, in the loop only.** The running service starts
one family of six hours or more a sweep at the built-in cadences (`takeTurns`),
because families marked in one sweep come due together for ever;
`turnsPerSweep` starts more when one a sweep could not keep every cadence, as
under `every.default: 6h`. `-once` runs every family that is due, and a primed
sweep, a card and a backfill run every family, none of them in turns. The
worst-wait table on the cadences page (eleven slow families at the built-in
cadences, 2h30m) is prose that no test pins: a cadence that crosses six hours
changes it.

**The cache file only makes a pass cheaper.** `<state>-cache.bin`, beside the
state file, keeps the client's conditional answers, the workflow runs whose
jobs were written and whether each listing named a job (`jobless`, which a
lost file lists again), the failed jobs whose log every sink took (`Logged`,
which a lost file fetches again), the standing refusals, the page sizes
`totals` set and the repositories that have never deployed (`Undeployed`,
which a lost file asks with their statuses once).
Losing it costs one full-price pass of each family and nothing else, and it
has to stay that way: anything whose loss loses data, which is `last_head`
and `held_runs` among others, or that claims a store holds rows, which is `commit_head`, belongs in the
state file, never here. An answer is keyed by its URL and a digest of the shape
of the type it was decoded into (`decodingName`), so a struct that gains a field
asks again unconditionally rather than replaying a body stored without it.
The body kept is that value encoded again, not what GitHub sent, so what
must never reach the disk is never decoded: a secret scanning alert's first
location is decoded as the names of its keys alone (`locationKeys`), since
the Action keeps the file in the repository's Actions cache. Three
versions are raised by hand, since nothing derives them: `cacheMagic` for the
file's layout, `ledgerMagic` for the write ledger's record, and `coauthoredRule`
for what the Pair Extraordinaire tally counts, raised with any change to its
search, its trailer or the commits it reads. A field gob decodes as absent
from a file an older release wrote, as `Logged` and a run's `Jobs` were, keeps
`cacheMagic`; only a change an older file would be misread by raises it. A file
or tally of another version is ignored and rebuilt once. A card-only run and a backfill read the file and
never write it: the card delivered no jobs to a store, and a backfill's pages
would push the sweeps' own out.

**Every process of the containerised suite dates itself by one instant.** The
stores it compares are loaded by three processes started seconds to minutes
apart, and a value the collector computes from its clock (`days_since_rotation`,
`seconds_open`, every row stamped now) differed between two of them whenever a
fixture's time of day fell between their starts; 2.9.0's release stopped once on
Secret rotation. So the suite fixes one instant (`suiteNow`, after the collector
is built), freezes every fake at it (`newSuiteGitHub`, the only constructor
there), and starts every process with `GHC_E2E_NOW` set to it, which only a
binary linked with `-X main.clockFrom=GHC_E2E_NOW` reads;
`TestTheSweepsBehindTheStoresAgree` holds the three sweeps to the same rows and
values, and `TestEveryFakeOfTheSuiteIsFrozenAtItsInstant` the package to
starting nothing any other way. Frozen is what a runner dates by its now: the
points, the ledger's sweep instant, the marks and `last_run`, the cache header,
progress and the backfill bound. The wall clock keeps the locks, the ledger's
days, refusals, the rate brake, the Reducer, OTLP's republish, Loki's horizon,
`stampOf`, `-setup` and the migrate plan, apply and purge. A frozen binary
never runs a second pass in service mode, since nothing comes due, backs off or
ages a day, so a test that needs one belongs in `test/e2e` or in `internal/run`
with `Runner.Now` stepped. A UTC midnight crossed after the instant fails by
name, because Grafana's ranges still end at the wall clock. A value reaches the
instant only because no collector reads the wall clock for one
(`TestNoCollectorReadsTheWallClock`, `TestEveryPointIsDatedByTheSweep`). No
release build links it (`TestNoReleaseBuildFreezesTheClock`, and the release
workflow's `-version` and `go version -m` checks), a linked binary says so in
`-version` and its first log line and refuses to start without the variable,
and `test/e2e` keeps the unlinked binary, so the path a release runs stays
tested; its `TestABinaryDatesEverythingByTheInstantItIsGiven` runs one linked
binary either side of a fixture's time of day. The fake's rate limits reset at
one instant per test binary, an hour after it started, whatever a fake is
frozen at. And the comparison of two stores pairs rows by a maximum matching
(`grafana.pairRows`): under a slack, first come, first served reported 352
against 354 where no row was more than a day apart.

**A batch carries each row once.** The write ledger reserves the whole batch
before it records any of it, so it does not dedupe within one. Since 2.10.0
every sink behind `sink.Settle`, which is every store, the file, the SQL file
and stdout, is handed one point per identity (`oneEach`: the larger `Own`, and
otherwise the last given); Loki, which is not behind it, is handed every point
and carries both; and the Reducer reduces the batch by `sink.Key` (`rows`),
which keeps two members or two own instants of one identity apart. So two
points a collector meant as one row are still a defect: what `oneEach` keeps
is one of them, not their sum, and Loki prints both. So a collector merges
before it returns: the entries of one Actions cache on one ref are
summed into their row, an answer both comment walks read is rendered once, and
the two reads of the day's pull requests and issues go through
`sink.Distinct`.

Some items have no id GitHub dates apart and are counted instead: inbox
threads, code scanning analyses, artifacts, rule suites (and their rule
failures), sponsors activities, and since 2.12.0 stars (by the stargazer's id),
forks (by the fork's id), issue events (by the event's node id) and
sponsorships (by the sponsorship's node id) of one second and one tag set are
one row, folded by `sink.Settle` per store from the `Point.Member` each
carries into a count (`notifications`, `analyses`, `artifacts`, `suites`,
`failures`, `activities`, `starred`, `forked`, `events`, `sponsorship`), sums,
every login of the second joined, sorted bytewise, in its field (nothing a fold
drops is a login), and the newest member's
other fields; `sink.Key`, the identity at the item's own instant and its
member, is what `sink.Distinct` and the Reducer count by, so two members are
two. Repository activity folds too, since 2.12.0: the entries of one activity
in one second are one row, `events` summed with no count field of its own,
actors joined and `ref_name` concatenated by actor (`concat`, `concatBy`). Loki
is handed every item unfolded, as OTLP and the exporters are, so
each item carries its count as 1 (`TestEveryFoldedItemCountsItselfOnce`): a
fork without `forked` reached them with nothing to count. A listing that stops with more to read
(a page cap on a full page, `Walk.past`, an error after page one) leaves its
oldest second out of the fold (`withoutEdge`): a fold of part of it would
overwrite a whole row with a smaller count. The windowed inbox read asks
`all=true`, so a read thread of the window is counted beside an unread one.

**One item GitHub refuses never ends a walk whose other items are in hand.**
`Actions` renders every run it listed, whatever the job listings answered, and hands the failures up joined (`runAlone`).
A listing that fails part way keeps the pages before it and says so with
`collect.RunsUnreadError`; job listings that stop with runs still to ask about
say so with `collect.JobsUnaskedError`. What is an amount and arrives twice
for one row is added up: GitHub's usage report lists a repository deleted and
created again under its name as two lines with one name. Two runs of one
workflow that finish in the same second were one row up to 2.9.0 (106 of 1,000
runs of one busy repository's week), and so were two jobs of one name in two
such runs. Since 2.10.0 each carries its id as `Point.Own`, and a store that was
moved receives it at `sink.Within`, its second plus 1 ms and the id modulo
999,000 in microseconds. From the id alone, never from the place in the listing:
that was tried in 2.8.1 and dropped, since a re-run or a deletion changes the
place, and the row left moves onto its neighbor's instant while its old one
stays, counted twice for good. A step stays one row of its job's name and
second, the newest job's within a batch, with `run_id` and `job_id` beside it.
Which instant a store gets is decided per store at each start
(`migrate.Instants`), from its answer or the state file's record, never by
guess: a store that neither answered nor has a record has its runs and jobs
held back (`migrate.Undecided`, `sink.Settled.Hold`) and is asked again before
a later write, because either guess doubles every run read again in a store
that holds the other instant, and the Action's new state file reads a month of
them.

**The actions pass after a stop is the only one that reads those runs.** It is
left unmarked while it lacks rows (the reserve, a run listing, job listings a
failure ended early, a sink that refused, and in the loop the jobs it left) and
for one day at most, counted in the state file as
`last_run["actions/unfinished"]`, so nothing that never comes right holds the
family unmarked for ever. Nothing deletes that record: one no newer than the
last run is of an earlier stop. A pass that wrote no row at all is not bounded
by that day: it has not run. Its job listings are bounded over the account
(`latePass`), or a `-once` on a schedule stops at the same repository every
time; after one whose rows a sink refused, the next ones in the same process
list twenty a repository until the sinks take their rows. What a head's
`ReadHead.Commits` holds is added to and never replaced: a commit the default
branch lost is still stored.

**A run waiting for approval is held, not written.** A fork's pull request run
is listed completed with conclusion `action_required` until it is approved or
the pull request is closed (the GitHub facts below), and `conclusion` is a tag,
so a row written while it waited stayed beside the row of its end. `runPoints`
writes no row of one and lists no jobs for it; `Actions` holds it in the state
file's `held_runs`, keyed by the repository's id (`heldKey`; the name only
while no id is known), asks each held run the pages did not answer for by id,
conditionally, and writes it once it concludes: the new attempt with its jobs,
or `failure` at the close. A 404 or 410 drops it, unasked of `Refusals`, since
the 404 is about the run; a run not yet `completed` stays held; one past
`runLifetime` is asked one last time and let go. Once a UTC day per repository
`?status=action_required` holds what no page showed (`seedDue`, marked in
`last_full` through `later`), which is what re-seeds the set on the Action's
new state file. A hold is kept at once, since it claims nothing about a store;
a release only once every sink took the run's row and its jobs (`settleHeld`),
which no day overrides, since the 35 days end every hold; a drop at once. A
held run never leaves the actions pass unmarked, a backfill holds too and a
resumed one gets back what the stopped one held, and the runs held for a
repository no longer collected are forgotten at twice a run's lifetime. 2.11.0
writes no `action_required` row; the ones stored before it are the prune
`2.11.0/gh_workflow_run/superseded`, and `decidedNothing` keeps the ones left
out of every failure count.

**A family is marked, and its marks move, only once every sink took its rows.**
A mark that narrows the next read (`last_run`, a stargazer list or star history
read whole, the dependency head, the day's read of the open items, the newest
event and inbox thread, the advisory read marks, the accepted answers) is a
claim that a store holds what the wider read would have found. A deployment list
walked whole with its statuses (`deployments_read`) is one more. Kept before the
rows were written, a sink that refused them left the next pass reading the
narrow window past rows no store held: two `-once` sweeps against a store that
answered 503 to the first stored no `gh_commit` and no `gh_pull_request`. So
each is learned as before and applied through `Runner.later`, which
`settleMarks` and, a repository at a time, `settleRepoMarks` run only when
`emit` says every sink took the rows. Every sink and not any: Loki takes every
point and writes only events. A refused family runs again at the next tick and
then backs off, doubling up to its cadence (`backingOff`), and after a day it is
marked whatever that sink says, so one store gone for good does not hold the
others back. commit_head, the runs whose jobs were listed, the open
Dependabot alerts, the advisory fixes a pass settled, the held runs it let
go, the forks it wrote as gone and the container versions it wrote with
`tag_count` 0 keep their own stricter rules (`settleHeads`, `settleExpanded`,
`settleAlerts`, `settleFixes`, `settleHeld`, `settleGoneForks`,
`settleVersions`), which no day overrides; `package_tags` adds a version
written tagged at once, since that claims nothing a store lacks. A family that reads only the newest page of
a list, or a current state, does not get back what fell off it while a store
refused; the How it works page lists which families do.

**The ledger keeps a sweep's own instant for that sweep only.** A row stamped
now has an identity no later sweep offers; `Ledger.BeginSweep`, told by
`Runner.OnSweep`, forgets the last sweep's, within one process, and
`Ledger.Save` never writes the sweep in hand's to the file, since the next
process dates its sweep by another instant. A row meant to be rewritten is
dated, never stamped now.

**A -once keeps the write ledger as the service does.** Since 2.11.0 the
service, a `-once` and a card that writes to the stores load it, and a `-once`
saves it on its way out (`Ledger.Flush`, once per run whatever the number of
sinks behind it), so a scheduled `-once` sends only what changed. Up to 2.10.0
it kept none and sent every row every run, and InfluxDB 3 Core, which does not
compact, keeps each snapshot that rewrites a partition as one more Parquet file
whether the rows changed or not: measured on 3.12.3 on 2026-12-09, an hourly
`-once` added about 366 files a run to `gh_contribution_day` (40,000 in about
four and a half days), 147 to `gh_dependabot_alert_item` and 67 to
`gh_code_scanning_alert_item`. A backfill holds the ledger too and writes
through it (`Ledger.WriteThrough`): every row it walks goes out, since a
backfill is how a store that lacks rows is filled, and a row the ledger already
remembers is recorded at the value sent, never one it did not hold. A card-only
run and `-migrate -yes` open none (`options.ledgerHolder`): the salt `-migrate
-yes` records makes every later ledger forget what it cleared. One process at a
time keeps a ledger file, through the lock beside it (`Config.LedgerLockFile`,
`holdLedger`), taken before the state file is read: two that each load it and
save the whole of it on the way out, or a writer without it beside one that
keeps it, can leave it saying a row went out at a value the store does not
hold, a stale write landing after a newer one, and the row of a past day is
then held back for ever. A `-once` waits for a `-once` up to the
configuration's shortest cadence and then ends without sweeping, exit 0
(`onceWait`, `ledgerBusy`), and ends at once beside a backfill; a backfill
waits for a `-once`, and the service for either. Beside the service a `-once`
or a backfill keeps none and writes every row, as before, the one case left
(documented). Closing the sinks is what saves the ledger, so a run that ends in
an error closes them before `fatal`. The SQL sink keeps none in a one-shot run
unless its `dedupe: true` is explicit (`sqlDedupe`): nothing tells it what psql
or a loader took. A sink pointed at another store keeps its name, which the
ledger keys by, so the record `migrate.Stamp` makes for the new destination
carries `StoreRecord.Ledger`, a salt `saltLedger` gives `Ledger.SaltStore`,
and `Runner.Retargeted` lists the runs' jobs again. A store wiped under a kept
ledger gets back only what changes until the ledger file is deleted or a run is
made with `dedupe_file: off`, the service's rule since the ledger existed and a
`-once`'s from 2.11.0.

**A `url` field is absolute or it is absent.** 87 of the 117 measurements
carry one (the measurements page says which), and a table listing the rows of
one selects it as a column called Link. The column itself is
hidden: the row's link hangs on the table's first column, `linkOn()`, reading
the url through `${__data.fields.Link}`, because on a phone the Link column at
the far right was reached in two tables of twenty-eight. That hidden column
carries no value mapping on purpose: Grafana hands `${__data.fields.X}` the
cell's display text, so a mapping to the word Open would make the link open
the word. A value that is not a url is a link to the wrong place, and a
relative one sends the reader to the Grafana host. Most of these urls are appended to something GitHub returned,
and GitHub does not always return it, so the concatenation lives in
`internal/collect/urls.go` (`pageURL`, `githubPage`, `githubRootedPage`), each
of which answers with the empty string when a part is missing, and callers pair
that with `setNonEmpty` or `withURL` so the point carries no url at all. Do not
build one with `+` in a collector, and do not build one in a panel either: a
table links from the url column its query returns, and `panel()` keeps a link
override only in the stores whose query returns that column, saying in the
others why it is absent. `cmd/check_dashboards` holds every link column of a
rendered dashboard to the rule: the column comes back, and holds nothing but
absolute urls and empty cells, a null from the SQL stores or the empty string
Elasticsearch buckets a missing url under.

**Push, never scrape.** InfluxDB, PostgreSQL, Loki, OTLP, Telegraf, Graphite
and Elasticsearch are all pushed to. The Prometheus exporter still exists for the
dashboard checker, but production feeds Prometheus through its OTLP receiver.
A gauge pushed once is invisible to an instant query five minutes later, so
the OTLP sink republishes the current state on `repeat`. A label on a
snapshot rule (`keepLast`) is a value of the series, not its key
(`sink.currentKey`): a milestone that closes, or a contributor renamed,
replaces its series in the republished state and on the exporter's page,
where up to 2.11.0 the old one stayed beside it, for a day on the exporter's
page (`Prom.Stale`) and until a restart in the OTLP sink's state; `labelAs`
publishes a field under the label the tag it replaced had, `milestone_state`
as `state`, so no series changes at the upgrade. The
Reducer also publishes `total`, a running distinct-item count per series,
which is what lets a Prometheus dashboard say "per day" through `increase()`.

**Tags Prometheus reserves.** A tag called `job` (or `instance`) collides with
the scrape labels and the OTLP receiver overwrites it with the service name.
Workflow jobs are tagged `job_name`.

**A fork's default branch is somebody else's history.** It is its upstream's,
synced in, and none of it is the account's work, so a fork writes the
account's part alone: `gh_commit` asks `history(author: {id})` with the
account's node id (`Runner.accountID`), never from before the fork was created
(`Repo.CreatedAt`, since GitHub walks the history to filter it and a whole
upstream's took 9.3 s for six commits), `gh_commits_week` writes the owner's
commits as `commits`, and there is no punch card, which GitHub does not split
by author. A new per-repository measurement of commits does the same. Its tags
are its upstream's too, so `gh_tag` asks a fork for none.

**Weekly rows are anchored to the week, not to today.** `gh_commits_week` is
stamped at the Sunday that starts each week. A sweep on Tuesday and one on
Friday have to land on the same row, or every re-read writes a second copy of
the year. `gh_star_day` is anchored the same way, to the `week` the API
returns plus the day's index, never to the clock.

**A panel reads what can go down from its newest row.** Open alerts, whether
a feature is on, stars: each series' newest row inside the range, never
`MAX()` over the range, which counts a fixed alert at its peak and a feature
switched off as on. So a count that can reach zero owes a row of 0 when it does
(`openByGroup`): a group of alerts that wrote nothing once its last one was
fixed left its last count as the newest row. And a 0 is written only when what
it counts was read to its end (`openAlerts`), or a refusal overwrites a true
count. So any refusal leaves each group's last open count standing as the
newest row until the range passes it: a list of open alerts refused part way,
and a feature switched off, by its owner or by GitHub, which since 2026-12-08
switches Dependabot alerts off on a repository with no push in a year,
archiving them until the next push. A list its owner switched off answers 403,
and a paused one is taken to answer the same (none paused here yet,
2026-12-14); either way `gh_security_feature`, written `enabled` false with 0
open, is what says the feature went off. A table that reads an owner's newest
snapshot day as its list owes the same when the list empties: an
organization's budget list read to its end with none writes one row of
`(none)` that the table leaves out (`gh_org_budget`). Archived
repositories are the other trap. One set aside by the filter gets two rows
from a sweep and no `gh_repo`: `gh_repo_total` dated now and
`gh_repo_archived` dated at its archive, read with no repository filter. The SQL
stores let the first through with `RFA`, under All and only when it has a row
inside the picker's seven days (`setAsideCollected`), and Elasticsearch and
Graphite hold the same seven days (`esCollectedWindow`, `grCollected`), so a
store's leftovers from a repository nobody collects any more count nowhere.
And InfluxDB 3 Enterprise 3.12.3 answers `col NOT IN (...) OR col = x` wrong,
with no error: measured on 2026-12-08 over three months of runs, it kept the
4,861 canceled ones and none of the 3,335 others. Such a filter is a `CASE`,
as `failedRunsPerCommit` writes it.

**A PostgreSQL table is declared in two steps.** `CREATE TABLE IF NOT EXISTS`
declares `time` and the tags, which are the primary key and the one thing a
CREATE can settle; every field follows as `ADD COLUMN IF NOT EXISTS`, because
a table an earlier release made lacks the new ones. The file sink writes every
ALTER, and psql prints a NOTICE for each column already there. The connecting
sink reads `information_schema` once per table per process and adds only what
is missing, because PostgreSQL takes an ACCESS EXCLUSIVE lock before it checks
IF NOT EXISTS, and one ALTER per field queued every restart behind whatever
Grafana was reading. Do not simplify it back. Its upsert conflicts on the key
the table has, read from the catalog, not on the one this release would
declare. A table dropped or renamed behind it answers 42P01, and the sink then
forgets the tables of that batch, declares them again and sends the batch once
more: without that, every write of the measurement failed until a restart and
took the rest of its batch along (measured on 18.6), which a migration setting
the table aside would meet every time.

## What GitHub will not give a personal account

Verified, so nobody spends an afternoon on it again:

- `stats/code_frequency` and `stats/contributors` are not called, though they
  answer now. On 2026-09-07 they answered 202 with an empty body on every ask;
  on 2026-12-14 a 202 started the computation and a later ask answered 200
  (jmrplens/kleidos, 5,269 commits: 202 twice, then 200 twenty seconds later,
  and three other repositories 200 at once). `gh_commit` holds what they would
  give, per commit, and `stats/participation` and `stats/punch_card` are read.
- `/settings/billing/{actions,packages,shared-storage}`: 410 Gone.
  `/user/settings/billing/usage`: 404. Only `/users/{login}/settings/billing/usage`
  works, and it returns full RFC 3339 timestamps in a field documented as a date.
- A date on the AI credit report. `/users/{login}/settings/billing/ai_credit/usage`
  names the model and the tokens the usage report lacks, and no day: a month is
  one line per model. Asked with `day=`, it answers that day, which on every day
  checked (2026-12-08) added up to the usage report's `AICredits` line of the
  day, so `billing` asks it about those days alone. A period that begins more
  than two years back is a 400, not an empty list, and the token counts were zero
  on every line before December 2026.
- A date on the premium request report either. `.../premium_request/usage?day=`
  answered the same lines as the AI credit report on the two days checked
  (2025-11-13 and 2025-12-21, asked on 2026-12-14), at `requests` and with no
  token counts, and the same 400 for a day more than two years back (on
  2026-12-14, 2024-12-14 answered and 2024-12-13 did not). The bill names its
  days as `unitType` `Requests`, and none after 2026-05-29: premium requests
  ended when GitHub moved to AI credits on 2026-06-01, so only a backfill reads
  them.
- Billing budgets of a personal account. `/users/{login}/settings/billing/budgets`
  is a 404; only `/organizations/{org}/settings/billing/budgets` answers, to
  its owners, with no history of a budget's past amounts.
- Custom repository properties, classic projects, cost centres, the audit log:
  organisation or enterprise only.
- `/user/installations`: 403 without a GitHub App. Yet
  `/user/installations/{id}/repositories` answers an organisation owner's
  personal access token for each app installed there (7, 1, 5 and 9
  repositories for four apps on kleidos-dev, 2026-12-14, with a 304 when
  unmoved), which is where `gh_org_app.repositories` comes from.
- `workflows/{id}/timing`: 200 with an always-empty `billable`.
- GraphQL reports zero packages while REST lists them. Packages come from REST.
- The stargazer list, since July 2026, to anyone but a repository's admins and
  collaborators: REST answers 404 and GraphQL's `stargazers` answers an empty
  list with `totalCount` 0, while `stargazerCount` still gives the real number
  (measured on cli/cli and octocat/Hello-World with a token holding every
  scope). So `gh_star`, who starred and when to the second, exists only where
  the token has that access, which it always has on the account's own
  repositories and on those of an organisation the account administers. The
  dated star counts come from `stargazers/history` below, which every
  repository gets.
- `stargazers/history` is not limited to the last thirty weeks; thirty weeks
  is its page size, which is both the default and the most `per_page` allows
  (a smaller `per_page` is honoured, a larger one is cut to thirty), so the
  walk sends none and a shorter page is the last one. It answers anyone who can see
  the repository, unauthenticated too, with stars per day grouped by week,
  and pages back to the repository's first week (cli/cli: 13 pages, back to
  2019). It names no stargazers. ghchronicle reads it for every repository as
  `gh_star_day`, and in every store that keeps rows (InfluxDB, PostgreSQL,
  Graphite, Elasticsearch) the per-day star panels, and the InfluxDB and
  PostgreSQL star curve, read that and not `gh_star`. Prometheus cannot: its
  `promRules` entry for `gh_star_day` is skip, so its Stars gained still
  counts `gh_star` through `github_stars_gained_total`, on purpose. `gh_star`
  also still supplies the names in Recent stars. No panel counts from both,
  so a repository with both cannot be counted twice. The days are
  America/Los_Angeles calendar days under a `week` labelled Sunday 00:00 UTC
  (measured against the lists of nineteen repositories, 440 stars: no
  mismatch by Pacific day, while by UTC day 38 of one repository's 127 days
  disagree), and each is stamped at 00:00 UTC of its date. It counts today's stargazers
  by the day each one starred, so an unstar rewrites a past day: page 1, the
  thirty weeks a sweep re-reads, is written with its zero days so the drop is
  applied, and older pages write only days with stars, because zero rows back
  to each repository's creation multiply InfluxDB 3 Core's file count in a
  backfill. A 304 carries no Link header, which is why ghapi's cache keeps
  the Link of the 200 beside its body and replays it, and why this walk reads
  no Link at all and stops on a short or empty page instead.
- The steps of old workflow runs. `runs/{id}/jobs` keeps listing every job
  for as long as GitHub holds the run, but each job's `steps` comes back
  empty for runs created before 12 April 2026 (measured 2026-09-24, about 166
  days back; one snapshot, so whether it is a rolling window is not known).
  A job that completed as success, failure or timed out ran at least one
  step, so the collector writes it with no `steps` field when that list is
  empty, and no `gh_workflow_step` rows. Any other job keeps `steps` as the
  list's length: a skipped job really has 0.
- The checks of older commits. Every gated commit stored in production from
  before March 2026, 34 of 34, answered `statusCheckRollup: null` and
  `checkSuites.totalCount: 0` on 2026-12-14, exactly as a commit no gate ran
  on, while 81 of 81 sampled from 2026-03-31 to 2026-11-14 still answered one.
  Whether the cutoff rolls is not known. So a commit
  older than `collect.PushReach` that GitHub answers with no rollup is written
  without `gate`, `checks_total` and `checks_failed` (`gateOf`), and a backfill
  leaves the gate a store holds; and the 2.12.0 reshape of `gh_commit` rewrites
  the rows in place rather than reading them again.
- The traffic window for a repository with no traffic is stale, not empty:
  GitHub keeps returning the last fourteen days that had data.
- A fork's `community/profile`: 404, for all 28 forks of this account and none
  of its 39 other repositories (2026-09-27), with no ETag, so it is charged
  every time. It is remembered as a refusal for a day.
- The REST gateway's 502 or 504 is not the page size: `per_page=1` took as
  long as `per_page=100`. It is rare: of 457,098 GETs in the production proxy
  log from 2026-09-11 to 2026-09-29, GitHub answered 50 with a 502 after 10.4
  to 11.0 seconds, 2 with a 504 and 9 with a 500, 7 of those the artifact
  listing of jmrplens/jmrp.io after 8.3 to 8.5 seconds. The proxy's own 502s,
  answered when this client canceled a request, are not GitHub's and are not
  counted. Of the 21 502s and 504s asked again two seconds later since 2.6.0,
  20 were answered.
- GraphQL aliased batches are bounded by the gateway's ten seconds, not by
  points. A hundred aliases cost 2 points and answered
  `RESOURCE_LIMITS_EXCEEDED` for every alias past the sixty-fifth; fifty
  movement aliases took up to 7.8 s on busy repositories, and fifty archived
  lifetime rows met the 502 twice at 10.7 and 11.1 s. Both batch 25
  (2026-09-26 and 27). Asked again on 2026-12-14 of the same search's
  hundred, it answered 164 such errors in 6.6 s with every alias null. Nested
  connections meet it sooner: five repositories by a hundred deployments with
  their statuses answered HTTP 200 with 1,483 of them, `state`, `latestStatus`
  and `creator` null on every node, in 2 of 3 tries, while 3 repositories
  answered in 5.3 s at cost 3 every time; asked again the same day with
  `statuses(last: 10)`, the five answered all three times, in 8.0 to 9.4 s at
  cost 5, so the limit comes and goes with GitHub's load.
- GitHub's GraphQL timeout is not always the 502 or 504 it documents. The
  production proxy's log from 2026-09-11 to 2026-12-09, 205,250 queries, holds
  ten answers of status 200 after 11.13 to 11.19 seconds, nine with an empty
  body and one broken off after 438,528 bytes (the commits of jmrplens/kleidos
  at fifty a page, 2026-12-09); the walks they ended were the pull request and
  issue walk, the totals batch, the outbound search and the commit walk. Their
  body carried no rateLimit block, so the log's cost is 0, but each answer's
  own `x-ratelimit-used` was above the answer before it, by the query's usual
  cost where nothing came between, so they were charged. Whether GitHub ended
  each stream or reset it is not known: the proxy drops the error of its read
  and hands on a 200 that ends cleanly. Beside them, 160 502s after 10.38 to
  11.75 s and 41 504s after 11.03 to 11.54, and nothing empty or broken off
  under ten seconds: the only other 200s without a rateLimit block were 177
  and 178 bytes in 0.95 and 1.42 s (2026-10-22), the size of a whole answer
  carrying errors alone. The proxy's own 17 502s, which carry no header of
  GitHub's, are not counted.
- A commit history page is bounded the same way, by the check contexts each
  commit carries. The production proxy's log from 2026-09-11 to 2026-09-29
  holds twelve pages of fifty answered with GitHub's timeout, in six
  repositories, and asked by hand on 2026-09-29 the newest fifty commits of
  jmrplens/phonometry answered 502 after 10.9 s, the same twenty-five in
  4.8 s, the next twenty-five in 7.8 s and twelve in 3.9 s.
- The Dependabot alert list pages by cursor and declares no last page, so no
  single request says how long it is. Code scanning's pages by number, and the
  `rel="last"` page at `per_page=1` is the total: 1,393 on
  jmrplens/Cloudflare-DNS-Updater, the count a backfill wrote.
- The Actions cache listing orders by last use by default, which every cache
  hit changes, so a walk across pages reads one entry twice and another never.
  `sort=created_at` is honoured, and a hit moves nothing in that order.
- A count of every workflow run ever. Since 2026-10-01 GitHub deletes runs at
  the repository's Actions retention, so the run listing's `total_count`,
  which `gh_workflow_run_total` stores, is the runs it still holds:
  jmrplens/jmrp.io's went from 4,527 (fortnight of 2026-10-08) to 743 two weeks
  later, and was 1,726 on 2026-12-14. The `gh_workflow_run` rows a store holds
  outlive GitHub's.
- Expired artifacts. Since about 2026-09-24 github.com no longer lists or
  serves an expired artifact, so `gh_artifact_total.count` is the artifacts it
  still holds: jmrp.io's weekly maximum went from 30,297 to 686, and the 544
  it listed on 2026-12-14 held none expired.
- A push's size and commits in the event feed. github.com's `PushEvent`
  payload carries `before`, `head`, `push_id`, `ref` and `repository_id` and
  nothing else (measured 2026-12-14), so `gh_event.commits` is never written
  there; GitHub Enterprise Server's documentation of 3.19 still lists both. A
  push's commits are `gh_commit`'s.
- Every accepted answer through search. `answered-by:` leaves threads out of its
  index: on 2026-12-19 it held 29 of the account's answers where
  `repositoryDiscussionComments(onlyAnswers: true)` listed 31, and between
  2026-10-11 and 19 it fell from 21 to 17 and came back. Nor does that list hold
  what the Galaxy Brain badge counted: the badge's detail page names
  requarks/wiki#8078 as the 32nd accepted answer, and two days after the tier
  was given that thread had no answer. So `gh_achievement_progress` counts the
  list and never goes below the threshold of the tier the page shows
  (`achievementRule.reached`).
- Search serves 1,000 results of any query and no more, without an error. Its
  default order is newest created first, `sort:updated-desc` is honoured, a
  `merged:` range is of UTC days, and the index's `updatedAt` can lag the
  item's own by years (facebook/flow pull requests updated in 2019 sort among
  2017), never ahead of it.
- `repositoryDiscussionComments` takes no `orderBy` and lists oldest first;
  `onlyAnswers: true` exists on github.com and in the schema of GHES 3.17, lists
  the same way and costs a point a page.
- A draft release has `published_at` null.
- A date on a container tag's move. A version's `updated_at` does not move when
  a tag leaves it: 0 of the 1,695 versions of the account's 7 container
  packages had one other than its `created_at` (2026-12-14), the versions
  `latest` had left included. The version list is newest created first, and
  each of the 185 tagged versions had one attestation manifest beside it, an
  untagged version but for its `sha256-<digest>` referrer tag. A version's own
  element, `{owner}/{type}/{name}/versions/{id}`, answers 404 for an id GitHub
  does not hold and 200 with the list's shape and an ETag otherwise
  (2026-12-14).
- A completed workflow run's `updated_at` that stays put. Seven of the newest
  hundred runs of forty repositories, all created in June 2026, were moved to
  2026-12-05 and 07 with nothing else changed (why is not known: the
  repositories keep logs ninety days); 2.9.0 stored two of them a second time
  with a `duration_seconds` of months. The run carries no other end. The jobs'
  `completed_at` is not it either, up to 22 minutes before `updated_at` on
  runs never moved. `runs/{id}/timing` is: its `run_duration_ms` was fixed when
  the run ended, and equalled `updated_at` less `run_started_at` on every run
  asked that had not moved. It is "closing down" since February 2025 and still
  answered on 2026-12-08, so `ended` asks it only of a run longer than the 35
  days GitHub lets one last, and a refusal (any 4xx but a 401) leaves the row
  at `updated_at` without a duration. Any other failure writes no row for that
  run in that pass, since one at `updated_at` would stay beside the row the
  next answered pass writes where it finished.
- The run listing's order: newest created first, so a run created long before
  it finished sits deep in it. A sweep reads it to its window, not to a page
  count: seven pages of thirty lost 26 runs of a burst of 235 on 2026-11-14.
- Whether a failed run waited for approval. GitHub concludes a run nobody
  approved `failure`, at 30 days or when its pull request closes, and from
  then on the run, its job listing (`total_count` 0), its check suite (no
  check run) and its timing answer exactly as a run GitHub failed to start
  does: 31 of those on 2026-11-09, push and schedule among them (2026-12-09).
  The annotation the documentation promises hangs on no check run the API
  serves. So a `failure` whose listing named no job of its attempt is written
  with `jobless` true and no duration, and every dashboard counts it as
  decided nothing (`ranNothing`), the run nobody approved and the run GitHub
  could not start alike; the cache file keeps what each listing answered, for
  Elasticsearch replaces a document whole. A failure's row waits for its
  listing (`jobsOf`), which is asked past `MaxJobRuns` and by a backfill told
  not to read jobs: written before, it stayed a failure in the exporter, which
  cannot take a count back, and kept the wait as its duration in the stores
  that merge a later row's fields. Every run's row carries the field, false
  on all but those, so the column the panels name exists from the first pass.
- A superseded deployment's statuses past 90 days. GitHub serves a deployment
  replaced by a newer one with its INACTIVE status alone once it is 90 days
  old: of the 3,532 deployments of this account walked on 2026-12-14, all
  1,394 that carried nothing but INACTIVE were created before 2026-09-15T17Z,
  and every superseded one created after still carried the status that
  concluded it. So `seconds_waiting`, `seconds_queued`, `seconds_running` and
  the time to the status that concluded a deployment are read in its first 90
  days or never. The statuses list newest first, inside `last:` as well, and
  none of those deployments carried more than six.
- `/users/{login}` all but never answers 304: 1 of 48 conditional reads in the
  production proxy log from 2026-09-12 to 2026-09-27. The billing month in
  progress answered 200 to all 56 conditional reads there, and the month
  before it 304 to all 56.
- A run waiting for approval as anything but a waiting state. A fork's pull
  request run is listed `completed` with conclusion `action_required`, having
  run nothing (no job, duration 0), until somebody approves it, which starts
  attempt 2 under the same run id, or the pull request is closed, which turns
  the same attempt `failure` at the close with the wait as its duration
  (49,479 s for one run, which `timing` agreed with). Inside one run and
  attempt nothing else changes after its row: `actor` changed in none of
  80,063 rows (2026-12-08). `runs/{id}` answers the newest attempt and its jobs
  are that attempt's, and asked again it answered 304, not charged.
  `?status=action_required` listed exactly the runs still waiting, 4 on one
  repository and none on two others. 42 of production's 46 waiting rows with
  nothing after them were of runs that now answer 404. GitHub documents an
  expiry after 30 days, not measured. `/attempts/{n}` dated an earlier attempt
  1 s after the listing in 8 of 50, so reading it would double rows.
- A renamed account's old login. `GET /users/{login}` answers 404, never a
  redirect: all 26 stored logins that no longer resolve did on 2026-12-14. The
  old login can be taken by a new account (AntFi03, since 2026-11-06), so only
  the id says who. A hidden account is listed by REST with its id (the forks
  of arifulislamsanto, owner 342022503) and answers 404 by login and by id.
  `GET /user/{id}` and `GET /organizations/{id}` answer an account's current
  login. REST's issue event `node_id` is GraphQL's timeline `id`, measured equal
  on five events of ghchronicle#154, and a review's `databaseId` is the number
  at the end of its url (13,592 of 13,592 stored).
- A renamed repository's old name for good. REST answers it with a 301 to
  `/repositories/{id}`, and GraphQL's
  `repository(owner, name, followRenames: true)` with the current
  `nameWithOwner` and `databaseId`, whatever the case asked (`JMRPLENS/GHCHRONICLE` answered `jmrplens/ghchronicle`, 2026-12-09),
  but only while no repository takes the name: once one does, the old name is
  the new one's, with its id, so only the id tells them apart. How long the
  redirect lasts otherwise is not measured. Search does not follow a rename:
  `repo:jmrplens/cxxward` answered 422 on 2026-12-08. An aliased batch with a
  name that leads nowhere answers the others with a NOT_FOUND for that alias,
  which the client keeps only as the error, so `FollowNames` asks each half
  again; production's names cost 30 points in 16.7 s that way, against 60 in
  26.6 s one name at a time.
- A list of the security advisories an account reported. Checked on 2026-11-16
  against the whole GraphQL schema and REST's OpenAPI description 1.1.4:
  GraphQL has no repository advisories and its `SecurityAdvisory` no credits,
  REST lists advisories per repository, per organization and in the global
  database only, and `/advisories?credit=` is ignored (it answers the newest
  hundred). What works is a repository's own `security-advisories`, which shows
  its author every report in every state, triage and closed included, and
  answers 304 to `If-None-Match`; `author` is null to anyone else. So
  `reported` finds the repositories to ask: inbox threads of subject type
  `RepositoryAdvisory`, which arrive on a state change or a comment and never on
  submission (a report in triage had none), and which `all=true` keeps listing
  after they are marked done; `involves:` and
  `repositoriesContributedTo`, which each held all three repositories with a
  report; and the reviewed global database by update, about 130 a day of which
  half carry credits, while 360 unreviewed ones carried none. That database
  pages by cursor and ignores `page=`, and none of the five published
  repository advisories looked up there (three received, two reported) was in
  it.
- Whether a reporter's fix was merged, after the advisory is published. The
  fix travels through the advisory's temporary private fork (`private_fork`),
  whose pull requests list to its collaborators and answer 304 conditionally;
  merging from the advisory marks the fork's pull request merged and leaves
  upstream a merge commit "Merge commit from fork" whose second parent is the
  fix's head, so the head keeps its id (measured 2026-12-08 on a throwaway
  advisory). Publishing deletes the fork, documented and not measured, so
  `gh_advisory_fix` keeps each fix last seen open in the state file and asks
  `compare/{branch}...{head}` upstream once the fork is gone: "behind" or
  "identical" is merged, anything else `unknown`, since a head rewritten after
  the last read ends the same way as one never merged. A closed advisory keeps
  its fork.
- A secret scanning alert's secret, unless asked for. The list sends each
  alert's `secret` unless the request carries `hide_secret=true`, which drops
  the key from the answer (measured 2026-12-14), and `state=all` answers 400
  "State needs to be either 'open' or 'resolved'": every state is listed by
  leaving `state` off. `sort=updated` is honoured with `page=`. Its
  `first_location_detected` carries the details of the first location and no
  `type`, which only the locations endpoint names, so the kind is read from
  the keys. A repository with the feature off answers 404 "Secret scanning is
  disabled on this repository.", one the token does not administer a plain
  404, neither with an ETag (38 and 1 of production's 73); the list and an
  alert's locations answer 304 at no charge.
- Private vulnerability reporting on a repository that is private or archived.
  `GET /repos/{r}/private-vulnerability-reporting` answered 404 on all 23
  private repositories of production and 422 "Repository must be public and
  not archived" on all 15 archived ones, neither with an ETag (2026-12-14), so
  neither is asked. `immutable-releases` answers 200 on an archived
  repository too, and 404 only to a token without admin, though its
  documentation says 404 means not enabled.
- The SBOM in one call, for much longer. GitHub said `dependency-graph/sbom`
  would not be accessible after 2026-11-13; on 2026-12-02 it still answered,
  with a Sunset header. `generate-report` answers 201 with a new report's
  address, conditional or not, charged to `dependency_sbom`, and 404 where there
  is no graph. `fetch-report` answers 202 with `Retry-After: 1` and then a 302
  to a URL signed for five minutes, charged to core, and 404 for an id it does
  not know. The report is the bare SPDX document, without the `sbom` key. The
  storage answers an Authorization header 401. GitHub Enterprise Server's
  documentation has only the one call up to 3.21, so `Dependencies` falls back
  to it when an answer carried `X-GitHub-Enterprise-Version`. A late report's id
  is kept in memory for the next pass, which asks for it once and reads it
  even if the head moved since: it is that commit's photograph, dated the day
  it was asked, and the range ends there. Read only for the head it was asked
  at, a slow report of a repository pushed to between every two passes was
  never read, and its range never written.
- Rule suites asked without a window, or with one it does not know. With no
  `time_period` the list looks back a day, and so it does for `year`, `Month`
  or `foo`, with a 200 and no error (2026-12-08: 0 suites for each, 68 for
  `month`, its longest); an unknown `rule_suite_result` answers every result,
  passes included. A month is all GitHub keeps. The list answers 404 to a
  token without admin on the repository, push access included
  (conda-forge/phonometry-feedstock, cli/cli), and the fine-grained permission
  documented is Administration: read. The organization's list answers 403 on
  a plan without Enterprise.
- A day's shade of its own. `contributionLevel` is a step of the day's count
  whose thresholds GitHub sets over the range asked and does not publish: on
  2026-12-08 the trailing year and the calendar year shaded 14 of the same 367
  days differently with every count equal, and 161 on 2026-02-01. So every
  family that writes `gh_contribution_day` asks whole UTC calendar years
  (`calendarYear`). A range with `Z` bounds lists the UTC dates between them,
  future ones as 0 and NONE, and a reversed one answers 0 with no weeks and no
  error. The default window ends on the viewer's local date. Bounds at other
  times than midnight answered inconsistently. Nor is the level the profile
  page's: 6 of 367 days, and 45 of the 365 of the 2025 view, differ.
- A repository's commit days past the first hundred in one answer, or more
  than a hundred repositories of one window. `commitContributionsByRepository`
  lists a repository's days a hundred at a time, and its cursor is an offset,
  base64 of the count of days before it, shared by every repository at that
  depth: on 2026-12-14 the trailing year's first page ended at `"MTAw"`
  ("100") for all five repositories with more, and asked again after it each
  answered its own days 101 to 200, or none, at one point; two aliases of
  `contributionsCollection` with two `after` values answered in one query at
  cost 1. So `moreCommitDays` asks one page for every repository at once, of
  the very window the first page was asked for, and stops on two cursors that
  disagree. The repositories are not pageable: `maxRepositories` is 100 at
  most and the least active past it are left out without an error (2026
  answered 74), so a window at a hundred is asked again in halves that meet at
  a UTC midnight, which shared no day on 2026-12-14 (32 repositories, 1 to 15
  and 16 to 30 November, every total and day the sum of the halves').
- The private numbers of `GET /user` to anyone but the account itself:
  `total_private_repos`, `owned_private_repos`, `private_gists`, `disk_usage`
  (KB), `collaborators`, `two_factor_authentication` and `plan` come only with
  the account's own token, `GET /users/{login}` never carries them, and which
  scopes serve `plan` and `two_factor_authentication` is not measured.
- A ruleset's history past about 180 days. `rulesets/{id}/history` served a
  version 142 days old and not one 190 days old (2026-12-08), and the
  documentation of Enterprise Cloud says 180; 15 of production's 67 stored
  versions are older. Each listed version is read at
  `history/{version_id}`, whose `state` holds the name and target the ruleset
  had when it was saved, and which answers 304 to `If-None-Match` without
  being charged; the history list names neither.

## Working here

```sh
make build vet test-race     # the race suite includes test/e2e; 42 s on the maintainer's machine
make golangci-lint           # config verify, fmt --diff, then run: CI's lint job
make analyze                 # CI's Go, Markdown, shell and generated-artifact checks, each failure reported at once
go run ./cmd/probe owner/name          # try collectors against one repository
GHC_DUMP=<family> go run ./cmd/probe   # print that family's line protocol
go run ./cmd/ghchronicle -config config.yaml -list
go run ./cmd/ghchronicle -config config.yaml -once
go run ./cmd/ghchronicle -config config.yaml -migrate   # what an upgrade left in the stores; changes nothing
```

The targets name their packages (`PKGS` in the Makefile) rather than `./...`,
because the git-ignored `plan/` holds a Go package of its own, and `./...` on
the maintainer's machine is not `./...` in CI. The containerised suite is
behind a tag: `go vet -tags dockere2e ./test/...` is what compiles it.

A Go change is not done until CI would pass on what is committed, and CI only
checks; it regenerates nothing. The first line is its Generated artifacts job,
the other two what the documentation is held to:

```sh
make check-dashboards check-gallery check-layouts check-config-options check-compose check-config-cases
make check-release-notes
make check-docs mdlint check-doc-links
cd site && pnpm run build && pnpm run lint
```

Each of the first six is regenerated by the same target without `check-`, the
dashboards by `go run ./cmd/gen_dashboards`. `config-cases` is derived from
`config-options`, so regenerate them in that order; a cadence or a setting
moves both. `make docs` rewrites `docs/`. In `site/`, `pnpm run lint` needs the
build before it, and its `stats:check` and `figures:check` hold the prose and
the figures to the code (`pnpm run stats` and `pnpm run figures` regenerate
them). A new measurement or family moves `site/src/data/stats.json` and every
count `site/scripts/gen-stats.mjs` pins in prose in both languages, and a count
with no word in its `NUMBER_WORDS` fails until it has one.

`config.yaml` is git-ignored. `config.example.yaml` is the documented one; keep
them in step when adding a setting. Its `every.families` block shows each
built-in cadence commented out and never sets one, because a copied file that
set them would pin them past the release that changes one;
`internal/config/documented_test.go` refuses a line that sets one. A setting is
expanded only where `config.go` calls `expandEnv` (credentials and addresses)
or `expandPath` (paths, which take a leading `~` as well); a new one without
the call is taken literally, as every path setting was before 2.6.1.

Adding a collector means: a file in `internal/collect` that takes a `Walk`;
for a per-repository family, its name in `perRepoFamilies` and a case in
`(*Runner).repoFamily`, or in `familyBatch` for a part that asks about every
repository in one query (and `batchOnlyFamilies` when that is all of it); for
an account family, an `r.family` call in `accountFamilies`; an entry in
`config.defaultEvery` with its group and a measured `why` (a cadence for a name
missing there is rejected at start-up, which has bitten twice), which the
cadence table of `configuration/cadences.mdx` repeats, the English `why`
verbatim, pinned by `documented_test.go`; a row in the cost table of
`api/cost.mdx`; a rule in `sink.promRules` (leaving it out means the exporter
skips it, which is the safe default); a Loki rendering if it is an event; a
fixture and a test in `internal/collect`; a row on the measurements page; a
panel in `internal/dashboards` with a query set per store; and the tag keys of
each measurement it writes in `internal/migrate/identity.json`, written by
`go test ./internal/migrate -run TestEveryChangeOfIdentityIsRegistered -update`
once the fake answers it, in `fakegh.EveryMeasurement` when the suites' own
account has none of it, which `TestIdentityHoldsEveryMeasurementACollectorWrites`
fails without; and its table in `internal/sink/tables.json`, the tags and each
field's kind the InfluxDB 3 and PostgreSQL sinks create a table with at start
when the store has none (`sink.Declare`, so that a panel over it answers
nothing rather than an error before its first row), written by
`go test ./internal/migrate -run TestEveryTableAStoreIsToldOfIsWhatTheSweepWrites -update`,
which a new field on an existing measurement owes as well.
`TestEveryTableAPanelReadsIsDeclared` fails on a table a panel reads that the
file lacks. A login of another account is a field with its id field in
`collect.LoginFields`, never a tag, and every tag name goes on `tagLogins`.
An account family's measurement that names a repository in `full_name` goes in `accountWide` (`internal/migrate/renames.go`), or
`-migrate` never finds a rename only it names:
`TestAccountWideIsEveryMeasurementAnAccountFamilyNamesARepositoryIn` fails on
one the list lacks, and on one whose fixture names no repository unless
`nameless` says why.

It also means an end-to-end fixture, a route for it in `test/e2e/fakegh`, and
an entry in that package's `Measurements`. The family list both suites schedule
is derived from `config.Families()`, so a new family is collected the moment it
has a cadence; what does not derive is whether the fake answers anything it
asks for. A family whose routes are missing runs, four-oh-fours, files that as
"this account has none" and writes no point, and the only symptom is a table
the stores hold empty, which surfaces three screens later as a handful of
dashboard panels that draw nothing (rejected for naming a table that does not
exist, before the sinks declared every table at start).
`TestTheSweepCollectedEveryFamily` and `assertEveryFamilyIsRepresented` are
what turn that into one failure naming the family.

A new measurement in an existing family owes the same `promRules` entry, Loki
rendering, measurements row and line in `identity.json`. A collector that
starts setting `Point.Own` on a measurement owes an `Instant` entry in the
registry and a line in `internal/migrate/testdata/instants.json`, which
`TestAnInstantIsTheItemsOwn` fails without. A new field on an existing measurement is a
field, never a tag (see above), and one written only under a condition goes in
`conditionalColumns` (`internal/dashboards/conditional_columns_test.go`) if a
SQL panel reads it.

Adding a sink means: a file in `internal/sink` with an httptest-backed test of
its exact wire format, a struct in `config.Sinks` with a validation message
that says what is required, a branch in `buildSinks`, a commented block in
`config.example.yaml`, a page under `site/src/content/docs/sinks/` with its
Spanish twin beside it, and a store in `internal/dashboards/stores.go` if it
can be queried by Grafana. It also means its place in `storesOf`
(`internal/migrate/stores.go`): whether a migration asks the store, follows
the state file's record of it, or has nothing to do there and says why, and
the destination, never a credential, that a record is kept against;
`TestEverySinkIsAStoreThePlannerKnows` fails on a sink left out. A store that
keeps rows needs its way to be brought along too, a `teardown.Clearer` or an
entry in `storeWays` (`cmd/ghchronicle/migrate.go`), and a section on its page
saying what a migration does there. Every sink that writes rows goes behind
`sink.Settle` in `buildSinks`, with `sink.Moved` when it keeps nothing a
second instant could double and nil otherwise, so that `migrate.Instants`
decides it; such a store owes a `teardown.Mover`, or a plan item that says
why it has none (InfluxDB 2, Graphite), since only a Mover applies an
`Instant` entry, and the same for a prune and a rename: a `teardown.Pruner`
and a `teardown.Finder`, the state file's record, or a note, said in
`storesOf` (`prunes`, `pruneNote`).

`docs/` is generated, never hand-edited either. The English pages of the site
are the source, `site/scripts/gen-docs.mjs` writes every file under `docs/` from
them, `make docs` runs it and `make check-docs` fails when what is committed no
longer matches the pages. There used to be two complete sets of documentation
maintained by hand, and they drifted in both directions; the twin the site
serves at each page's own URL and the file under `docs/` are now the same
reduction of the same source. A page added to the site fails `make check-docs`
until it is claimed by an entry of that script's manifest, which is what keeps
`docs/` complete without anyone remembering it exists.

The dashboards are generated, never hand-edited: `internal/dashboards` is
the one source, `cmd/gen_dashboards` writes the five files and refuses to write
them when their layouts have drifted apart, and `cmd/check_dashboards` and
`cmd/check_prometheus` run every panel through Grafana's own query path. A panel
a store cannot answer becomes a text panel with the same title, so every store
gets the same layout.

The figures are generated too, for the same reason and by the same kind of
gate. `site/scripts/gen-figures.mjs` reads `defaultEvery`, `perRepoFamilies`,
`accountFamilies`, `config.Sinks` and the five dashboard files, and writes an
inline SVG per figure, locale and layout under `site/src/data/figures/`, the
markdown each figure reduces to in the twins, and the contents of the mermaid
fence in `how/index.mdx`. `pnpm run figures:check` fails when any of them no
longer matches. Nothing a figure states is typed into it: the one figure this
site drew by hand had aged past thirteen families, said sixteen event
renderings where there are twenty-two, and left one configured destination out
of the list it claimed to be. A figure lives in the site's own `--rb-*` tokens,
so it follows the theme toggle and `check-contrast.mjs` can gate it; a raw hex
inside an SVG is invisible to that gate.

## Style

- Everything in the repository is in English: code, comments, commits, pull
  requests, documentation.
- No em dash or en dash characters anywhere.
- Comments explain why, not what. A comment that restates the code is worse
  than no comment.
- No attribution lines in commits or pull requests.
