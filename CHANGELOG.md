# Changelog

What changed in each release, why, and what was left unproven.

Each section says what changed, the reason it changed, the measurement behind
it, and the part nobody verified. Where a claim here was measured, it says on
what. From 2.5.1 on, a release's section is its notes on GitHub, each paragraph
and list item put on one line, so every link in one is absolute; from 2.12.0 on
the page opens with a short summary kept in
[`.github/release-notes/`](https://github.com/jmrplens/ghchronicle/tree/main/.github/release-notes)
and folds the section away under it, and the release page adds the pull and
verification commands and a link to the commits.

Versions follow [semantic versioning](https://semver.org/). The dates are the
day the tag was pushed, with two exceptions: 2.5.2 has a section and no tag,
and its changes shipped in 2.6.0; 2.6.2 has a tag and no release, since its
release stopped at the containerised suite, and its changes shipped in 2.6.3.

## 2.12.2 - 2026-12-20

- **Galaxy Brain counts every accepted answer.** Achievement progress read the
  count from GitHub's `answered-by:` search, whose index leaves threads out: on
  2026-12-19 it held 29 of jmrplens's accepted answers where the account's own
  list holds 31, without fosrl/pangolin#3698 and #3792, and in October it fell
  from 21 to 17 and came back with no acceptance taken back that we know of.
  The count is now the length of that list, at the same one point. The answers
  themselves, in `gh_discussion_comment`, were always read from the list and
  are all there.
- **An acceptance taken back no longer contradicts the badge.** GitHub gave the
  account the fourth tier for its 32nd accepted answer, requarks/wiki#8078,
  whose thread had no accepted answer two days later, and kept the badge. The
  count is now never below the threshold of the tier the profile page shows, so
  the row agrees with the page and keeps its bar. It is a floor: where more
  answers than that were taken back, GitHub does not say how many. The other
  three badges are counted as before. Rows of past days keep the count they
  were written with.

## 2.12.1 - 2026-12-16

- **An alert reopened after it was resolved is no longer listed as
  resolved.** Time to resolve an alert and Scanning alerts resolved kept every
  row with a time to resolve, and a reopened alert keeps the one it had: the
  collector writes it again without the field, and InfluxDB 3 and PostgreSQL
  keep a field the newer row leaves out. Dependabot closed
  jmrplens/mikroscope#13 itself in the second it raised it, on 2026-12-14, and
  opened it again five hours later; both stores listed it as resolved in 0 s,
  with Outcome `open`. The two SQL tables now keep only an alert whose state is
  neither `open` nor `withdrawn`, which the exporter's tables already did.
  Elasticsearch replaces a document whole and never kept the old time.
  Graphite, which cannot read the state, still averages it in. It was the one
  such row in production's three alert tables on 2026-12-16.
- **A bot is named once in Reviewers.** Every bot's login already ends in
  `[bot]` (9,554 of 9,554 bot reviews in production), and the table added
  the word `(bot)` after it, as in `coderabbitai[bot] (bot)`, since before 2.12.0. The
  mark is now added only to a bot login without it.

## 2.12.0 - 2026-12-16

- **Upgrading: stop the service, run `-migrate` and then `-migrate -yes`, and
  start it again.** 2.12.0 adds twenty-two entries to the registry. Eighteen
  are reshapes, a new kind that rewrites each stored row where it is and turns
  a tag into a field: `2.12.0/gh_commit/author_branch`,
  `2.12.0/gh_contribution_day_repo/private`, `2.12.0/gh_milestone/state`,
  `2.12.0/gh_notification/private` and the fourteen of the logins, `2.12.0/gh_star/user` to
  `2.12.0/gh_sponsorship/sponsorable` (each below). One is a move,
  `2.12.0/gh_pull_request_review/instant`, each review to an instant of its
  own inside its second, which the reshape of the reviews waits for. One is
  cleared and read again, `2.12.0/gh_package_version/tag_visibility`, and two
  are notes that change nothing, `2.12.0/gh_fork/forks` and
  `2.12.0/gh_package/tagged_versions`. `-migrate -yes` applies every one in
  every store that can be brought along: the reshapes and the move without
  asking GitHub anything, each table set aside once and the reviews twice,
  which InfluxDB 3 keeps 72 hours; the container versions by setting the old
  rows aside, writing every one back in the new shape and reading the versions
  again, about 48 requests here, 26 to 30 of them charged; and it removes the rows a renamed account,
  `targets.user` or one of `targets.orgs`, left under both logins. A start
  never applies a reshape or the move, under any `migrate` setting, nor do the
  Action's ordinary runs. Until they are applied each store keeps receiving
  the shape it holds, so the upgrade doubles nothing however long it waits,
  and the panels that name a column that changed read it in either shape in
  InfluxDB and PostgreSQL;
  Elasticsearch reads the new field alone, so until the reshape a document
  written before the upgrade is grouped under `(before 2.12.0)`, shows an
  empty value, or, in "Commits by author", is left out. What a start does on its own, under `migrate: auto`,
  the default, is the container versions in InfluxDB 3, PostgreSQL and
  Elasticsearch, since that loses nothing: a one-shot run on a new state file,
  which is the Action's, does not. Every start also asks GitHub which account
  each configured login is, one GraphQL point, records the ids, follows a
  renamed one with a warning and refuses a login GitHub has given to another
  account. A configured login GitHub no longer knows stops the first start
  too, where 2.11.0 went on, since no id is on record yet to follow it by: an
  organization renamed before the upgrade is one. Set the login it has now,
  which `GET /user/{id}` or `/organizations/{id}` names. And the start says
  what is owed, with the command that plans it and the
  one that applies it. Graphite and InfluxDB 2, which cannot rewrite a row,
  keep the old shape of every reshape, and the Prometheus labels keep their
  names. With the Action, dispatch one run with `mode: migrate`, the state
  file restored from its cache, and do not cancel it. The [upgrading
  page](https://jmrp.io/docs/ghchronicle/install/upgrading/#to-2120) says what
  each store does and what it costs.
- **One commit is one row.** `gh_commit` tagged each commit with its author,
  the account GitHub matched the commit's email to or the name git recorded
  when it matched none, and GitHub changes that match after the commit:
  3fa2df962b9d of jmrplens/gitlab-mcp-server was stored as `bfs2021` and again
  as `zgy`. The default branch's name, a tag too, would have doubled every
  commit read again after a repository renamed or switched its default. Both
  are fields now, `commit_author` and `default_branch`, and `-migrate -yes`
  rewrites every stored row in place (`2.12.0/gh_commit/author_branch`), the
  two rows of one commit folded into one. In place and not cleared and read
  again, because GitHub no longer serves the checks of older commits the rows
  hold: every gated commit stored here from before March 2026, 34 of 34,
  answered no rollup and no check suite on 2026-12-14. For the same reason a
  backfill no longer writes `gate=none` over a commit older than thirty days
  that GitHub answers without checks: it leaves the gate the store holds.
  The Prometheus exporter keeps the label `author`, read from the new field.
  Graphite keeps the old shape, where a commit GitHub stops matching is still
  counted under both authors. Not proven: the time the InfluxDB 3 rewrite
  takes on a long history, measured only on this account's 25,840 rows.
- **The discussions the account opened in other people's repositories are work
  elsewhere.** `gh_external_contribution` takes `discussion` as a `kind` beside
  `pull_request` and `issue`, written by the `outbound` family from the
  account's own list of discussions, `user(login).repositoryDiscussions`, every
  page on every pass at a GraphQL point a hundred. Up to 2.11.0 no family wrote
  them: `gh_discussion` is each collected repository's forum and the account's
  comments elsewhere are `gh_discussion_comment`, but a thread it opened in a
  stranger's repository was nowhere. Measured on 2026-12-09 and 2026-12-14 on
  the account this was written against: 13 discussions, one page that cost 1
  point and answered in about a second, 9 of them in its own repositories or in
  the organisation it collects, which `gh_discussion` holds, and 4 elsewhere
  that no store held, alshedivat/al-folio #457, l5yth/potato-mesh #415 and
  community/community #207705 and #207706. A search would not have done:
  `search(type: DISCUSSION)` with the same qualifiers found 2 of the 4, leaving
  out the two on github.com/orgs/community. A discussion in a repository the
  configuration collects (the account's own, a listed organisation's or one
  named in `targets.repos`) is left out, as the searches leave out the pull
  requests and issues there. Its `state` is `open`, a daily snapshot at 00:00
  UTC, or `closed`, dated when it closed. What can change after that date is a
  field, never a tag: `has_answer` and `seconds_to_answer`, `upvotes`,
  `category`, `answerable` and `state_reason`, the names `gh_discussion` uses.
  No tag is added or removed, so nothing is owed to `-migrate`: the rows arrive
  at the first `outbound` pass, and the repositories they went to join
  `gh_upstream_repo`. The family's pass is about ten points where it was nine.
  The Work elsewhere table lists the discussions with their kind in every store
  that has a Kind column, and its Elasticsearch query keeps three kinds a
  repository where it kept two, which would have dropped the least documented
  of the three; Loki says a closed one "was closed", and Prometheus counts them
  among each repository's contributions. Not proven: an account with more than
  a hundred discussions, whose later pages were read only against the fake.
- **Every commit day of every repository in the contribution calendar, and
  every repository the account created.** GraphQL lists a repository's commit
  days a hundred at a time and up to 2.11.0 the collector read only the first
  hundred, so a busy repository's oldest days of each year were never dated:
  547, 317, 1,032 and 472 commits for 2022 to 2025 here, and in 2026
  phonometry kept 17 days at twice GitHub's count, which no read had rewritten
  since GitHub lowered them. The days are now paged, by a cursor measured to
  be an offset shared by every repository of the window, and a window that
  answers GitHub's limit of a hundred repositories is split in halves. With
  `history` on, `gh_repo_created` holds every year back to the account's
  creation and not a trailing year: 21 creations from 2017 to 2024 here.
  `gh_account` gains the private numbers GitHub gives the account itself
  (private repositories and gists, disk use, collaborators, two-factor and
  plan), read from `/user` only when the token is the account's own, and
  `gh_sponsors_activity` dates every sponsorship started, cancelled, changed
  or refunded, a row per activity at its own instant. Not proven: an account
  past a hundred repositories in one year, met only in the fake.
- **A repository made public no longer doubles its commit days.**
  `gh_contribution_day_repo` tagged each day with whether the repository was
  private, and a repository whose visibility changed wrote every day again
  under the other value, both kept: 20 days here, 19 of them of one
  repository. It is the field `repo_private` now, and the same `-migrate -yes`
  rewrites the stored rows in place
  (`2.12.0/gh_contribution_day_repo/private`), keeping the private row of a
  doubled day, which the next `history` pass rewrites with today's value
  wherever GitHub still lists it. Graphite and InfluxDB 2 keep the old shape,
  and "Commits the profile hides" is unchanged there. The inbox had the same
  tag: `gh_notification` wrote a thread of a repository made public, read
  again, beside its row at the same instant (4 seconds here, 3 of them of the
  same repository), and its `repo_private` is a field too
  (`2.12.0/gh_notification/private`). The two rows of such a second are one
  thread, which the folded row counts twice, as the store did, until a pass
  reads that thread again.
- **A milestone closed during the day is one row.** `gh_milestone` is a
  daily snapshot rewritten by every pass, and its `state` was a tag, so a
  milestone closed after the day's first pass was written that day as open
  and as closed, both kept: 7 days here, of 9 milestones closed.
  Elasticsearch listed such a milestone twice over any range holding its
  close, and Prometheus kept the open series published until a restart. It is
  the field `milestone_state` now, and the same `-migrate -yes` rewrites the
  stored rows in place (`2.12.0/gh_milestone/state`), keeping the closed row
  of a doubled day, which on every one of them was the day's last reading.
  The Milestones table reads the state in either shape in InfluxDB and
  PostgreSQL, before the reshape as after. Prometheus keeps the label `state`,
  now a value of each milestone's one series rather than its key. Graphite and
  InfluxDB 2 keep the old shape and its doubled days. Not proven: a milestone
  reopened on the day it closed, which none here was, whose day would be kept
  as closed.
- **Premium requests by model, and an organization's budgets.** The bill
  says what Copilot's premium requests cost each day and not which model
  spent them: GitHub's premium request report does, and
  `gh_premium_request_usage` (and its organization twin) writes its lines for
  each day the bill charged requests, as `gh_ai_credit_usage` does for AI
  credits. Premium requests ended when GitHub moved to AI credits on
  2026-06-01, so a sweep asks about no day, and the history comes from a
  billing backfill, which GitHub serves for two years: here 44 days,
  2025-11-13 to 2026-05-29, 272.7 requests. `gh_org_budget` is each
  organization's budgets as a daily snapshot, the only record of when one was
  raised or lowered, since GitHub keeps none. From 2027-01-01 GitHub's usage
  report serves 24 months, and a backfill that walks past them ends at that
  answer instead of failing.
- **An organization's packages, the account's Copilot agent tasks and its
  SSH signing keys.** The `profile` family reads each listed organization's
  packages beside the account's, with `user` naming the owner, and
  `gh_agent_task` dates each task of Copilot's cloud agent when it was
  created, with its state, sessions and whether it opened a pull request or a
  branch; never its name or its prompt. The `keys` family reads the account's
  SSH signing keys as `gh_key` of kind `ssh_signing`. Not proven: an
  organization package, since no organization here has one, and the agent
  tasks API's retention, which GitHub does not document.
- **A container version is one row, with every tag it carries.**
  `gh_package_version` wrote a row per container tag, so a version tagged
  both `v2.11.0` and `latest` was two rows, and `latest`, which every release
  moves to the new version, stayed on every version it had named: 57 of the
  64 `latest` rows here named a version that no longer carries it. A version
  is one row now, dated when it was published as before, with its tags in
  the field `version_tags` and how many in `tag_count`, and the package's
  visibility, also a tag that could change after the date, is the field
  `package_visibility`. A start under `migrate: auto` brings InfluxDB 3,
  PostgreSQL and Elasticsearch along on its own
  (`2.12.0/gh_package_version/tag_visibility`): the old rows are set aside,
  written back in the new shape and read again from GitHub, about 48
  requests here, 26 to 30 of them charged, since the version pages answer
  200 once to the new type they are decoded into. InfluxDB 2, Graphite, the SQL file and a store behind
  Telegraf keep no copy, so a version deleted before the upgrade does not come
  back there, which the plan says, and it prints the command that removes
  Graphite's old files. A version whose tags all moved off it, or that was
  deleted, is written with `tag_count` 0 and leaves "Container tags
  published", which lists each version with the tags it carries now.
  `tagged_versions` on `gh_package` counts versions, where it counted tags,
  and no longer depends on how far a pass walked (a package of 735 versions
  read 35 in a sweep and 67 in a backfill). Not proven: a package that moves a
  tag such as `nightly` off versions that carry no other, met only in the
  tests.
- **What an organization has installed, allows and keeps secret.** Up to
  2.11.0 the GitHub Apps installed on an organization and its Actions secrets
  were counts on `gh_org`. `gh_org_installation` dates each installation when
  it was made, and `gh_org_app` is a daily snapshot of what each app may do
  (repositories, permissions and how many write, events, suspended), since
  GitHub changes those in place: two of the six apps here changed on
  2026-12-11. `gh_org_policy` is the organization's Actions and security
  policy as a daily snapshot (which actions may run, the workflow token,
  forks, retention, the default security configuration, Dependabot's access,
  immutable releases), and `gh_org_secret` its Actions and Dependabot secrets
  with their age and last rotation. A part an organization refuses (a member
  is refused eighteen) is asked once a day instead of every hour, and one
  organization that fails no longer stops the next.
- **Secret scanning alerts.** `gh_secret_scanning_alert_item` writes each
  alert GitHub raised on a repository, dated when it was raised, with its
  state, resolution, validity, whether it leaked publicly and whether push
  protection was bypassed, and the Security section lists every open one and
  counts them beside Dependabot's and code scanning's. The secret itself is
  never asked for (`hide_secret=true`, measured to drop it from the answer)
  and no store gets where it was found, its path, line or commit, which in a
  public history would point at a working credential; the row's link opens
  the alert. `gh_security_setting` gains private vulnerability reporting and
  immutable releases, `gh_release_published` whether each release was
  published immutable, and `gh_dependabot_alert_item` the version the
  manifest asks for. Past a page of a hundred, the feature's `alerts` is the
  list's total, read from its last page as code scanning's is. Not proven: a
  repository with more than a hundred alerts.
- **Environment secrets and Pages sites.** A deployment environment's
  secrets are `gh_secret` rows of kind `environment`, named
  `environment:secret`, since one repository here holds the same name in two
  environments. `gh_pages` is each repository's Pages site as a daily
  snapshot: how it is built, its domain, whether HTTPS is enforced and its
  certificate's state and days left. The Inventory section lists the sites by
  how soon their certificate expires: measured on 2026-12-14, the account
  site's certificate, which ten project sites share, was in a state GitHub
  cannot renew from, 29 days before it expires.
- **The certificate a Pages site really serves.** GitHub's state is its own
  certificate's, and a domain behind a proxy is served the proxy's: the
  `bad_authz` above is the account site's domain behind Cloudflare. So the
  inventory family shakes hands with each site's host, once a pass per host,
  with no request after it and no token, straight or through the proxy
  `HTTPS_PROXY` names as the API's requests go (a CONNECT of an HTTP or HTTPS
  proxy, a SOCKS5 CONNECT of a SOCKS5 one; a proxy that cannot be reached is
  written as `proxy unreachable`, not as every host failing), and writes on
  `gh_pages` what the host served: `served_valid` (verified for the host
  against the system's roots), `served_error`, `served_issuer`,
  `served_issuer_cn`, `served_domains`, `served_days_left` and
  `served_by_github`. A host that does
  not answer is written so and fails nothing. Pages sites puts every fault
  first, under a Status that flags one only when what visitors get is refused,
  has fewer than 14 days left, or is GitHub's own certificate in a state GitHub
  no longer renews from (renewal failing), so a `bad_authz` behind a proxy reads
  valid and the same state on a site GitHub serves does not. A table a build
  without these columns made answers its rows as not read until the next pass
  writes them. Measured on 2026-12-15: the twelve sites were two hosts, both
  served Google Trust Services' WE1, valid with 63 and 68 days left, while
  GitHub named its own with 28 (`bad_authz`) and 35 (`approved`).
- **How long a deployment waited for approval, for a runner and to run.**
  `gh_deployment` reads each deployment's oldest statuses and writes
  `seconds_waiting` (held by the environment's rules), `seconds_queued` (for
  a runner) and `seconds_running`, and `seconds_to_status` from the status
  that concluded it rather than from the last, so a deployment first read
  after a newer one superseded it gets one where GitHub still serves its
  statuses. Of the 3,386 successful deployments here on 2026-12-14, 1,428 had
  none; the first pass after the upgrade walks each repository's whole list
  once and gave one to 127 of them. The other 1,301 are superseded and older
  than about 90 days, and GitHub serves such a deployment with its INACTIVE
  status alone, so they keep none: after that pass production held 3,405
  successful deployments, 2,104 with a time to status. The chain gave the
  stored value for every deployment it could be checked against.
  "Deployments by environment" shows the median wait and queue.
- **What GitHub stopped keeping, said where it shows.** Since 2026-10-01
  GitHub deletes workflow runs at the repository's retention, so the run
  listing's total is the runs it still holds, not every run ever (one
  repository here went from 4,527 to 743 in two weeks): the panel says so in
  its title. Since about 2026-09-24 it no longer lists expired artifacts, so
  `gh_artifact.live` was true on every row and is no longer written; whether
  an artifact is still held is its date and `retention_days`. github.com's
  event feed no longer carries a push's commits, so `gh_event.commits` is
  written only where GitHub Enterprise Server sends them.
- **Actions policies.** A repository's Actions policy (which events and
  actors may start which workflows) is a ruleset GitHub keeps apart and the
  ruleset listing refuses: it is written as `gh_ruleset` of target `actions`,
  with its rules in `gh_ruleset_rule`, by the `rulesets` family, one
  conditional request per repository a day. GitHub keeps no history of them.
- **An issue's status.** `gh_issue` carries the issue's status and its
  category (`Done` and `completed`, `In progress` and `started`, and so on),
  always written: `none` when the issue has none, `unavailable` on a server
  whose schema has no issue statuses, where the query is asked again at once
  without the field. GitHub records no history of a status, so the row holds
  the status as of its last read.
- **Every git tag, dated.** `gh_repo_total.tags` counted them; `gh_tag` dates
  each tag of a repository that is not a fork, an annotated one when it was
  tagged and a lightweight one at its commit's date, the nearest GitHub
  serves, with the commit it points at. A tag without a release now has a
  date: here `v2`, the Action's moving major tag, and `v2.6.2`. A tag moved is
  a new row where it was set again, and the old row stays as where it was.
  The tags ride on the query that reads branches, at no extra point.
- **Who else contributes.** `gh_contributor` is each repository's
  contributors list as GitHub counts it, commits on the default branch per
  account over the repository's whole life, as a daily snapshot, with bots
  flagged, and the Code section lists the people other than the account who
  contributed most: 32 in 21 repositories here.
- **The forks curve counts the forks GitHub counts.** It counted every fork
  row ever written, so it sat above GitHub's own count wherever a fork had
  been deleted or belonged to an account GitHub hides: 22 too many over six
  repositories here, phonometry 34 against 25. `gh_fork` gains `listed`
  (false once a whole read of the list no longer holds the fork) and `hidden`
  (listed by REST but not by GraphQL, which GitHub's count follows, as nine
  spam accounts created in one quarter of an hour are), and `forks` is 1 only
  for a fork that is both. The rows stay, as history. A fork deleted before
  the upgrade is in no read to compare with, so it keeps 1 and no `listed`:
  the SQL panels leave it out and Graphite still counts it, as `-migrate`
  notes (`2.12.0/gh_fork/forks`). Not proven: a repository past five hundred
  forks, where no deletion is seen.
- **A renamed account no longer doubles a row.** GitHub frees a renamed
  login without a redirect and gives it to the next account that asks, and
  fourteen measurements tagged rows about other people with their login, so
  a pass that read an item again after its author, stargazer, reviewer or
  actor renamed the account wrote it a second time beside the first: here
  six accounts, four stars, three forks and an issue, and one of the old
  logins now names somebody else. The login is a field in every one of them
  (`stargazer`, `forked_by`, `author_login`, `reviewer_login`,
  `actor_login`, `mentioned_login`, `requested_reviewer_login`,
  `review_requester_login`, `party`), with the account's GitHub id beside it,
  except on workflow runs and repository activity, whose rows carry the login
  alone, and items are told apart by what GitHub
  names them by: their number or id, a review's own instant inside its
  second, and for stars, forks, issue events and sponsorships, which stored
  rows give no id, one row per second that counts them and names every login
  of the second. The same `-migrate -yes` rewrites the stored rows in place
  (fourteen reshapes and a move of the reviews, the `2.12.0/...` entries),
  keeping every item and every login; a doubled star or fork counts two until
  it is read again. Graphite and InfluxDB 2, which cannot rewrite, keep the
  old shape, and the Prometheus labels keep their names (`reviewer`,
  `actor`). Your own account is known by its id too: a renamed
  `targets.user` is followed with a warning to update it, `-migrate` removes
  the rows both logins hold, and a configured login GitHub has given to
  another account refuses to start. The first pass after the upgrade asks the
  stargazer, fork and issue event listings once without the condition the
  cache would send. Not proven: a repository whose stars arrive several a
  second, and an organization's rename, met only in the fake.
- **What GitHub keeps, corrected.** `stats/code_frequency` and
  `stats/contributors` now answer, once GitHub has computed them, where up to
  September 2026 they answered 202 for good; they are still not called, since
  `gh_commit` holds what they would give, per commit. A branch row of a day
  means a read of that day listed it. Closed Dependabot alerts leave the API
  two years after closing, since 2026-09-25, and alerts are paused on
  repositories with no push in a year: the documentation says what each does
  to the stored rows.
- **An accepted answer taken back is written as no answer.** The account's
  comments are read again from the newest hundred, and its accepted answers
  from GitHub's list of them, so a comment whose acceptance was taken back
  once it had left the newest hundred was read by neither and kept `answers`
  1 for good. The state file now keeps the ids of the accepted answers the
  last whole read of that list named (`accepted_answers`), and each one the
  next whole read no longer names is asked for by id, 25 to a GraphQL point:
  a comment that is no longer the answer is written again at its own instant
  with `answers` 0, and one GitHub no longer serves, deleted or out of the
  token's sight, is left as it was. A read cut short by its page bound, a
  timeout or an error asks nothing, and the mark moves only once every sink
  took the rows. Checked on 2026-12-14: the 30 accepted answers GitHub lists
  are the 30 stored with `answers` above 0, so nothing here is wrong today.
  Not proven: an acceptance taken back on GitHub, met only in the fake.
- **An aliased query GitHub answers with `RESOURCE_LIMITS_EXCEEDED` is asked
  again in halves.** GitHub answers such a query with HTTP 200, an error per
  node past its limit and those nodes' fields null, and up to 2.11.0 that
  failed the whole family. Measured on 2026-12-14: five repositories with a
  hundred deployments and their statuses answered so in two tries of three,
  three repositories in 5.3 seconds every time. An aliased batch now halves
  on it as it does on GitHub's timeout, down to one repository, and the error
  GitHub sends with no data is a typed value whose text is the same as
  before. Not proven: a limit met by a batch of one, which stays a failure.
- **A migration can now rewrite rows in place.** A fifth kind of registry
  entry, a reshape, turns tags into fields by rewriting each stored row where
  it is, the old tag kept as a field and two rows the new identity makes one
  folded into one, without reading anything from GitHub: InfluxDB 3 through
  the rewrite engine and a spool of its own, PostgreSQL in one transaction
  after a copy, Elasticsearch with create before delete, the SQL file and
  Telegraf with one guarded block. Like a move and a prune it is applied only
  by `-migrate -yes`, and until then each store keeps receiving the shape it
  holds, so a 2.12.0 binary that runs before the migration doubles nothing.
  Graphite and InfluxDB 2, which cannot rewrite a row, keep the old shape for
  good.
- **A panel over a table no row has made yet answers nothing, not an error.**
  InfluxDB 3 and PostgreSQL refuse a whole query that names a table they do
  not have, and a table exists there once its first row is written, so after
  the upgrade every panel of a measurement 2.12.0 adds (Tags, Outside
  contributors, Pages sites and the rest) was red until its family first ran,
  up to about three hours in production, and for good where the configuration
  leaves the family off. Every start of the service, a `-once` and a backfill
  now creates, through the same sinks, each table the store lacks, with its
  tags and its fields typed as its rows will be (`internal/sink/tables.json`,
  held to a sweep of the fake GitHub). A table that exists is never touched,
  `-migrate -yes` creates none, and a store that refuses is warned of and
  written to as before. Not done: the SQL file and Telegraf, whose stores
  this cannot ask.
- **Tables fit their panels, and no heading is cut.** Measured on the
  2.12.0 review at 1,600 pixels, where a full-width table has 1,526: Tags and
  Outside contributors fixed every column's width and drew 615 and 440 pixels,
  with Repository cut at 110; "Organizations: policy" asked for 1,570 pixels
  of fixed columns and pushed Security default off the edge; Discussions and
  Discussion answers cut their headings ("ments each", "pvotes", "pted
  answers"), as they did before 2.12.0, and so did other tables ("Numbei",
  "elete on merge", "Community prof"). A column given a width is now never
  narrower than its heading, measured in Grafana's own font with the arrow of
  the column a table is sorted by. Every table of every store leaves a column
  to take what the others leave: where the widths of the SQL stores leave none
  in a store that draws fewer columns, the widest is freed, which gives
  Prometheus' "Organizations: policy" its Organization column back and
  Prometheus' and Elasticsearch's "Gists", which fixed 634 pixels in 556,
  their Gist column. No table of the SQL stores is wider than its panel,
  which seven rows get by sharing their width otherwise ("Largest merged pull
  requests", "Discussions", "Discussion answers", "Commits by author" and
  "Force pushes", "Community profile", "Time to resolve an alert",
  "Deployments by environment") and four by a narrower column ("Open the
  longest", "Packages", "Deployments by environment", "Organizations:
  budgets"). "Open the longest" fits with Title and Labels at their minimum,
  so a long title is still cut there. In "Organizations: policy" Fork
  approval takes the rest, the approval column reads "Approves PRs", and the
  log retention reads in days, "90 days" where it read "12.9 weeks".
- **Built with Go 1.27.5**, which fixes GO-2026-7038, GO-2026-7049,
  GO-2026-7051 and GO-2026-7052 in the standard library that govulncheck
  reported in Go 1.27.4.
- Dependencies are at their latest releases: golang.org/x/sys 0.51.0, x/term
  0.49.0 and x/text 0.45.0, govulncheck 1.11.0, golangci-lint 2.16.0,
  GoReleaser 2.20.6 (GHSA-9r5f-rcwj-xjr9, GHSA-79fr-fm79-p6hc and
  GHSA-5gw7-cgm7-rvfg, three ways a secret reached the release job's log),
  CodeQL's action 4.39.7 (GHSA-r4rr-x8p7-qv2x), Node 26.15.0, pnpm 12.29.0,
  the site's packages, the build image on Alpine 3.25, and the containerised
  suite's Elasticsearch 9.6.0, Prometheus 3.17.0, OpenTelemetry collector
  0.167.0 and Grafana 13.4.0, which the compose files the Docker page offers
  now name. TypeScript stays at 6: `astro check` refuses 7.0 by name, and
  typescript-eslint parses no `.astro` file with it. An override moves the
  site's css-what to 8.1.0 for its three advisories of 2026-12-10;
  `pnpm audit` keeps one moderate advisory, on the glob 7 under pa11y-ci,
  which no 7.x fixes. None of the advisories named was in the binary. YAML
  is read through go.yaml.in/yaml/v3 3.0.6 in place of gopkg.in/yaml.v3,
  whose repository is archived and which the YAML organization continues
  under the new path with the same API.
- No family's cadence changed; eleven families' descriptions of what a pass
  costs did, `outbound` among them.

## 2.11.0 - 2026-12-10

- **Upgrading: stop the service, run `-migrate` and then `-migrate -yes`, and
  start it again; nothing in 2.11.0 rewrites a store on its own.** What
  changes what is written (a run waiting for approval held, a repository known
  by its id, `repo_id` on five account-wide measurements, `jobless` on a
  workflow run) takes effect at the
  first start and needs nothing done, but for the runs an earlier release
  stored that ran nothing, which only a backfill of `actions` reads again
  (below). What changes rows already stored, the
  prune of superseded runs and the rows a renamed repository left under both
  names, both below, is applied only by `-migrate -yes`: never by a start,
  under any `migrate` setting, nor by the Action's ordinary runs. The Action
  applies them in `mode: migrate`, which runs `-migrate -yes`, and should run
  it with its state file restored from a cache and not be cancelled: InfluxDB 3
  writes back each table it sets aside from a file beside the state file,
  which a cancelled job takes with its runner. Every start says what is owed,
  once per migration and once per rename and store, with the command that
  plans it and the one that applies it; it asks no store more than a
  bounded question (the prune's candidate rows, or Elasticsearch's runs with a
  row waiting for approval, and each store's last thirty days of ids under two
  names) and GitHub nothing. Stop the service first: `-migrate -yes` holds the
  state file's lock, and InfluxDB 3 sets each table it rewrites aside while it
  writes it back, keeping the copy 72 hours. Neither the prune nor a rename
  changes what any sink writes, so a store that does not answer holds nothing
  back. The [upgrading
  page](https://jmrp.io/docs/ghchronicle/install/upgrading/#to-2110) says what
  each store does, what it costs and what the plan prints.
- **A workflow run waiting for approval is written once it concludes, not
  while it waits.** A fork's pull request run is listed completed with the
  conclusion `action_required` until somebody approves it, which starts a new
  attempt, or the pull request is closed, which concludes the same attempt
  `failure` at the close, or it waits 30 days and GitHub expires it as
  `failure`. Each was written at the waiting state and again at
  its end, `conclusion` being a tag: 42 runs in production held both on
  2026-12-08, and "Workflows that keep failing" counted the waiting row as a
  failure. Such a run is now held in the state file, `held_runs`, keyed by its
  repository's id so a rename does not orphan it, and asked about by id each
  pass, conditionally (on 2026-12-09 each of the four held runs answered 200
  with an ETag and two repeats with that `If-None-Match` 304, and the listing
  `status=action_required` the same twice: `X-Ratelimit-Used` stayed put
  across all twelve 304s and rose by one for each 200), until it concludes, is
  deleted (a 404 or 410: no row, it ran nothing), or is 35 days old, when it is
  asked one last time and let go: a run that still waits then has run nothing
  and gets no row. A run closed without approval, or expired, is written as
  the `failure` GitHub reports at the close or the expiry, with `jobless`
  true and no duration (below), and an approved one as its new attempt with
  its jobs. Once a
  day per repository the listing `status=action_required` holds what no page
  showed, which also re-seeds the held set after an upgrade, a stop or a
  backfill. A hold is kept at once; a release only once every sink took the
  run's row and its jobs, and no day overrides that, since the 35 days end
  every hold. A held run never leaves the actions pass unmarked, and a
  backfill holds too. `conclusion` and `actor` stay tags: nothing else changes
  inside an attempt (0 actor changes in 80,063 rows). The Action's state file
  is new at every run unless cached, so a run closed without approval between
  two runs of the Action, once behind the pages one reads, gets no row, where
  2.10.0 kept its waiting row. The rows already stored are the prune
  `2.11.0/gh_workflow_run/superseded` below. GitHub expires a run that waited
  30 days, as documented: of microsoft/vscode's fork pull request runs created
  from 2026-11-08 to midday 2026-11-09, 87 had turned `failure` 30 days and
  8 s to 5 min 17 s after they were created. Each was attempt 1, with no job
  and no check run, and the 6 created 40 minutes later still waited
  (2026-12-09). Not every waiting run ends that way, nor does GitHub cancel one
  at 35 days. A run whose pull request was pushed to again stays waiting while
  the new head's runs expire: 11 runs of two open vscode pull requests had
  waited 93 and 99 days, and 22 of five pull requests of pytorch/pytorch and
  vercel/next.js waited back to 2026-07-16, two of those pull requests closed.
  Runs started by Copilot waited back to 2026-03-08. Such a run is held its 35
  days and let go without a row. The four runs held in production are of their
  pull request's current head and should fail at about 13:15 UTC on
  2027-01-03.
- **A run nobody approved is neither a success nor a failure, and lasts no
  time.** GitHub concludes it `failure`, at the expiry or at the close, having
  run nothing, and nothing else in its answers says so: on 2026-12-09
  microsoft/vscode run 42569215048, expired 30 days and 8 s after it was
  created, answered attempt 1, a job listing of `total_count` 0, a check suite
  of no check run and a timing of 2,592,008,000 ms, so it was a failure lasting
  30 days, in "Workflows that keep failing", below every success rate and in
  every mean of a run's duration. Every run's row now carries `jobless`, a
  field, true when the run concluded `failure` and the job listing every pass
  already asks named no job of its attempt, false otherwise; on every row, so
  that the column the panels name exists from the first pass on, which writes
  the newest runs of every repository. A failure's row is written only once
  its listing has answered, now or in a pass the cache file remembers, which
  keeps that answer beside the runs whose jobs were written: a failure is
  listed past the twenty runs a repository a sweep lists the jobs of, which an
  expired run, created 30 days before, is always behind on the first sweep and
  on every run of the Action, and by a backfill told not to read jobs, which
  writes none of them (one request a failure: 894 of production's 18,046 runs
  of the 30 days to 2026-12-09); a failure whose listing fails, like a run
  whose end is not known, is held in the state file's `held_runs` and asked
  about on its own once the pages no longer show it, until a pass writes it,
  since the next pass reads only back to its window and a busy repository's
  failure leaves it within the hour, and one held past the 35 days a run can
  last is let go only once written; and a failed run a cache
  file of an earlier release remembers is listed once more. Written before its
  listing answered, it was counted as a failure by the exporter for good, kept
  the whole wait as its duration in the stores that merge a later row's
  fields, and became a failure again in Elasticsearch, which replaces a
  document whole. A `failure` with `jobless` true carries no
  `duration_seconds`, and every dashboard counts it beside the runs that
  decided nothing: the success rate leaves it out, "Undecided runs" counts it,
  "Workflows that keep failing", "Time on unsuccessful runs" and "Commits
  behind a red branch" leave it out, "Runs by outcome over time" draws it as
  its own series, `ran no job`, in all five stores (the exporter labels its
  runs `jobless="true"`, and no other), and "Run duration", "Run duration over
  time" and the Workflows table leave its duration out in InfluxDB and
  PostgreSQL, where one an earlier release wrote keeps the wait after a
  backfill rewrites it. A table only earlier releases wrote has no `jobless`
  column, and InfluxDB 3 and PostgreSQL refuse a whole query that names one:
  the containerised suite found "Runs in range" refused over such a store
  after `-migrate -yes`, which is production's state until the first actions
  pass, and for good in a store 2.11.0 no longer writes to. So those panels
  read the runs through a union by name in InfluxDB 3, which gives the column
  a NULL where the table has none and is planned away (DataFusion 52.5.0, the
  time filter still on the scan), and the column through `to_jsonb` of the row
  in PostgreSQL. A union by name needs InfluxDB 3 Core or Enterprise 3.4 or
  later: 3.0.3, 3.1.0, 3.2.0 and 3.3.0 refuse it at planning, "UNION ALL BY
  NAME not implemented", whatever the store holds, so on those servers the
  eight run targets that name `jobless` (the success rate, "Undecided runs"
  and "Run duration" tiles, "Runs by outcome over time", "Run duration over
  time", the two Workflows tables and "Commits behind a red branch"), which
  answered there before, are refused; 3.4.0, 3.8.3 and 3.12.3 answer them
  (measured 2026-12-09). 3.4 is the floor of the whole dashboard (below).
  Graphite's Workflows table
  counts the runs that carry a duration, which a run 2.11.0 wrote that ran no
  job does not; one an earlier release wrote keeps the wait there after a
  backfill rewrites it, and is counted, as the panel says. The job listing cannot tell
  a run nobody approved from one GitHub could not start: production's store
  held 155 failed runs with no job row on 2026-12-09, of which 54 listed no job
  on GitHub, 23 the fork pull requests of jmrplens/gitlab-mcp-server closed
  without approval and 31 a burst GitHub failed in 50 to 62 s on 2026-11-09,
  on push, schedule, workflow_dispatch and Dependabot, whose check suites
  answer as the expired run's does. Those ran nothing either and count the
  same; a `startup_failure` keeps its meaning, a workflow file GitHub could not
  read. A row written before 2.11.0 has no `jobless` and is the failure GitHub
  reported until it is read again, which an ordinary pass, reading its two
  hours, does not do: a backfill of `actions` with `backfill.jobs: false` over
  the range the store holds lists the job listing of each failure alone, and
  production's 54 such runs, from 2026-10-16 to 2026-11-09, take a `since` of
  60 days, where the whole store, back to 2025-10-30, holds 5,960 failures. Rewritten, such a
  row keeps its old duration in Graphite, which no panel there can leave out.
  Loki takes no line older than its stream looks back, so a backfill sends it
  none of those runs; a run its reach does hold, which the first pass after
  the upgrade reads again, is sent the line it was sent before, since Loki's
  line leaves `jobless` out while it is false and keeps a line of another text
  at the same instant beside the old one, and only a failure that ran nothing
  gains its line, "without running a job", beside the old one.
- **A renamed or transferred repository is read on under its new name
  without reading its history whole again.** The state file now keeps each
  repository's GitHub id (`repo_ids`) at every discovery, archived ones set
  aside included, and a listing that answers a known id under a new name
  carries every mark kept by name to it (`first_saw`, `history_read`,
  `last_head`, `commit_head`, the day's reads of `last_full`, `open_alerts`,
  the backfill checkpoint's entries and a late SBOM report), keeping one the
  new name already has, records the rename in `renames`, and warns: the
  stargazer list and star history are not walked whole again, the month of
  commits and issues is not written again, and the dependency diff and the
  open Dependabot alerts carry on. A name another id held has its marks
  forgotten, and a swap of two names keeps each repository's own. Before,
  jmrplens/cxxward, renamed jmrplens/safekeel on 2026-12-06, was read as a new
  repository. A name in `targets.repos` that GitHub now serves under another,
  through the 301 to `/repositories/{id}`, is collected once under GitHub's
  name, with a warning to update the configuration, and its marks are carried
  from the configured name; it was collected under the configured name, and a
  second time under the new one when the account also owned it. Such a
  repository is left out of the searches for work elsewhere under both names,
  since search does not follow a rename (`repo:jmrplens/cxxward` answered 422
  on 2026-12-08). An `exclude` entry naming a former name still excludes the
  repository, and only it, with a warning naming both names. A test walks the
  state file by reflection and fails on any map keyed by repository name that
  a rename does not carry and no reason leaves behind. The cache file is
  untouched: an answer kept under the old name's URL misses once.
- **Stars given, outbound work, discussion comments and inbox threads carry
  the repository's id.** The field `repo_id` on `gh_star_given`,
  `gh_external_contribution`, `gh_upstream_repo`, `gh_discussion_comment`
  (from both families that write it) and `gh_notification`, GraphQL's
  `databaseId` or REST's `repository.id`, lets a store tell one repository
  from another across a rename or a transfer, which GitHub allows any
  repository at any time: MadsLorentzen/ai-job-search, starred, is now
  ai-job-search-dev/ai-job-search, and was one star stored under two names. It
  is a field, written where GitHub answers one, so no row changes identity and
  no migration is owed; rows written before 2.11.0 lack it, and `-migrate`
  asks GitHub about their names instead. Graphite writes no path for it on
  these five and keeps the one `gh_repo` has always had.
- **`-migrate -yes` removes the run rows a later row of the same run
  replaces.** A fourth kind of migration, a prune, removes rows this release
  no longer writes, and only where the store holds the row that replaces each:
  `2.11.0/gh_workflow_run/superseded` names 44 of the 135 rows of 90 runs in
  production, 23 rows waiting for approval of runs GitHub then concluded in
  place, 19 waiting rows of runs approved into a new attempt, and the two runs
  of jmrplens/pe-mcp-intraweb stored again where GitHub moved their
  `updated_at` months later, with durations of 15,568,722 s and 13,870,782 s,
  which 2.10.0 left to be removed by hand. Rows of one second are never
  compared, a run with two final conclusions in one attempt is left whole and
  named whatever the store's status, and the 46 rows waiting with nothing
  after them stay: 42 are the only record of runs GitHub has deleted, and the
  others become removable once their run ends and this release writes the end,
  which is why `-migrate` asks again in a store the prune was applied to. The
  plan counts each part and shows up to five rows of each beside the row that
  replaces it. Like a move, a prune is never applied by a start, under any
  `migrate` setting, nor by the Action's ordinary runs, only by
  `-migrate -yes`, which the Action runs in `mode: migrate`. InfluxDB 3 writes
  every other row to a file beside the state file, sets the table aside (the
  server keeps the copy 72 hours) and writes it back. A `-migrate -yes`
  stopped after a table was set aside, for a prune or a rename, leaves it to
  the next one, which writes every such table back first whether or not
  anything pending still names it, and every start warns of it; until then
  the prune, the renames, the move and any other change of that table are
  kept pending or undecided rather than read from the short table as done;
  PostgreSQL deletes in one transaction after a copy; Elasticsearch after a
  clone, by the `_id` each document was read with; the SQL file gets one `DO`
  block and Telegraf the statement; InfluxDB 2 and Graphite keep the rows, and
  the plan says so. Measured read-only against production on 2026-12-09: the
  candidate read took 0.42 to 0.48 s on InfluxDB 3 (0.6 s the day before) and
  the rule named the same 44 rows as the day before.
- **`-migrate -yes` removes the rows a renamed repository left under both
  names.** A repository renamed or transferred keeps its id, but every row is
  keyed by its name, so a store that read it before and after the rename holds
  each item read again twice, once under each name at one instant, and the
  panels that add up every repository count those rows twice. `-migrate` now
  finds each rename in three places: the state file, each store holding one id
  under two names, and GitHub, which it asks with `followRenames` about every
  old name and every name the account-wide measurements hold of a repository
  the configuration does not collect, somebody else's or one of the account's
  own that the filter sets aside. Where a store's newest rows under both names
  tie, as a star read again does, GitHub decides which name is the new one.
  Before anything is removed it asks GitHub again whether the old name still
  leads to the same id; a name another repository holds since is refused, and
  a rename that only changed the letter case counts as one. It then removes only the
  old name's rows whose instant and every other tag the new name also holds,
  in the same pass over each table as a prune, and the plan counts what stays.
  Every other row of the old name stays, since it is history GitHub may no
  longer serve. A row that carries another repository's id is never removed,
  nor is a folded row that counts more than the new one. In a store that owes
  a refill which writes a copy of the old rows back, the old name's rows among
  them, or where a change pending in the same plan leaves one, the rename is
  pending even when nothing is held twice yet, the rows are removed after the
  refill, the tables it wrote read as well, and while that refill is still
  owed, or the change is not applied, the rename waits for the `-migrate -yes`
  that pays it. Graphite and InfluxDB 2 are noted. The SQL file
  and Telegraf's operator get one guarded block per measurement with a
  `full_name` tag their record does not say the rename was settled in, which
  does nothing where the table is missing and reads a
  tag column the table lacks as empty on both rows, as the stores that are
  asked compare a tag a row lacks. Measured against production on 2026-12-09:
  jmrplens/cxxward, renamed jmrplens/safekeel, holds 1,262 rows under both
  names in ten measurements (499 artifacts, 294 commits, 159 runs), and 59,717
  other rows stay under the old name; two transferred repositories hold a star
  and a discussion comment twice. Finding and checking the renames costs 30
  GraphQL points in 16.7 s, and the whole plan about 45 s. A start never
  removes them and asks GitHub nothing; it reads the last thirty days of each
  store and warns. A rename is looked for in every measurement a collector
  writes with a `full_name` tag, 85, and each store's record names the ones it
  was settled in, `renamed_in`. The build that first applied the removal to
  production, on 2026-12-09, looked in 81: it read the list from
  `identity.json`, made from a sweep of the suites' own account, which writes
  no `gh_repo_created`, `gh_contribution_day_repo`, `gh_repo_archived` or
  `gh_issue_event`. It removed the renames' 1,264 rows, with the prune, in
  the three minutes and twenty seconds from the service stopped at 11:16:45
  UTC to the removal recorded at 11:20:05, the plan included and the twelve
  tables set aside between 11:18:26 and 11:19:48, and recorded all three
  removed while 9 rows of jmrplens/cxxward stayed under both names, 8 commit
  days and the day it was created, and nothing would have looked again. The
  sweep now adds what that account lacks, a test fails when a collector writes
  a measurement the file does not hold, and another holds the dashboards' tag
  table to it. A record that does not name those four, as none of that
  build's do, is not settled in them: a start warns of it naming them,
  `-migrate` counts every measurement in a store it can ask whatever the
  record says, which in production finds those 9 rows and nothing else, and
  the SQL file and Telegraf, whose earlier blocks replay with the file, are
  handed a block for each of the four their record does not name. Once
  `-migrate -yes` has removed what it found of a rename its plan lists, or
  found nothing of it, the record names all 85 and a start no longer asks. A
  measurement a later release adds reopens no rename already removed, since
  its rows carry the name GitHub answers with when they are read. Production's
  two other renames are not listed again, as no store holds a row under their
  old names any more and the state file never recorded them, so their records
  stay as that build left them, which nothing reads unless one is found again.
  A copy a removal sets aside is found by asking the store, as a migration's
  is, where the state file does not name it.
- **`-migrate` asks GitHub about every repository an account-wide measurement
  names, not only stars, outbound work, discussion comments and the inbox.**
  The list of measurements whose names of repositories the configuration does
  not collect are looked up with `followRenames` was typed by hand and held 5
  of the 20 an account-wide family names a repository in, so a rename of a
  repository named only by a contribution day, an event of the feed, a line of
  the billing report, a package, a pinned item or the account's own
  repositories the filter sets aside was never found. It now holds all 20, and
  a test fails the day a collector writes a measurement that names a
  repository and the list lacks it. A row about no repository, which the
  billing report writes with the empty tag's sentinel in `full_name`, and a
  pinned gist, whose `full_name` is the login and the gist's hash, are no
  longer listed as repositories that lead nowhere. Measured in production on
  2026-12-09, with `-migrate` and no `-yes`: no rename but `jmrplens/cxxward`
  again, 21 names that lead nowhere where there were 4 (10 deleted
  repositories the billing report still names, 2 temporary private forks of
  security advisories, 5 other repositories deleted since), and the plan took
  59 seconds where it took 36. Production pins no gist, so leaving one out is
  held by the tests alone, on the fake and against each store of the
  containerised suite.
- **Every copy a store holds is listed by `-migrate` and purged by its day.**
  A copy a migration, a prune or the removal of a renamed repository's
  doubles set aside in PostgreSQL or Elasticsearch, found by a start on a new
  state file or by `-migrate -yes` before its 24 hours were over, was never
  recorded, so the service's purges between sweeps, which ask the stores
  nothing, left it for good. It is now recorded as found (`found` in the
  store's record) and purged once its day is over, and no refill ever reads
  from it, since a rename's or a prune's copy holds rows a carry must not write
  back. `-migrate` now asks PostgreSQL, Elasticsearch and InfluxDB 3 for every
  copy they hold of any measurement a copy can be of, InfluxDB 3's with the
  time its system table says the server purges it, and lists the ones the
  state file does not name, with what purges each. A store that did not answer
  when a start on a new state file asked which copies it holds was never asked
  again, although the log said it would be; the state file now records that it
  did not answer (`unlisted`), and every purge asks it again, between sweeps
  too, until it does. Production's state file names all 18 copies its
  InfluxDB 3 holds, each with the migration or rename that made it, on
  2026-12-09.
- **A rename's redirect has no end but the old name's reuse, and `-migrate`
  reads a batch of names whole around one that leads nowhere.** GitHub's
  documentation gives the redirect no lifetime and names reuse as what ends
  it: "If you create a new repository under your account in the future, do
  not reuse the original name of the renamed repository. If you do, redirects
  to the renamed repository will no longer work." On 2026-12-09 REST answered
  301 to `/repositories/{id}`, and `followRenames` the new name with the same
  id, for twitter/bootstrap (twbs/bootstrap since 2013), 6to5/6to5
  (babel/babel since 2015) and Homebrew/homebrew (Homebrew/legacy-homebrew
  since 2016), and for seven other old names; ry/deno, whose name was taken
  again, answers another repository's id, which is what makes `-migrate`
  refuse a rename. In production the five measurements that carry `repo_id`
  hold 271 repository names, `gh_notification` 136 of them, and of those
  `-migrate` asked GitHub about the 223 it does not collect: 29 queries of a
  point each in 22 s, since a batch of 25 holding a name GitHub serves nowhere
  was asked again in halves down to that name, two such names in one batch
  costing 13. Four of the 223 lead nowhere and none is a rename. GitHub's
  answer to such a batch already holds every other name, with `null` and a
  `NOT_FOUND` whose path is the alias for the one it does not serve, and the
  client threw that data away with the first error; `FollowNames` now reads
  both (`ghapi.GraphQLPartial`), so those 223 names are 9 queries, one a
  batch, and only an error that names no alias halves a batch. The whole
  `-migrate` plan against production, which asks about the names of all 20
  account-wide measurements, took 27 s with it on 2026-12-09 where it took 59
  s without, and named the same 21 names leading nowhere and the same rename.
- **Dashboards: every advisory whatever the range, alerts by when they were
  resolved, no "(none)" bar, and a run that waited for approval is no
  failure.** The three advisory tables read their whole history, as their
  descriptions promised: GHSA-fq4c-jvch-7jr8, published on 2026-10-25, was in
  no thirty days on 2026-12-08. "Time to resolve an alert" and "Scanning
  alerts resolved" list the alerts resolved in the range, whenever raised,
  with a Resolved column: over thirty days, 33 against 26 and 113 against 108.
  Elasticsearch and Graphite still read the alerts raised in the range and say
  so. Languages starred leaves out the stars of a repository GitHub detects no
  language in, the fourth bar of production's 98 stars, in the four stores
  that draw it. A run stored while it waited for approval counts as undecided,
  as does one nobody approved (above), no longer as a failure in "Workflows that keep failing", its twins and
  "Commits behind a red branch", whose filter became a `CASE`: InfluxDB 3
  Enterprise 3.12.3 answers `NOT IN` (three values)
  `OR conclusion = 'cancelled'` with the canceled runs alone, and the table
  listed 66 commits over thirty days where the runs held 342. "Workflows that keep failing"
  names the workflow file, and Run duration over time, Stars over time, Stars
  by repository, the calendar, Forks, Rules bypassed and Container tags
  published say what they count. The Continuous integration and Security
  screenshots are retaken from the demonstration account on this release's
  dashboard.
- **Dashboards: a run that timed out or that GitHub could not start is a
  failure in the success rate, as GitHub shows it.** The success rate was the
  runs that succeeded over those that succeeded or concluded `failure`, so a
  `startup_failure`, a workflow file GitHub could not start, and a `timed_out`
  were in neither half: production's 350 startup failures of the thirty days
  to 2026-12-09, 307 of them one repository's labeler, read 94.3 % where with
  them it reads 92.1, with 1,160 failures decided against 810; over ninety
  days 92.9 against 92.1, 3,221 failures against 2,867 (no run timed out in
  either). The tile counts both now in all five stores. "Workflows that keep
  failing", "Time on unsuccessful runs" and "Commits behind a red branch"
  already counted them, and the tests of all three now say so with a startup
  failure and a timeout in their fixtures, as the containerised suite's fake
  now lists one of each for the five stores to agree on. `neutral` and
  `stale`, the two other conclusions GitHub documents for a run, which it
  fails nothing by, were in the same split, outside both halves of the rate
  while those panels counted them as failures: they are undecided now in
  every panel, beside the canceled and skipped runs, and production has never
  held either. A `startup_failure` lists no job and is never `jobless`,
  which only a `failure` is: none of production's 358 such rows carries it
  true, and the collector already wrote it false, as its test holds. "Runs by
  outcome over time" draws `startup_failure` in red beside `failure` and
  `timed_out`, where it took a color of the palette's. The Workflows table
  says in each store what its columns count and how it picks its rows: in the
  SQL stores and Prometheus the thirty files with the most runs, Runs every
  run in the range, Not successful every one that did not conclude success,
  the canceled, skipped, waiting and jobless ones included, which the success
  rate leaves out of both halves, so the two do not add up to each other, and
  Duration the median from start to end without the failures that ran no job,
  which in Prometheus, whose exporter keeps a mean per series, is the mean of
  the row's conclusions' means, each weighing the same; in Elasticsearch the thirty file names with the most runs across every
  repository, each split by repository, with a success rate over every run of
  the row; in Graphite Runs as the runs that carry a duration. The Events by type legend writes each share
  to one decimal: Grafana writes it with the field's decimals, none unless
  set, and production's `other` slice, 22 events of 7,329 over thirty days,
  read "other 0%" as though it were empty, where it is 0.3 %. A type of one
  event in several thousand, which Elasticsearch draws as a slice of its own,
  still reads 0.0 %, and the tooltip writes a count as 22.0.
- **Dashboards: the InfluxDB dashboard answers on InfluxDB 3 Core or
  Enterprise 3.4 and later, every panel of it.** 3.4.0 reads a bare `user` as
  SQL's `USER`, a function it does not have, and refused the three star panels
  that name a star's `user` ("Invalid function 'user'"), Recent stars,
  Languages starred and Recently starred, as it had since those panels named
  the column; 3.5.0 and later read it as the column. The query builder now
  quotes the column wherever a SQL panel names it bare, which the PostgreSQL
  translation already did, since PostgreSQL reserves the word too; nothing
  else of the five dashboards changes. Every InfluxDB target of the generated
  dashboard was asked of 3.4.0 over a database holding every table and column
  they read: those three were the only ones refused, and none is now
  (2026-12-09). The containerised suite runs 3.4.0 beside the store it loads
  and asks it every panel of the dashboard over what a sweep wrote there, then
  again over a database holding every table and column the panels read, from a
  sweep of every measurement and the few fields its fixtures leave out, since a
  panel over a table a sweep never wrote is refused before a column or a
  function of it is planned; and the run panels over a table with `jobless`
  and one without.
- **Dashboards: the advisory tables are as tall as the advisories they hold,
  and every GHSA id is whole.** "Advisories reported" was nine units tall and
  showed 6 of production's 14 advisories whole on 2026-12-09, the oldest,
  GHSA-fq4c-jvch-7jr8, under the scroll. Measured in Grafana 13.3.2, a table
  of H units shows (38H - 94) / 36 rows whole: that table is now 20 units, 18
  rows, for a list that was 7 at its first read on 2026-11-16 and 14 three
  weeks later. At that pace it scrolls again within weeks, which is accepted:
  no height holds a whole history for good. "Fixes sent for advisories" is 9
  units like "Security advisories", 6 rows each against 4 and 3. The GHSA
  column is 185 px wide: at 170 it left 157 px of text, and 6 of production's
  17 ids took 158 to 165 and lost their last letter. The Security screenshot
  is taken with fourteen reported advisories in the demonstration account, as
  production has.
- **Dashboards: the four lists of what to do next read the repositories'
  flags over the picker's seven days, and what every whole-history panel
  reads is measured.** "Open the longest", "Open issues the longest",
  "Workflows idle in the range" and "Stale branches" join `gh_repo` for its
  `fork` and `archived` tags, and read it over thirty years, which was one
  parquet file of 59 rows when it was measured on 2026-09-17. `gh_repo` is
  written at every sweep: on 2026-12-09 production held 89,599 rows in 1,954
  ten minute partitions, twenty-four more a day, which InfluxDB 3 Core files
  one each, past its
  default `--query-file-limit` of 432 at eighteen days and at its 40,000 in
  about four years, when the four lists would have failed whole. They read the
  picker's seven days now, which hold a row of every repository the lists can
  show, since each filters on the picker. The fourteen panels that read their
  measurement whole read thirteen tables holding 961 ten minute partitions,
  the floor of the files Core would open, the most `gh_policy_file`'s 249; the
  three advisory tables this release reads whole hold 36, and the two alert
  tables 183 and 87, which "Oldest open alerts" already read whole. Production
  runs InfluxDB 3 Enterprise, which keeps files per day across tables and
  lists none in `system.parquet_files`, so the partitions were counted from the
  rows, and each of those panels answered there in 0.40 to 0.57 s.
- **InfluxDB 3's move became one rewrite that a prune shares, and each store
  that keeps rows has a Pruner.** Every kept row of a table is spooled beside
  the state file, `<state>-rewrite-<measurement>.lp.gz` for a prune and the
  move's own file for a move, so a spool 2.10.0 left is resumed as it was; the
  table is set aside once, written back and checked day by day, and the rows
  removed are asked for again. Every reason one `-migrate -yes` has to remove
  rows of a measurement in a store is one pass, after any move of the table,
  and a table holding none of the rows named is never spooled. A resumed
  rewrite records applied exactly the steps its spool names, and a prune killed
  before its delete reached the server applies nothing. PostgreSQL copies the
  table and deletes each row by its instant and every key column with
  `IS NOT DISTINCT FROM`, so a tag column holding NULL is matched; Elasticsearch
  clones the index and deletes by the `_id` each document was read with, never
  one computed again. Every store refuses an identity that names two rows
  before it changes anything. The rewrite keeps one line per identity, taken
  from each row's measurement, tags and time and never cut out of its line:
  the first production run of this release cut the line at its first space,
  which a tag value holds escaped, so every billing row of one repository and
  day whose SKU began "Actions" read as one, and 2,430 rows of
  `gh_billing_usage` and 19 of `gh_commit` whose author's name has a space
  were not written back. They were written back from the copy InfluxDB had set
  aside, and every table then held its copy less exactly the rows named. The
  day-by-day check compared the table with the spool, which had already lost
  them, so it is now held by a test of rows that differ after a space. The
  SQL file's block is held by a tokenizer that
  refuses any statement naming a table but the one measurement. InfluxDB 3
  Enterprise's own row deletes are not used: they are asynchronous, keep no
  copy, and Core lacks them. The containerised suite applies the prune and a
  rename with `-migrate -yes` in InfluxDB 3.12.3 Core, PostgreSQL 19.0 and
  Elasticsearch 9.5.7 and in the SQL file replayed into PostgreSQL, holds every
  store to its seed less exactly the rows named, row by row and value by
  value, and draws "Runs in range" and "Usage by repository" alike in each of
  them after it, Graphite unchanged; its last run on this release, 80 tests
  in 545 s, passed. An earlier one found that last test asking InfluxDB 3 for
  a table its fixture never made, and another "Runs in range" refused for a
  `jobless` column the store did not hold yet (above).
- **Each failed job's log is read once, and its lines keep their order.** The
  `joblogs` window is two cadences wide on purpose, so a failure of the last
  cadence is in the next pass too, and nothing recorded which logs a pass had
  read, so each was fetched again: a charged request with no ETag, then a
  download of the whole log. The production proxy saw 2,345 fetches of 1,152
  jobs between 2026-11-22 and 2026-12-09, 943 of them fetched twice and 125
  three times, in every release since the first. A pass now skips the jobs
  whose log every sink took, kept in the cache file as `Logged`, so a restart
  and a `-once` on a schedule skip them too; a ledger the configuration keeps
  that reads empty, a store added since the file was written, a sink pointed
  at another store since, and a migration that names `joblogs` get them again, and a backfill reads every log. A job
  of a re-run is a new job and is read. A line printed without a timestamp of
  its own, such as the rest of a JSON summary, was dated at the job's
  completion, so the lines of a summary shared one instant: Loki dropped the
  repeated `}` and `},` (job "CI" of run 48288480268 kept 36 of its 40 lines;
  387 of the 631 jobs production's Loki held more than one such line of
  between 2026-09-10 and 2026-12-09 were short of the tail's forty, 1,905
  lines in all), and a store keeps one row of an instant, so it held one of
  each job's. Each such line is now dated at the first whole microsecond after
  the line before it that no other line of the tail holds, truncated or
  rounded, since a microsecond is the finest instant PostgreSQL keeps (a
  nanosecond, the first version of this change, put a stamped line and the
  unstamped ones after it on one row there, and so did a microsecond after
  the line before whenever a stamped line followed within that many
  microseconds, as two stamped lines did in 173 of those jobs). The last such
  line of the tail is the exception: it keeps the job's completion and so sorts
  after everything the job printed, as it always did, but for 5 of the 645
  jobs with such lines, whose completion, a whole second, fell up to 0.2 s
  before their last stamped line. Loki is still sent
  every such line at the job's completion, a repeated text a nanosecond after
  the one before it. So a log an earlier release stored that 2.11.0 reads
  again, in the first pass's window after the upgrade or in a backfill, leaves
  nothing beside it: a store writes the row at the job's completion again with
  the same line, and Loki is sent the entries it holds, which it keeps once,
  and gains only the repeated lines it dropped. InfluxDB leaves `gh_job_log`
  out unless its `exclude` is changed.
  The write ledger no longer keeps an entry for each line InfluxDB leaves out,
  so they count as `filtered` on every pass instead of `unchanged` on the
  second.
- **A GraphQL answer whose body stops arriving at GitHub's timeout is that
  timeout.** GitHub's gateway does not always end a query it gives up on with
  the 502 or 504 it documents. The production proxy's log from 2026-09-11 to
  2026-12-09, 205,250 queries, holds ten answers of status 200 after 11.13 to
  11.19 seconds whose body was empty, or once broken off after 438,528 bytes
  of a commit page of fifty, beside 160 502s after 10.38 to 11.75 seconds and
  41 504s after 11.03 to 11.54. The service logged each as a failure,
  "graphql: EOF" or "graphql: unexpected EOF", so the walk did not halve its
  page and the pull request walk, the totals batch, the outbound search or the
  commit walk lost that repository or that pass. Such an answer of any status,
  once the ten-second window has passed, timed to where its body stopped and
  not to its headers, is now a query too large: every paged walk halves its
  page on the same cursor and every batch or parted query splits, as for the
  502 or 504. The empty or broken-off 200 is how the recording proxy hands on
  an answer whose body stopped, ended cleanly or reset alike, so any way a
  body stops arriving counts, a reset stream or a broken connection as well as
  an early end, and not a body that arrived whole as bad JSON, nor one this
  client stopped reading at its own deadline or because its caller went away.
  A body that stops sooner stays a failure; none did in the log, where the
  only other two 200s without a rateLimit block were 177 and 178 bytes in
  under a second and a half, the size of a whole answer carrying errors alone.
- **A `-once` keeps the write ledger as the service does, so a scheduled one
  sends only what changed.** Up to 2.10.0 a one-shot run opened no ledger, on
  the grounds that it writes once and exits, so a `-once` from cron or a timer
  sent every row every family offered, every run. InfluxDB 3 Core, which does
  not compact, keeps each snapshot that rewrites a ten minute partition as one
  more Parquet file whether the rows changed or not, and the account family
  offers the calendar's trailing year at every pass: measured on 3.12.3 on
  2026-12-09, an hourly `-once` added about 366 files a run to
  `gh_contribution_day`, 147 to `gh_dependabot_alert_item` and 67 to
  `gh_code_scanning_alert_item`, past 40,000 files in about 4.5, 11 and 25
  days, where the service, keeping its ledger, brings no whole-history table
  there in under 4.6 years. A `-once`, and a card that writes to the stores,
  now load `state-written.bin` (`sinks.dedupe_file`), record what each store
  took, and save it on the way out, once however many sinks are behind it and
  without the rows the run stamped with its own instant, which no later run
  can offer. Measured against two throwaway 3.12.3 Core servers and the
  end-to-end suite's fake GitHub, two `-once` runs of the release build two and
  a half minutes apart with every family due: the second added 210 files to
  the 221 the first left without the ledger, and 33 with it, one in each of 31
  tables dated by the run or changed with it and two of stars the first had not
  read, and none to `gh_commits_week`, `gh_star_day`, `gh_contribution_day` or
  either alert table, which took 52, 18, 6, 3 and 1 without it. The ledger is
  saved however the `-once` ends: one stopped by a timer or Ctrl-C, or ended by
  a failure, left by an exit that skipped closing the sinks, which is where it
  is saved. A backfill still writes everything it walks, which is how a store
  missing rows is filled, and now holds the ledger while it does, recording
  the value it sent for a row the ledger already remembered; a card-only run
  and `-migrate -yes` keep none. One process keeps a ledger file at a time,
  through `state-written.bin.lock` beside it, taken before the state file is
  read: two that each load the file and save the whole of it, or a writer
  without the ledger beside one that keeps it, can leave it saying a row went
  out at a value the store does not hold, a stale write landing after a newer
  one, and that row of a past day would be held back for good. So a `-once`
  that meets one still running waits for it, for as long as the
  configuration's shortest cadence, and starts from the marks, the cache and
  the ledger it left, or past that ends without sweeping and exits 0, since
  the next start runs what is due and a run that hung would otherwise have
  every later start wait behind it; one that meets a backfill ends at once; a
  backfill waits for a `-once` and the service for either; and a `-once` or a
  backfill beside the service on the same files keeps none and writes every
  row, as before, which is the one case left, said on the page. The SQL sink
  keeps no ledger in a `-once`, a card or a backfill unless its `dedupe: true`
  is set in so many words: its statements are done once they reach a pipe or a
  file, psql goes on past one it refused, and a row recorded as sent would have
  been held back from the next run after a failed load, where up to 2.10.0 the
  next run printed it again. A sink pointed at another store keeps its name,
  which the ledger keys by, so the new store was sent only what changed since
  the last run, by the service as well; the state file's record of the store
  now carries a salt for the new destination, and the ledger forgets that sink
  and the cache file's runs are listed again for it. What a kept ledger asks
  of a `-once` it has always asked of the service: a store emptied between
  runs gets back only what changes until `state-written.bin` is deleted or one
  run is made with `dedupe_file: off`. The Action keeps one only where its
  state directory is cached, and [its
  page](https://jmrp.io/docs/ghchronicle/install/actions/#two-things-a-hosted-runner-does-not-keep)
  now restores and saves that directory in two steps, the save whatever the
  job came to, since a ledger older than the store's last write would hold
  back a row whose value moved and moved back in between, and gives the
  workflow a `concurrency` group, since the lock is on each runner's disk and
  two overlapping jobs would save two ledgers.
- **What InfluxDB 3 Core holds, measured.** On 2026-12-09 production's rows
  were loaded into InfluxDB 3.12.3 Core. Each table held one Parquet file per
  ten minute partition with rows when written in time order, which is the
  floor: ninety days of jobs came to 10,007 to 10,036 files, and `gh_commit`
  to 11,948. Loaded a repository at a time, as a checkpointed backfill writes,
  the commit panels opened 4,270 files at ninety days against 4,258; the jobs
  and runs tables were not loaded that way, and production's pairs of
  partition and repository over ninety days bound them (jobs 21,222 against
  9,444, runs 16,284 against 8,175). Each panel's own query under EXPLAIN
  ANALYZE opened what its table holds: 2 to 249 files for the whole-history
  tables (`gh_policy_file` 249, Oldest open alerts 183 and 87 in two scans),
  answering in 0.37 s at most, and 365 for the calendar. Core counts its limit
  per table scan, not per query: Commits behind a red branch read 4,258, 9,356
  and 8,096 files under a limit of 10,000. A table grows by its rewrites, not
  its rows: three writes in one snapshot left one file, an identical rewrite of
  every row added a file per partition as a changed one did, and a set-aside
  copy or a refill resets the live table to its floor. The service, with its
  ledger, rewrites `gh_contribution_year`'s row of the year in progress when the
  account family runs and it changed, at most once an hour, so at that ceiling
  of 24 a day the table reaches 40,000 in 4.6 years and no other sooner.
  Against Core's default `--query-file-limit` of 432 the six `gh_commit` panels
  are refused at ninety days now (4,258 files), and the calendar's row of today,
  at the same ceiling, passes it in about three days after a store starts: [the
  InfluxDB
  page](https://jmrp.io/docs/ghchronicle/sinks/influxdb/#rewriting-is-free-in-rows-and-not-in-files)
  says what to raise it to, 10,000 for a store written in time order and
  25,000, above that bound, for one a backfill filled.
- **Not measured.** Whether a run that a later push left waiting can still be
  approved once it is past 35 days, which only approving one would tell, and
  production and GitHub are read and never written to measure; and whether
  GitHub ends the stream of a query it gives up on or resets it, since the
  recording proxy drops the error of its own read and the log keeps no
  bodies.

## 2.10.0 - 2026-12-08

- **Upgrading: the move of runs and jobs waits for `-migrate -yes`, run with
  the service stopped, and the star migration applies itself at start.** Two
  runs or two jobs that finish in the same second now get an instant of their
  own inside it (below), and a store that holds runs and jobs at their second
  receives the new instants only once it has been moved, through
  `2.10.0/gh_workflow_run/instant` and `2.10.0/gh_workflow_job/instant`. No
  start applies that move under any `migrate` setting, since the stores' rows
  are the only copy of the runs GitHub no longer serves; every start says it
  is pending until it is applied. Stop the service, run
  `ghchronicle -config config.yaml -migrate` to read the plan and
  `-migrate -yes` to apply it, and start the service again: `-migrate -yes`
  holds the state file's lock, and InfluxDB 3's move sets the table aside
  while it writes it back. Every instance that writes to a store, the Action
  included, has to run 2.10.0 before the move, or the runs it writes at their
  second show the move pending again. A SQL file and a store behind Telegraf
  receive the new instants only once `-migrate -yes` has recorded the move
  there, so a new install with either shows the two moves pending until then.
  `-migrate -yes` records Telegraf's move as soon as it runs, taking that as
  your word that the rows behind Telegraf were moved, so move them first, to
  the instant the plan prints; where they cannot be moved, run it with a
  configuration that leaves the `telegraf` sink out, and the move stays
  pending there.
  The star migration, `2.10.0/gh_star_given/language`, is applied on its own
  at the first start under `migrate: auto`, the default, in InfluxDB 3,
  PostgreSQL and Elasticsearch, and reads `outbound` again for the stars
  alone. The [upgrading
  page](https://jmrp.io/docs/ghchronicle/install/upgrading/#to-2100) says what
  each store does.
- **Two workflow runs that finish in the same second are two rows again, and
  so are two jobs of one name in such runs.** GitHub dates runs and jobs to
  the second, and a run's identity is its workflow, event, conclusion and
  actor, so every store kept one of two runs that shared all of them and a
  second: 106 of 1,000 runs of one busy repository's week, by estimate about
  2% of the account's November. 2.10.0 writes each run and job at an instant
  of its own inside its second, 1 ms plus its id modulo 999,000, in
  microseconds, so the same run gets the same instant whatever GitHub listed
  beside it and a re-read still converges. A store receives those instants
  only once it holds no run or job on the second: a store new to this release,
  one a start found holding none, or one `-migrate -yes` moved. A store that
  does not answer at a start and has no record of either is handed no run or
  job until it says, rather than either instant on a guess: they are refused,
  so the family is read again, and the store is asked again before a later
  write, at most every two minutes: either instant sent on a guess doubles
  every run read again in a store that holds the other, which on the Action's
  new state file is a month of runs. PostgreSQL is
  moved in place in one transaction after a copy of the table. Elasticsearch
  writes each document at its new instant before it deletes the one it came
  from. InfluxDB 3 counts each day and reads it into a gzipped spool beside
  the state file, synced, before the table is set aside, and a day that
  answers short, or a table whose oldest row the server will not name, stops
  the move before anything is deleted; a move cut short after the delete
  resumes from the spool at the next `-migrate -yes`. In every store a run
  2.10.0 already wrote at its own instant keeps its values. The SQL file gets
  one `DO` block, InfluxDB 2 is a note, and Graphite, whose path holds one
  value a second, has nothing to move. A start never moves them and never
  resumes a move cut short: of production's 78,142 runs and 525,656 jobs on
  2026-12-08, 29,322 and 181,949 were past GitHub's 90 days and exist nowhere
  else. A job written before 2.10.0 has no `job_id`; the move reads it after
  the last `/job/` of its `url`. A step stays one row of its job's name and
  second, the newest job's within a pass, now with `run_id` and `job_id`;
  Graphite gives the two new ids no path and keeps `run_id` and `suite_id`
  where they were. `backfill.jobs: false` reads back the last 90 days of runs
  after the move without listing their jobs, a page of a hundred runs a
  request. Production's busiest day is 9,739 jobs, read in 0.08 s, and spooling
  production's 78,195 runs and 526,058 jobs, read and not deleted, took 6.1 s
  and 28.6 s into 5.0 MB and 21.0 MB. The containerised suite moves runs and
  jobs in InfluxDB 3.12.3 Core, PostgreSQL 19.0 and Elasticsearch 9.5.7, and
  its first run found a new InfluxDB 3 bucket answering the
  move's question with "database not found", which is now read as a store
  holding nothing. In production, on InfluxDB 3 Enterprise 3.12.3 with the
  service stopped, `-migrate -yes` moved 526,230 jobs (spooled in 30 s, written
  back in 106 s) and 78,216 runs (7 s and 16 s): every row came back, none was
  left on its second, and every job carries `job_id`. The whole
  `-migrate -yes`, the star migration and its refill included, took 3 min 39 s.
  The backfill of `actions` that followed, `since: 90d` and `jobs: false`, read
  back 1,691 runs with about 450 core requests: 1,163 the second had hidden and
  520 that 2.9.0 never read, deep in a burst's listing. GitHub served no run of
  the account older than 2026-10-11, so a run hidden before then is lost and the
  moved rows are its history's only copy. The burst of 2026-11-14 in one
  repository, 235 runs finished in nine minutes of which the store held 147, is
  now whole. Checked row by row against the copies the move set aside: every
  run and job is there once, at its own instant, with its values; the 299 runs
  whose `title` or `pull_request` differ were read again and match GitHub.
- **A workflow run GitHub touched months after it finished is written where it
  finished, and a burst of runs longer than seven pages is read whole.** A
  completed run's `updated_at` can move long after the run ended with nothing
  else about it changed: on 2026-12-08 seven of the newest hundred runs of
  forty repositories, all from June, had been moved to December 5 and 7, and
  the service had stored two of them a second time with a `duration_seconds`
  of 15,568,722 and 13,870,782 for runs of 58 s and 1 s. No run may last more
  than the 35 days GitHub allows, waits and approvals included, so a run that
  seems to is now asked `runs/{id}/timing`, whose `run_duration_ms` GitHub
  fixed when the run ended. Its row is dated at its start plus that duration,
  in the second it was first written at, with its real duration; on every run
  asked that had not moved, that duration equalled `updated_at` less
  `run_started_at`. GitHub has called that endpoint closing down since
  February 2025, though it still answered. Where it refuses (any 4xx but a
  401), the run keeps its `updated_at` and carries no duration rather than a
  wrong one, the refusal is kept for the day, and the Loki line says so. Where
  the request fails in any other way, the run gets no row in that pass and is
  asked again in the next, so it is never stored at both instants. Graphite
  now counts runs by their `attempt` rather than their duration, so a run
  without a duration is counted there as in every other store. Separately, an
  ordinary sweep stopped at seven pages of thirty runs wherever they ended. On
  2026-11-14 the sweep after 235 runs of one repository finished in nine
  minutes read the newest 210, and 26 of the 28 runs behind them that had
  finished inside its window have no row in any store. The sweep's window now
  ends the walk, which reads that burst in eight pages, with a ceiling of a
  thousand runs outside a backfill and a warning when the ceiling cuts a walk
  short. Left unproven: why GitHub moves `updated_at`, and what the timing
  endpoint will answer once it closes; a refusal remembered for a day that
  GitHub later answers still leaves the run at two instants.
- **Inbox threads, code scanning analyses and artifacts that share a second
  and every tag are one row that counts them.** Each was a row standing for
  whichever of them was written last: the inbox had lost 100 of its last 1,000
  threads that way on 2026-12-08. The row now counts them in `notifications`,
  `analyses` and `artifacts`. Rule suites and their failures were already
  counted in `suites` and `failures` when they were read, and their rows do not
  change; that fold moves from the collector to the stores, so the exporter and
  Loki now see each suite. A group
  of threads is unread when any of them is, analyses add up their `results`
  and keep the largest `rules`, and artifacts add up their sizes and are
  `live` when any is. The reads of the inbox between the daily one list read
  threads too, at the same page cost, so a read thread is counted beside an
  unread one of its second, and a listing that stops with more to read leaves
  its oldest second to a deeper read rather than overwrite a whole row with
  part of it. Loki still writes a line per item. No migration is owed: the
  next read of each window writes the counted row over the old one, a row
  older than GitHub's window keeps what it held, and the registry notes the
  four as `2.10.0/<measurement>/fold`.
- **A starred repository's language is the field `repo_language`, and the
  migration that brings a store along loses no star.** Until 2.9.0 the
  language was the tag `language`, and GitHub detects a repository's language
  again after the star, so a star read before and after was two rows at one
  instant, counted twice by every panel over the measurement: in production on
  2026-12-08, 101 rows for 98 starred repositories, 3 of them twice.
  `repo_language` is the language as last read, like `repo_stars` beside it;
  each pass reads the newest 500 stars again, so an older star keeps the
  language it had then. The migration `2.10.0/gh_star_given/language` is
  applied on its own under `migrate: auto` in InfluxDB 3, PostgreSQL and
  Elasticsearch. Before `outbound` is read again, it writes back every row of
  the copy it set aside, in the new shape, and records each copy in the state
  file so a resumed refill does not carry it twice. That keeps what GitHub no
  longer lists: a star taken back, and the earlier star of a repository
  starred again. Where a copy holds one star in both shapes, because 2.10.0
  swept the store before it was brought along, the row 2.10.0 wrote is kept,
  and otherwise the one whose values sort last. A store whose carry fails is
  not walked and keeps its copy, and the others go on. The refill walks every
  outbound search to write the one measurement: 92 s and at most 56 GraphQL
  points on the author's account, measured during design. InfluxDB 2,
  Graphite, the SQL file and a store behind Telegraf keep no copy, and the
  plan says in each, before anything is applied, which stars do not come back;
  Telegraf's plan now says the same for the alerts of 2.9.0, which it did not.
  Graphite's Languages starred becomes a text panel, the Prometheus label is
  `repo_language` (the panel counts the old `language` series under their
  language), and Loki's lines say `repo_language=`. Each store's star panels
  say what that store does with a star still in 2.9.0's shape. The
  containerised suite applies it in InfluxDB 3, PostgreSQL and Elasticsearch
  and carries back the stars GitHub no longer lists; it has not run against production.
- **A ruleset version is tagged with the name and target the ruleset had when
  that version was saved,** read from `history/{version_id}`. Until 2.9.0 it
  carried today's name, so a rename would have written the whole history again
  under the new name; none happened in production, 67 rows for 67 versions on
  2026-12-08. Each version costs one request, once: asked again it answers
  304, which `X-Ratelimit-Used` showed is not charged. GitHub keeps about 180
  days of a ruleset's history, somewhere between 142 and 190, and 15 of
  production's 67 versions are older, so a store keeps what it collected. A
  store that first read a ruleset after it was renamed gains one more row for
  each earlier version GitHub still serves; the registry notes this as
  `2.10.0/gh_ruleset_version/ruleset`, and the SQL panel reads one row per
  version. Not checked: whether GitHub Enterprise Server serves a version's
  own read.
- **A day's shade is its calendar year's, whichever family wrote it.**
  `gh_contribution_day`'s `level` is GraphQL's `contributionLevel`, a step of
  the day's count whose thresholds GitHub sets over the range a query asks for
  and does not publish. The account family asked for the trailing year and
  `history` for the calendar year, so with both on, a day the two ranges
  shaded differently changed `level` at every pass of either while its count
  agreed: on 2026-12-08, 14 of the trailing year's 367 days, all in December
  2025, with every count equal. Both families now ask for whole UTC calendar
  years. The account asks, in a query of its own, for the shade of every year
  its calendar spans, two years or three in the first week of January: one
  more GraphQL point a pass, two in all, and 44 KB (63 KB for three years),
  while the calendar query drops the shade and shrinks from 125 KB to 111 KB.
  A day whose shade does not come back is still written with its count and no
  level, and the family reports the failure. A past year's shade is final; a
  day of the current year can still change shade until 31 December, because
  GitHub's thresholds move as the year fills: 53 of 273 days moved between 1
  October and 8 December 2026. A row older than the trailing year that an
  earlier release wrote without `history` keeps its trailing-year shade until
  one `history` pass rewrites it. No panel and not the card read `level`, and
  no tag changed. Not verified: viewers west of UTC, and any time zone but
  UTC+1, for the window's start.
- **The year `history` asks is UTC's, as its bounds were.** It took the year
  from the local clock and the bounds from UTC. East of UTC, in the first
  hours of 1 January, it asked for the new year with its end before its start,
  which GitHub answers with nothing, and wrote a year row of 0 that the next
  pass superseded. West of UTC, on the evening of 31 December, it asked for
  the old year ending in the new one, and wrote that total, 1 January
  included, as a partial row dated 1 January, newer than the final one, so
  every dashboard would have read it as the year's value for good. `history`
  now asks for the year in progress whole, as the account does, and writes its
  days up to today. On 2026-12-08 every total and every shade came out the
  same as when asked to the minute. Not seen on a real 1 January.
- **The panels renamed in 2.8.1 and 2.9.0 are named only beside what they
  became, and each screenshot is held to the panels it shows.** In 2.9.0
  "Minutes spent on failed runs" became "Time on unsuccessful runs"; the
  Continuous integration screenshot's alt text still named the old title in
  both languages, three Go comments named it without the new one, and a fourth
  named "Workflows that never ran", renamed "Workflows idle in the range" in
  2.8.1. The comments now name both, and the alt texts of Continuous
  integration, Delivery and access, Security, Cost and The collector itself
  are rewritten in both languages. Two tests hold this. One fails when a
  retired title appears in the pages, the README, a dashboard's titles,
  descriptions or text panels (Loki's included) or a Go comment without the
  name that replaced it, or in an image's alt text at all, and it knows each
  wording the pages shipped, Spanish ones included, found with `git log -S`.
  The other fails when a section's panels differ from the titles its
  screenshot is recorded as showing or as missing, with why, when an image
  lacks its record or a page, or when a retired title is listed either way.
  Neither sees a change inside a panel. The six images of Continuous
  integration, Delivery and access, Security, Cost, Organizations, which had
  none, and The collector itself are retaken from the demonstration account on
  this release's dashboard, so every panel of those sections is in its image
  and none is recorded as missing.
- **The containerised suite dates every process it runs by one instant.** Its
  stores are loaded by three processes started seconds to minutes apart, and a
  value the collector computes from its clock, such as a secret's days since
  rotation or an open pull request's seconds open, differed between them
  whenever a fixture's time of day fell between two starts. The release of
  2.9.0 stopped once on it, on Secret rotation at 15:07 UTC, where
  TOKEN_GITHUB's age most likely turned from 353 to 354 days between the first
  sweep and the second; the comparison then paired rows first come, first
  served and reported 352 against 354, where no secret differed by more than
  one. Each process is now started with the suite's instant, which only a
  binary linked for the suites reads, every fake is frozen at it, a test holds
  the three sweeps to the same rows and values, and the comparison pairs rows
  by a maximum matching. The databases the suite's own tests make in InfluxDB
  3 Core are dropped when each test ends, since Core takes five. Measured
  without Docker on one linked binary, two sweeps at one instant a second
  apart wrote the same 347 rows, and a second either side of the fixture's
  15:07:14 the secret turned from 353 to 354 days and the comparison named it.
  A UTC midnight crossed during a run now fails by name instead of drawing a
  day apart. The suite's run on this release, 70 tests in 403 s, passed with
  every store loaded at one instant. No release build links it: the release workflow asks every binary
  and image whether it was, and a binary that was says so in `-version` and in
  its first log line. Nothing changes in what a release collects.
- **Known and not changed.** `gh_ruleset_version` still tags the ruleset by
  name, so a repository ruleset and an organization ruleset of one name share
  a series. Graphite holds one value a second on a path, so of two runs that
  finish in one second it keeps one. The two runs production stored at the
  instant GitHub moved them to, with durations of months, stay until removed
  by hand; they are the rows of `gh_workflow_run` whose `duration_seconds` is
  above 3,024,000, the seconds in 35 days. A run's conclusion is a tag, so a
  run that waited for approval as `action_required` and failed once approved
  is two rows, one of each: production held 25 such runs before the backfill
  of 90 days and 42 after it, which read runs that finished long after they
  began. A repository renamed keeps its runs
  under the old name, and a read after the rename, a backfill above all, writes
  them again under the new one: the backfill of 90 days after the move left
  159 runs of one renamed repository under both names, against 30 before it.

## 2.9.0 - 2026-12-08

- **The fix sent with a report is collected, and whether it was merged.** A
  reporter's fix travels through the advisory's temporary private fork, which
  the advisory names and whose pull requests list to its collaborators. The new
  `gh_advisory_fix` is each pull request the account opened there: open as a
  daily snapshot, merged or closed dated when the fork said so, with
  `seconds_to_merge`. Measured on 2026-12-08 with a throwaway advisory: the
  maintainer's "Merge pull request(s)" marks the fork's pull request merged as
  an ordinary merge does, and upstream receives a merge commit whose second
  parent is the fix's head, so the head keeps its id there. GitHub documents
  that publishing deletes the fork, so a maintainer who merges and publishes
  within the hour leaves nothing to read: the state file keeps each fix last
  seen open with its head and branch, and once the fork is gone the next pass
  asks `compare/{branch}...{head}` upstream. It answers "behind" once the head
  is in the branch, and the fix is written merged; anything else is written
  `unknown`, not closed, since a head rewritten after the last read and merged
  as the rewrite ends the same way as a fix never merged. That row is dated when
  the advisory was published, withdrawn or closed, or a second after the last
  pass that saw the fix open where that was later, so it is never older than an
  open row, and the state file forgets the fix only once every sink took it,
  however long one refuses. "Fixes sent for advisories", near the foot of
  Security, lists them in InfluxDB, PostgreSQL and Elasticsearch, and Loki
  renders each once it is settled. On this account it
  found four fixes, all open, in four zephyr advisories, for four conditional
  requests an hour that answer 304. Not verified: a real publication deleting a
  fork with a fix in it, which no advisory of this account has reached yet; the
  state file of the Action is not kept, so there an open fix stays open.
- **Every push that walked past a rule, or was stopped by one, is collected,
  with the rule and GitHub's reason.** `gh_ruleset_rule` said who may bypass a
  rule; nothing said who did, and GitHub keeps the answer for a month: on
  2026-12-08 the window reached back to 2026-11-08 at 15:50 UTC. The `rulesets`
  family now reads each repository's rule suites for the month, bypasses and
  failures only, into `gh_rule_suite`, one row per push dated when it was
  pushed, tagged result, ref type and actor and naming the rules it failed, and
  `gh_rule_failure`, one row per failed rule, tagged source, ruleset id and rule
  type, with the ruleset's name and GitHub's reason as fields, so a rename does
  not split the row. Measured over the account's 83 repositories: 17 bypasses in
  the month, 16 in one repository, none blocked, 333 passes. Classic branch
  protection is judged by the same machinery and appears with source
  `protected_branch` and no ruleset, so every repository is asked.
  `time_period=month` is always sent, because without it, or with a value GitHub
  does not know such as `year`, the list silently looks back one day; a result
  GitHub does not know answers every result, so a row is kept only when its
  result is the one asked for. A suite GitHub will not detail writes nothing
  until a pass that reads it, and a suite the list repeats across pages is read
  once. The list needs admin on the repository: push access answered 404, which
  is remembered for a day, and a backfill reaches one month and no further.
  "Rules bypassed", at the foot of Security, lists the rules in the stores that
  keep rows and counts them in Prometheus and Graphite, and Loki renders each
  push as a `rule_suite` line. Passes are not collected: GitHub writes a suite
  per commit and their pages change with every push. A conditional read of the
  list answers 304 and leaves the core budget where it was (measured twice on
  2026-12-08). In production the organization kleidos-dev had 28 blocked pushes
  in the month, among 115 bypasses, and every count by repository and result
  matched GitHub's list; a push a since deleted ruleset blocked is written with
  the ruleset id `(none)` and enforcement `deleted ruleset`, as GitHub reports
  it.
- **Copilot AI credits are collected per model and per day, with their token
  counts.** The bill (`gh_billing_usage`) says what a day of AI credits cost but
  not which model spent it. GitHub's AI credit report says which model, and how
  many tokens, but gives no date. The `billing` family now asks the AI credit
  report about each day the bill charged AI credits on, one request a day, into
  `gh_ai_credit_usage`, and for each organization in `targets.orgs` into
  `gh_org_ai_credit_usage`. Each row is a day at 00:00 UTC, tagged with product,
  SKU, model and unit, holding gross, covered and billed credits and dollars. A
  new "AI credits by model" panel in Cost draws them. Measured on 2026-12-08,
  the report's lines for each of eighteen days added up exactly to the bill's
  line of that day, and its monthly totals to the bill's from June to
  December 2026. That is why only the bill's days are asked: June charged
  credits on 13 days and the months since on one or two. The daily rows show what a monthly
  row would hide: June's 108,441 credits, 870 dollars billed, fell mostly on the
  3rd to the 7th. It is the same money as the bill's AI credit lines split
  another way, so nothing adds the two together. A model Copilot picked itself
  is named "Auto: ..." and is a series of its own. The six token counts are
  written only when one is non-zero, because every line before December 2026 had
  all six at zero. GitHub answers 400 to a day more than two years back, so a
  backfill asks no older day; the day exactly two years back is asked, and a 400
  on that day alone is read as the day having expired, since which clock GitHub
  dates by was not measured. A day or an organization's report GitHub fails to
  answer twice costs that day or that report alone: the rest are still read and
  the failure is reported with them. Unproven: the organization form has only
  been seen answering empty (kleidos-dev) or 404 (conda-forge), never with
  lines.
- **A Dependabot alert's severity, relationship and scope are fields, and the
  migration loses no alert.** They were tags, so an alert GitHub re-rated, or
  whose relationship it resolved after raising it, was two rows at one instant:
  measured in production on 2026-12-08, 462 rows for 456 alerts, two alerts with
  two severities and four with two relationships; compared with GitHub's answer
  for 441 alerts in eight repositories, nothing else had moved. 2.9.0 writes
  them as `alert_severity`, `alert_relationship` and `alert_scope`, under the
  migration `2.9.0/gh_dependabot_alert_item/severity_relationship_scope`, and
  since GitHub lists every alert in every state, a start under `migrate: auto`
  brings InfluxDB 3, PostgreSQL and Elasticsearch along on its own. Its refill
  writes what GitHub still lists, and GitHub lists no alert whose advisory it
  withdrew: 15 in production, 4 of them open in the store. So once the refill
  ends, every row of an alert it did not write again is carried over from the
  copy the migration set aside, in the new shape, in those three stores. A
  carried row that says open is asked of GitHub by number and written
  `withdrawn` on its 410. A carry that fails leaves the refill owed, and no copy
  is purged while its store owes the refill it backs, the 2.6.1 comments'
  included, and such a copy is read past its day; InfluxDB 3 still deletes its
  copy on its own schedule, and only a copy it already deleted is refused for
  its age. `-migrate -yes` exits 1 while a failed carry leaves the refill owed.
  InfluxDB 3 is asked for the copy's rows one repository at a time, its numbers
  in `IN`: in production on 2026-12-08, InfluxDB 3 Enterprise 3.12.3 answered an
  OR of one condition per alert with the rows of 12 of the 15 alerts asked for,
  and the same alerts asked per repository came back whole. The three left out
  of that first carry were written back by hand from the copy. InfluxDB 2,
  Graphite, the SQL file and a store behind Telegraf keep no copy, and the plan
  says those rows do not come back. Of two old rows at one instant the one
  carried is the one whose values sort last, since which the store took last is
  not recorded. Graphite's old paths are three nodes deeper, and its resolve
  table no longer groups by severity; through Prometheus the label is
  `alert_severity`. Code scanning keeps its tags: none of its 1,639 rows had
  moved, though its path, ref and category could in principle. Measured against
  the real stores in the containerised suite; not run against production.
- **Elasticsearch stores a whole float as a float.** The sink sends no
  mapping, so a field's type is fixed by the first document that carries it,
  and Go wrote a float of 10 as `10`, which dynamic mapping takes for a long.
  Every later fractional value in that field was then summed truncated: in the
  containerised suite a bill of 10 and 0.4865148 dollars summed to 10 in
  Elasticsearch and to 10.486515 everywhere else. A whole float is now written
  as `10.0`. An index already mapped long keeps that mapping until it is
  recreated; a carried row reads a number with a point or an exponent as a
  float whatever the mapping says.
- **An alert GitHub withdraws is written as withdrawn.** A withdrawn advisory
  takes its alerts out of every list, in every state, and asked for by number
  they answer 410, so its alert stayed open in the stores for good, among the
  oldest open alerts. The state file now keeps every alert a pass found open
  (`open_alerts`). One that the next complete read of the list does not return
  is asked for by number: a 410 rewrites its row with `alert_state` `withdrawn`,
  same tags and instant, an answer writes it as GitHub has it now, which also
  closes an alert fixed behind the hundred a sweep reads, and a 403 or a failure
  keeps it, the 403 asked once a day. A 404, with the list answering in the same
  pass, is no alert of that number at all, and is forgotten. An alert is
  forgotten only once every sink took the row that closed it, and a pass a sink
  refused still adds what it found open. Not verified against a real withdrawal
  in production.
- **A store that refuses a sweep no longer loses what that sweep read.** Up to
  2.8.1 a family whose rows a sink refused was marked as run all the same. Its
  marks moved too: the stargazer walk and star history recorded as done, the
  dependency head, the day's read of open items, the inbox and feed windows, and
  the advisory read marks. The next sweep then read the narrow windows past rows
  no store held. Two `-once` sweeps against an InfluxDB that answered 503 to the
  first stored 0 `gh_commit` and 0 `gh_pull_request`, against 2 of each with the
  store up. Now a family is marked, and its marks move, only once every sink
  offered its rows took them. A refused family is read again at the next tick,
  then after waits that double up to its own cadence (a twelve-hour family
  refused all day runs nine times instead of two). After a day it is marked
  whatever that sink says, so one store gone for good does not hold the others
  back; what it missed is for a backfill. The rule is every sink rather than any
  sink because Loki takes every point and writes only events, which would have
  made "any sink" a no-op beside InfluxDB. Sinks behind the write ledger are not
  sent the rows twice; stdout, the file, Loki, OTLP and every sink of a `-once`
  run are. `joblogs` now reads back to a cadence before its last run when that
  run is older than two cadences, like `issueevents`, so a stop or a refused
  pass no longer loses the failures in between. The How it works page lists
  which families read a refused pass again and which, reading a current state or
  only the newest page of a list, leave what fell off it for a backfill. The
  production journal since 2026-11-28 has no refused write, so this is unproven
  against a real outage.
- **The time wasted on CI is runner time, a new table lists the jobs that passed
  on a re-run, and Stale branches no longer lists deleted branches.** "Minutes
  spent on failed runs" is now "Time on unsuccessful runs". In InfluxDB and
  PostgreSQL it adds up the runner time of each run's jobs, under how the run's
  newest attempt ended. The old figure was each run's elapsed time, so a run of
  twenty parallel jobs counted once: over thirty days on 2026-12-08, kleidos
  read 34,568 minutes that way, where its jobs ran 213,223 and GitHub billed
  230,613, and phonometry headed a table kleidos should have headed. A job no
  runner took is left out: every skipped job (negative durations, -4,264
  minutes) and the canceled jobs that never got a runner (33,733 minutes); the
  runner tells them apart, not the steps, which GitHub stops serving for old
  runs. The copies a re-run lists of jobs that had already passed count once
  (18,835 minutes), and a canceled run still counts as wasted, which the
  description says. Elasticsearch, Graphite and Prometheus cannot join jobs to
  runs and keep the elapsed time, and each says which time it draws. "Jobs that
  passed on a re-run" is new in Continuous integration, drawn by InfluxDB and
  PostgreSQL: the jobs that failed and then passed in a later attempt of the
  same run, with their share of the job's runs and a link to the failed attempt,
  124 such pairs in thirty days, led by gitlab-mcp-server's summary "CI" job at
  15 of 671 runs. It answers in under a second up to two years back; a first
  form sorted every job of the range in a window and InfluxDB 3 refused it at
  six months for memory. "Stale branches" now reads each repository's newest
  daily list, so a deleted branch no longer stays for the whole range: 560 rows
  fell to 178, matching GitHub's own lists. Elasticsearch does the same,
  Graphite keeps the branches listed in the two days before the end of the
  range, and Prometheus says how long a deleted branch lingers. A branch deleted
  after the day's list still shows until the next one. Not proven: Graphite's
  window over ranges served from the daily archive.
- **The services `-setup` writes on macOS and Windows hand the binary its token,
  through a new `-env-file` flag.** Up to 2.8.1 the launchd agent set
  `GHCHRONICLE_ENV_FILE`, which nothing read, so every agent started without a
  token, exited, and was restarted by KeepAlive. The Windows task named no
  credentials at all, declared UTF-16 while holding UTF-8, a document xmllint
  and Python's parser both refuse, and used a boot trigger with no principal,
  which takes an administrator. `-env-file` reads `NAME=value` lines as
  systemd's EnvironmentFile reads them, a name assigned twice taking the last,
  before the configuration expands `${VAR}`. It never overrides a variable the
  process already had, never quotes the file in an error, and warns when other
  accounts can read it. Without the flag `GHCHRONICLE_ENV_FILE` is read, so
  agents written by 2.4.0 to 2.8.x start once the binary is replaced. The agent
  passes the flag and is written 0600, even over an older 0644 one. The task is
  UTF-16LE with a byte order mark, runs at the account's logon as that account,
  so it stops when the account logs off, passes the flag, and is started with
  `schtasks /run`. Paths are XML-escaped in both files, and the systemd unit
  quotes and escapes them, because a `%` in a directory name was expanded
  (measured on systemd 257: `%d` becomes the credentials directory) and a space
  split the path. The one-shot command `-setup` prints is the same single line
  in every shell. `-setup` over a configuration whose Elasticsearch prefix is
  not the dashboard's, as the `ghchronicle-` that 2.4.0 to 2.8.0 wrote, asks
  before changing it and keeps it by default, since the write ledger never
  resends rows already written and a silent change left the history behind. A
  config.yaml written over keeps its owner and mode. A test starts the binary
  with only what each of the three files gives it and checks that GitHub sees
  the token. CI lints the agent with plutil and registers and deletes the task
  with schtasks, under a runner account that is an administrator; neither has
  run against a real launchd or Task Scheduler.
- **The Action checks what it downloads, and looks up the latest release with
  the workflow's own token.** The install step unpacked the release archive and
  put it on the PATH unchecked, then handed it the personal access token and the
  store secrets. It now downloads `checksums.txt` beside the archive and
  installs only when the archive matches its line. The name is matched as a
  whole field, as `install.sh` does, because every archive's name is a prefix of
  its SBOM's, and macOS runners use `shasum`. `checksums.txt` comes from the
  same release, so this catches a damaged or mismatched download, not someone
  able to replace release files; only the signature bundle covers that, and the
  Action does not check it. With `version: latest` the lookup used to ask
  api.github.com for a hundred releases with no token: 1,046,086 bytes on
  2026-12-08 to read one tag, from a budget of sixty an hour shared by every job
  on the runner's address. A refusal ended the step on curl's bare error, and a
  listing with no matching tag ended it under `pipefail` before its own message.
  It now asks for ten releases (570,437 bytes) with the workflow's
  `github.token`, only on github.com, and asks again without it if that fails.
  When the lookup fails it says the limit may be spent and that `version:` skips
  the lookup. Not yet seen on a real runner, and the refusal itself was never
  observed there.
- **A slow SBOM report is read even when the head has moved since.** A report
  not built within the fifteen-second wait was kept for the next `deps` pass
  only if the default branch head had not moved. On a repository pushed to
  between every two passes whose report takes longer than the wait, every pass
  dropped the last report, asked for a new one, waited and failed. No photograph
  was ever taken, and that repository's `gh_dependency_change` range, which
  waits for the photograph, was never written. The late report is now read as
  the photograph of the commit it was asked at, dated the day it was asked, and
  the range ends at that commit. A report for the new head is asked for without
  a wait for the next pass to read, so such a repository is photographed one
  pass late rather than never. Found by reading the code: production's `deps`
  passes from 2026-12-02 to 2026-12-08 show no such failure, and no repository
  with a report that slow is known.
- **A dependency compare that failed no longer moves the dependency head.** The
  head a diff ends at is where the next one starts, and it was recorded even
  when the compare for the range failed, a 502 asked twice or a budget that ran
  out at that call, so the next pass diffed from the new head and the changes
  of the range reached no store. It was so in 2.8.1 too. The head now moves
  only when the compare answered, and once every sink took the rows.
- **A push Loki took all of but the entries behind their stream is written.**
  Loki keeps every entry of a push but those behind the newest entry of their
  stream, and answers the whole push with a 400. Read as a failure, it held the
  family unmarked and sent the pass again. A process that starts knows no
  stream's newest entry, so a stream that looks back further than `max_age`
  meets it on its first pass after a restart: in production, 1 of 26
  `workflow_run` entries. A 400 whose every reason is an entry too far behind
  or out of order is now a drop of those entries, counted as such, and the
  rest is written; any other 400 is still a failure. Measured against Loki
  3.7.11: the other entries of that stream and of another stream in the same
  push were stored.
- **Every Loki stream looks back the cadence of the family that writes it.**
  Every line is dated when the thing happened and first seen by its family's
  next pass: a fork at its creation by the twelve-hourly `forks` pass, a package
  version by `profile`, a webhook delivery by the six-hourly `settings` pass, a
  ruleset version or a push past a rule by the daily `rulesets` pass, an
  advisory or a fix by the hourly `advisories` and `reported` passes. With
  `max_age` alone, one hour by default, such a line was left out whenever the
  pass came more than an hour after the moment: at the defaults about eleven
  forks in twelve never reached Loki. Up to 2.8.1 only the release and
  contribution streams looked back. Each stream now looks back its family's
  cadence plus `max_age`, the family is read from the table of renderings, and
  a test sweeping the fake GitHub one family at a time holds each to the family
  that writes the measurement.
- Known and not changed: `gh_ruleset_version` still tags the ruleset by name, so
  a ruleset renamed after a version was saved writes that history again under
  the new name beside the old rows, and a repository ruleset and an organization
  ruleset of one name share a series; moving it to the id changes what a stored
  row is keyed by, which needs a migration of its own. Two runs of one workflow
  with one actor and one conclusion that finish in the same second are still one
  row. `gh_star_given` keeps `language` as a tag, so a repository whose main
  language GitHub changes is two rows at one instant (3 of 101 in production); a
  migration there would drop the repositories the account has unstarred since,
  or leave every row doubled.

## 2.8.1 - 2026-12-02

- **A commit pushed long after it was made is collected.** A sweep read the
  commits made in the last two hours, going by each commit's own date, and one
  page of fifty at most. A commit pushed later than that was never read by any
  sweep, and a repository whose newest commit was older was skipped. Measured on
  2026-12-02 for one repository: GitHub listed 227 commits since 2026-11-22
  and production held 27. A sweep now goes by the id of the default branch's
  head. The state file keeps the last head each repository was read up to, and a
  head that changed is read back thirty days, however many pages that takes. The
  head is recorded only when the walk reached its end and no sink failed. A head
  that replaced another is read again for the two cadences after, so the checks
  of a late push do not stay as pending as the push found them. Loki still
  leaves out what is older than its `max_age`, one hour by default, so a late
  commit reaches the stores that keep rows and not Loki.
- **A push writes the commits no pass delivered, and not the month it was read
  in.** The state file keeps the short id and the day of every commit of the
  last thirty days that was delivered, under the head on record or an earlier
  one. So stdout, the file sink and a run without the write ledger get a commit
  older than the two-cadence window once, as long as no sink refuses it and the
  push that brought it is more than two cadences old. A commit newer than that
  goes out on every pass that reads it, as before, for the checks that finished
  since. The exporter and OTLP do not count an old month as new after a restart,
  and a renamed branch, a default branch switched to one that is behind and
  brought level later, or a commit whose author or signature changed does not
  get a second row because of a later push. A commit made in the last two
  cadences can still get a second row when the default branch is switched, as in
  2.8.0. A repository renamed or transferred has no head on record under its new
  name, so its last thirty days are written once more under it, as its star
  history already was. No row changes its key.
- **After upgrading, the first pass of `commits` reads and writes the last
  thirty days of every repository that has commits in them**, because no head is
  on record yet. That fills the last month of the hole. The exporter and OTLP do
  not count those rows as new. A commit already stored under another branch
  name, author or signature gets a second row, as with a backfill. One
  `-backfill -families commits` fills the rest, and is also what a commit needs
  when it is more than thirty days old as it reaches the default branch. By the
  account's commit counts on 2026-12-02 (28 repositories, about 5,060 commits)
  the pass was estimated at about 120 GraphQL points and eight minutes, and on
  this account in production it took under nine, wrote the 594 commits of that
  month the store lacked out of 5,274, and gave one commit a second row. It is
  once only where the state file is kept:
  a run that starts with a new one, such as an Action that keeps none, pays it
  every time. While any sink keeps refusing the rows no head is recorded, so a
  repository with no head on record has its month read again and offered to
  every sink on each pass: the stores behind the write ledger skip what they
  hold, and stdout and the file sink print the month again each time. A
  `-card-only` run still reads one page a repository. Later, each sweep that
  finds a push reads that repository's month again, at a point per fifty
  commits.
- **`commits` and `actions` read back to their last run after a stop**, as
  `issues`, `outbound` and `issueevents` already did. `actions` never goes past
  thirty days. On that pass it reads up to ten pages of a hundred runs, keeps
  the newest thirty of each repository and, past those, only the runs that
  finished since, and lists the jobs of up to 300 runs a repository. All the job
  listings of one such pass together spend at most half of the budget above the
  reserve, with twenty a repository always allowed. The pass is not marked as
  run when it reaches the rate limit reserve, when a run listing fails, when a
  failure ends the job listings of a repository with runs still to ask about, or
  when a sink refuses its rows, and the next one reads the same span again. In
  the service it also goes on for the jobs it left. After a day of that it is
  marked as run, with a warning: what is still missing then needs a backfill of
  `actions`. A `-once` that meets the bound on job listings marks the family and
  logs a warning: every run listed has its row, and the jobs past the bound come
  only from a backfill. A repository with more than a thousand runs since the
  last pass has rows for the newest thousand, and the older ones come only from
  a backfill, with no warning. Before, it read runs of the last two hours: over
  the ten days to 2026-12-02, 28 of 32 eight hour windows held a repository with
  more runs than one page of thirty, up to 294.
- **A run listing that fails part way keeps the pages before it.** A `502` on
  the second page of a repository's runs discarded the first. The runs of the
  pages read are written now, and the failure is still reported.
- **A run whose jobs GitHub cannot list costs its jobs and nothing else.** The
  `actions` family reads a repository's runs newest first and stopped at the
  first one whose job listing failed. GitHub answered `502` to that listing for
  one run of kleidos-dev/meter 326 times, from 2026-11-24 to 2026-11-26, and for
  those 41 hours that run had no row, the runs behind it were not read, and the
  repository's `gh_workflow_run_total` and cache were not written. A backfill
  would have stopped there every time. Every run listed is written now, and the
  jobs of the others are still read; after three refusals in one repository the
  pass stops asking for jobs. It is still reported as a failure and the run is
  asked for again by the next sweep.
- **A sweep reads fifty failed job logs per repository, not ten, and says when
  it stops there.** Between 2026-11-21 and 2026-12-02, 28 passes stopped at ten
  and 43 failed jobs near them were never read, with nothing in the log.
- **An alert that was fixed stops counting as open.** `gh_dependabot_alert` and
  `gh_code_scanning_alert` had a row for a group only while it had an open
  alert, so when its last one was fixed nothing was written again and the newest
  row, which the tile and the two bar charts read, went on saying it was open.
  Measured on 2026-12-02 over thirty days: "Open alerts" read 68 Dependabot and
  76 code scanning alerts where 43 and 3 were open. Each group seen in the
  alerts a sweep reads now gets a row, 0 when none of them is open, at no extra
  request: about 72 rows a sweep on that account where there were 6. "Alerts by
  severity" and "Alerts by ecosystem" draw those groups as a bar of 0, and a
  severity with nothing open is drawn as 0 in "Open alerts over time" from the
  first sweep after upgrading; what is already stored keeps its gaps.
- **A charge listed twice is added up.** A repository deleted and created again
  under its name is two lines of GitHub's usage report with one name, and
  `gh_billing_usage` and `gh_org_billing_usage` kept one of the two. Measured on
  kleidos-dev/meter: four rows of November 2026, one of them 645 Actions minutes
  beside another of 767. The two months a sweep reads are corrected by the first
  one; older ones need a backfill of `billing`.
- **A billing walk reads every month once, whatever the day.** Months were
  counted back from the day of the walk, and Go reads November 31 as December 1:
  from the 31st of December a walk asked for December and October twice and
  never for November, September, June, April or February, and from the 29th or
  30th of any month it skipped February. A backfill run on one of those days
  wrote nothing of the months it skipped and recorded itself complete: run
  `-backfill -families billing` again. A sweep reads two months, and on the 31st
  of May, July, October or December, or from 29 March (30 March in a leap year)
  to the end of that month, it read the current one twice and the month before
  not at all; the next month's sweeps never read it again. A service already
  running had read that month until then and can lack only its late corrections;
  one first started on such a day needs the same backfill for the whole month.
- **The dependency photograph is read as a report.** The `deps` family, off by
  default, read the SBOM with one call that GitHub said would not be accessible
  after 2026-11-13. It still answered on 2026-12-02, but a 404 from it would
  have read as a repository with no dependency graph, and nothing would have
  said so. The family now asks for a report and fetches it, waiting at most
  fifteen seconds. Measured on 2026-12-02: the reports of three repositories
  were ready within two seconds, and for jmrplens/phonometry the report held the
  same 1,018 packages as the old call, the same number in each ecosystem and
  under each license. The report is downloaded from storage without the token.
  One that is not ready, or cannot be read, is a failure in the log, where a 202
  used to be taken as read. The family's next pass asks for the late report
  again, or for a new one if the repository moved, GitHub no longer holds it, a
  day has passed or the service was restarted. GitHub Enterprise Server, whose
  documentation up to 3.21 has only the old call, is still asked that way. The
  rows are the same. A photograph costs one core request or more on top of its
  one of `dependency_sbom`.
- **A renamed repository listed by its old name is read with the token.** GitHub
  answers a read under an old name with a 301 to the repository's number, on its
  own host. The dependency family's read of the head and the job logs followed
  it without the token, so a private repository was a 404 and a public one was
  read from the anonymous budget of sixty requests an hour, which the client
  then kept as its own budget. Measured on github/hub on 2026-12-02: the 301s,
  and the limit of sixty. A redirect that stays on the API now keeps the token.
  One to storage is still followed without it. Behind a proxy that is the base
  URL and leaves GitHub's own address in the redirect, that read still goes
  without the token, as it has to, and the anonymous budget in its answer is no
  longer kept as the token's.
- **A failed download no longer puts its signed address in the log and the
  stores.** A job log, and since this release an SBOM report, is read from an
  address in object storage that is its own credential for a few minutes. When
  storage could not be reached, the error quoted that address whole, and the
  error goes to the log and to the `error` field of `gh_collector_family` in
  every store. It now names the path that was asked for, and the cause as
  before. A redirect to an address that does not parse, and an answer whose
  status line or headers do not parse, are no longer quoted, and a refusal of an
  SBOM report by storage is reported by its status alone, since storage may
  quote the signature in its explanation. For job logs this was so in 2.8.0 too.
  An address already written has expired.
- **"Workflows that keep failing" lists workflows that fail.** It counted every
  conclusion but success, so a workflow its own condition skipped 349 times in
  350, and that never failed, headed the table at 99.7%. A run canceled by
  concurrency or skipped decided nothing, as the success rate has always read
  it, and is now in neither column, in all five dashboards.
- **"Commits behind a red branch" lists commits where a run failed.** GitHub
  marks a commit red when a check was only canceled, and the table counted every
  run that was not a success, so in 12 of the 25 rows it showed on 2026-12-02 no
  run had failed. A run canceled or skipped is not counted now, except a
  canceled one that holds a failed job. A run that was re-run is one failed run,
  where each attempt used to count. The Run link and the run number were taken
  apart from each other, and could name two different runs: over thirty days
  they did in 105 of the 194 commits the query matched with more than one run.
  Both are now the newest failed run's. This is in the InfluxDB and PostgreSQL
  dashboards, the two that draw the table.
- **"Workflows that never ran" is now "Workflows idle in the range".** The query
  has always read the dashboard's range alone, and 43 of the 79 workflow files
  it listed over thirty days had runs in the same store: a release workflow is
  there in any range without a release. The description said each was dead or
  waiting on a trigger that no longer fires. It now says that the list follows
  the range, that it goes back only as far as the runs collected, and that a
  reusable workflow has no run of its own when another one calls it. The rows
  are the same.
- **`-setup` writes a service that can start.** `-config` has a default of its
  own, `config.yaml`, so a plain `ghchronicle -setup` wrote in the directory it
  was run from and named that relative file in the unit. A system service starts
  in `/`, and systemd 257 says it ignores an `EnvironmentFile` that is not
  absolute. Without `-config`, the file now goes where the system keeps it:
  `/etc/ghchronicle` as root, the account's own configuration directory
  otherwise, `%APPDATA%\ghchronicle` on Windows. A path given with `-config` is
  made absolute. The directory of the state file is created as well: systemd 257
  refuses to start a unit that names a missing one as writable (exit 226).
- **`-setup` keeps the credentials that were typed.** They were written only
  along with a new service, so answering no to it, or to replacing the one
  already there, threw them away. `ghchronicle.env` is now always written, after
  asking if one is there, and always as a new file that only its owner can read
  (Windows keeps no such mode, and `-setup` says so there). Its values are
  quoted when they need it, so that a shell and systemd read the same thing: a
  connection string with an `&` or a `$` in it used to break in a shell. The
  command `-setup` ends with now loads that file; before, it failed with
  `GITHUB_TOKEN is unset`. Every other command still reads `config.yaml` in the
  current directory unless `-config` is given, and `-setup` now says so.
- **An Elasticsearch dashboard published by the binary has data.** The
  datasource it creates filtered on a field called `time`, and the documents
  carry `@timestamp`. Its index pattern is now lowercased, as the sink does to
  every index it names. The next publish corrects the datasource; one named in
  `grafana.datasource.uid` is left as it is.
- **`-setup` writes an Elasticsearch prefix the dashboard reads.** It wrote
  `ghchronicle-`, the sink adds its own hyphen, and the panels never read the
  index that made, `ghchronicle--gh_repo`. It now writes `ghchronicle`, and
  publishing with any other prefix prints a warning (capital letters do not
  count: the sink lowercases them). **If `-setup` wrote your configuration,
  changing the prefix is not enough**: the write ledger would not send the rows
  already written again. Stop the service, reindex each `ghchronicle--X` into
  `ghchronicle-X` (that keeps the document ids), change the prefix and start it.
  Until then the dashboard stays empty.
- **The write ledger forgets what no later sweep can offer.** A row stamped with
  the sweep's own clock was remembered for thirty days though its identity never
  comes back. They were about half of it: 3.38 million entries in production
  against a limit of four million, in memory and in a 67 MB file rewritten up to
  every five minutes. Within one process each sweep now forgets those of the
  sweep before; the last sweep before a stop, and a one-shot run, still leave
  theirs for the thirty days. What an older release left in the file ages out
  over the month after upgrading, so the file shrinks over that month, and the
  memory at the first restart after it.
- **The write ledger is saved hourly.** Rewriting that file whole was about 120
  times and 8.1 GB a day, to keep about 2 MB of new records. It is now saved
  every five minutes for the first hour after a start and hourly from then on,
  and once more at a clean stop. A save that fails is tried again after five
  minutes. A process killed outright offers again about the last hour's rows at
  most. A store that keeps one row per identity takes them as the same rows; the
  SQL file, which appends, holds them twice. The cache file still saves every
  five minutes.
- **A value that changes and changes back around a crash is sent.** The ledger
  file could still hold the value before the last one when the process was
  killed. If GitHub's value then went back to it, the row was held back as
  already sent and the store kept the wrong one. A row already known whose value
  changes is now added to the end of the file at once.
- **Two failures that were not are no longer reported.** `totals` logged an
  error when its query of ten counts met GitHub's timeout, with all ten read one
  by one right after; and `issues` logged one for a repository deleted since the
  hourly listing, which every other family reads as nothing there.
- The migration check that compares every measurement's tags with the recorded
  ones now covers `gh_dependency`, `gh_dependency_license` and
  `gh_dependency_change`. No tag changed.
- Dependencies are at their latest releases: the GitHub Actions, GoReleaser
  2.20.3, cosign 3.1.6, govulncheck 1.10.0, markdownlint-cli2 0.24.2, Node
  26.14.0, pnpm 12.25.1, the site's packages, the base image, and the stores of
  the containerised suite, which now runs PostgreSQL 19. TypeScript stays at 6,
  the newest `astro check` accepts. Three overrides close the four advisories
  `pnpm audit` listed, all in tools that build or lint the site.
- **The compose file's PostgreSQL is 19.** A volume that 18 wrote is refused by
  19 and left as it was, so a file already in use keeps working until its image
  is changed. The [Docker
  page](https://docs.jmrp.io/ghchronicle/install/docker/#from-postgresql-18-to-19)
  has the commands that carry the data over, run as written from 18.7 to 19.0.
- Known and not changed: two runs of one workflow with one actor and one
  conclusion that finish in the same second are one row, since GitHub dates a
  run to the second and the tags do not name it. Measured on 2026-12-02: 185 of
  the 9,757 runs a first sweep of this account reads, and 5 of 1,789 over the
  three and a half days before. Telling them apart changes what a stored row is
  keyed by, which needs a migration of its own. Of the security alerts, a group
  none of whose alerts is among the newest hundred, an alert whose advisory
  changed severity, and a repository whose feature was switched off, get no 0,
  and neither does any group of a repository past a hundred alerts in a sweep
  where GitHub refuses the list of open ones. Their last count stays until it
  leaves the range or, through OTLP with `repeat`, until the next restart.
  `joblogs` keeps no memory of what it read, so about half of its downloads are
  repeats, and a failure GitHub lists after it has left the window (twice the
  cadence) is not read. The launchd agent and the Windows task that `-setup`
  writes do not load `ghchronicle.env`, so on those two systems the service
  still needs the token set another way. An SBOM report that takes longer than
  fifteen seconds is asked for again by the next pass only if the repository's
  head has not moved; a repository whose head moves between every two passes and
  whose reports are all that slow is reported as a failure each time and gets no
  dependency rows.
- Not verified: the pass of `actions` after a long stop against production; for
  the SBOM, the fallback to the old call against a real GitHub Enterprise
  Server, what GitHub will answer to that call once it is closed and a report
  that takes longer than fifteen seconds, which was only tested with the fake; a
  private renamed repository on GitHub itself; the Elasticsearch fixes against a
  live Elasticsearch and Grafana, the PowerShell command on a Windows machine
  and the quoting in a real zsh; and a run whose jobs GitHub refuses, against
  GitHub itself, since the run above was deleted with its repository, so only
  the fake one answers that way; object storage quoting a signature in a
  refusal, which is taken from S3's and Azure's documented error fields and was
  only tested with a fake.

## 2.8.0 - 2026-11-21

- **A section of the dashboard for organisations.** Listing an organisation in
  `targets.orgs` collected its repositories and nothing it says about itself.
  A new `orgs` family writes `gh_org`, one row per organisation stamped at the
  sweep: its members and how many own it, teams, outside collaborators,
  invitations, Copilot seats against the ones used this cycle, whether it
  requires two-factor authentication, its plan, its repositories, self-hosted
  runners, Actions secrets and variables, webhooks, installed apps, projects,
  custom properties and what its repositories hold in the Actions cache. Most of
  it answers an owner alone: measured on conda-forge on 2026-11-21, where this
  account is a member, nine of the parts were refused, and a refused part
  leaves its fields out rather than writing a zero. Every part answered 304 to
  `If-None-Match` on kleidos-dev, so the family runs hourly at no cost while
  nothing moves. The new Organizations section, after Cost, draws two tables of
  it in every store but Graphite.
- **An organisation's bill, apart from the account's.** A repository an
  organisation owns is billed to the organisation, and the account's usage
  report never names it: on 2026-11-21 kleidos-dev had burned 1,866 Actions
  minutes that month, none of them in the account's report. The `billing`
  family now reads `/organizations/ORG/settings/billing/usage` for each listed
  organisation into `gh_org_billing_usage`, a measurement of its own because it
  is another bill that somebody else pays, and the Cost panels add up
  `gh_billing_usage` alone. The Organizations section draws it the way Cost
  draws the account's: spend in range, cost and Actions minutes over time by
  organisation, and usage by repository linked to the bill. Only an
  organisation's owners may read it, and to anyone else it is a month with
  nothing in it, not a failure.
- **What the configuration collects is no longer work elsewhere.** The
  searches behind `gh_external_contribution`, `gh_upstream_repo` and the three
  `_elsewhere` totals left out the account's own repositories alone, so a pull
  request in an organisation the configuration collects whole was written once
  by the repository families and again as work sent elsewhere: 33 of the 134
  pull requests of this account on 2026-11-21, all in kleidos-dev. They now
  leave out each listed organisation and each named repository as well, with
  `-user:` and `-repo:`, which GitHub took seven at a time without complaint.
  An organisation the account belongs to without listing it still counts as
  elsewhere, and the tag `own` keeps meaning the account owns the repository,
  since it is part of each row's identity. Rows written before this release
  stay where they are: the merged items of a collected organisation already
  stored as work elsewhere keep their rows until the two tables are dropped and
  read again.
- Verified against GitHub: kleidos-dev listed and
  conda-forge/phonometry-feedstock named wrote a `gh_org` row with every count,
  48 daily rows of kleidos-dev's bill in `gh_org_billing_usage` and none in
  `gh_billing_usage`, and no work elsewhere in kleidos-dev.
  Not verified: an organisation with a Copilot seat of its own, and the
  Organizations tables on a configuration whose every organisation the account
  is only a member of, where InfluxDB and PostgreSQL refuse the columns no row
  has written; kleidos-dev has no seat, and this account owns it.

## 2.7.3 - 2026-11-21

- **A fork's history is read from when the account forked it.** 2.7.2 asks
  GitHub for a fork's commits filtered by the account, and GitHub filters by
  walking the history, so a fork's whole history is a walk of its upstream's.
  The backfill that refilled this account's commits after 2.7.2 met the
  gateway's timeout on jmrplens/winget-pkgs at the smallest page: its first
  six commits took 9.3 seconds unbounded, where bounded by the fork's creation
  the same page took 3.0 seconds and held the same eleven commits. Nothing in
  a fork from before it was created is the account's work there, so a history
  filtered by author now starts at the repository's creation, which the
  listing that finds it already carries.
- **A line chart writes its counts out, as a bar chart does since 2.7.1.** The
  same rounding of `short` with no decimals gave "Commits per week" an axis of
  2K 2K 2K 1K 1K once the forks no longer filled it with their upstreams'
  commits and its counts fell to the low thousands.

## 2.7.2 - 2026-11-17

A fork's commits are the account's commits, and every GraphQL query has a
smaller one to ask when GitHub gives up on it.

- **A fork counts the account's work and not its upstream's.** A fork's
  default branch is its upstream's history, synced in. The forks under
  `targets.repos` had put six to seven thousand commits a week by other people
  into "Commits per week", and their authors into "Commits by author". In a
  fork, `gh_commit` now holds the account's commits alone: GitHub filters the
  history by the account's node id before it answers, so a fork costs a page
  however long its upstream is (jmrplens/renovate's default branch held
  27,158 commits on 2026-11-17, none by the account). `gh_commits_week`
  writes the owner's commits as `commits`, and a fork writes no
  `gh_commit_punchcard`, which GitHub does not split by author.

  A store keeps what an earlier release wrote. The weekly rows rewrite
  themselves within a year, since each week is one row. The upstream commits
  in `gh_commit` and `gh_commit_check`, and a fork's last punch card, stay
  until they are removed. PostgreSQL can delete a fork's rows by `full_name`.
  InfluxDB 3 deletes whole tables only, so its way is to drop `gh_commit`,
  `gh_commit_check` and `gh_commit_punchcard` and backfill the `commits` and
  `stats` families, which GitHub serves whole.

- **A query that pages nothing is asked in parts when GitHub gives up on it.**
  The account query, a year of contribution history and the achievement counts
  are each made of parts that answer on their own. When GitHub's gateway gives
  up on the whole, each half of the parts is asked on its own, down to a part
  a query, and the answers are read into one. The account query took more than
  six seconds 114 times and met the gateway's 502 three times in the
  production proxy's log to 2026-11-16. The commits past the first hundred
  of several pull requests, read for the Pair Extraordinaire count, are asked
  in halves of the batch the same way.
- **Planning pages its labels and milestones.** It asked one page of sixty
  labels and thirty milestones, which met the gateway's timeout twice in
  11,247 asks. It now pages both and asks a page GitHub could not finish
  again at half the size. It reads every label, where it read the first sixty,
  and the thirty milestones updated last, as before.

## 2.7.1 - 2026-11-17

A look at every section of the dashboard against the account's own store after
2.7.0 found two tables drawing rows that were stored correctly and read wrongly,
two ways numbers were written that misread, and one search GitHub kept giving
up on.

- **Contributions by year lists each year once.** The history family writes
  the year in progress as a row a day, stamped at the start of each UTC day and
  marked partial, and a past year as one row. The InfluxDB and PostgreSQL
  query listed every row it found, so the year in progress was a row for each
  day the family had run: sixty rows of 2026 in production on 2026-11-17.
  Each year is now read as its newest row, as Elasticsearch, Graphite and
  Prometheus already read it.
- **The advisory tables say when each advisory was opened.** "Security
  advisories" and "Advisories reported" showed the row's own date as When, and
  an advisory still in triage or a draft is a daily snapshot stamped at 00:00
  UTC, so every open report read 00:00 of the same day. They now show Opened,
  when it was reported, to the second, and Published or closed, empty while it
  is neither. Opened is the row's date less `seconds_open`, which is negative
  on the day an advisory is opened, since the row is stamped before it
  existed. 2.7.0 clamped that to zero after its review, and so lost the hour
  of every report opened that day; this release writes it as it is again.
  Elasticsearch cannot subtract one field from another and has neither column,
  which its description says.
- **Every paged GraphQL walk asks a page GitHub could not finish again at half
  the size.** The search for the account's pull requests and issues in other
  people's repositories reads a hundred items a page, each with its
  repository. From 2026-10-17 to 2026-11-16 the production proxy logged
  fifteen of those pages answered with GitHub's 502 after 10.6 to 10.8
  seconds, and each ended the family's pass as a failure. Such a page is now
  asked again on the same cursor at half the size, down to six, as the pull
  request and commit walks already did. The same goes for every other walk
  that pages a connection and did not: the issue timeline's listing, which met
  the timeout twice in 14,958 asks; the discussion comments and the issue
  comments the account left elsewhere, which took up to 9.6 and 9.2 seconds;
  the repository's discussions and the stars given; and the two sources of the
  reported family. A query that pages nothing, the account's, the planning
  one and the totals' counts among them, has no smaller page to ask and hands
  the timeout up as before.
- **A bar chart writes its counts out.** Every count in a bar chart is a whole
  number, and `short` with no decimals rounded every tick between two
  thousands to the same label: the axis of "Pull requests by author" read 1K
  1K 1K 1K 2K, and its longest bar 2 K for 2,092. Counts on a bar are now
  written as the number itself.
- **Zero days reads "today".** Grafana writes a count of zero days as "0 day",
  which is what every repository, package or ruleset touched that day showed
  in Idle, Age or Last changed.

Looked at and left as they are: "Open alerts over time" falls to one alert on
2026-10-23 because one repository had an open alert that day, not because a
sweep was missed; and "Covered by the plan" above "Gross" in Cost is GitHub's
own figure, a discount 25 cents larger than the gross of one SKU.

## 2.7.0 - 2026-11-17

GitHub's security advisories, in both directions: the reports sent to the
account's repositories, whatever became of them, and the reports the account
sent to other people's, found with no list in the configuration. Every
dependency moves to its latest release.

- **Two new families, `advisories` and `reported`, and two new measurements.**
  `advisories` reads `GET /repos/{owner}/{repo}/security-advisories` for every
  collected repository and writes `gh_repo_advisory`: the reports others sent
  through private vulnerability reporting, in triage, accepted, published or
  closed, and the maintainers' own drafts and publications. A report closed
  without publication is visible nowhere else. `reported` writes
  `gh_advisory_reported`, every advisory the account reported, authored, is
  credited in or collaborates on in a repository it neither owns nor collects.
  An advisory is dated when it was published or closed, and is a daily
  snapshot while it is in triage or a draft. Both run hourly; a list that has
  not moved answers 304.
- **No endpoint lists the advisories an account reported, so `reported` finds
  the repositories to ask.** Checked on 2026-11-16 against the whole GraphQL
  schema and REST's OpenAPI description 1.1.4: GraphQL has no repository
  advisories and no credits, and `/advisories?credit=` is ignored. A
  repository's own list shows its author every report in every state, so the
  family asks the repositories four sources name: the inbox's advisory threads,
  which arrive when a report moves and which `all=true` keeps listing after
  they are marked done; the issues and pull requests that involve the account
  elsewhere and the repositories GitHub says it contributed to, which hold a
  report still in triage that has notified nothing; and the reviewed global
  advisory database, read by update. Every repository that named one is kept
  in the state file, under `reported`, because inbox threads expire after
  months. Measured on this account, a first complete read cost 98 inbox pages,
  379 pages of the global database, 4 GraphQL points and 71 candidate lists in
  6.5 minutes; a sweep with no read on record reads the last thirty days of the
  inbox and the database instead, and a backfill reads both whole.
- **A new setting, `advisories.unpublished_details`, off by default.** An
  advisory that is not published describes a vulnerability under embargo. Off,
  its row keeps the GHSA, the state, the severity, the scores, the dates and
  the url, a page only its author and the repository's maintainers can open,
  and its `summary` reads `(not published)`; the CVE, the CWEs and the packages
  are left out. The `notifs` family wrote the title of an advisory's inbox
  thread, which is its summary, whatever any setting said; with this setting
  off it now writes `(security advisory)` there.
- **Two tables at the foot of the Security section, in all five dashboards.**
  "Security advisories" and "Advisories reported" list each advisory's newest
  row; Prometheus and Graphite say why they cannot. Both measurements have a
  Loki rendering once an advisory is published, withdrawn or closed, which
  makes twenty-four.
- **Every dependency to its latest release**
  ([#136](https://github.com/jmrplens/ghchronicle/pull/136)): pgx 5.13.0 and
  the golang.org/x modules; seven actions; GoReleaser 2.20.2 and syft 1.57.2;
  the base image digests; the documentation site on Node 26 and pnpm 12.21,
  with astro 7.4.12 and Starlight 0.43.1, and the pin on
  `@astrojs/markdown-remark` lifted now that 7.3.9 no longer breaks the code
  blocks; and the containerized suite against the latest release of every
  store, InfluxDB 3.12.2, PostgreSQL 18.7, Elasticsearch 9.5.6, Prometheus
  3.16.0, Loki 3.7.10 and Grafana 13.3.1 among them. The ready-made stacks take
  Grafana by `13.3`.

What production showed before the tag. The build of
[#135](https://github.com/jmrplens/ghchronicle/pull/135) and #136 ran on this
account's own server with `unpublished_details: true` and a new organization
under `targets.orgs`. Its first sweep wrote the three published advisories of
the account's one repository that has any, two of them private reports with
their reporters, and found every report the account had sent, in three other
people's repositories, with no list; `-migrate` had nothing to do, and every
panel of the InfluxDB dashboard answered against the store, the two new tables
included, with no panel failing or empty.

Left unproven: a report sent to a repository the account never otherwise took
part in is found only once it moves or is commented on, which is when its
inbox thread arrives. Nothing lists it before that.

## 2.6.5 - 2026-09-30

A check of 2.6.4 in production found that the read which writes each open pull
request and issue its row of the day asked GitHub for the fifty items of any
state updated last, so an open item that fifty others had moved past went
without its row, and that on the busiest repository the same read met GitHub's
GraphQL timeout every day and read half of what it asked for. The day's read
now asks for the open items themselves, reads what moved by date, and is
recorded for each repository.

- **Every open pull request and issue gets its row every day.** An open item
  is stamped at 00:00 UTC of each day it is open, and one nobody touches keeps
  its `updatedAt`, so the hourly read, which walks by `updatedAt`, never
  reaches it again; the day's read is what writes it. That read was one page of
  the fifty items updated last, of any state: in production, 3 of the 26 open
  issues of `jmrplens/gitlab-mcp-server` had no row for one to five days
  between 23 and 29 September, and on the 30th the oldest of them was 59th by
  `updatedAt`. No open pull request had lost a day. The first sweep of each UTC
  day now asks for the open items only, `states: OPEN` on both connections,
  and walks every page, sized from the open counts of the last totals and never
  more than twenty-five. The rows those days missed are not written after the
  fact: GitHub serves no past day's state of an item.
- **The day's read of what moved reaches back to the day before, whatever
  moved.** The fifty items of any state were also a net for what closed: the
  family is marked run when one repository failed and the others answered, so
  two failed sweeps in a row on one repository leave what moved between them
  outside the next window, and only the day's page read it again, while fewer
  than fifty had moved. The first sweep of each day now also reads everything
  that moved since a cadence before the repository's day's read before it, by
  `updatedAt` and every page. A close moves `updatedAt`: of the 1,136 closed
  pull requests and issues updated last in the account's 40 repositories, a
  hundred of each at most, none was updated before it closed,
  so a closed item is read by the hourly read after it, or by this a day later
  at most, and needs no reading after that, its row being dated when it
  closed. A repository with no day's read on record, which is every repository
  of a new state file and so of every run of the Action, reaches back a month,
  as the first sweep of actions does, and asks for a first page of fifty, the
  newest fifty of each kind that 2.6.4 wrote there whatever their age.
- **The day's read is recorded for each repository.** 2.6.4 recorded it for the
  family once every repository had answered. One repository that kept failing
  made every sweep take the day's read of every repository again, each
  reaching back to the last day they had all answered, which the read by date
  would have made a longer walk every hour; a backfill, which reads no open
  item it has no reason to, recorded it, so an open item last touched before
  the backfill's bound went without its row that day; and so did a pass
  stopped for want of budget, for the repositories it never reached. Each
  repository's read is now recorded when both of its reads answered, under
  `issues/<full_name>` in `last_full`; a state file 2.6.4 wrote is read by the
  family's record, and no further back than a month.
- **The busiest repository's day's read fits the gateway again.** Fifty pull
  requests of `jmrplens/phonometry` with their reviews and review threads met
  GitHub's ten seconds on every day from 19 to 29 September, 10.45 to 10.98
  seconds, and the read went on at twenty-five, half the page it was meant to
  cover. Its open read asks for its 10 open pull requests on a page of ten, and
  the read of what moved asks for pages of twenty-five, which answered there in
  3.2 to 9.5 seconds on eleven of those days and met the timeout once, on the
  19th, answering when halved to twelve. A page of 5, 10, 20, 25 or 50 costs 1,
  2, 3, 4 or 9 points, with the state filter or without it (asked with
  `dryRun` on 2026-09-30).
- **An item both of the day's reads find is written once.** An open item that
  moved in the day is in both. A store keeps one row either way, and the
  Reducer has reduced a batch to one row per identity since 2.6.2, but a sink
  that prints or streams what it is handed, stdout, the SQL file or Loki,
  would carry both. `sink.Distinct` keeps the later of the two.

`TestTheDaysReadWritesAnOpenItemFiftyOthersMovedPast` puts an open issue last
touched two months ago 160th, behind fifty-eight closed in the last minutes
and a hundred closed forty days ago, and fails on 2.6.4, whose day's read
writes it no row, where this one writes it one and writes the open issue both
reads find once. `TestTheDaysReadIsRecordedPerRepository` and
`TestABackfillTakesNoDaysRead` fail on the family's record, the first with the
repository that answered taking the read again, the second with the backfill
recording it. The tests of the query filtered to the open items on both
connections and walked to its last page, of the day's window reaching back to
the repository's day's read before it, to the family's record of 2.6.4 and to
a month, of the open items read in a repository the movement query says has
not moved while what moved is gated as before, and of `sink.Distinct` are new.
The fake GitHub of the end-to-end suites now answers a query filtered to the
open items with the open items of its fixture only.

Production has run this release since 30 September at 02:16 CEST. Its first
day's read, at 00:35 UTC, asked the 40 repositories for their open items in 41
queries and 45 points, the slowest answered in 4.8 seconds and the 10 open pull
requests of `jmrplens/phonometry` in 3.8, and no later sweep of the day asked
again. The next day's path was then taken by moving each repository's record
back a day: the open items were read the same way, and what had moved since
was read in the 5 repositories where something had, in 20 points, the slowest
in 8.3 seconds. Every pull request and issue open on GitHub had its row of the
day, 42 of 42, the open issue 961 of `jmrplens/gitlab-mcp-server` among them.

Not verified:

- The net for two failed sweeps in a row is tested as the window it reads, not
  by failing a repository twice against GitHub.
- What a closed item's row carries can change without moving its `updatedAt`:
  its reactions (16 of 200 reactions on 320 open items of `cli/cli`,
  `microsoft/vscode`, `kubernetes/kubernetes` and `golang/go` came after the
  item's `updatedAt`), and the name of a milestone renamed in its repository
  (`microsoft/TypeScript` issue 26306, last updated on 2018-08-08 when it was
  put in the milestone "Future", now called "Backlog"). An open item's row is
  rewritten by every day's read; 2.6.4's daily page also rewrote such a field
  on the closed items among the fifty updated last, and nothing rewrites it
  once the item has closed.

## 2.6.4 - 2026-09-30

A review of 2.6.3 in production on the day it was released: the service's
journal, the recording proxy's log of every request it sent GitHub, the stored
rows read against GitHub, every panel of the dashboards, and the repository's
issues, pull requests, workflows and code scanning. It found six code scanning
alerts open on main since mid-September, a repository whose pass failed each
time GitHub answered its artifact listing with a 500, a job log whose storage
was asked again through the API, a PostgreSQL dashboard that lists text in the
database's order rather than in InfluxDB's, five groups of tiles and a bar
gauge that draw nothing over a range no sweep reached, three commit walks that
took a GraphQL 503 for the end of the history and twelve that took GitHub's
GraphQL timeout for it, and a migration's copy that an InfluxDB before 3.2
keeps for good while ghchronicle said the server would purge it. Each is fixed
here, and so are the three Elasticsearch groups that 2.6.2 left without some of
their tiles over a range no sweep reached; the migration's copy is the
server's doing, and ghchronicle now says so wherever it matters, with what
removes the copy.

- **Six code scanning alerts are closed at their cause.** CodeQL's
  `go/incorrect-integer-conversion` stood at four lines of the card's
  accumulator and one of the Reducer: each read a field as a float64 and
  converted it to an int with nothing in between, and Go leaves converting a
  float that no int holds to the platform. On amd64 a repository written with
  1e19 stars drew -9223372036854775808 on the card, and a row whose `events`
  said 1e19 or an infinity set the running total of its series there. A field
  kept as a count is now read whole, an int64 staying one instead of passing
  through a float64, and a NaN, an infinity or a value no int holds is
  refused: the card leaves it out, and the Reducer weighs such a row as one
  item, as it weighs a row that says nothing. CodeQL 2.27.1, run locally,
  reports none of the five with the bound and reports the new reader when the
  bound is taken out. The sixth, `js/useless-regexp-character-escape`, was the
  documentation's parity check building a regular expression out of a code
  fence read from the page. It now matches the closing run with a fixed
  pattern and compares it with the opening afterwards, which is the rule the
  pattern stated, and a self-test that passes against the old check and the
  new pins it.
- **A 500 or a 503 from GitHub is asked once more.** GitHub answered the
  artifact listing of `jmrplens/jmrp.io` with a 500 seven times between 28 and
  29 September, on pages 1, 2 and 3, each after 8.3 to 8.5 seconds, and three
  more times on the 29th before these notes; each cost that repository's
  pass. It is the same slow listing whose 502s arrive after ten and a half
  seconds, giving up at the application's own limit instead of at the
  gateway's, and the client asked only a 502 or a 504 again. On the recording
  proxy's log from 11 to 29 September, 457,098 REST requests, GitHub answered
  50 with a 502, 2 with a 504, 9 with a 500 (those seven and two SBOM exports
  that timed out) and none with a 503. Of the 21 gateway errors asked again
  two seconds later since 2.6.0, 20 were answered. A 500 asked again by
  hand two seconds later answered 500 once more, one sample; it is asked
  again all the same, since a retry that fails costs a core request and eight
  seconds, as a 502's costs one and ten. So a 500 and a 503 now take the one
  retry a 502 and a 504 take, after the same pause, through the rate brake and
  with the same `If-None-Match`. A 501, a 505 and any 4xx are not asked
  again, and a GraphQL query is asked again by the rule of the next bullet.
  The 36 gateway errors 2.6.0 counted held eight that were not GitHub's: five
  the recording proxy answered for requests this client canceled on a stop,
  and three of the proxy's own failed lookups. The
  [API page](https://jmrp.io/docs/ghchronicle/api/#an-answer-github-could-not-finish-is-asked-once-more)
  now counts only GitHub's.
- **A GraphQL failure that is not GitHub's timeout is asked once more, and no
  longer ends a walk.** The client read every 5xx from the GraphQL endpoint,
  and every answer that was not JSON, as a query too large. The pull request
  walk, the co-authored walk and an aliased batch then halved their page or
  their batch for it, and the commit walk and the other walks took it as the
  end of what they could read, stopped there and reported success. GitHub
  documents its GraphQL timeout as a 502 or a 504 once a query has run for
  more than ten seconds, and the recording proxy's log from 11 to 29
  September agrees: of 66,821 queries GitHub answered 42 with a 502 after
  10.45 to 11.20 seconds and 9 with a 504 after 11.03 to 11.23. Three more
  were answered 503 after 0.70 to 1.08 seconds, on 13 and 18 September, each
  a page of a commit history 28 to 2,488 pages into its walk
  (`jmrplens/staged-recipes` twice, `jmrplens/Trilium` once), each charged a
  point, and each ended that repository's walk as though its history had run
  out. The query sent after each, the first page of another repository, was
  answered; none of the three pages has been asked for since. The log's three
  502s that came sooner than ten seconds carry no header of GitHub's: the
  proxy answered them itself. So only a 502 or a 504 that took the ten seconds
  is a query too large now. Any other 500, 502, 503 or 504 to a query is
  asked once more on the same page, two seconds later and through the brake,
  as a REST GET is, and a second failure, or an answer that is not JSON and
  is not that timeout, is a failure the collector reports: the next sweep
  asks again, and a backfill does not record the repository as walked. The
  [API page](https://jmrp.io/docs/ghchronicle/api/#an-answer-github-could-not-finish-is-asked-once-more)
  and the
  [troubleshooting page](https://jmrp.io/docs/ghchronicle/reference/troubleshooting/)
  say which answer is which.
- **A commit page GitHub's GraphQL timeout answers is asked again at half the
  size.** The commit walk asks fifty commits a page, each with the checks it
  carries, and never asked a smaller page. Of the 51 queries the recording
  proxy's log from 11 to 29 September holds answered with a 502 or a 504 after
  more than ten seconds, 38 were pages of the pull request walk, which already
  halves, one was a search of work in other people's repositories, and 12
  were pages of fifty commits, the last on 18 September: six of
  `jmrplens/phonometry`, sweeps reading the first month and walks, two of
  `jmrplens/winget-pkgs` and one each of `jmrplens/gitlab-mcp-server`,
  `jmrplens/kleidos`, `jmrplens/mcp-registry` and `jmrplens/ModBus_M5Stack`.
  Each ended its walk there as though the history had run out. The log holds
  no halved commit page, so the page was asked by hand on 29 September: the
  newest fifty commits of `jmrplens/phonometry` answered 502 after 10.9
  seconds, the same page at twenty-five answered in 4.8 seconds, the next
  twenty-five in 7.8 and twelve in 3.9. The walk now asks the same cursor
  again at half the page while it is larger than ten, fifty at 25, 12 and 6,
  as the pull request walk does, and carries on at the size that answered.
  What a sweep may read is counted in commits rather than in pages, so its one
  page of fifty becomes two of twenty-five and reads the span it was given
  rather than half of it. The
  [cost page](https://jmrp.io/docs/ghchronicle/api/cost/) says so.
- **A GraphQL timeout no smaller page gets past is a failure, not the end of
  the data.** The collectors read GitHub's timeout as "nothing here", the
  answer a switched-off feature or a renamed repository gives, so a walk with
  no smaller page to ask took it for the end of its data and reported success,
  and a backfill recorded the repository as walked: nothing past that page was
  read on a resume. The twelve commit walks above did. So, by the code, did
  the discussions, the issue events of a sweep and of a backfill, the labels
  and milestones, the stars given and the searches of work in other people's
  repositories, the merged pull requests' search meeting the timeout once, on
  28 September; and Branches, having halved its batch down to one repository,
  dropped one that still timed out as though it had no branches. Now the pull
  request, commit and co-authored walks halve their page, and an aliased batch
  and Branches their batch down to one, as before, and what still times out
  at the smallest, and every other walk or single query, returns the rows it
  read together with the timeout. The runner writes those rows, logs
  `collector failed`, writes the family's `gh_collector_family` row with the
  reason `query too large`, and keeps the repository out of a backfill's
  checkpoint; a sweep reads it again on the next pass, since the commit, issue
  event and outbound windows reach two cadences back and the movement gate
  asks the head and the newest update rather than what the last pass read.
  None of the walks that now hand the timeout up halves: only the outbound
  search has met it, and the merged search answered the other 116 of its 117
  asks from 11 to 29 September in at most 5.3 seconds, and the other four
  searches all 468 of theirs in at most 3.5, so a smaller page is not its
  remedy. The comments left anywhere handed the timeout up already. The
  [API page](https://jmrp.io/docs/ghchronicle/api/#an-answer-github-could-not-finish-is-asked-once-more),
  the
  [backfill page](https://jmrp.io/docs/ghchronicle/how/backfill/#two-endpoints-that-needed-their-own-handling)
  and the
  [troubleshooting page](https://jmrp.io/docs/ghchronicle/reference/troubleshooting/)
  say what a timeout does now.
- **A request that got no answer is still not asked again, and a test says
  so.** The only such failure since 11 September was a name that could not be
  looked up, six times, three of them on 28 September on the way to a job
  log's storage. Each took ten seconds to fail, which is the resolver asking
  every server twice before it gives up, so the lookup had been asked again
  already. No refused connection, reset or TLS handshake timeout appeared, and
  Go's HTTP client already sends again a GET whose kept-alive connection
  closed before it was answered. Tests now hold a failed lookup, a refused
  connection, a reset and a handshake that timed out to one attempt each.
- **A job log's storage is asked again on its own.** A failed job's log is two
  requests: the API answers with a redirect, which is charged (the used count
  in the proxy's log moved by one on 8,484 of the 8,612 redirects it logged),
  and object storage sends the text from a URL signed for ten minutes. Go's
  HTTP client followed the redirect inside the API request, so a storage 502
  or 504 was asked again by asking the API for a new redirect, through the
  brake and paying for it, and a budget at its reserve did not ask at all. The
  client now stops at the redirect and follows it itself, one hop at a time
  and without the token, as before. A hop that answers a 500, 502, 503 or 504
  is asked once more on its own signed URL after the same pause, without the
  brake, since storage spends no budget. The limit of four hops is what it
  was.
- **The PostgreSQL dashboard compares text by its bytes.** InfluxDB orders
  strings by their UTF-8 bytes; PostgreSQL orders them by the database's
  collation, which on glibc under a locale such as `en_US.UTF-8` sets case and
  punctuation aside on its first pass. Measured against `postgres:18.6` on
  Debian, whose database is created as `en_US.utf8`, loaded with the
  containerised suite's sweep: "Pull requests by author" and "Reviewers" put
  "(ghost)" after "alice" and "bob", and "Commits by signature" put "VALID"
  after "unsigned", where InfluxDB draws both the other way round. The suite's
  `postgres:18.6-alpine` agreed with InfluxDB only because musl compares bytes
  whatever the locale is called. The translation of the dashboard's SQL now
  gives `COLLATE "C"` to every text key of an `ORDER BY`, of a window's
  `ORDER BY` and of a `MIN` or a `MAX`, and leaves numbers, flags and times
  alone, which PostgreSQL refuses a collation on; a key it cannot type stops
  the generator. Nothing changes in the database. The suite now runs the
  Debian image, on which three panels drew their rows in another order before
  and none does now, and a new containerised test asks PostgreSQL itself:
  every expression the dashboard sorts by without the collation is run again
  with it, and PostgreSQL refuses a collation on anything but text before it
  reads a row. Against the dashboard before the change 218 such probes of 103
  panels were answered, each a text left to the collation; now all 220 are
  refused. The
  [PostgreSQL page](https://jmrp.io/docs/ghchronicle/sinks/postgres/) says
  how the dashboard compares text.
- **The account's own tiles say "not read" over a range no sweep reached.**
  Community, Account, Since the account began, Sponsorship and the repository
  count of Repositories read the newest snapshot of the range, and over a
  range with no sweep in it they drew "No data" in all five stores, beside
  groups that said what the range lacked: InfluxDB answers no row with no
  frame and PostgreSQL with a frame with no fields, and the other three stores
  had been built to draw the same. Every store now answers one value per tile
  there. The SQL stores join the newest row to a row that is always there;
  Prometheus takes the largest series of the gauge, or NaN where there is
  none; Graphite keeps the series of nulls, with a fallback for a path never
  written; and Elasticsearch reads the newest document of one date histogram
  bucket a century wide, since asked for its empty buckets instead the
  datasource fails the whole panel with "index out of range [0] with length
  0". Checked on the containerised suite's Grafana 13.2.1 over 26 July to 25
  August 2025, every tile of the five groups reads "not read" in every store,
  the Elasticsearch Repositories group by the means of the next bullet. Over
  the suite's own range every store draws the fixture's values as before. The
  containerised check of tiles over nothing now also holds InfluxDB to
  drawing, over nothing, every tile it draws over the dashboard's range:
  comparing five stores that drew nothing had let these 21 tiles of five
  panels through. The
  [panels page](https://jmrp.io/docs/ghchronicle/dashboards/panels/) says so.
- **The Elasticsearch Repositories group draws its three tiles over a range no
  sweep reached.** Its stars and forks add up the newest document of each
  repository, which a terms bucket answers over nothing with no field at all,
  and a stat reduces every value with one calculation, so the group summed all
  three. Its repository count was read in a terms bucket of its own, which
  answered nothing there either, since in the century-wide bucket of the other
  snapshots Grafana 13.2.1 sums a field with no value to 0. So over such a
  range the Overview drew "No data" where the other four stores read "not
  read". The panel now makes the calculation per value in its own
  transformations: every field becomes a row of its sum and its count, the
  rows of one name are added up, the sum becomes no value where the count is
  0, and each name turns back into a field. The repository count is read as
  the account's other snapshots are, and two queries that answer only the
  names Stars and Forks, over any range, stand in for the table of
  repositories where it answers nothing. Checked on the containerised suite's
  Grafana 13.2.1: over 26 July to 25 August 2025 the three tiles read "not
  read" as in the other stores; over a repository with nothing in it the count
  reads 42 and the stars and forks "not read", as in InfluxDB and Graphite;
  over the suite's own range they read 42, 80 and 9 as before; and a scratch
  index of four repositories, one written twice and two with no star, read 37
  stars and 6 forks, their newest documents added up.
- **Runs in range, Downloads and Open alerts draw every tile in Elasticsearch
  over a range no sweep reached.** Each adds up the newest document of each
  repository, release or alert: the artifact storage and the cache, the
  download total, and the Dependabot and code scanning counts. A terms bucket
  answers that with nothing at all over nothing, and each stat added every
  value up, so Runs in range did not ask for its success rate, run duration and
  queue wait over nothing either, which a sum would have read as 0. Over such a
  range the three drew two tiles, one and "No data", where the other four
  stores drew seven, two and two, and each said so. They now go the way of the
  Repositories group: each value arrives as a series under its tile's name, and
  the panel adds up the values of each name and leaves no value where none was
  read. The newest document of each item is read in a date histogram bucket a
  century wide under the terms, since a newest-document metric right under the
  terms answers a table whose column is "Top Metrics" whatever the query and
  its alias, which would have made the artifact storage and the cache, or the
  two kinds of alert, one name before anything could add them up; beside each
  total a query answers only its name, over any range. The single values, the
  run and release counts, the success rate and the two medians, are asked in
  the century-wide bucket, where a count reads 0 over nothing and a mean or a
  median no value, which the tile draws as its panel's word for it. Checked on
  the containerised suite's Grafana 13.2.1: over 26 July to 25 August 2025 the
  three draw every tile as the other four stores do, "0", "none decided", "no
  runs", "no jobs", "not read", "no releases" and "none open"; over the suite's
  own range they read 2, 50%, 0, 4.33 mins, 47.5 s, 200 KiB and 75.5 MiB, 16
  and 2, and 1 and 2, as before; a scratch index of three repositories, two of
  them one name under two owners and one read twice, read 300 B, 30 B, 100
  downloads and 8 and 7 open alerts before and after; and over one repository
  with a Dependabot alert and nothing else Open alerts reads 1 and "none
  open", where it drew the one tile. The containerised check of tiles over
  nothing now excuses no panel, and the
  [panels page](https://jmrp.io/docs/ghchronicle/dashboards/panels/) no
  longer says three are left.
- **Each bar of Contribution mix (last year) says "not read" over a range no
  sweep reached.** The bar gauge draws four shares of the newest contributions
  snapshot, the one the Contributions tile of Account reads. Over such a range
  it drew "No data" in InfluxDB, PostgreSQL, Prometheus and Elasticsearch, and
  its four names with nothing beside them in Graphite, beside tiles that now
  say "not read": the checks of a value over nothing asked stats and gauges
  alone. It now takes each store's treatment of those tiles, Prometheus reading
  the largest series of each gauge and Elasticsearch making a field of each
  count with the Repositories group's transformations before the panel
  computes the shares, and every store maps a bar with no value to "not read".
  A review of the change found the stores disagreeing where the newest
  snapshot holds none of the four kinds and an older one in the range holds
  some: the SQL statement left out every snapshot whose four added up to 0,
  and Graphite's bars took the last share the range held, so InfluxDB,
  PostgreSQL and Graphite drew the older snapshot's mix beside a Contributions
  tile of 0 while Prometheus and Elasticsearch drew "not read". Every store
  now reads the newest snapshot, and a year with none of the four has no mix
  to draw. Checked on the containerised suite's Grafana 13.2.1: over 26 July
  to 25 August 2025 every bar reads "not read" in all five stores; over the
  suite's own range InfluxDB, PostgreSQL, Graphite and Elasticsearch read
  82.9, 9.8, 4.1 and 3.2 per cent as before, and "not read" beside
  Contributions 0 once a snapshot of 0 is written after the sweep's.
- **An InfluxDB before 3.2 keeps a migration's copy for good, and ghchronicle
  says so.** A migration clears an InfluxDB 3 table by deleting it, which the
  server turns into a rename and purges later on its own. The review took the
  purge to be missing up to 3.3. Measured on Core in throwaway containers, it
  begins at 3.2.0: 3.0.0, 3.0.3 and 3.1.0 start no deleter, ignore
  `hard_delete_at`, have no `system.tables` in `_internal`, and answer a
  delete of the renamed table with a 200 and a second rename, while 3.2.0 and
  3.3.0 schedule the hard deletion 72 hours out and carry it out as 3.4.0
  does. So 2.6.3's "before 3.4.0 may keep it until somebody drops it" was
  wrong both ways. The binary now reads the release from `/ping`. Before 3.2
  the plan says `set aside for good`, applying says it with the copy's name,
  and `-migrate` asks the server for every copy nothing will purge and lists
  each with the request that removes it once the server runs a release from
  3.2 to 3.9. That list holds copies the state file has forgotten too: a copy
  made before 3.2 keeps no hard deletion time through an upgrade (copies of
  3.0.3 and 3.1.0 opened by 3.2.0, 3.4.0, 3.9.13 and 3.11.5), so it stays
  after the upgrade as well. 3.2.0, 3.4.0 and 3.9.13 took
  `DELETE ...&hard_delete_at=now` for such a copy and dropped it from their
  catalog after the grace period, while 3.10.0 to 3.11.5 answer a 409 either
  way, which is why the request is sent on the way up. The
  [InfluxDB page](https://jmrp.io/docs/ghchronicle/sinks/influxdb/#before-32-the-copy-stays)
  and the [upgrading page](https://jmrp.io/docs/ghchronicle/install/upgrading/#migrations)
  say what stays and what removes it.
- **`-uninstall data` says which tables an InfluxDB keeps for good.** Each
  table it deletes is a rename, and its note said the server purges the
  renamed tables 72 hours later and refuses to be asked sooner. On 3.0 and
  3.1 neither is true, and on 3.2 or later a table a release before 3.2
  deleted is never purged either. The note now says, before `-yes`, which
  tables stay: every one on a server before 3.2, and from 3.2.1 on each that
  the server's system table shows with no hard deletion time, the question
  `-migrate` asks, with the request that removes it where the release takes
  one. 3.2.0's system table has no such column and answers the question with a
  500, and there the note says which tables stay cannot be read. The rest keep
  the note of the purge schedule, which now says the server refuses an earlier
  removal only from 3.10 on. Measured with a copy 3.1.0 made, opened by 3.4.0
  and by 3.2.0, and on 3.11.2.

Each change in behaviour carries a test shown to fail against the code before
it, run there again for these notes, in each change's own tree with everything
but its tests undone: a count no int holds on the card and in the Reducer,
where the old code drew and totalled -9223372036854775808; a 500 and a 503
followed by an answer, and twice in a row, where the old code asked once; a job
log's storage failing with each of the four statuses, twice, and at a spent
budget, where the old code asked the API for a new redirect or did not ask; a
GraphQL 500, 502, 503 or 504 quicker than the timeout followed by an answer,
and twice in a row, and the retry of one at the reserve, where the old code
asked once and read a query too large; an answer that is not JSON, and a 5xx
dressed as JSON, which it read as too large as well; a commit walk refused once
and twice, where it stopped at two commits of three and reported success; the
pull request walk refused once, where it asked again for 25 where it had asked
for 50; a commit page the gateway gave up on at fifty, where the walk stopped
at two commits of three and a sweep read none, each reporting success; a commit
page it gave up on at every size, where the walk halved it down to six and
reported success; the discussions, the issue events of a sweep and of a
backfill, the labels and milestones, the stars given and the searches of work
in other people's repositories cut short by the timeout, and Branches left with
one repository the gateway gave up on alone, each of which reported success;
the timeout read as nothing here; a backfill whose commit walk the gateway cut
short, which it recorded as walked; the three panels measured in PostgreSQL's
order; every stat value over nothing, which failed on the six statements and 21
values of the five groups in the SQL stores, their 21 Graphite series, 21
Prometheus queries and five Elasticsearch buckets; the Elasticsearch
Repositories group replayed over what its datasource answers, where over
nothing it drew none of its three tiles; every value of the contribution mix
over nothing, which failed on its statement in the SQL stores, its four
Prometheus queries and its Elasticsearch bucket, and its Elasticsearch bars
replayed over nothing, none of which drew; the mix over a newest snapshot
holding none of the four, which failed on the statement of both SQL stores and
on Graphite's four bars, drawn at 80, 10, 6 and 4 per cent; Runs in range,
Downloads and Open alerts replayed over what the Elasticsearch datasource
answers, over nothing and over documents, where the old panels drew none of
their tiles, since their values were the stat's own sum, which the replay does
not make; the same check of every stat value over nothing, which refused the
three for adding every value up; and the uninstall's note on a server before 3.2 and on one
upgraded from it. Where such a test calls something the old code lacks, a
helper, it was run there with that call stubbed. The tests of what did not
change, a 4xx, a 501, a 505 and each network failure asked once, a storage
refusal and a failed lookup of storage asked once, GitHub's GraphQL timeout
read as a query too large and asked once, the pull request and co-authored
walks and the aliased batches halving their page or batch for it and giving up
below the smallest, and the comments left anywhere handing it up, pass against
the old code and the new, as does the parity check's self-test. The tests of
what the plan, applying and `-migrate` say on a server before 3.2 call fields
and functions the old code lacks, and were not run against it; its plan said
only that a server before 3.4.0 may keep the copy until somebody drops it. The
containerised checks were run against the dashboards before each change when it
was made: the Debian PostgreSQL drew three panels' rows in another order, the
collation probes found 218 expressions of 103 panels left to the collation, and
InfluxDB drew no tile of five panels, 21 tiles, over a range no sweep reached;
with the Elasticsearch Repositories group no longer excused, the check of tiles
over nothing failed on both of its questions, and with Runs in range, Downloads
and Open alerts no longer excused, it found 226 of the 248 pairs of stores it
compares alike, where the new dashboard has all 248; InfluxDB drew no bar of
the contribution mix over such a range, and the stores disagreed about it; and
where the newest snapshot holds none of the four kinds, InfluxDB, PostgreSQL
and Graphite drew 80, 10, 6 and 4 per cent. The containerised suite passed on
this release, without a GitHub token, against InfluxDB 3.11.2, PostgreSQL 18.6
on Debian, Elasticsearch 9.5.3, `graphiteapp/graphite-statsd:1.1.10-5`,
Prometheus 3.14.0 and Loki 3.7.7, through Grafana 13.2.1.

Not verified:

- Production has run this release since 29 September at 17:08 CEST without its
  last six changes, the GraphQL retry, the halved commit page, the timeout
  handed up as a failure, the Elasticsearch Repositories group, the three
  Elasticsearch groups after it and the contribution mix, which have run in the
  tests and the containerised suite alone. By 23:10 GitHub had answered five of
  its REST requests with a gateway error, four artifact listings of
  `jmrplens/jmrp.io` and `jmrplens/phonometry` with a 502 after 10.4 to 11.0
  seconds and the workflow run listing of `jmrplens/winget-pkgs` with a 500
  after 0.88 seconds, and each was answered when asked again two seconds later;
  no collector failed, and GitHub answered every GraphQL query with a 200.
  Whether the artifact listing of `jmrplens/jmrp.io` answers a second attempt
  after a 500 is still not known: none came there, and the one asked again by
  hand answered 500 again.
- GitHub's REST API has not been seen answering a 503: none of the 457,098
  requests did, nor any since. It is asked again for what the status means, a
  server that could not take the request just then, as the three GraphQL 503s
  read: each came in about a second, and the query sent after it was answered.
- No GraphQL query has been asked again outside the tests. None of the three
  pages answered 503 has been asked for since, so whether a second attempt two
  seconds later is answered is not known, and GitHub has not been seen
  answering a query with a 502 or a 504 in less than ten seconds.
- The halved commit page was asked by hand on one repository, a page or two at
  each size. Whether a page of twenty-five, twelve or six gets past the
  timeout in the other five repositories that met it, or further back in
  `jmrplens/phonometry`, is not known. The walks that now hand the timeout up
  are held to it by tests against a stand-in for GitHub alone: of them only
  the outbound search has met it in production, once, under the old code.
- A refused connection, a reset and a TLS handshake timeout were not seen, and
  are not asked again; whether a second attempt would get past one is not
  known.
- No job log's storage has been seen answering a 500, 502, 503 or 504: the
  journal holds no such failure since 11 September. The retry of a hop is held
  by tests against a stand-in for storage alone.
- The collation was measured against PostgreSQL 18.6 on Debian under
  `en_US.utf8` and against the Alpine image. An ICU collation and other
  locales were not tried.
- Code scanning closes an alert when it next analyses main. The five Go
  alerts were checked with CodeQL 2.27.1 run locally; the JavaScript one was
  not run locally.
- The "not read" tiles and bars were drawn through Grafana 13.2.1 alone. A
  datasource that answers the Elasticsearch century-wide bucket over nothing
  otherwise would draw something else there, and the transformations that
  Runs in range, Downloads, Open alerts, the Elasticsearch Repositories group
  and the contribution mix make their values with were measured on that
  release alone.
- Every InfluxDB measurement above was made on Core, in throwaway
  containers. Enterprise has still not been sent a delete, and no copy has
  been removed with `hard_delete_at=now` on a server that holds real data.

## 2.6.3 - 2026-09-29

2.6.2 was tagged and never released. Its release workflow stopped at the
containerised suite, before anything was built or published: two tests of the
upgrade migration built their configuration without a GitHub token, so they
took the one in the environment, which the machine they were written on had
and the release job does not. Everything 2.6.2 changed ships here, as its
[section of the changelog](https://github.com/jmrplens/ghchronicle/blob/v2.6.3/CHANGELOG.md#262---2026-09-29)
describes: the five dashboards drawn and held to the same values across the
stores, and the upgrade migration that brings a store along when a release
changes a measurement's shape
([#96](https://github.com/jmrplens/ghchronicle/issues/96)).

- **The migration tests carry their own token.** They talk to the fake GitHub
  and to the stores in their containers, and need no real one; they now say
  so in their configuration, as every other test of the suite does.
- **The containerised suite runs without the maintainer's token.**
  `make test-e2e-docker` now clears `GITHUB_TOKEN` and `GH_TOKEN` for the
  suite, as the release and the scheduled job run it, so a local run that
  passes is the run the release will see.
- **The suite no longer depends on the host's free disk.** Run again that
  way, it failed on Loki and on a test that read Loki's refusals as
  Elasticsearch's: the disk of the machine that ran it had passed 90 per cent,
  and Loki's write-ahead log refuses every push past that threshold with
  "Ingester is shutting down" while its readiness check still answers ready.
  The suite's Loki runs without the write-ahead log, which nothing in a run
  outlives; the harness now pushes one line before it calls Loki ready, so a
  Loki that takes no write stops the start with Loki's own reason; the
  Elasticsearch check reads only the Elasticsearch sink's lines; and a
  migration test waits for carbon to write every file it was sent. The suite
  passed on the commit these notes are part of, at 90 per cent of disk.

Not verified: the release workflow itself on this tag until it runs; the
suite's clean run above is the reason to expect it through.

## 2.6.2 - 2026-09-29

A visual and cross-store review of 2.6.1 on the containerised stack: the five
dashboards imported into its Grafana 13.2.1, every panel of every store
photographed over the last thirty days, and the numbers of each panel read side
by side across the five stores, which the suite fills from the same fixtures.
It found eleven differences no description explained. Seven were defects of one
store's panel: a Prometheus table that drew seven rows for one repository, a
Prometheus bar chart that never drew, Elasticsearch stat tiles without their
units, an Elasticsearch deployment count of one against two, a table that asked
its question differently in two of the stores, pie slices all of one color and,
in two stores, all called "Events", and Elasticsearch series and columns under
the names its response parser gives them. Four were differences of number or of
row: InfluxDB estimating the medians PostgreSQL computes, a Graphite row for a
repository with nothing in the range, an Elasticsearch table without the
columns that say what it lists, and the Prometheus spend at exactly double,
which was the exporter adding up a point every store keeps once. Beside them,
what a reader sees: charts whose one point was not drawn, tiles with an empty
space where the number goes, tables that led with a flag or a date, raw values
and field names where the SQL stores draw words, fractional ticks under counts
and full names cut short. Comparing what the five stores draw then turned up a
few more of the same kind. The review is now a test: the containerised suite
replays what Grafana draws from each store's answer and fails when two stores
draw a panel differently for a reason the panel's own description does not
give.

A second round took up what the first had left open: tiles that left their
group over nothing in three stores, Graphite charts whose newest hour stood
past the right edge, a fold into other that only the SQL stores made, an
Elasticsearch table that drew a success rate under a title about wasted
minutes, Prometheus and Graphite tables headed in an order of their own, SQL
lists whose `ORDER BY` left ties each store broke its own way, and a fake
GitHub that answered every search with every item and left out a flag GitHub
gives every discussion category. Each is fixed, or said in the panel of the
store that cannot. The check grew with it: it now also holds the order of a
table's columns, the columns a store lacks, the order of the two SQL stores'
rows and every tile over nothing, and its list of excused differences went from
29 entries to 25, each naming only the stores that draw its difference.

The release also brings a store along after an upgrade, which is
[#96](https://github.com/jmrplens/ghchronicle/issues/96). A point is keyed by
its measurement, its tags and its time, so a release that takes a value out of
the tags leaves every row already stored under the old key, beside the new rows
for ever: 2.6.1 did it to `gh_discussion_comment`, and its notes left the
operator to drop the measurement and read it back with a backfill by hand. The
binary now carries the list of such changes, asks every configured store which
of them it still holds, and brings each store along the way that store allows,
on its own at start-up when nothing can be lost and on `-migrate -yes`
otherwise. The first start after an upgrade from 2.6.1 sets aside and reads
back the comments of a store that still holds `is_answer` as a tag, or names
that store at every start with the two commands that do it, as the entries
below say.

- **Elasticsearch stat tiles keep their units.** Grafana applies a panel's
  field overrides in the order they are listed, and a `byName` override matches
  the name a field carries when its turn comes. The units of a stat group are
  shared overrides addressed by the name each tile draws, and in Elasticsearch
  that name is given by an override of the store's own, a display name on the
  query, which came after them, so every unit was looked for under the name the
  response parser makes and was dropped. On the review "Time to merge" read
  194 K where the other four stores read 2.25 days, the time to review 82.8 K
  for 23 hours, "Run duration" 260 for 4.33 mins, "Queue wait" 47.5 for 47.5 s,
  "Artifact storage walked" 205 K for 200 KiB, "Actions cache" 79.1 Mil for
  75.5 MiB, and "Actions minutes", a count, $214. The success rate and the
  signed share kept theirs only because the store set them again after its own
  names. The overrides that name a field now come before every override that
  addresses it, in every store, and on the same stack the Elasticsearch tiles
  read 2.25 days, 23 hours, 4.33 mins, 47.5 s, 200 KiB, 75.5 MiB and 214.
- **"Every repository, ever" draws each repository once in Prometheus.** The
  table asks seven queries, one per column, and merges them. Each was a
  selector joined by `or` and `unless`, which hands the series back with its
  metric name, and a merge joins rows on every field the frames share, so seven
  metric names were seven rows for `hello-world`, each holding one number. Each
  query is now an aggregation over the labels the table draws, and the table
  reads one row with the numbers InfluxDB, PostgreSQL and Elasticsearch read.
- **"Languages starred" draws in Prometheus.** It sums
  `github_stars_given_total` by `language`, and the exporter kept only `user`
  on `gh_star_given`, so the grouping was one series with no label and the bar
  chart refused it with "Bar charts require a string or time field". That is
  the exporter's doing, for every account and not only the fixture's. The
  exporter now keeps the language, which is bounded by the languages GitHub
  recognizes: a series per language the account has starred in. The repository
  is still not kept, since that would be a series per star. The series made
  from `gh_star_given` carry `language` from this release on, so they are new
  series and the ones without it go stale. "Recently starred" reads the same
  gauges, so in Prometheus it has a row per language with the mean star count
  of the repositories starred in it, as its description and the
  [panels page](https://jmrp.io/docs/ghchronicle/dashboards/panels/) now say.
  A test that holds every label a Prometheus panel groups, joins or matches by
  to one the exporter keeps found one more: "Open the longest" grouped by
  number and author, which the exporter never kept, so those two columns were
  always empty. It now groups by the repository its description already said a
  row is.
- **Elasticsearch counts every deployment of an environment.** "Deployments by
  environment" bucketed the deployments of each environment and outcome by the
  address they put live, a url per deployment, so each bucket held one
  deployment and the table counted, and took the medians of, one address's
  deployments. On the review `github-pages` read 1 deployment and a To status
  of 0 s, where InfluxDB and PostgreSQL read 2 and 33 s from the same two. The
  counts and medians are now one query, bucketed by the repository's
  deployments page, one value for all of its documents, and the address a
  second one that keeps the address that sorts last, as `MAX(environment_url)`
  does in SQL; the panel merges the two. It reads 2 and 33 s.
- **"Workflows that keep failing" asks the same question in every store.**
  InfluxDB, PostgreSQL and Prometheus list a workflow once it has failed more
  than three times in the range, a failure being any conclusion but success.
  Graphite counted the `failure` conclusion alone and kept no threshold, and
  Elasticsearch listed every workflow that ran with its success rate: on the
  review the same two runs read no row in three stores, one failure in Graphite
  and a row of 2 runs at 50% in Elasticsearch. The threshold is now one
  constant all five queries read. Graphite drops the successful runs by the
  conclusion's node and keeps the groups past it, and Elasticsearch counts the
  runs and adds up the success flag while the panel works out the failures and
  their share, keeps the workflows past the threshold and the twenty with the
  highest share, the columns the SQL stores select. On the fixture, whose
  workflow failed once, no store that answers the panel lists a row; checked
  with the threshold set to zero, it read one failure in two runs, 50%.
- **Each event type is a slice of its own color and name.** "Events by type"
  answers a row per type, and Grafana colors a pie by field, so a column of
  counts was one field and every slice the same green in all five stores; in
  Graphite and Elasticsearch every slice was also named "Events", the display
  name of that field. The panel's last step now makes each row a field of its
  own, named by the type, in every store, and the fixture's three types are
  three slices in three colors, each under its name.
- **Elasticsearch shows the SQL stores' names, in their order.** The legends of
  "Time to merge over time" read `p50.0 seconds_to_merge` and
  `p90.0 seconds_to_merge`, and those of "Run duration over time"
  `p50.0 duration_seconds` and `p95.0 duration_seconds`, where the SQL stores
  read Median and the percentile; each percentile is now a query of its own
  under the SQL name. "Slowest steps" opened with a `full_name.keyword` column,
  the bucket that keeps two owners' repositories of one name apart, which is
  now hidden as every other table that buckets on it hides it. And an
  Elasticsearch table's columns came in the order the response parser met
  them, the buckets first, so nineteen tables led with a flag, a date or a
  kind, "Every repository, ever" with Fork and "Repositories" with Language
  among them. Every Elasticsearch table now ends with the order the InfluxDB
  statement selects its columns in: of the 66 that drew rows beside their
  InfluxDB twin on the stack, 39 headed the columns the two share in another
  order, and none does now.
- **"Open the longest" names each item in Elasticsearch.** The SQL stores list
  each pull request with its title, author and labels, and Elasticsearch listed
  a number and a repository. It now carries all three, and "Open issues the
  longest" its author and labels, each as a bucket of one value under the item,
  kept by the open time, so a title edited inside the range reads as it stands,
  as the SQL stores read it from the newest row; a document without the field
  is an empty cell. Fork is still absent, and the description now says why: the
  flag is `gh_repo`'s, and Elasticsearch cannot join it.
- **The exporter reduces a batch as the stores hold it.** The billing collector
  reads two months, and the fake GitHub of the containerised suite answers both
  with the same rows. InfluxDB, PostgreSQL, Graphite and Elasticsearch key a
  row by measurement, tag set and time, so each kept one of each; the
  exporter's reducer added up every point it was handed, and the Prometheus
  "Spend in range" read exactly double: $23.4 gross, $3.42 covered by the plan,
  $20 billed and 428 Actions minutes, against $11.7, $1.71, $10 and 214. The flaw was in every rule that reads more than one point:
  `count` counted and averaged a pull request offered twice as two, and
  `keepLast` kept the first of two readings stamped at one instant where every
  store keeps the last. The reducer now folds a batch into one row per
  identity before it reduces it, the later point's fields over the earlier
  one's, and the tile reads $11.7, $1.71, $10 and 214 in all five stores.
  Across sweeps nothing changes: a gauge is replaced by the next sweep's, and
  `total` remembers what it counted, now by the same identity. Reviewing the
  change found one more: `sum` added up `price_per_unit` across the days a SKU
  was billed, so the Prometheus Price column read the price times the days,
  0.024 for three days of Linux minutes where the SQL stores' `MAX` reads
  0.008. A sum now takes the highest price, as the
  [dating page](https://jmrp.io/docs/ghchronicle/how/dating/#the-reducer-and-what-it-makes-of-each-measurement)
  and the [Prometheus page](https://jmrp.io/docs/ghchronicle/sinks/prometheus/)
  say.
- **Every median in InfluxDB is exact.** "Queue wait" read 52 s in InfluxDB and
  47.5 s in PostgreSQL and Elasticsearch, from four jobs that waited 30, 35, 60
  and 65 seconds: InfluxDB estimated every median with
  `approx_percentile_cont`, a t-digest, where PostgreSQL computes the exact
  `percentile_cont`. The containerised suite carried it as an allowed
  disagreement, and no panel said so. DataFusion's exact `percentile_cont` is
  refused by InfluxDB 3 Core before 3.9.0 (3.8.3 answers "Invalid function"),
  and its `median` is exact but, over an integer column, an integer that reads
  47, so every median is now `median(CAST(x AS DOUBLE))`, which reads 47.5 on
  3.0.3, 3.9.0 and 3.11.2, and PostgreSQL asks `percentile_cont(0.5)`. The
  95th percentile of the run duration and the 90th of the time to merge are
  still estimates in InfluxDB, and both panels now say so. On the stack the
  tile reads 47.5 s in InfluxDB, PostgreSQL and Elasticsearch, and every panel
  with a median that answers there reads the same in the two SQL dashboards.
  Graphite reads 50 s, from what its storage kept, as its description says.
- **Graphite draws no row for a group with nothing in the range.** "Discussion
  answers" listed `someone_else` with 0 comments beside the two repositories
  commented in during the thirty days; its one comment was seventy five days
  old. Graphite answers for every path that exists, a series with nothing in
  the range as a row of nulls, and `isNonNull` turned the nulls into zeros
  before the grouping, so the `removeEmptySeries` around the table no longer
  saw an empty series. Every Graphite table and bar chart that counts per group
  now drops those series first; "Ruleset changes", which drew a version from
  outside the range with 0, was the other one the stack showed. A stat keeps
  its zero, since there a range with nothing in it is a count of 0, which is
  what `COUNT(*)` answers too.
- **A count over nothing reads 0 in every store.** Comparing what the five
  stores draw found "Undecided runs" missing from the Graphite and
  Elasticsearch tiles, where the SQL stores read 0, and "Issues closed" missing
  from Elasticsearch: Graphite has no series for a path it has never held, and
  an Elasticsearch terms bucket keeps no term without a document. A Graphite
  count now falls back to a constant 0 when nothing matches, and `asPercent`
  over two of them reads 0 of 2 as 0 and 0 of 0 as nothing, measured against
  graphite-web 1.1.10; an Elasticsearch count asks for its empty buckets and
  reads 0. The Releases tile of "Downloads" was the last Graphite count without
  the fallback. A median or an average over nothing has no number, and a wrong
  one is worse than none: the Elasticsearch plugin of Grafana 13.2.1 reads the
  percentile of an empty terms bucket as 0, so such a tile is asked another
  way, which the entry on every tile of a stat group, below, describes.
- **A chart draws a series of one point.** Every time series panel drew its
  points `never`, and a line needs two, so a series whose range held one value
  drew nothing while its legend read the value: "Time to merge over time" was
  an empty grid in all five stores, and a snapshot written once, the star and
  fork counts, artifact storage and the rate budget, was one in Graphite and
  Elasticsearch. The points are now `auto`, which Grafana draws while they are
  fewer than the plot has room for, and the single merged pull request, the
  Graphite and Elasticsearch star count and the rate budget each draw their
  point, at a month and at a year. Four Graphite charts read "Data outside
  time range" instead: graphite-web had moved their one point past the end of
  the range, which the Graphite buckets below put right.
- **A tile with no number says what the range lacked.** A median or a share
  over a range with nothing to measure has no number, and Grafana drew the tile
  as an empty space under its label: "Time to close an issue" in InfluxDB,
  PostgreSQL and Graphite, and in Prometheus the success rate, the signed share
  of commits and the webhook failure rate gauge. Each such value now carries
  words, as the review wait already did with "no human review": "none merged"
  under the time to merge and the lines per pull request, "no issue closed",
  "none decided" under the success rate, "no runs" and "no jobs" under the run
  duration and the queue wait, "no commits" under the signed share and "no
  deliveries" on the gauge. Grafana draws a no-value text in the color of the
  field's lowest threshold, which is red for the success rate and the signed
  share, and "none decided" is not a failed build, so the words are a value
  mapping in the color of the text. On the stack the tile reads "no issue
  closed" in the three stores, and the Prometheus ones "none decided", "no
  commits" and "no deliveries".
- **Every tile of a stat group is drawn over nothing, in every store.** Over a
  range or a repository with nothing in it, the SQL stores draw every tile of
  a group, a count as 0 and anything else as the words its panel gives a
  missing value. Graphite, Elasticsearch and Prometheus left such a tile out:
  a Graphite path nothing was written to answers no series, an Elasticsearch
  bucket with no document is not returned, a Prometheus aggregation of no
  series is an empty answer, and Grafana draws no tile for a field that is not
  there. Over a repository with nothing in it, eighteen tiles were missing
  from Graphite and twenty from Elasticsearch. Graphite now falls back, value
  by value, to a series with nothing in it, which the tile draws as the SQL
  stores draw null, and a count to 0 before that. Prometheus adds `vector(0)`
  to a count and `vector(NaN)` to any other aggregation. Elasticsearch takes a
  median, an average or a sum over one date histogram bucket a century wide,
  which the datasource returns whether a document falls in it or not:
  measured against Grafana 13.2.1, its median or average reads null with
  nothing in it, where a terms bucket reads the median of nothing as 0, and a
  sum, which is 0 over nothing in any bucket, is kept only where a count
  beside it is not 0. A total of nothing is null in SQL too, and a group whose
  every value was one, the traffic or the open alerts of a repository without
  any, drew a panel with nothing in it at all, not even the names, in all five
  stores, since Grafana sizes a tile's text by its value; each total now says
  what the range lacked, "no traffic", "not read", "no releases", "none open"
  or "no usage". Over a range no sweep reached, Graphite drew "Community",
  "Account" and "Since the account began" as such empty panels, and
  Elasticsearch the four names of "Sponsorship" with nothing beside them; the
  four read "No data" in every store now, as the SQL stores do with no row to
  read. In Prometheus a share whose part had never been seen read the words for
  nothing, "no commits" beside a count of 57; the part falls back to 0, and a
  test puts such queries, through promtool inside the stack's Prometheus, to
  series the fixture never makes. One case is left, in Elasticsearch, and its
  four panels say so: a value added up from the newest document of each
  repository, release or alert still leaves its group over nothing, because the
  datasource answers a 500 for the whole panel on a newest-document aggregation
  over an empty bucket, and in "Runs in range" the success rate and the two
  medians leave it beside the byte totals, since that panel adds each value up
  and would read nothing as 0. The containerised suite asks every stat and
  gauge of the five dashboards about a repository with nothing in it and over
  thirty days that ended more than four hundred days ago, and holds the stores
  to drawing the same tiles with the same words: on this release 228 pairs of
  stores were compared on a group, 198 of them alike and the rest excused by
  the words of those four Elasticsearch panels. The
  [panels page](https://jmrp.io/docs/ghchronicle/dashboards/panels/) says what
  each tile reads over nothing.
- **The series of a state or a reviewer take the SQL stores' names.** Graphite's
  path node, Elasticsearch's bucket and Prometheus's label drew the raw value,
  `MERGED`, `OPEN`, `true` and `false`, where the SQL stores draw Merged,
  Closed, "Open that day", Bot and Human, and the colors and the line the SQL
  stores pin to those words missed them: the merged bar of "Pull requests over
  time" was yellow in Graphite, with the open count stacked on it as a bar.
  The three stores now draw each value under the SQL word, and Graphite and
  Elasticsearch draw Merged in purple beside the orange "Open that day" line,
  and Bot and Human.
- **Graphite's "Contribution totals" reads as the other stores do.** It drew a
  row per field under Field and Value, each named by the path's last node,
  `pull_requests` and `restricted` among them, in the alphabet's order. It now
  reads Commits, Pull requests, Reviews, Issues, New repositories and Private
  under Metric and Last year, with the numbers the other four show.
- **Counts tick in whole numbers, flags read yes or no, full names fit.** A bar
  chart of counts took Grafana's default decimals, so the one open alert of
  "Alerts by severity" stood on an axis ticked every 0.05 up to 2, and the
  three events of "Events by repository" on one ticked every 0.2; they tick in
  whole numbers now. The flag mapping knew the SQL stores' 1 and 0 and not the
  `true` and `false` of an Elasticsearch document or a Prometheus label, so
  "Sponsorships" read true and false in Elasticsearch and "Discussions" 0 and 1
  there and false and true in Prometheus. One mapping carries both spellings,
  and each reads yes and no wherever it is a flag; Graphite's Answered is a
  share and keeps its percentage. A
  Repository column of full names was held to the 110 pixels measured for short
  names and read `another/projec`; the six such tables give it a minimum of 160
  instead.
- **The Graphite page says the dashboard shows a name as the path holds it.**
  `(ghost)` reads `_ghost_`, `Actions Linux` `Actions_Linux`, `another/project`
  `another_project` and a cache key's `go-1.27.1` `go-1_27_1`. The sink turns
  what a path node cannot hold into an underscore, and the dashboard names a
  series by that node. Nothing undoes it on the way out, since an underscore in
  a node may have been one in the name.
- **Four smaller differences the comparison found.** "Downloads by release"
  lists what has been downloaded, and Graphite drew a release nobody downloaded
  as a bar of nothing and Elasticsearch as a row of 0; both leave it out now,
  and Elasticsearch names its bars by tag, as its description says, where both
  of the fixture's were called `hello-world`. "Work elsewhere" breaks a tie on
  an item's newest row by the state's name in both SQL stores: two states at
  one instant cannot come from GitHub, whose searches for each state are
  disjoint, but the fake answered every search with the same items, and
  InfluxDB and PostgreSQL drew the one pull request as open in one and closed
  in the other; the fake now answers as GitHub does, as an entry below says.
  "Deploy keys" says in Graphite and Prometheus that a key never used has no
  row there, and "Answers elsewhere" says in Graphite that it answers only
  inside the range.
- **Graphite charts sum into the buckets the SQL stores bin by.** A Graphite
  chart over time asked for a hundred points, or as many as it is pixels wide,
  and graphite-web fits a series with more into bands, moving each point one
  storage step later as it does, so in the last step before each band
  boundary the newest point of a chart stood past its right edge. The first
  round could only say so, since how many points a series holds depends on
  the reader's retention and no one `maxDataPoints` is enough. Every dated
  Graphite chart now sums its points into buckets of the width the SQL stores
  bin by through `$__dateBin`: the range over a hundred, rounded as Grafana
  rounds an interval and never under the chart's floor. The dashboard computes
  that width in three hidden variables, `bucket_1d`, `bucket_1h` and
  `bucket_5m`, since `$__interval` follows the panel's own `maxDataPoints`,
  and each chart asks for 5,000 points, more than it has buckets, so
  graphite-web hands the buckets back as they are. Measured against
  `graphiteapp/graphite-statsd:1.1.10-5` with one hour a step, at 15:35 UTC
  over thirty days, the star count a sweep had written in that hour came back
  stamped 16:00 at a hundred points, after the end of the range; after the
  change it came back at 00:00 in the day's bucket, and the artifact storage
  at 12:00 in its six-hour one. Over thirty days an hourly chart is 120
  six-hour buckets, as in the SQL stores, where graphite-web drew 90
  eight-hour bands. The star and fork counts and the rate budget, drawn at the
  storage step before, sum the newest reading of each into the bucket, and
  the contribution calendar sums into days, as its SQL rows are. The two Code
  charts pinned to ninety days keep a fixed day, since a bucket variable
  follows the dashboard's range and not a panel's own. `/api/ds/query`
  substitutes no variable, so the panel runner that `cmd/check_dashboards` and
  the containerised suite share computes these as Grafana does. Every other
  Graphite panel asks for 5,000 points as well: a table, a bar chart or a stat
  reduces the points of the whole range, the fitting drops the first of them,
  and Grafana asks a panel that names no number for as many as it is wide, so a
  panel narrower than the range's points lost the first hour or hours of the
  range. The containerised suite asked every panel for 500 and found it on a
  run begun between 19:00 and 20:00 UTC, when "Languages starred" drew as 0 the
  star its fixture gives at 20:00 thirty days back, which the four other stores
  drew as 1; measured on the same Graphite, a point at 20:00 read from 19:05
  over thirty days summed to nothing at 500 points and to 1 at 5,000. The panel
  runner now asks a panel for the points it names, as Grafana does. The
  [Graphite page](https://jmrp.io/docs/ghchronicle/sinks/graphite/) says how a
  chart is binned and why every panel asks for 5,000 points.
- **Elasticsearch charts bin by the range, and a week stands at its Sunday.**
  An Elasticsearch chart binned by the interval written in the panel, an hour
  or a day at every range, where the other stores bin by the range over a
  hundred and never under that floor: over thirty days "Events over time" was
  721 hourly buckets against 120 of six hours. A histogram at the panel's
  floor is now `auto`, which the datasource sends as the query's own interval
  and widens where a range would ask for too many buckets. The sentence every
  such chart carried in every store, "a day over a month, a week over a year",
  held on no floor at both ranges, and now states the rule of the chart's own
  floor, under an hour's "six hours over a month and a day over a year", which
  a test holds to Grafana's rounding. "Commits per week" summed its
  Sunday-stamped rows into seven-day buckets counted from the epoch, a
  Thursday, in Graphite and Elasticsearch, so every bar stood three days early
  and the first week of a thirty-day range fell before it began. Elasticsearch
  offsets the week by three days, and Graphite sums into days and drops the
  empty ones, which keeps each week at its Sunday.
- **Every store folds the rest into other, or says it does not.** Sixteen
  panels share a description saying their busiest few series, bars or slices
  are named and the rest are one called other, "Events by type" among them,
  and only the SQL stores folded: Graphite and Elasticsearch drew every series
  in all sixteen, and Prometheus in every one it answers. Graphite now folds
  all sixteen. The busiest over the whole range are named, a tie going to the
  name that sorts first as the SQL's `ORDER BY` breaks it, and other is the
  sum of every series less those, point by point, drawn only where something
  is left over; measured against graphite-web 1.1.10 on points written under a
  root of their own, ten event types of 20 events down to 2 drew the eight
  busiest and other at 6, and five types drew the five and no other.
  Prometheus folds the six whose counts the exporter holds, the pie among
  them, and ranks a chart's series over the dashboard's range with the
  `@ end()` modifier rather than at each step, so the same series are named at
  every bar; on ten synthetic series of 10 down to 1 the pie drew the eight and
  other at 3. The seven others it answers say they fold nothing. Elasticsearch
  cannot fold, since a terms aggregation says nothing of the values it does
  not keep, and says so in all sixteen; its pie keeps thirty types, since a pie
  of eight would draw each of the eight larger than it is, and "Events by
  repository" keeps the ten bars the SQL stores name. The Prometheus pie also
  ranked the types whose series stood still over the range, so it named types
  with no event and drew an other of 0; only the series above 0 are ranked and
  counted now. The
  [panels page](https://jmrp.io/docs/ghchronicle/dashboards/panels/) says
  which store folds.
- **Elasticsearch draws the minutes wasted on failed runs.** "Minutes spent on
  failed runs" drew, in Elasticsearch, each repository's total time beside the
  mean of the boolean `success` field, under a sentence calling that the
  complement of the wasted share. It is not: the rate counts runs and the
  share weighs them by their minutes, so two runs of 100 and 50 seconds, one
  of each outcome, are half the runs and a third of the time. On the
  containerised suite's sweep the SQL stores read 300 s wasted of 520 s,
  57.7%, where Elasticsearch drew a 50% success rate. The table now draws the
  three columns the SQL stores select. A bucket cannot add up a field over
  some of its documents, so the runs that did not succeed are a query of their
  own, merged onto the repository's row, and their time is their mean times
  their count. A repository with no failed run has no row there, which the
  merge leaves undefined and Grafana's arithmetic reads as NaN, so the panel
  adds each value up over its row first, which reads it as 0, as the SQL
  `CASE` does. In Prometheus the wasted minutes and their share read nothing
  for a repository with no failed run, and read 0 now.
- **Every SQL list orders its rows completely.** InfluxDB and PostgreSQL run
  one statement over the same rows, and where its `ORDER BY` leaves two rows
  tied, each store's sort breaks the tie its own way, and DataFusion's not the
  same way on every run. Measured on the stack, of the 49 tables and bar charts
  both stores drew with more than one row, twelve and then eleven drew the
  same rows in another order on two runs, the two open items of "Work
  elsewhere", which every sweep stamps at the same midnight, among them; with
  a `LIMIT`, or a fold into other, a tie at the edge keeps a different row in
  each store. Every statement a table, a bar chart or a pie reads now orders
  by what tells its rows apart after what it sorts by: its grouping keys, the
  partition of an item's newest row, the full name where a repository is shown
  by its short name, and a name after the value a fold ranks by. A test that
  reads every grouped and newest-row statement found 116 without such an
  order, and the containerised suite now holds the two SQL stores to the same
  rows in the same order, plain lists of rows included.
- **The fake GitHub answers each search with the items it selects.** The fake
  both suites sweep answered the five outbound searches with every item of its
  fixture, whatever kind and state each asked for, and the collector writes an
  item with the kind and the state of the search that found it, so a sweep
  wrote the one merged pull request five times, once as an open issue, and
  every store drew those rows: the tie the first round broke in "Work
  elsewhere" was one of them. The fake now narrows its answer by `is:pr`,
  `is:issue`, `is:open`, `is:closed`, `is:merged` and `is:unmerged` as GitHub
  does, and fails the test on a qualifier it cannot read. Its discussion
  categories carry `isAnswerable`, true for Q&A and false otherwise, which the
  fixture lacked, so every discussion had read as one whose category takes no
  answer, and "Latest discussions" drew n/a beside the question that had been
  answered. With the flag in, Elasticsearch read an idea's Answered as no
  where the SQL stores read n/a, under an allowlist entry that said a row could
  not read the category's flag, which every document carries: the flag now
  enters the panel's arithmetic as an enum of its two words and divides the
  answer, 0 over 0 reads n/a, and the entry is gone.
- **The dashboard checker asks every query of a panel at one instant.** A
  dashboard resolves its range to two instants in the browser before it asks.
  The checker posted `now-30d` to `now`, and Grafana resolves `now` once per
  query, so the six instant queries of Prometheus's "Contributions by year"
  came back a millisecond apart and a merge drew six half rows where the
  panel draws three whole ones. `cmd/check_dashboards` and the containerised
  suite now resolve the range once per panel, and end the range of a panel
  pinned to its own, as two Code panels are, at now, as Grafana does, where
  they had kept the dashboard's end.
- **The five dashboards are held to drawing the same values.** The
  containerised suite asked the stores to agree only on panels that reduce to
  one number and whose descriptions were identical, so a table, a tile's unit
  or a bar's name was never compared. `grafana.Draw` now replays what Grafana
  does between `/api/ds/query` and the screen, for the steps the dashboards
  use, with Grafana 13's semantics as its frontend has them: the Prometheus
  datasource's reshaping of a table, the transformations (organize, merge,
  reduce, calculateField, convertFieldType, groupBy, filterByValue, sortBy,
  limit, transpose and rowsToFields), the `byName` and `byFrameRefID`
  overrides in their order, display names and value mappings; a step it does
  not know is an error rather than a guess. `TestTheStoresDrawTheSameValues`
  compares every pair of stores on every panel: a tile's number, unit and
  no-value text, a table's rows over the columns both draw, and a bar's name
  and length. A difference fails unless `dashboardsDiffer` names the panel, the
  stores and words from each store's own description of it, and an entry fails
  when its words have left the description or the stores have come to agree.
  `TestNoPanelDrawsAFieldUnderTheNameItsDatasourceGave` fails on a raw name
  such as `p50.0 seconds_to_merge` in any panel, time series included. On this
  release 866 pairs of stores drew the same panel, 779 of them alike and the
  rest excused by 25 entries. Run against the dashboards of 2.6.1, the two
  tests fail on eight of the nine findings that lived in the dashboards; the
  ninth, the columns Elasticsearch's "Open the longest" lacked, is not a
  difference of values, since a column only one store draws is not compared,
  and is what the check of the columns a store lacks, below, asks. A test
  over the generated files holds every `byName` override of a stat or a gauge
  to a field the panel carries when the override is reached, and one of a
  table to a field some store draws. The
  [testing page](https://jmrp.io/docs/ghchronicle/reference/testing/) and
  [CONTRIBUTING](https://github.com/jmrplens/ghchronicle/blob/main/CONTRIBUTING.md)
  say what a store that draws a panel differently now owes.
- **Every table heads its columns in the SQL stores' order.** A Prometheus
  table's columns come a label at a time, alphabetically, and then each
  query's value, and a Graphite table's as the row's name and then its
  reducers, whatever the SQL twin selects. The first round gave Elasticsearch
  the SQL order and left these two, because the column a Prometheus or
  Graphite row is named by is often one the SQL does not select, and the SQL
  order would have moved it to the end. Measured on the stack, 28 Prometheus
  tables and 4 Graphite ones headed the columns they share with the SQL
  stores in another order: "Every bucket" put Most used last, "Secret
  rotation" led with the repository, and Graphite's "Slowest jobs" counted its
  runs ahead of their duration. Every Elasticsearch, Prometheus and Graphite
  table now takes the order its SQL statement selects. The column a Graphite
  row is named by stands where the SQL draws the first column its path nodes
  name, so "Repository, number" leads where the SQL leads with Number, and a
  Prometheus column the SQL does not select is placed by hand, the hook where
  the SQL stores draw the endpoint; the generator refuses a placement that no
  longer names a column the store draws. The containerised suite holds every
  pair of stores to one order of the columns both draw in every table that
  draws a row, which a comparison of rows over the columns two stores share
  cannot see, and writes each table's headings per store to
  `out/dashboards/columns.txt`. On this release 645 pairs of stores drew a
  table with rows, every one of them in one order.
- **Every store draws each column of the SQL stores, or says why not.** The
  comparison of values holds two stores to the rows they draw over the columns
  both have, and says nothing of a column one of them lacks, which is how
  Elasticsearch's "Open the longest" went without its title, author, labels
  and fork flag through it. The containerised suite now holds every column
  InfluxDB or PostgreSQL draws in a table to being drawn by each other store
  that draws the table, or named in that store's own words about the panel,
  what its description adds to the text every store shares. Measured before,
  33 tables of Graphite, Elasticsearch and Prometheus lacked a column their
  descriptions did not name. Where the store holds the data the column is
  drawn now: in Prometheus the ratio of "Clone amplification", the mean
  reviews of "Open the longest", the wasted share of "Minutes spent on failed
  runs", the rules of "Scan results by tool", and the successes and pending
  deployments of "Deployments by environment", as zeros where the range holds
  none; in Elasticsearch "Webhooks configured" buckets by the hook, so two
  hooks of one host are two rows as in the SQL stores, and "Sponsorships",
  which asked for a `tier_number` that `gh_sponsorship` does not have, reads
  `tier` and draws the Tier. The Prometheus "Checks that are not Actions" drew
  the conclusion of a check run under the heading Check, which the SQL stores
  give the check's name; the exporter keeps no name, so the column is called
  Conclusion and the description says so. Every other gap is named in the
  store's description with its reason. The same rule over every table of the
  specification, not only those the fixture fills, found six more, the
  Prometheus failure rate of "Workflows that keep failing" among them, which
  is drawn now. And the one Graphite sentence fifty tables carried, "keeps the
  column it is sorted by and drops the others", was false on eleven; each
  table now says which numbers it keeps and names the columns it drops. On
  this release 204 tables of the three stores were held to the SQL stores'
  columns.
- **Each excuse names only the stores that need it.** An entry of
  `dashboardsDiffer` excuses a pair of stores when it names either of them, so
  a store named beside the one that draws the difference was excused of
  whatever it drew. The suite now records, per panel, which pairs of stores
  drew it alike, and fails on an entry that names a store drawing the panel as
  every store the entry does not name; none did. Of the 29 entries, three
  went with their differences: the Elasticsearch time to close an issue, the
  Graphite "Work elsewhere" and the Elasticsearch "Latest discussions".
  "Answers elsewhere", "Policy files" and "Sponsorships", which gave Graphite
  and Elasticsearch one reason in two entries, are one entry each on the words
  both descriptions state, and "Commits by repository", which named three
  stores on the fragment "Named in full here", is three, each on its own
  store's reason. Eight reasons that quoted the tail of a sentence now quote
  the sentence that gives the reason. The 25 that remain are each words of
  the current descriptions, and the four Elasticsearch panels that leave a
  tile out over nothing are a list of their own, held the same way.
- **`-migrate` says what an earlier release left in each store.** The binary
  carries the list of every change that can leave a 2.x store holding rows of
  another shape, each under an ID that names the release and the measurement:
  `2.6.1/gh_discussion_comment/is_answer`; the `state` tag of both alert item
  measurements, and the `reason` tag of the code scanning one, which only
  builds before 1.0.0 wrote, under `1.0.0/gh_code_scanning_alert_item/state`
  and `1.0.0/gh_dependabot_alert_item/state`; and
  `2.6.0/gh_actions_cache_entry/sum`, a note, since its rows dated before 2.6.0
  hold one entry of each cache and ref rather than their sum and no API lists a
  past day's caches. `ghchronicle -migrate` prints, per store and per change,
  what it found and the evidence, what bringing the store along would do there,
  which families would read the measurement again and from when, what would
  not come back, and whether applying it needs anybody's word. It changes
  nothing: the stores are only asked questions, GitHub is asked for the
  repository list alone, the state file is read and never written, and it
  exits 0 whatever it finds. A store that can be asked decides for itself:
  InfluxDB 3 by whether the old tag is a tag column of the live table,
  InfluxDB 2 by whether any row carries it, PostgreSQL by whether any row
  holds a value in its column, and Elasticsearch by a count of the documents
  that carry it. A SQL file, a Graphite and whatever is behind a Telegraf
  cannot be asked, and are decided by a new `stores` key of the state file,
  which records per sink where it points and the release that first wrote it,
  so a fresh install, and every run of the Action on a new state file, has
  nothing to migrate. The renaming of 2.0.0, which added `owner` and
  `full_name` to thirteen measurements, is not on the list: two of them are
  windows GitHub forgets, so a 1.x store is still recreated or cleaned by
  hand. The
  [upgrading page](https://jmrp.io/docs/ghchronicle/install/upgrading/#migrations)
  says what each line of the plan means.
- **A start applies what loses nothing, and names the rest at every start.**
  Every run that writes to the stores, the service, `-once`, `-backfill` and a
  card drawn beside them, checks them before its first sweep. Under `auto`,
  the default of the new
  [`migrate`](https://jmrp.io/docs/ghchronicle/configuration/#migrate)
  setting, it applies a pending change on its own only when all three hold:
  GitHub still serves the whole history, so reading it again brings back every
  row the store holds; the old rows are set aside rather than deleted, which
  InfluxDB 3, PostgreSQL and Elasticsearch do; and every row in the store is
  this configuration's, which the store is asked, as it is asked for rows of
  repositories the configuration no longer covers or of families it switches
  off, which a refill would not bring back. It says so at `WARN`, as
  `applying a migration before the first sweep`, with what it found, why the
  change exists and where the old rows go, reads the measurement back, and
  only then sweeps. A one-shot run on a new state file, which is every run of
  the Action that does not restore one, applies nothing on its own, since the
  record that a refill is still owed would go with its runner. Any other
  pending change, and every one under `migrate: warn`, is a `WARN`
  `migration pending` at every start, naming the store, the reason it was left
  and the two commands, `-migrate` and `-migrate -yes`, with the service to be
  stopped first. No value applies the rest on its own. A store that does not
  answer within 30 seconds is a `WARN` and the sweep goes on, and once every
  change is settled for a store, a start asks that store nothing.
- **`-migrate -yes` applies the rest.** It prints the same plan and applies
  every pending change, the ones that need somebody's word too, recording each
  in the state file as it goes, so a rerun after a failure does nothing twice,
  and says under the plan what was applied, what failed, what was held back or
  not reached, what was read back and what was reconciled. A store holding
  rows of accounts this configuration does not collect, or whose rows could
  not be compared with it, is held back unless `-migrate-others` is given as
  well: set aside, those rows come back only when whoever collects them reads
  them again. It refuses before changing anything without a token or a
  repository list, and while another process holds the state file. It exits 0
  when everything pending was applied and read back, 1 when anything was left,
  with the sentence that says how to go on, and 2 for `-migrate-others`
  without `-migrate`. With the SQL sink on standard output the plan and the
  report go to standard error, so the pipe into psql carries the SQL alone.
  The [systemd](https://jmrp.io/docs/ghchronicle/install/systemd/#after-an-upgrade)
  and [Docker](https://jmrp.io/docs/ghchronicle/install/docker/#after-an-upgrade)
  pages run it as the service's own user with its environment, since a state
  file saved by root is one the service can no longer read. The Action gains
  `mode: migrate`, which runs it, and in every mode turns each line that says a
  change is pending, was applied at the start, failed or left its history
  owed into a warning annotation on the run, as the line is written.
- **Each store is brought along the way it allows, in that one measurement.**
  Measured in throwaway containers of the versions the containerised suite
  runs, with the same measurement in a second namespace, another table beside
  it and a name that only starts like it, none of which was touched. InfluxDB 3
  deletes the one table, which is InfluxDB's own set-aside: the table is
  renamed `<measurement>-<instant>` and stays queryable, the old name takes the
  new shape at once, and the server purges the copy 72 hours later by default,
  a time read back from its `_internal` database (measured on Core 3.11.2 and
  3.11.5); `hard_delete_at` is never sent, and a server before 3.4.0 keeps the
  copy for good, which the plan says. InfluxDB 2 deletes every row of the
  measurement in the bucket, which is final, so no start does it on its own.
  PostgreSQL renames the table `<measurement>-<instant>` in the sink's schema,
  under a 5 second `lock_timeout` tried three times, and Elasticsearch blocks
  writes to the index, clones it to `<index>-<instant>`, checks that the clone
  holds every document and deletes the index; ghchronicle purges those two
  copies once they have been kept 24 hours, after a sweep of the service, at
  the start of any run or at `-migrate -yes`. The SQL file gets
  `DROP TABLE IF EXISTS` in its stream, and declares the table again after it;
  Graphite, whose paths nothing but its host can delete, gets the exact
  `find ... -delete` of the old paths, one node deeper than the new ones,
  printed for whoever runs that host; a Telegraf gets what to do in the store
  behind it. No start applies those three on its own. Loki, the Prometheus
  exporter, OTLP, the file sink and stdout keep nothing a release could
  reshape, and have nothing to do. The
  [upgrading page](https://jmrp.io/docs/ghchronicle/install/upgrading/#what-applying-does-in-each-store)
  has the table, and each store's page says how to undo the change while its
  copy is there.
- **What was cleared is read back, and only that.** Right after applying, the
  same run reads the history back with a backfill of its own, the refill: the
  families that write the measurement, `discussions` and `outbound` for the
  comments and `security` for the alert items, and no other; writing that
  measurement alone; into the stores that were cleared and no other, never
  Loki, the exporter, OTLP, the file sink, stdout or a Telegraf, which would
  keep every row a second time. It reads as far back as the day of the oldest
  row the store held, read before the store was cleared, and with no bound
  where the store cannot say, the SQL file and Graphite. It has a GitHub
  client of its own that waits for a spent rate limit, as a backfill does, and
  `-backfill-retry` goes back for what it leaves. The state file records the
  refill as owed before a store is touched, since a store cleared and not read
  back looks exactly like one that never held the old shape, and a refill cut
  short keeps a checkpoint of its own, `<state>-refill.json`, which
  `-migrate -yes` run again, or any start under `migrate: auto`, resumes, and
  which `-backfill-status` prints. The write ledger forgets the measurement in
  the cleared store alone, through a salt in its identity that leaves every
  other identity the number it was, and the cache file forgets what it claims
  about the families that write it. When the refill ends, each copy of the old
  rows is compared item by item with the table read back, and the report names
  what GitHub no longer serves, a repository deleted or no longer covered or a
  comment deleted, whose rows are then only in the copy until it is purged.
  Read-only against production's InfluxDB 3.11.5 Enterprise on 2026-09-29, the
  copy InfluxDB kept of the table dropped by hand for 2.6.1 held 114 comments,
  every one of them among the 121 the table read back holds, one row each. See
  [reading the history back](https://jmrp.io/docs/ghchronicle/install/upgrading/#reading-the-history-back).
- **What the first start after 2.6.1 does.** `gh_discussion_comment` is
  pending in every store written before 2.6.1 and not dropped since. In an
  InfluxDB 3, a PostgreSQL or an Elasticsearch holding this configuration's
  rows alone, the first run that writes to it under the default
  `migrate: auto` sets the table aside, reads `discussions` and `outbound`
  back into it and then sweeps, saying all of it at `WARN`: the containerised
  suite's whole `-migrate -yes` against those three took 2.6 seconds on the
  run for these notes, and on the author's account the `outbound` walk it
  needs took 33 seconds when 2.6.1's comments were read back by hand. An
  InfluxDB 2, a store shared with
  another collector or holding rows a refill would not bring back, an
  InfluxDB 3 Core whose table is past its query file limit and so cannot say
  whose rows it holds, and the SQL file, Graphite and Telegraf, which cannot
  be asked and so are taken to hold the old shape until `-migrate -yes` has
  run, are named at every start with the commands. Until a store is brought
  along, an answer accepted and taken back since still reads accepted on both
  comment panels, as it did in 2.6.1, and the dashboards still read both
  shapes, one row per comment. A store
  already dropped and read back by hand holds no `is_answer` and is left
  alone. A store holding `gh_actions_cache_entry` gets its note once at
  `INFO`. The alert items need nothing in any store a release wrote: only a
  store a build before 1.0.0 wrote can hold their old tags, and there they
  would be set aside and read back from `security` as the comments are.
  Production's InfluxDB, the one store builds before 1.0.0 could have
  written, read from its catalog on 2026-09-29, holds neither tag in either
  table, no `is_answer` in the comments and 4,888 cache entry rows from
  2026-09-17, so its start records the three as not needed, says the note and
  applies nothing.
- **`-backfill -families` walks the families named, and no other.** A store
  that lost one family's history had no way back but a whole backfill or a
  configuration written for the occasion, which is how production read 2.6.1's
  comments back. `-backfill -families discussions,outbound` walks those two
  into every configured store. A name that is not a family, or the flag
  without `-backfill`, exits 2, and a family the configuration switches off
  exits 1 before anything is asked. Its checkpoint records the families, so a
  backfill of others refuses it and names the difference, and
  `-backfill-status` prints the resume line with them. See
  [some families only](https://jmrp.io/docs/ghchronicle/how/backfill/#some-families-only).
- **The PostgreSQL sink writes on across a table dropped behind it.** The
  connecting sink declared each table once per process, so a table another
  connection dropped or renamed made every later write of that measurement
  fail with 42P01, and the rest of its batch with it, until the collector
  restarted, which is why the pages that told the reader to drop
  `gh_discussion_comment` by hand after 2.6.1 had to say to restart it. On
  42P01 the sink now declares the batch's tables again from the catalog, which
  creates the one that went, and sends the batch once more; a table still
  missing after that, and any other refusal, is reported as before. Measured
  for these notes against PostgreSQL 18.6, three writes of a comment and a
  discussion after another connection dropped the comment table: 2.6.1's sink
  wrote no row of the three batches and left the table missing, and this
  release's wrote both rows each time into a table made again, keyed by time,
  comment and full name.
- **`-uninstall data` no longer says it removed what InfluxDB 3 keeps.**
  InfluxDB 3 lists a table it has deleted, under `<name>-<instant>`, until it
  purges it, and answers a delete of it with a 409 the uninstall took as done,
  so it said "removed" of a table that was still there, at every run. Such a
  table is now left out, and said once to be the server's to purge; a
  migration makes those names common.
- **A lock beside the state file.** The service holds an advisory lock on
  `<state>-lock` for as long as it runs, `flock` on Linux, macOS and the BSDs
  and `LockFileEx` on Windows, which the operating system lets go of however
  the process ends. `-migrate -yes`, and `-uninstall -yes` of the data or the
  state, refuse while another process holds it and name that process; a
  service started while `-migrate -yes` runs waits for it, a second service on
  the same state file is refused, and a one-shot run takes it only while it
  applies. A save of the state file keeps what another process recorded of
  the stores since the file was read, and a state file that cannot be read or
  parsed stops a run that writes to the stores, rather than being taken for a
  new one that forgets a refill still owed.
- **A change to a measurement's tags owes an entry on the list.**
  `internal/migrate/identity.json` holds the tag keys of every measurement one
  sweep of the fake GitHub writes, and its test fails on any difference;
  `-update` refuses to rewrite it while a tag that went away has no entry,
  which is the review that would have caught `is_answer` in 2.6.1. A second
  test sweeps the fake one family at a time and fails on an entry whose
  families are not exactly the ones that write its measurement:
  `gh_discussion_comment` is written by `discussions` as well as `outbound`,
  and the fake's discussion threads now carry their comments so that the
  second writer shows. Every shipped entry is pinned in
  `internal/migrate/testdata/registry.json`. CLAUDE.md and
  [CONTRIBUTING](https://github.com/jmrplens/ghchronicle/blob/main/CONTRIBUTING.md)
  say what such a change, a new sink and a step that deletes data owe.

Each change in behaviour carries a test shown to fail against the code before
it, run there again for these notes, in each change's own tree with everything
but its tests undone: the order of the field overrides of every stat and gauge
of the five dashboards; the seven Prometheus lifetime queries merged as Grafana
merges them, and every merged Prometheus table to queries that begin with an
aggregation; every label a Prometheus panel groups, joins or matches by against
what the exporter keeps; two deployments of one environment bucketed as
Elasticsearch buckets them; the threshold of "Workflows that keep failing" in
every store, and the Elasticsearch twin over the runs of two workflows; the pie
of "Events by type" in every store; every Elasticsearch series and bucket to a
name of its own; a point read twice in one batch; every Graphite panel that
reduces a series list to rows; the item columns of the two Elasticsearch
open-longest tables; every median of both SQL stores; a chart of one point; a
tile over nothing, and its words off red and orange; the Elasticsearch column
order; the words of a state or a reviewer, taken from the SQL's own `CASE`; the
Graphite contribution totals; count axes, flags and full names; the instant a
panel is asked at; a count over nothing in every store, and the Graphite
Releases tile; a release nobody downloaded; a tie in "Work elsewhere"; and a
price billed over three days. The second round's were run the same way: the
fake's answer to each outbound search and its discussion flags, with the
end-to-end sweep and the cap test that read them; every grouped and newest-row
SQL statement to an order that leaves no tie; the Elasticsearch wasted share
over runs of two lengths and over a repository with no failed run; the fold
into other in every store, the Prometheus pie's still series with it; every
stat value over nothing, a Graphite snapshot over a range no sweep reached
among them, and the metrics a bucket script reads; every Graphite chart to its
bucket, every Graphite panel to the points it asks for, and the panel runner to
sending a panel the points it names; every table to the SQL column order;
every Elasticsearch chart to the range's bucket, the weekly rows to their
Sunday and every chart's sentence about its bucket; every column a store lacks
to its description; an idea's Answered in Elasticsearch; and, in the replay, a
value a merge leaves out, a number as an operand, a flag held as text and the
range of a pinned panel. Where such a test calls something the old code lacks,
a constant, a helper or a field, it was run there with that call stubbed. The
containerised checks the second round added were run against the dashboards
before each change, with the suite of the change and a stack of their own: the
two SQL stores drew nine panels' rows in another order, seven stat groups over
a repository with nothing in it and five over a range no sweep reached drew
differently, 29 tables headed their columns in another order, 33 lacked a
column their descriptions did not name, and seven Prometheus queries answered
series the fixture has none of otherwise than the SQL stores. The
containerised suite passed on this release against InfluxDB 3.11.2, PostgreSQL
18.6, Elasticsearch 9.5.3, `graphiteapp/graphite-statsd:1.1.10-5` and
Prometheus 3.14.0, through Grafana 13.2.1, and the values this release reads,
given above, were read off its Grafana once the suite had filled the stores.

The migration is new, and every step of it that deletes or sets aside data is
held three ways: that it touches only what it must, the same measurement in a
second namespace, a table beside it and a name that only starts like it left
as they were; that the dry run changes nothing, the stores sent nothing but
questions, GitHub asked for the repository list alone and no file beside the
configuration changed; and a run against the real store. End to end against
the fake GitHub, 2.6.0's comments are written through the InfluxDB, SQL and
file sinks themselves, `is_answer` put back as the tag it was and each
accepted comment written a second time as read before its acceptance, into an
InfluxDB held in memory that answers each query as a throwaway InfluxDB 3.11.2
Core answered the same writes, and `-migrate`, `-migrate -yes`, a start under
`migrate: auto` and one under `migrate: warn` are run against them. The
containerised suite writes the same shape into InfluxDB 3.11.2, PostgreSQL
18.6, Elasticsearch 9.5.3, Graphite 1.1.10-5 and a SQL file replayed into
PostgreSQL, each in a namespace of its own with Grafana datasources that read
it, has the fake GitHub take back an accepted answer, and asks both comment
panels through `/api/ds/query` and each panel's own transformations.
`-migrate` finds all five pending and changes nothing. Before the upgrade all
five read the answer accepted, one row for the comment; after a start under
`migrate: auto` the three stores that set rows aside read it not accepted,
still one row, while Graphite and the SQL file, which no start touches, still
read it accepted and are warned about; after `-migrate -yes`, with the
Graphite commands it printed run in the container and the file replayed from
where it was, all five read it not accepted. Every other measurement of the
namespace holds what it held, and a third namespace holding the same rows,
which no configuration names, is untouched. Of the two changes of behaviour
that came with it, the PostgreSQL sink across a dropped table was measured
against 2.6.1's code for these notes, as above, and the test of
`-uninstall data` over a table InfluxDB 3 has deleted was run there and fails,
with the renamed table reported removed.

Not verified, and worth saying plainly:

- None of it has run in production. Every measurement of the review above was
  taken on the containerised stack, whose fixture is one account with one
  repository of its own, through Grafana 13.2.1.
- `grafana.Draw` is a reimplementation, from Grafana 13's frontend, of the
  steps these dashboards use. It was not run beside the browser on every
  panel, and a Grafana that changes one of those steps can draw what the
  replay does not.
- The comparison leaves out time series and bar charts over time, which each
  store buckets by a step of its own, and the Prometheus panels built on a
  range function, which the suite's short-lived exporter cannot answer. So the
  Prometheus "Languages starred" was seen drawing a bar per language only with
  the few minutes of history the stack gave it, each at 0, and the charts of
  one point were read by eye. The Graphite buckets, the Elasticsearch `auto`
  interval and the weekly bars at their Sunday are held by tests over the
  generated dashboards and by the measurements given above, not by a
  comparison of what the stores draw.
- The folds into other were measured on synthetic points, against graphite-web
  1.1.10 and Prometheus 3.14.0. The stack's fixture names fewer than a panel
  keeps, three event types among them, so no store drew an other on the
  suite's sweep.
- The reducer's one row per identity was measured where the fixture repeats a
  month's rows. Whether a real sweep ever hands the exporter one identity twice
  in a batch, and so what the change moves in a production Prometheus, was not
  measured.
- The exact median was run on InfluxDB 3 Core 3.0.3, 3.9.0 and 3.11.2, and no
  other version.
- The Graphite buckets were measured with an hour a storage step, at one
  moment in the hour before a band boundary. A Graphite whose storage step is
  longer than a chart's bucket, a day kept where the chart sums into six
  hours, was not tried. A panel that is not a chart over time holds a point
  per storage step, so a retention that keeps more than 5,000 steps of a range,
  an hour a step for longer than the suite's hundred and twenty days or
  anything finer, is fitted into bands again.
- The Elasticsearch median and average over a bucket a century wide read null
  over nothing on Grafana 13.2.1, which is the only Grafana they were measured
  on; a plugin that reads such a bucket as 0 would draw a wrong number there.
- `TestEverySQLListOrdersItsRowsCompletely` reads the grouped and newest-row
  statements. A plain list of rows is held to one order only by the
  containerised comparison of the two SQL stores, over the rows the fixture
  gives it.
- In InfluxDB "Workflows that keep failing" asks for `gh_workflow.url`, which
  the fixture does not write, so there the panel is an error on the stack, as
  the suite lists, and its threshold is held by the query test alone.
- No migration has been applied outside the test suites and throwaway
  containers. Production's comments were dropped and read back by hand before
  this release, so its start will find nothing to apply; what was checked
  there was read-only: its catalog, the copy InfluxDB kept and the counts
  above.
- The InfluxDB 3 table delete was measured on Core, 3.0.0 to 3.11.5, and the
  72 hours before the purge on Core 3.11.2 and 3.11.5. Production runs
  Enterprise 3.11.5, where only reads were made, so the delete has not been
  sent to an Enterprise server. Which release between 3.0.0 and 3.4.0 began
  purging was not measured.
- InfluxDB 2's delete was measured by hand against 2.7.12 in a throwaway
  container and is held by a test of its request; the containerised suite runs
  no InfluxDB 2.
- The alert items' change has never been applied to a real store: no store at
  hand holds what a build before 1.0.0 wrote. Its plan, its set-aside and its
  refill of `security` are held by unit tests, and the containerised suite
  keeps today's alert rows beside the comments only to show they are not
  touched.
- The refill has run only against the fake GitHub. On a real account the
  `outbound` walk it needs took 33 seconds when 2.6.1's comments were read back
  by hand; a refill long enough to meet a spent rate limit, and one resumed
  from its checkpoint after a real stop, were not run there.
- The lock was run on Linux, under the systemd unit's sandbox and across two
  containers on one named volume. `LockFileEx` on Windows and `flock` on macOS
  are held by the lock tests of the CI legs for those platforms, which have not
  run this release yet.
- The Action's `mode: migrate` and its annotations are held by tests that run
  its Run step's script in bash with a stand-in for the binary. They were not
  run on a runner, and GitHub was not seen drawing the annotations.

## 2.6.1 - 2026-09-28

An audit of the documentation against the code of 2.6.0, every page in both
languages read beside what it describes, and a second pass that followed each
fault it found in a dashboard to every panel of its kind. Most of what it found
was prose the release had left behind, and the pages now say what the code
does. Some of it was the code, and the image most of all: a Docker volume
mounted where the example configuration keeps the state belonged to root, so
the collector saved neither its state nor its cache in it and every restart
started from nothing. Beyond that, a path setting took `~` and `${VAR}` as the
characters they are, whether a discussion comment is the accepted answer was
part of its row's identity although a maintainer decides it days later, the
repository list could outlive its hour by a tick, the example configuration
pinned every cadence of its release for whoever copied it, the card and the
dashboards, in their sums and in every table and chart per repository, counted
two owners' repositories of one name as one, several dashboard tables read the largest
value of the range where they meant the newest, or the other way round, or
counted an item once per row a store held of it, or one cell of a grid where
they meant them all, some Elasticsearch panels read every repository whatever
the picker held, ranked by a measure they did not name or failed outright, the
Graphite charts were labelled with the function that consolidated them, the
Graphite cache table was empty for the last hour of every UTC day, and
every one-shot run reported at Info, as news, how it always runs. And
production, read on 2026-09-28, held no contribution line in Loki for that
day: the sink rendered the daily reading of each item still open, which
reached Loki only on a day a pass wrote in the first hour after midnight UTC,
and held each closing to an hour the pass after it could miss. It also warned
on every pass that the Pair Extraordinaire count was a floor, a false alarm the
walk could have settled by reading on.

- **A Docker state volume belongs to the collector.** Up to 2.6.0 neither
  image had `/var/lib/ghchronicle`, where the example configuration keeps the
  state and every compose stack in `deploy/` mounts its `state` volume.
  Docker fills a new named volume
  from the directory it is mounted over, owner included, so with no directory
  there the volume was created owned by root and the collector, which runs as
  uid 65532, could not write to it; with nothing mounted there, it could not
  make the directory. Whoever ran either image that way without handing the
  volume to uid 65532 themselves kept nothing a sweep learns: every sweep
  warned `state not saved`, and from 2.6.0 `cache file not saved` too, and
  every restart, or every run of a Docker one-shot, which is a new container
  each time, started from nothing. It collected every family whatever its
  cadence, walked the stargazer list, the whole star history and the
  co-authored pull requests again, and had no ETag to be answered 304 with.
  Both images now carry the directory, owned by uid 65532, made in an empty
  stage since distroless has no shell to make it with. Measured with images
  built here from both Dockerfiles, each run once with `-once` against the
  fake GitHub: before, a new named volume stayed `0:0` and both warnings came
  back; after, it was `65532:65532` and held `state.json` and
  `state-cache.bin` with no warning. The collector-only stack, brought up with
  compose and restarted, read its cache back. An empty volume a 2.6.0
  container left to root is handed over the first time a container of 2.6.1 is
  created on it, which `docker compose pull` followed by `docker compose up -d`
  does, as the
  [upgrade page](https://jmrp.io/docs/ghchronicle/install/upgrading/#a-docker-state-volume-needs-no-chown)
  says. A host directory mounted there is left as it is and still needs its
  `chown`, and a named volume mounted anywhere else is still root's, as
  [what has to be writable](https://jmrp.io/docs/ghchronicle/install/docker/#what-has-to-be-writable)
  says. CI's image job and the release workflow now create a new volume on
  every image they build and read its owner from the host, so an image that
  lost the directory fails CI, and a release whose image lost it is published
  without becoming `latest`.
- **A path setting means the path it spells.** `state_file`,
  `sinks.dedupe_file`, `log.file`, `sinks.file.path` and `sinks.sql.path` were
  taken as written, where credentials and addresses were expanded, so
  `state_file: ~/.ghchronicle/state.json` was a directory called `~` under
  wherever the process started: `-backfill-status` printed the checkpoint as
  `~/.ghchronicle/state-progress.json`, the cache recipe on the Actions page
  cached nothing, and the Windows page's `${LOCALAPPDATA}` paths were folders
  named after the reference. The five now take a leading `~` as the home
  directory and `${VAR}` from the environment, and the state file is expanded
  before the ledger, the checkpoint and the cache file are derived from it, so
  they land beside it. `~name` is left as written. Two spellings that would
  put files where nobody looks stop the start, naming the key: a `~` with no
  home directory, and a `${VAR}` that is unset or empty, which expanded to
  nothing made `state_file: ${STATE_DIRECTORY}/state.json` the root's
  `/state.json`. The configuration file's own path is a command-line argument
  and is not expanded, and the header `-setup` writes now says which values
  are. A configuration that used either spelling kept its state in the oddly
  named directory, where 2.6.1 does not look: move the files across before the
  first start if the walks they save are worth keeping, as the
  [upgrade page](https://jmrp.io/docs/ghchronicle/install/upgrading/#a-path-setting-is-expanded)
  says.
- **Whether a comment is the accepted answer is a field.**
  `gh_discussion_comment` carried `is_answer` as a tag, and a maintainer
  accepts an answer days after the comment was written, or takes it back, so
  the value moved after the row's own date, which is what the measurements page
  says makes a field. As a tag, a comment read before it was accepted and again
  after was two rows at the same instant for ever, and in the exporter an item
  of two series, counted in both. 2.6.1 writes no `is_answer`: the `answers`
  field every row already carried, 1 for the accepted answer and 0 for any
  other comment, says the same thing, so no store needs a column, and InfluxDB
  3, which fixed `is_answer` as a tag column, has nothing to refuse. The
  exporter keeps `user`, `own` and the repository as labels, and not the
  answer. A store written before 2.6.1 and after it holds the measurement in
  two shapes: a comment an earlier release read gains one more row, without
  the tag, when a 2.6.1 sweep reads it again.
  The dashboards read both shapes, one row per comment in every store, accepted
  when any of its rows says so, so an answer accepted before the upgrade and
  taken back since still reads accepted. What makes it one shape again is
  dropping the measurement and running a `-backfill`: the table in InfluxDB 3
  and in PostgreSQL, the `github.discussion_comment` paths in Graphite, the
  `ghchronicle-gh_discussion_comment` index in Elasticsearch, as the
  [measurements page](https://jmrp.io/docs/ghchronicle/collectors/measurements/#how-to-read-the-tables)
  says; Prometheus holds nothing across a restart and needs nothing. A tool
  that makes the change is planned for a later release, in
  [#96](https://github.com/jmrplens/ghchronicle/issues/96).
- **The PostgreSQL sink conflicts on the key its table has.** The connecting
  sink built its `ON CONFLICT` from the tags of the points in hand, the key
  this release would declare, and a table an earlier release made keeps the
  key it was made with. Once `is_answer` stopped being written the two
  differed: measured against PostgreSQL 18.6, with a `gh_discussion_comment`
  table made with `is_answer` in its key, a point without the tag was refused
  with "there is no unique or exclusion constraint matching the ON CONFLICT
  specification", and the `gh_discussion` row of the same batch was rolled
  back with it. The sink now reads a table's primary key from the catalog when
  it reads its columns, once per table per process, and conflicts on that; a
  key column the point no longer carries takes the empty string every tag
  column defaults to, so the new rows sit beside the old ones until the table
  is dropped. Measured the same way, both rows were written, and the batch's
  other row with them. The SQL file sink cannot read a catalog: replayed into
  such a table, its `gh_discussion_comment` statements are refused one by one
  and the rest of the file loads.
- **The repository list is rebuilt half a tick before its hour.** Discovery
  kept the list while it was an hour old or less, to the millisecond, and the
  sweep an hour after the listing reads its clock a few milliseconds either
  side of the hour. When it read a hair short, the list outlived that sweep
  and a repository created in between waited a tick more: an hour and a
  quarter at the quarter-hour tick. It is the lateness 2.5.2 took out of when
  a family is due, and discovery takes the same half-tick margin.
- **The example configuration shows the cadences without setting them.**
  `config.example.yaml` set all thirty-four families under `every.families`,
  each to its release's built-in value, so a configuration copied from it
  pinned every cadence of that release. One copied from 2.5.1, compared line by
  line against the tagged example, keeps twelve families slower than 2.6.0
  runs them: `account`, `outbound` and `totals` at `12h`, `achievements` at
  `24h`, `stars`, `billing` and `analyses` at `6h`, `discussions` at `2h`,
  `deployments` at `1h`, and `activity`, `events` and `notifs` at `30m`. Nothing
  warns, since the warning at start-up is for a cadence four times shorter than
  the built-in one. The block is now commented out, every line with its
  built-in value and the reason for it, and a test fails when the example sets
  any cadence. Deleting those lines from a copied configuration is what picks
  up the current cadences; a line kept is a cadence chosen. The reason given
  for `actions`, "the only family with a per-minute rhythm", was wrong beside
  `events`, `notifs`, `activity` and `ratelimit`, which run at the same quarter
  hour, and it now says what the cadence is for.
- **"Security features" and "Artifact storage counted" read the newest row.**
  "Security features" took `MAX()` of `enabled` and `open_alerts` over the
  range, so a feature switched off inside the range read as on and an alert
  fixed inside it still counted at its peak. Every store now reads the newest
  reading of each repository's feature: InfluxDB and PostgreSQL number each
  full name and feature's rows newest first and keep the first, Elasticsearch
  buckets them by their newest timestamp, Graphite reads the last value of each
  series, consolidated by the last value, and Prometheus asked an instant query
  already. "Artifact storage counted" put `MAX()` of each of its four counts
  side by side, so the live size was the largest the range had held and
  Walked came from whichever sweep read furthest, which hid the short Walked a
  walk cut short by a failed page writes on purpose; the SQL stores now take
  all four from each repository's newest row. In the containerised suite,
  against InfluxDB 3 with a newer reading that finds a feature switched off
  and an older artifact total that walked further written beside a sweep, the
  two tables as they were read Enabled 1, Open alerts 1, Walked 9 and a live
  size of 205,800 bytes, where the newest rows say 0, 0, 2 and 204,800; they now
  read the newest rows.
- **Every other table of current state reads its newest reading.** The same
  fault was looked for in every panel of every store. In InfluxDB and
  PostgreSQL, "Account keys" took the least `days_since_use` of the range and
  "Environments" the least `days_since_change`, each of which climbs by one a
  day, so both read the range's first day, a month short over thirty days;
  "Account keys" also took the most `never_used`, which kept a key reading
  never used after its first use; "Repository settings" took each column's
  largest, so a setting switched off or a CODEOWNERS file mended inside the
  range read as it had been; and "Cache against the ceiling" kept a repository
  at a size its evictions had brought down, beside a tile and a table that
  read the newest. Each now keeps its series' newest row.
  Elasticsearch took the largest reading of the range, and said so, in
  seventeen tables where a `top_metrics` could not be used, since it hands a
  boolean back as text and appends nothing for an absent field: the security
  settings, code scanning setup, token permissions, branch protection, ruleset
  bypasses, deploy keys, stale branches, community profile, repository
  settings, policy files, sponsorship tiers, pinned items, profile flags, star
  lists, Dependabot ecosystems and both punch cards. Each series is now
  narrowed to its newest document before it is read, and a tag that can
  change, a status or a path, is one row as in SQL. Measured through Grafana
  13.2.1 and Elasticsearch 9.5.3, a branch protection whose second reading
  switched signatures off and dropped its review count read signatures 1 and
  reviews 2 before, and 0 and empty now. Two Elasticsearch tables failed
  outright there, "frame has different field lengths": "Account keys", whose
  `top_metrics` asked for three fields no key carries all of, and "Achievement
  progress" whenever a badge's page disagrees with its count, since such a
  badge carries no `percent` and no `next_threshold`. Both read the newest
  document the same way now, and the disagreeing badge is a row with empty
  progress. What still takes an extreme of the range does so because the
  extreme is what the panel means: a peak, an event rather than a reading, or
  a value that cannot fall.
- **The punch cards add up every cell of each repository's grid.** A punch
  card is a grid, a point per weekday and hour, and one read stamps every cell
  with the same instant. InfluxDB and PostgreSQL kept the newest row per
  repository and hour, or per repository and weekday, which is one arbitrary
  cell of those tied on that instant, and Elasticsearch the largest cell of
  each repository's hour or weekday. Through Grafana 13.2.1 in the
  containerised suite, with a cell added so that an hour holds two weekdays,
  Monday (3 at 09:00 and 5 at 10:00) read 3 in InfluxDB and PostgreSQL and 5
  in Elasticsearch, and 09:00 (3 on Monday and 6 on Tuesday) read 3 and 6;
  only Graphite, which sums every cell, read 8 and 9. The three now add up
  every cell of each repository's newest grid in the range. Graphite keeps
  each cell as a series of its own, so a cell a rewritten history emptied
  keeps its last count there, as both panels now say.
- **"Every bucket" gives the extremes of the range in every store.** The SQL
  stores put the most any reading in the range had used and the least any had
  left under Most used and Lowest remaining. Graphite and Elasticsearch put
  the newest reading under those names, and Prometheus the value as it stands,
  so a bucket spent to its last request an hour ago read as untouched in three
  of the five dashboards once it had refilled. Graphite now keeps the lowest
  remaining, consolidated by the minimum, Elasticsearch takes the largest
  limit and used and the smallest remaining, and Prometheus asks
  `max_over_time` and `min_over_time` over the range.
- **"Work elsewhere" lists each item once in Elasticsearch.** It listed the
  newest forty documents of `gh_external_contribution`, and an open item is a
  document for every day it is seen open, so one pull request filled a row a
  day and pushed older items off the table. Each item is now a bucket holding
  its newest document.
- **"Discussion answers" counts each comment once.** It counted rows in
  InfluxDB and PostgreSQL and documents in Elasticsearch, so a comment read
  before and after it was accepted was two comments and two accepted answers,
  and in Graphite it was one row for the whole account under a Repository
  column. It now reads one row per comment in every store, as "Answers
  elsewhere" does, and Graphite gives a row per repository.
- **Five Elasticsearch figures follow the repository picker.** The "Open
  alerts" tile of the Security row, in both its Dependabot and its code
  scanning count, the artifact and cache bytes of "Runs in range" and the
  total of "Downloads" read the newest value of every repository in the store,
  whatever the picker held, where their SQL twins and every other
  Elasticsearch panel of their rows read the picked repositories. The query
  the five share now names the picked repositories, as its SQL twin always
  has.
- **Four Elasticsearch panels rank by the measure they name.** "Events by
  type", "Events by repository", "Notifications" and "Topics" keep their top
  values by a metric, and named it by an id no metric of their query carried.
  Grafana then leaves the buckets in Elasticsearch's own order, by document
  count, so each kept the values with the most documents rather than the
  largest sum or the most repositories, and said nothing. Measured through
  Grafana 13.2.1 and Elasticsearch 9.5.3, with one event type of three
  one-event documents and another of one ten-event document, "Events by type"
  cut to one value kept the three events before and keeps the ten now. The
  punch cards and "Contributions by year" ordered by `_term`, the name from
  before Elasticsearch 6.0, which Elasticsearch 9.5.3 answers with "Cannot
  find aggregation named [_term]"; they worked only because Grafana 13.2.1
  rewrites it, and they now say `_key`.
- **The newest-reading sums keep two owners' repositories apart, and "Open the
  longest" lists the longest open.** "Open alerts", the artifact and cache bytes
  of "Runs in range" and "Downloads" add up each repository's newest reading,
  and InfluxDB, PostgreSQL and Elasticsearch took that reading per short name,
  so `alice/dotfiles` and `acme/dotfiles` were one series and whichever was read
  later stood for both. The exporter kept the five measurements behind them by
  `repo` alone, so Prometheus held one series for the two before any query ran;
  Graphite keeps the full name in every path and never merged them. The queries
  now take each series by `full_name`, still narrowed to the picked
  repositories, and the exporter keeps `owner` and `full_name` beside `repo` on
  `gh_dependabot_alert`, `gh_code_scanning_alert`, `gh_artifact_total`,
  `gh_actions_cache` and `gh_release`. "Alerts by severity", "Alerts by
  ecosystem", "Open alerts over time" and the count of releases beside the
  downloads read the same series, so their bars still add up to the tile; in
  Elasticsearch that count is still of distinct tags, as its description says.
  Measured through Grafana 13.2.1 with `alice/dotfiles` at 2 open Dependabot
  alerts and `acme/dotfiles`, read an hour later, at 5, the Dependabot count
  read 5 before and 7 now in InfluxDB 3.11.2 and PostgreSQL 18.6, and
  Elasticsearch 9.5.3 answered one row of 5 before and a row for each
  repository, 5 and 2, now, which the tile adds up; the exporter's reducer and
  the Prometheus tile, evaluated over the same two, read 5 and 7. "Open the
  longest" and "Open issues the longest" kept, in Elasticsearch, the twenty-five
  pull requests or issues of each repository with the most documents, for up to
  fifty repositories, where the SQL stores and Graphite list the twenty-five
  open longest, so a repository with more open items than that showed whichever
  had the most rows in the range. The repository and number buckets now keep
  their values by the largest open time, which puts the twenty-five open longest
  among the rows, and the table sorts them by it and keeps twenty-five. Measured
  the same way, with thirty pull requests in one repository open one to thirty
  days and the younger ones written more often, the query answered the
  twenty-five youngest before and the twenty-five oldest now. In Prometheus,
  where a row of "Open the longest" is a repository and its description now says
  so, the comments beside the open time were not capped, so the table listed
  every repository with an open pull request, those past the twenty-fifth with
  an empty Open for; they now keep to the rows the open time ranks. Both faults
  were reported in [#97](https://github.com/jmrplens/ghchronicle/issues/97).
- **Every panel keeps two owners' repositories of one name apart.** The sums
  above were the first of a class: about fifty panels in each store still
  partitioned, grouped, joined, deduplicated, ranked or bucketed by the short
  `repo` alone. "Open the longest" read `alice/x#5` and `acme/x#5` as one pull
  request, the configuration tables kept the newer reading of the two, "Commits
  behind a red branch", "Release assets" and the workflow tables joined one
  repository's rows to the other's, and every chart and bar per repository drew
  the two as one. InfluxDB and PostgreSQL now key 55 panels by `full_name`,
  Elasticsearch buckets 57 by it with the short name inside, Graphite groups 30
  by the full name's node and names the row by the short one, and Prometheus
  lists `full_name` in every `by` and `on` of 51. A table still shows the short
  name and the picker still filters by it; a chart in the two SQL stores names
  a series in full only when two in the range share its short name, as the
  [panels page](https://jmrp.io/docs/ghchronicle/dashboards/panels/) says. The
  exporter kept 46 measurements by `repo` alone, so Prometheus had merged the
  two before any query ran: every rule that keeps `repo` now keeps `owner` and
  `full_name` beside it, and the issue and discussion comment counts, which
  kept no repository and drew all of them as one row in "Comments left" and
  "Discussion answers", keep all three. Seven Graphite panels named their rows
  after a `sumSeries` that had already added every series into one, which
  graphite-web answers with one row named after the first series: measured
  against `graphiteapp/graphite-statsd:1.1.10-5`, three series grouped that way
  came back as one row holding 3. "Workflows that keep failing", "Steps that
  fail", "Comments left", "Clone amplification", "Checks that are not
  Actions", "Languages starred" and "Transitions over time" now group the
  series themselves. Four Prometheus tables that show the full name, "Comments
  left", "Discussion answers", "Commits by repository" and "Work elsewhere",
  dropped that column before renaming it and now show it. Measured through the
  containerised stack with `alice/twin#5` open ten days and `acme/twin#5` three,
  "Open the longest" answered one row before and two now in InfluxDB 3.11.2,
  PostgreSQL 18.6, Graphite and, through Grafana 13.2.1, Elasticsearch 9.5.3;
  "Views over time" in InfluxDB drew one series, `twin`, of 24 views before and
  `acme/twin` at 15 and `alice/twin` at 9 now.
- **Graphite tables that add their points up are consolidated by sum.** A
  table sends no `maxDataPoints`, so Grafana asks for the panel's width and
  graphite-web averages neighbouring points to fit it before the table adds
  them up: measured against `graphiteapp/graphite-statsd:1.1.10-5` with the
  repository's storage schema, three discussion comments over the last thirty
  days read 1.5 at 500 points and 3 with none. The twenty tables that add
  their points up now ask for the sum.
- **The Graphite cache table answers in the last hour of the day.** "Cache
  entries by key" reads, in Graphite, the refs of the last UTC day of the
  range. graphite-web rounds the end of what it reads up to the next hour, and
  `summarize` ends its days on the day after that end, so a range ending in
  the last UTC hour gained a day with no point in it; the query filled the
  empty buckets with -1 after `summarize` and kept the refs whose last value
  was not below zero, so it kept none, and the table was empty from 23:00 to
  midnight UTC. The -1 now goes in before the days are made, the day after
  the range has nothing to fill and stays null, and the last value read
  passes over it. A `timeSlice` to `now` does not mend it: graphite-web counts
  a sliced series' time from the start of the request rather than from the day
  `summarize` aligned it to, and the day after the range still read as inside
  it. Measured against `graphiteapp/graphite-statsd:1.1.10-5`, directly and
  through Grafana 13.2.1, with two refs written on the last day of the range
  and one evicted the day before, the range ending at 22:30, 23:30 and 23:59
  UTC: the two refs, then nothing and nothing before; the two refs at all
  three now. No other Graphite query fills the buckets of a daily
  `summarize`: the charts' extra bucket lies after the range and is not drawn,
  and the stats add up over one bucket aligned to the range's start.
- **The Graphite charts name their series again.** graphite-web renames every
  series it consolidates, as `consolidateBy(name,"sum")`, and Grafana draws
  that name as it is. Measured against the same image and Grafana 13.2.1,
  "Views over time" drew its two repositories as `consolidateBy(r1,"sum")` and
  `consolidateBy(r2,"sum")`, "Open alerts over time" its severity as
  `consolidateBy(high,"max")`, which its colours by severity then did not
  match, and "Artifact storage over time" its repository wrapped in two
  functions. Every consolidated chart, twenty-four targets, now gives its
  series back the names they came with and keeps the consolidation: the three
  read `r1` and `r2`, `high`, and `r1`.
- **Panel descriptions say what the panels read.** "Oldest open alerts" called
  itself the rows the two counts are made of, where since 2.6.0 the counts
  come from a read of the open alerts alone and the rows from the newest
  hundred in every state. The Overview's archived repositories hung on a range
  Prometheus does not take. "Achievement progress" had Pair Extraordinaire
  walked every hour, where the state file keeps a tally the hourly pass adds
  to and the whole history is walked once a week. "Work elsewhere" said the
  event feed forgets an item in three days, where it keeps its last three
  hundred events of thirty. The artifact tables blamed the five-page cap alone
  for a live size that is a floor, and a failed page does it too. "Every
  family" said its Repositories column was how many repositories a family was
  asked about, where it is the most one sweep of the range asked it about, and
  for `commits`, `issueevents` and `issues` it counts the repositories the
  movement query found nothing new in and the family left unread, so a family
  that read three can stand at thirty. Seventeen Graphite tables that take no
  median said the medians were over what the storage kept, two said a boolean
  is not a metric in Graphite, which keeps it as 1 or 0, and the note on
  failed job output told readers to set `every.joblogs`, which the loader
  refuses, where the key is `every.families.joblogs`.
- **The card counts two owners' repositories of one name as two.** The
  accumulator behind the SVG card keyed `gh_repo` and `gh_repo_language` by the
  short `repo` tag, so a user's `.github` and an organisation's, in a sweep
  that targets both, were one repository: the later reading replaced the
  other's stars, forks and language bytes, and the card's totals lost them,
  where the Overview, which keys by full name, counted both. The card now keys
  both measurements by `full_name`, and by the short name where a point
  carries none. The top repositories still show the short name, so they can
  show one twice, and a tie between two such rows is broken by the full name
  rather than by the order of a map. Fed two owners' `dotfiles`, a later
  reading of one of them, their languages and a repository with no full name,
  the card read 9 stars, 1 fork and 41 bytes of Shell before, and 16, 3 and
  141 after.
- **A one-shot run no longer reports at Info how it always runs.** "no write
  ledger remembers what the stores hold, listing the jobs of the runs the cache
  file remembers again" was printed at every `-once` run after the first,
  which is every cron job, every Action run and every Docker one-shot, and at
  every start of a service whose sinks keep no ledger (Loki, OTLP, the
  exporter, stdout, the file). It is now said at Debug, as
  `not every store keeps a write ledger, ...`, and at Info only when a ledger
  the configuration keeps reads empty, which is what deleting it to fill a
  wiped store looks like, as `the write ledger remembers nothing, ...`. What
  the runner does is unchanged: in none of these cases does it recall the runs
  the cache file remembers. The two `achievements` warnings that said "no
  progress rows today" say "no progress rows this pass", since the family runs
  every hour and the next pass writes the day's rows. A filter on the old
  texts stops matching.
- **Loki gets a contribution when it closes, and gets every closing.** The
  `external_contribution` stream rendered every row of
  `gh_external_contribution`, and the row of an item still open is stamped at
  00:00 UTC of each day it is seen open, so its line was sent only when an
  `outbound` pass wrote within an hour of that, and `max_age`, an hour by
  default, left it out otherwise. Measured in production on 2026-09-28: the
  pass before midnight ran at 23:59 UTC and the next, after a restart at
  00:44, at 01:01, and Loki held no contribution line for that day, against
  32 to 40 lines of open items on each of the five days before, all stamped
  00:00, and 3 lines of closings in all five. A closing is stamped when the item
  closed, and it had `max_age` alone as well, so it was sent only when the
  next pass wrote within the hour of it: an hourly pass does not, for an item
  closed in the seconds after the last one read the searches, nor, when it
  runs late, for one closed in the minutes it is late by, and no later pass
  sees it younger. Loki now gets what is an event: a pull request merged, one
  closed without merging and an issue closed, each at the moment it closed,
  in the sentences 2.5.2 gave them
  ([#83](https://github.com/jmrplens/ghchronicle/issues/83)). The row of an
  open search is no line at all, since it is a reading and not something that
  happened, and opening the item is already a line of the event feed; a
  closed row whose state and merged flag disagree still reads
  `USER's contribution OWNER/REPO#N`. The stream looks back the `outbound`
  cadence plus `max_age`, as the release stream has looked back the `repo`
  one since 2.6.0: two hours at the defaults, never more than six days and
  never less than `max_age`. A closing inside the lookback is sent by two
  passes, and its line carries the item's comment count and title, which can
  move in between: measured against Loki 3.7.7, the same line sent twice was
  kept once, and one whose `comments` had moved from 1 to 2 was kept as a
  second line at the same instant. Lines already in Loki keep what they said,
  and under `-once` `every.families.outbound` should say the schedule's
  cadence, as the
  [Loki page](https://jmrp.io/docs/ghchronicle/sinks/loki/) says.
- **The co-authored walk reads every commit of a long pull request.** The
  walk behind Pair Extraordinaire's progress reads the first hundred commits of
  each merged pull request beside the search page, and one with more and no
  `Co-authored-by` trailer in those hundred was counted as not co-authored and
  as a floor, kept in the state file with the count, so every pass said so.
  Production warned `co-authored pull request count is a floor` with
  `capped=false truncated=3` on every pass. Measured on 2026-09-28, the three
  were
  [jmrplens/gitlab-mcp-server#108](https://github.com/jmrplens/gitlab-mcp-server/pull/108),
  [#39](https://github.com/jmrplens/gitlab-mcp-server/pull/39) and
  [#190](https://github.com/jmrplens/gitlab-mcp-server/pull/190), of 143, 144
  and 248 commits, and the rest of their commits held no trailer, so the count
  of 33 was exact and the warning a false alarm. Such a pull request is now
  read on by its node id, a hundred commits at a time and ten pull requests to
  one aliased query, until a trailer turns up or the commits run out, and it
  stays a floor only when the query for its remaining commits fails. Against
  the live API the same day, the three took two queries of one point each, 77
  KB and 44 KB, and a whole walk of the account read 33 with nothing
  truncated: 41 queries with the counts query, in 1 minute 53 seconds. The
  rule the count is kept by has changed, so the first `achievements` pass
  after the upgrade walks the whole history once, as the
  [upgrade page](https://jmrp.io/docs/ghchronicle/install/upgrading/#achievements-walks-the-whole-merged-history-once-more)
  says; after that the extra queries are paid by the weekly whole walk and by
  each pass that walks the day such a pull request merged.
- **The documentation says what 2.6.0 does, in both languages.** The collector
  and measurement pages: `achievements` hourly, the two measurements whose url
  no table links, `gh_account_total` as one GraphQL query and one search, a
  cache walk that loses an entry still writing the total, what
  `gh_collector_family.repos` counts for the three families that ask first
  what moved, and the types of the fields 2.6.0 added. The cost pages: those
  three families and the movement query at a point per twenty-five
  repositories, the half hour `notifs` asks for, the starred list `outbound`
  reads, what makes a card pay cold, the co-authored walk of a first sweep,
  and a backfill that resumes where it stopped. How a sweep and a backfill
  run: one slow family a sweep, when a primed sweep runs every family, and
  what a backfill reaches that a sweep does not. Configuration: which keys are
  expanded and which are not, when the cache file is saved, the seven Debug
  lines, the lines a 2.6 sweep prints routinely, and the families whose cost
  follows activity. Installation: the Docker state directories that still need
  a `chown`, a state file mounted on its own, which is never saved, an Actions
  cache recipe that caches, the slow families arriving over two and a half
  hours after a service's first start, the five quarter-hour families an
  hourly schedule slows, and a new
  [upgrade page](https://jmrp.io/docs/ghchronicle/install/upgrading/) for
  2.5.x to 2.6.x and for 2.6.1. The start and reference pages: the log lines
  2.6 added, a 502 or 504 in `collector failed` that has already been asked
  twice, a dropped PostgreSQL table declared again only after a restart, the
  flat cadence keys the parser refuses, and a `state not saved` that names
  each way the rename into place fails. The sink pages: what both PostgreSQL
  sinks do to a table an earlier release made, Loki's one measured
  figure for the old release lines, its line formats and its lookback, and the
  joins and second windows Graphite and Elasticsearch cannot ask for. The
  dashboard and card pages: every panel paragraph against the generated files,
  the measurements each section reads derived from them, the archived
  repositories the Overview counts and the card does not, and how the card
  counts a repository. The landing page's calendar runs every hour. README,
  CLAUDE.md, CONTRIBUTING, SECURITY, RELEASING, the Action's notes, which
  promised a card without a token, and the pull request and bug report
  templates say what the code and CI do, and the stacks' README says the
  collector-only stack writes to its own log, not to a file. The code comments
  that still called `deployments` hourly and `achievements` daily, or had the
  event feed forget work in three days, say what 2.6.0 does.
  `make analyze` runs `check-compose` as CI does, and the site's stats check
  every row of the dashboards README's panel counts, four of which said 152
  where all five files hold 154.

Each change in behaviour carries a test shown to fail against the code before
it, run there again for these notes: the five path settings with `~` and with
`${VAR}`, a `~` with no home and an unset variable, each refused; the list
rebuilt a millisecond short of the hour; the refill said at Debug where no
ledger is kept; the example setting any cadence; a comment accepted between
two reads, in both walks that write it; the upsert on a table made with
`is_answer` in its key; the two comment tables read per comment in every
store; the newest reading of "Security features" and "Artifact storage
counted"; the extremes of "Every bucket"; "Work elsewhere" in Elasticsearch;
the twenty Graphite tables that add their points up; every description
above; the two `achievements` warnings; both Dockerfiles shipping the state
directory owned by the user they run as; the four tables of the SQL stores
read from their newest row and the seventeen of Elasticsearch from their newest
document; an extreme of the range read by any panel without a listed reason; a
`top_metrics` over a field the collectors do not always write; the punch cards
in every store; the five Elasticsearch figures without the picker their SQL
twins name; an Elasticsearch ranking by an id its query lacks; a consolidated
Graphite target under the name `consolidateBy` gives it; the card's totals,
the newest-reading sums in every store and the exporter's five gauges over two
owners' repositories of one name; the two open-longest tables in every store;
every query of every store, and every exporter rule that names a repository,
over two owners' repositories of one name; a Graphite query that fills the
buckets of a `summarize` not aligned to its range; the Loki line of every
kind, state and merged flag of a contribution, an open item's row sent or
counted as dropped, the lookback of each stream from its family's cadence, and
a contribution merged an hour and a half before the write, through the sink
the configuration builds; and a pull request of 150 commits whose trailer is
on its second page, and one whose remaining commits could not be read. Where
such a test calls something the old code lacks, it was run there with that
call stubbed. The binary against the fake GitHub holds that a one-shot run
says its refill at Debug and never at Info, that no comment carries
`is_answer`, that no row of an open outbound search reaches Loki, and that a
contribution merged an hour and a half before the pass does while one merged
past the lookback does not. The
containerised suite holds the two newest-reading tables against InfluxDB 3, as
above, and every bar of both punch cards against what the sweep's own points
add up to, in the four stores that draw them; against the dashboards before
it, that test failed in InfluxDB, PostgreSQL and Elasticsearch. CI's image job
and the release workflow read the owner of a new state volume on every image
they build, a check that fails on the images of 2.6.0.

Not verified, and worth saying plainly:

- None of it has run in production, which runs 2.6.0. The upgrade that puts
  the second shape of `gh_discussion_comment` beside the first is the first
  reading of it in a store.
- The dashboards over two shapes were checked on the statements and queries
  each store is sent, read offline. No suite writes a row of the old shape
  into a real store, so the Graphite join across the two depths of path and
  the Elasticsearch fold per comment have not read a store holding both. The
  PostgreSQL conflict on the old key was measured by hand against PostgreSQL
  18.6, and is held by a test with the catalog stubbed.
- The newest-reading tables were checked for their values against InfluxDB 3,
  and in Elasticsearch on one branch protection and two achievement badges
  read by hand; the punch cards are read bar by bar in the four stores that
  draw them. Beyond those, in the other four stores the containerised suite
  sends every panel through Grafana and holds that it is accepted and answers,
  not what it answers.
- The Graphite sum was measured on one table, the discussion comments, and
  the other nineteen follow from the same wrapper. The Graphite names were
  read on three of the twenty-four consolidated chart targets, and the ranking
  of the Elasticsearch panels on "Events by type" alone; the rest follow from
  the same change.
- The five Elasticsearch figures that now follow the picker are held by a test
  of their queries; no store was read with a repository picked.
- The state directory in the image was measured with images built here for
  linux/amd64, with Docker. The arm64 images, Podman and Docker Desktop were
  not run, and the check that CI and the release workflow now make was run by
  hand, against the published 2.6.0 image and one built here from the root
  Dockerfile, not yet on a runner.
- The card's count by full name is held by the accumulator's test. No account
  with two owners' repositories of one name was drawn.
- The keying by full name of the other panels was measured on "Open the
  longest" in four stores and "Views over time" in InfluxDB. The rest follow
  from the same helpers and are held by a test that reads every query of every
  store and the exporter's rules; the containerised suite sends every panel
  through Grafana and holds that it is accepted and answers. No Prometheus was
  read with two owners' repositories of one name.
- The newest-reading sums by full name were measured on the Dependabot count, in
  the three stores above; the other figures follow from the same two helpers and
  the same exporter rule, and are held by a test of their queries, which
  evaluates the Prometheus and Graphite ones over the two repositories as each
  store holds them. The Elasticsearch open-longest order was measured on one
  repository's pull requests. The cut to twenty-five across repositories, and
  the sum of the Elasticsearch tile's rows, are Grafana transformations and
  reductions, which run in the browser and which no measurement here reached.
- The path expansion was run on Linux. The `${LOCALAPPDATA}` paths of the
  Windows page and the cache recipe of the Actions page follow from it and
  were not run on Windows or on a runner.
- The discovery margin is held by the loop's tests, not seen in production.
- The contribution lookback is held by the sink's tests and the binary's
  against the fake GitHub, and the second line a moved comment count makes
  was measured against Loki 3.7.7 in a container; no production pass has
  sent a closing through it yet. How often a comment count or a title moves
  between the two passes that send a closing was not measured.
- The co-authored walk reading on was run live on one account, whose three
  long pull requests carry no trailer past their first hundred commits. A
  trailer found on a later page, and a refused query for the rest, are held to
  fixtures only, and no production pass has run it yet.
- Left out rather than unproven: a tool that drops and fills
  `gh_discussion_comment` again, which is
  [#96](https://github.com/jmrplens/ghchronicle/issues/96), and a warning for
  a cadence slower than the built-in one: a slower cadence is a configuration's
  to choose, and the example no longer chooses one for whoever copies it.

## 2.6.0 - 2026-09-27

Built on 2.5.2, which made every family run at the cadence it states, this
release runs ten of them at the cadences their measured cost allows and adds
what a reader of the store asked for and could not get: how large a
contribution elsewhere was and whether its repository is private, the moment
each release was published, an answer accepted after its comment left the
newest hundred, and an open security alert however old it is. A release now
reaches Loki once, at its publication, where every release was sent again
every hour, and a PostgreSQL database an earlier release made takes the new
fields, which it would have refused. And it stops paying for what an audit of
the production service's request log, 30.9 hours of 2.5.1, found bought
nothing: a fork's community profile and a second read of each named fork, 14
per cent of the charged `core` requests; a query for every repository where
nothing had moved, 43 per cent of the GraphQL points; the whole merged pull
request history read every day for one count, 31 per cent of the bytes; every
ETag the process held, forgotten at each restart; and the daily families run
in one sweep for ever, which made the first hour of each UTC day eight times
the median. The same audit found two things the store said wrong, fixed here
too: the entries of one Actions cache on one ref overwrote each other, and a
502 from a slow listing cost a repository its artifact storage row.

2.5.2 was never released on its own. Its changes, the Loki sentences, the
outbound searches past a hundred, the archived repositories in the totals, the
threads commented elsewhere and a scheduler that ran families a tick late,
ship in this release: they are in the
[2.5.2 section of the changelog](https://github.com/jmrplens/ghchronicle/blob/v2.6.0/CHANGELOG.md#252---2026-09-26).

- **Outbound rows say how large the change was and whether the repository
  is private.** `gh_external_contribution` said where a contribution went and
  what became of it, and nothing about the change or the repository, although
  the search it comes from returns both. A page that renders this work for
  others had to ask the API again for every pull request, and had no way to
  leave out an organisation's private repositories: the searches run with the
  account's token, and those come back beside the public ones. Each row now
  carries `private`, from the repository's `isPrivate`, and a pull request
  carries `additions`, `deletions` and `changed_files`, the names
  `gh_pull_request` uses; an issue carries none of the three.
  `gh_issue_comment` and `gh_discussion_comment` carry `private` as well, so
  every outbound measurement can leave private work out. They are fields and not tags, so no row already stored gains a second
  identity, and none of them moves once an item is closed, which is what lets
  them sit on a row dated when it closed. Every open item has them from the
  first sweep after the upgrade; an item closed before it has them once a
  backfill reads it again.
  ([#79](https://github.com/jmrplens/ghchronicle/issues/79))
- **The upstream repository's stars are a row of their own,
  `gh_upstream_repo`.** They were asked for on each contribution, as
  `repo_stars`, and are not there because that row is dated when the item
  closed: a count that moves nearly every day would rewrite a row of the past
  each time it moved, and in InfluxDB 3 an old partition with it. The new
  measurement is one row per repository the searches reached in the pass,
  stamped at the sweep, tagged `full_name`, `owner` and `repo`, with `stars`,
  `forks`, `private`, the primary `language` when GitHub detects one, and the
  repository's page. The Prometheus exporter keeps its newest reading per
  repository, as it does for `gh_pinned_item`. The "Work elsewhere" table
  gains a Stars column, the newest of these rows inside the range, joined onto
  each item in InfluxDB and PostgreSQL and merged by full name in Prometheus;
  Graphite and Elasticsearch cannot join two measurements in one table and say
  so in the panel. Until the first `outbound` pass of this release writes the
  measurement, which is within the hour, InfluxDB and PostgreSQL refuse that
  table rather than leave the column empty, as the
  [troubleshooting page](https://jmrp.io/docs/ghchronicle/reference/troubleshooting/)
  now says. A repository whose items are all closed, and further back than the
  page a sweep reads, keeps the row of the last sweep that read one of them, or
  of the last backfill.
- **Every release is dated at its publication, in `gh_release_published`.**
  `gh_release` is stamped at the sweep, because its downloads move, and
  carried the release's age as whole days counted back from it. The
  publication itself was stored nowhere, and the floored age cannot give it
  back: the date it reconstructs is a day late for any release published later
  in the day than the sweep ran, so jmrplens/libgen-mcp v2.0.1, published
  2026-09-23T18:28Z, read as the 24th. The new measurement is one row per
  release at its `published_at`, tagged `tag`, with `published` at 1,
  `prerelease` and the release's page, so counting releases per month is a sum
  and the latest stable release is the newest row with `prerelease` false. It
  costs no request, since the release list already carries the date.
  `prerelease` is a field here where it is a tag on `gh_release`: a
  pre-release is promoted by unticking the box on the published release, and
  as a tag the promotion would have been a second row at the same instant,
  which the sum counts twice. The exporter skips the measurement as history,
  as it does `gh_package_version`, since `gh_release` already serves a series
  per release. The first sweep after the upgrade dates the releases on the
  page it reads, and a
  [backfill](https://jmrp.io/docs/ghchronicle/how/backfill/) dates the rest.
  ([#80](https://github.com/jmrplens/ghchronicle/issues/80))
- **A draft carries no `age_days`.** GitHub sends a draft with `published_at`
  null, and the age measured from Go's zero time saturated at 106751 days on
  every draft row, beside a real maximum of 271 for the 159 published releases
  of the account measured, which skewed anything that averaged or ordered the
  field without leaving drafts out first. A draft has not been published, so
  it writes no `gh_release_published` row either. No panel read the field.
- **Loki gets each release once, at its publication, instead of every
  release every hour.** The `release` stream was rendered from `gh_release`,
  stamped at the sweep, so every `repo` pass pushed every release again as
  `release TAG of OWNER/REPO, N downloads`. Measured on 2.5.1 in production,
  over 30.9 hours and 27 `repo` passes, that was 4,313 of the 10,467 lines the
  sink sent, 41 per cent and about 3,355 a day: 160 releases 27 times each, in
  428 distinct texts, for the 2 releases actually published in those hours.
  The line now comes from `gh_release_published`, as
  `published release TAG of OWNER/REPO`, or `published prerelease`, at the
  second the release was published, which on that window is 2 lines. The
  stream keeps `kind="release"`, so a query written against it still reads
  it, and the download counts stay in the metrics store, where a gauge
  belongs. Lines already in Loki keep what they said.
- **The release stream looks back a `repo` cadence.** Dated at the
  publication, a release is first seen by the `repo` pass after it, so one
  published just after a pass read its repository is a whole cadence old when
  the next pass writes, plus however late that pass runs, and `max_age`, an
  hour by default like the cadence, would have left it out for good. That
  stream alone now looks back the `repo` cadence plus `max_age`: two hours at
  the defaults, seven with `repo: 6h`, and never more than six days, a day
  short of the week Loki's `reject_old_samples_max_age` allows. Loki refuses
  an old line only for being behind a newer one in its stream, which the sink
  still checks against what it sent before. A release published in the hour
  before a pass is sent by that pass and again by the next, the same line at
  the same instant, which Loki keeps once. Under `-once` the cadence that
  matters is the schedule that runs the binary, so `every.families.repo`
  should say it. The sink also stopped judging a push against the push's own
  newest entry: it sends each stream oldest first, which Loki takes whole, and
  that rule would have dropped the older of two releases one pass carried.
- **Loki's out-of-order window is an hour, and the pages say so.** The Loki
  and troubleshooting pages, the configuration's comment and
  `config.example.yaml` gave it as about two hours, and told whoever raised
  `max_age` to raise `out_of_order_time_window` with it, which is a Prometheus
  setting. The window is half of the ingester's `max_chunk_age`, an hour by
  default, and that is the setting they now name. `max_age` keeps its default
  of an hour, which is that window.
- **An answer accepted late is read.** A sweep reads the newest hundred
  discussion comments the account wrote, and a comment's `is_answer` was
  refreshed only while it was inside that window, which is measured in
  comments and not in time: an answer accepted after its comment had left it
  was written as an answer only by a backfill. On 2026-09-26 the account had
  108 comments and 15 accepted answers, one accepted fourteen days after it
  was written, and the newest hundred no longer held one of the 15. The
  `outbound` family now also reads
  `viewer.repositoryDiscussionComments(onlyAnswers: true)`, which lists the
  comments that are their discussion's accepted answer whatever their age,
  walked back from the newest end: five pages on a sweep and every page in a
  backfill, a GraphQL point a page. An answer both reads return is written
  once, because the write ledger does not dedupe within a batch and the
  exporter would count it, and weigh its upvotes, twice. The comment walks
  also hand up the rows they read before an error now, as the searches
  already did, so a failed answer walk does not cost the newest hundred.
  ([#81](https://github.com/jmrplens/ghchronicle/issues/81))
- **An open security alert is counted however old it is.** A sweep reads the
  newest page of each alert list, a hundred alerts in every state, and took
  `open_alerts` on `gh_security_feature` and the per-severity `open` of
  `gh_dependabot_alert` and `gh_code_scanning_alert` from that page. An alert
  still open behind a hundred newer ones that were fixed was not counted, so
  such a repository read 0 open in the Security panels of all five stores,
  the number a reader is most likely to repeat. When a walk stops with alerts
  still behind it, a full page on a sweep or the date bound of a backfill, the
  list is now read again with `state=open`, to its end, Dependabot by cursor
  and code scanning by page, and the counts come from that. The item rows are
  unchanged. The extra requests are conditional like every other page, and a
  refusal of them is taken as being about the walk rather than the
  repository: the counts fall back to the page, and the feature is not
  recorded as switched off nor the refusal remembered for a day. A list
  shorter than a page, and a backfill that walked the whole list, ask nothing
  more, so on the account measured two lists pay for it, code scanning on
  jmrplens/Cloudflare-DNS-Updater and Dependabot on jmrplens/jmrp.io.
  ([#82](https://github.com/jmrplens/ghchronicle/issues/82))
- **Code scanning's `alerts` is the repository's total.** When the page comes
  back full, it is read from the last page GitHub declares for a page of one
  alert: 1,393 on jmrplens/Cloudflare-DNS-Updater, where a sweep wrote 100.
  A 304 carries no Link header, and the client replays the one its 200 came
  with. Dependabot's list pages by cursor and declares no last page, so there
  `alerts` stays the rows read, and the measurements page now says that 100
  on a sweep means a hundred or more; a backfill that walks the whole list
  writes the total.
- **PostgreSQL takes a field an earlier release never wrote.** The SQL file
  sink and the PostgreSQL sink declared a table the first time a process, or a
  rotated file, met its measurement, as a `CREATE TABLE IF NOT EXISTS` with
  every column of that batch, and that statement does nothing at all to a
  table an earlier release made. A field the earlier release did not write
  reached the `INSERT` with no column, and PostgreSQL refused the statement
  and the batch around it, on every write after it, since the sink took the
  table as declared. This release adds fields to three measurements that have
  tables already. The `CREATE TABLE` now declares the time and the tags, which
  are the key, and each field follows as
  `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`, which means the same thing to a
  new table and to one any earlier release made. The PostgreSQL sink reads
  the catalog the first time its process meets a table and adds only the
  columns it lacks, because PostgreSQL takes an `ALTER TABLE`'s exclusive
  lock before it checks `IF NOT EXISTS`, so one per field on every restart
  would wait behind each Grafana query reading the table and hold up every
  query after it. A statement the server refuses is sent again on the next
  write rather than taken as done. The file says every field, since a
  replayed file cannot ask, and psql prints a notice for each column a table
  already has.
- **The entries of one Actions cache on one ref are one row, and it holds
  them all.** `gh_actions_cache_entry` is stamped at the start of the UTC day
  and tagged with the repository, the ref and `cache`, the key cut before its
  content hash, and every CodeQL overlay cache on a branch cuts to the same
  tag, as several other caches do. The entries of one cache on one ref were so
  many writes of one row, and the store kept whichever came last: on
  2026-09-26 the fifteen CodeQL caches on main of jmrplens/jmrplens, 57.9 MB
  between them, were stored as one of 3.8 MB, and on 2026-09-27 the account's
  737 entries came to 380 rows. The write ledger holds one value a row, so it
  sent the rest of each group again on every pass: an `actions` pass with
  nothing new wrote 345 rows, about 270 of them these. The collector now sums
  them into the row: `caches` is how many entries there are, `size_bytes`
  their total, `days_since_use` and `key` those of the most recently used, and
  `age_days` that of the oldest. The fields are the ones the measurement had,
  so no store needs a column, and the rows of the days before the upgrade keep
  the one entry the store kept. "Cache entries by key" reads the sums in all
  five stores: the SQL stores add up `caches` where they counted rows,
  Prometheus gains an Entries column, Graphite adds each ref's last value, and
  Elasticsearch takes each ref's newest document where it summed every
  document in the range.
  ([#91](https://github.com/jmrplens/ghchronicle/issues/91))
- **The cache listing is read past its first hundred, in an order a cache hit
  does not change.** It stopped at the hundred entries used most recently, and
  on 2026-09-27 jmrplens/ghchronicle listed 118 and jmrplens/mikroscope 232.
  It is now read a hundred a page, up to ten pages, newest created first.
  GitHub's default order is by last use, which every cache hit changes: an
  entry restored between two pages moved to the front, the one that ended a
  page was read twice and one further down never was. By creation a hit moves
  nothing, and a new entry lands on a page already read. A deletion between
  two pages still loses one, so a walk is taken as whole only when it read as
  many distinct entries as the first page's `total_count` said; otherwise the
  pass writes the totals and no entry row, reports no failure, and the day's
  next pass writes them. A page past the first that fails leaves the rows out
  rather than write part of a cache over the whole of it. The extra pages are
  conditional, and the account's listings answered 304 to 3,059 of 3,256
  requests from 2026-09-25 12:58Z to 2026-09-27 01:39Z.
- **A REST request the gateway gives up on is asked once more.** GitHub's
  artifact listing turned slow on the two repositories of the account with
  the longest artifact history, and a request past the gateway's ten seconds
  comes back 502: in the audit's 27 `artifacts` passes, jmrplens/jmrp.io's
  walk ended in one 12 times and jmrplens/phonometry's 3. Over the whole log,
  2026-09-11 to 2026-09-27, 36 of 397,455 REST GETs answered 502 or 504, 25
  of them after 10.4 to 10.8 seconds, and a page of one took as long as a
  page of a hundred. The client now asks a 502 or a 504 once more, two
  seconds later, before any collector sees it, so every REST family has it.
  The retry is charged like the request it repeats, so it passes the brake
  again; it carries the validator the first attempt carried; and a
  cancellation during the pause sends nothing more. A 500 and a 503 are not
  asked again, and neither is GraphQL, whose gateway error means a query too
  large, which the collectors already ask again with a smaller page.
  ([#89](https://github.com/jmrplens/ghchronicle/issues/89))
- **An artifact walk cut short still writes the repository's total.**
  `gh_artifact_total` was appended after the walk, so a failed page cost the
  repository its storage row for the pass, as it did jmrplens/jmrp.io in 12
  passes of 27. It is now written from the pages walked when a later one
  fails, with `walked` below `count` marking the live figures as a floor, as
  it already did for a walk the five-page cap stopped. A failed first page
  still writes nothing, because a row of zeros would read as every artifact
  gone.
- **Ten families run more often.** `events`, `notifs` and `activity` every
  quarter of an hour instead of every half, `deployments` every half hour
  instead of every hour, `stars`, `billing` and `analyses` every hour instead
  of every six, `account` and `totals` every hour instead of every twelve, and
  `discussions` every hour instead of every two. Their extra passes are
  answered almost entirely by 304s, which are free, or cost a handful of
  GraphQL points, and several of them change far more often than they were
  read: the event feed had moved in 43 of 46 half hours, and the billing
  report's month in progress answered 200 to all 46 six-hourly conditional
  reads since 2026-09-13. Costed from the request log of the production
  process from 2026-09-25 12:58Z to 2026-09-26 19:50Z, over 37 repositories
  and with each family's first pass left out so that every pass counted had a
  warm ETag cache, they add about 250 billable `core` requests and 500 GraphQL
  points a day, 0.2 and 0.4 per cent of what the two hourly budgets of 5,000
  allow in a day, and 22 search requests. The points are mostly `deployments`,
  eight a pass, and `totals`, six; the `core` requests mostly `activity`,
  `events` and `analyses`, which are charged only for what moved. With the
  half tick of 2.5.2 these are the cadences the families really run at, and
  the shortest is still a quarter of an hour, so the tick does not move. A
  configuration that names one of them under `every.families` keeps what it
  names. The Overview's archived stars, which a range shorter than the
  `totals` cadence can leave out, now need a range of an hour rather than
  twelve.
  ([#93](https://github.com/jmrplens/ghchronicle/issues/93))
- **The reasons the start-up warning quotes are the ones measured.** Each
  family's `why`, which the warning about a cadence set far shorter than the
  built-in one quotes, now says what a pass costs and how fast the data moves.
  Five were not so, and are corrected whether or not their cadence changed:
  `commits` said a request per commit, where it is a GraphQL point per
  repository, and since the change below only per repository whose default
  branch moved, 38 of 999 answers measured, with one more per twenty-five
  repositories to ask which; `issues` said a request per item, where it is one
  or two points per repository whose items moved, and up to about nine once a
  day for a whole page; `repo` said one request, where it is three REST
  requests per repository and two points per ten; `rulesets` said its
  requests answer 304 until somebody edits one, which held only in a process
  that lived a day, none of the 43 after a restart being conditional, and now
  holds across a restart, since the ETag cache is kept beside the state file;
  and `billing` said a few times a day at most, where it had changed at every
  read. `issueevents` and `achievements` say what they cost after the changes
  below. No family ships at two hours any more, and that rung stays on the
  ladder the warning's factor of four is worked out from, since it is where
  one step down from six hours lands.
- **The families of six hours or more take turns.** A family that runs is
  marked with its sweep's instant, so families that once ran in one sweep came
  due together at every cadence for ever, and the state file carried them
  across restarts. In production the eight daily families ran in the first
  sweep of each UTC day and the twelve-hour ones together 45 minutes later: on
  2026-09-26 that first sweep took 294 charged `core` requests and 24.3 MB,
  where the median sweep took 17.5 requests, and its hour was eight times the
  median hour in `core` requests. The service now starts at most one family
  of six hours or more in a sweep and leaves the others due for the next
  tick, the one overdue longest first, counted from the later of its last run
  and the last time it was let start, so a family whose every pass fails does
  not take every turn. Once two have run in different sweeps they stay apart,
  so the wait is paid once, and at worst it is a tick for each other slow
  family: 2h30m for the last of the eleven at the built-in cadences, 3h with
  `deps` and `history` on at a day. A configuration with more slow
  families than one a tick can start within their cadences starts the fewest
  that fit. `-once` still runs every family that is due, having no next tick
  to leave one for, and a backfill, a card and the sweep that primes the
  Prometheus exporter run every family; the primed sweep now marks as run
  only those that were due, where marking them all put the group back
  together at every restart. The log names who starts and who waits, under
  `slow families due together take turns`. Every family keeps its cadence and
  its cost; only the sweep it lands in moves.
  ([#87](https://github.com/jmrplens/ghchronicle/issues/87))
- **Commits, issues and issue events ask first what moved.** The three read
  only what moved since a window of their own, one GraphQL query per
  repository on every pass, and GitHub charges a query for the page it asks
  for, not for what comes back. In the audit's 30.9 hours, 961 of the 999
  `commits` answers held no commit, and 468 of the 968 incremental `issues`
  answers and 486 of the 1,005 `issueevents` answers held no item: 2,077
  points for nothing, 43 per cent of the process's GraphQL spend. A sweep that
  runs any of the three now first asks every repository, twenty-five to an
  aliased query at a point each, when the head of its default branch was
  committed and when its newest issue and pull request were updated, and each
  family leaves unread a repository where nothing moved since the start of
  its own window. For `commits` that is exactly when the read comes back
  empty, since `history(since:)` filters on the committed date. The query is
  asked once a sweep, by the first of the three to reach a repository. A
  repository it did not answer for, a failed query, the daily whole page of
  `issues` and every backfill are read as before, and the log says how many
  repositories each family left unread. On this account it costs two points
  a sweep and would have saved 2,023 points in those hours, about 66 an hour,
  and more than that, since a repository whose items all predate the window
  answered a page anyway and is skipped too. Twenty-five is the batch because
  fifty took up to 7.8 of the gateway's ten seconds on busy repositories.
  ([#92](https://github.com/jmrplens/ghchronicle/issues/92))
- **The co-authored pull request count is kept, and each day adds to it.**
  `achievements` counted Pair Extraordinaire by walking every public merged
  pull request of the account, with the message of every commit in it, on
  every daily pass, though a merged pull request never changes: 34 or 35
  queries and 18 to 24 MB a day for one number, on an account with 2,315 such
  pull requests, and 22.0 of the 70.9 MB the service transferred in the
  audit's 30.9 hours. The state file now keeps the count, the last UTC day it
  covers, the version of the rule it was counted by and the day the whole
  history was last walked, and each pass walks only the days since and adds
  what it finds. Today is counted but not settled, since pull requests are
  still being merged into it, and the next pass walks it again; a `merged:`
  range is of UTC days, which is what lets a pass settle a day by the clock.
  The whole history is walked again once a week, when the rule changes, on a
  backfill and when the tally is missing or dated today or later, because the
  count can go down: a repository made private or deleted takes its pull
  requests out of `is:public`. A walk that fails leaves the tally as it was.
  Run live, a pass over the last one to four days read 54 KB to 874 KB in two
  to three seconds, where the whole walk is 35 queries, 23.7 MB and 94
  seconds. The first pass after the upgrade finds no tally and walks the whole
  history once.
  ([#90](https://github.com/jmrplens/ghchronicle/issues/90))
- **A fork's community profile is asked once a day, and a named repository is
  not read twice.** GitHub serves no community profile for a fork, and its 404
  carries no ETag, so it was charged in full on every `repo` pass: 404 of them
  in the audit's 30.9 hours for the fifteen forks the account names in
  `targets.repos`. Discovery also read each named repository again for the
  four flags the owned listing had just returned, and a fork's body embeds
  its parent's counters, which move, so 212 of those 405 reads were charged.
  Together that was 616 of the 4,426 charged `core` requests, 14 per cent.
  The community profile now goes through the refusals the runner remembers
  for the `repo` family, as security, analyses, inventory and deps already
  do, so a repository GitHub refuses it for, fork or not, is asked once a
  day, 15 a day here where the hourly cadence made it 360, and one it starts
  answering for is noticed within the day; a backfill still asks. Discovery
  takes a named repository from the listing that returned it, matched without
  regard to case and keeping the configuration's spelling, and reads only a
  name no listing returned, such as another owner's repository.
  ([#86](https://github.com/jmrplens/ghchronicle/issues/86))
- **A restart keeps what the process learned about GitHub.** The ETag cache,
  the workflow runs whose jobs were written, the refusals remembered for a
  day and the page sizes `totals` sets for the pull request query lived in
  the process, so every restart paid for all of them again, and a daily
  family in a process that did not live a day never got a 304: the first 38
  minutes after the restart of 2026-09-26 spent 1,092 charged `core` requests
  on passes that cost about 66 warm. The runner now keeps all four in a file
  beside the state file, `<name>-cache.bin`, read at the first sweep, written
  at most every five minutes and once more on the way out, with mode 600 like
  the state file, since it holds what GitHub answered about private
  repositories too. It has no setting and follows the state file, so the
  Docker volume, the systemd `ReadWritePaths` or the Action's cached
  directory that holds the state file holds it as well; the
  [configuration page](https://jmrp.io/docs/ghchronicle/configuration/#the-cache-beside-it)
  says what is in it. An answer is kept under its URL and a digest of what
  its collector decodes, so an upgrade that adds a field to one asks those
  URLs again rather than answer a 304 with a body stored without it. The file
  keeps what was asked for within twice the longest cadence, never less than
  a day, leaves out any answer over a megabyte and stops at 64 MB, least
  recently asked for first. A file cut short, damaged or of another format is
  set aside with a warning, which costs what deleting it costs: one pass of
  each family at a cold cache's price, and nothing else. A card-only run and
  a backfill read it and do not write it, the backfill because its deep pages
  would crowd the sweeps' answers out.
  ([#88](https://github.com/jmrplens/ghchronicle/issues/88))
- **A remembered run is recalled only where every store holds its jobs.** A
  run in the cache file is a claim that its jobs were written, so a start
  recalls none where nothing says what the stores hold: with no write ledger,
  as when the ledger is deleted to fill a wiped store again, with
  `dedupe_file: off` or a store's own `dedupe: false`, or in a run that ends
  with its sweep; and where a destination was added since the file was
  written. A pass a store refused forgets its runs as well. Their jobs are
  then listed and offered again with every other point.
- **A first sweep with no page sizes runs `totals` first.** The pull request
  query is sized per repository from the counts `totals` reads, and a restart
  was meant to run `totals` first; only the sweep that primes the Prometheus
  exporter did. On 2026-09-26 the daily whole page of `issues` cost 328 points
  where it had cost 139 on each day before, a page of fifty for 37 of its 38
  requests. A first sweep that finds no page sizes, in the process or in the
  cache file, now runs `totals` before the pull requests, whatever its
  cadence says.

These were found by checking this release, deployed, against GitHub panel by
panel, and are fixed before the tag:

- **The Overview counts an archived repository only while the collector
  reads it.** With All selected, the stars and forks let every archived
  `gh_repo_total` row in the range through, however old, where a live
  repository counts only while the picker lists it, which is while a sweep has
  written its `gh_repo` in the last seven days. Measured on 2026-09-27 against
  the production store over the default thirty days:
  jmrplens/portainer-mcp-enhanced, an archived fork this configuration does
  not collect, with `include_forks` off, had one row, from a backfill on
  2026-09-18 under an earlier configuration, and added 8 stars and 3 forks,
  so the tile read 393 and 106 where GitHub gives 385 and 103 for what the
  sweeps collect: 305 and 79 for the 37 live repositories and 80 and 24 for
  the 17 archived ones set aside. An archived row now counts only for a
  repository with a `gh_repo_total` row in those same seven days, which every
  `totals` sweep writes for one set aside, an hour apart by default. InfluxDB
  and PostgreSQL ask that of the repository, as the picker does, so a range
  that ended a month ago still counts one the collector reads today; the query
  now gives 385 and 103 against production. Elasticsearch and Graphite cannot
  ask one window about another, so they keep the archived rows of the last
  seven days, and a range that ended more than a week ago leaves the archived
  repositories out there, which their panels say. Prometheus needs nothing: an
  instant query sees what the running collector pushed in the last five
  minutes. ([#78](https://github.com/jmrplens/ghchronicle/issues/78))
- **"Every repository, ever" is each repository's newest row.** It took
  `MAX()` of every column over the range, grouped by the short name, and
  stars, branches, tags, releases and open issues go down: on the same day
  jmrplens/FFT2octave read 4 stars, from that backfill's row of 2026-09-18,
  where GitHub and its newest row said 3, and it listed
  portainer-mcp-enhanced as well. The SQL stores now keep each repository's
  newest row in the range, one per `full_name`, so two owners' repositories
  of one name are two rows, with the Overview's rule for archived ones; commits
  and merges only grow, so they read as before, and the link is the newest
  row's. InfluxDB 3.11.5 refused the row numbering and the `IN` of that rule
  in one `SELECT` over `gh_repo_total` ("Window schema has wrong number of
  fields") and answers with the filter a level below, so that is where it
  sits.
  Against production the table lists 54 repositories, FFT2octave at 3 stars
  and portainer-mcp-enhanced not at all. Elasticsearch buckets by the full
  name, and hides the column, where it bucketed by the short name, and keeps
  the archived documents of the last seven days; Graphite keeps the archived
  points of the last seven days; Prometheus already read each series' current
  value.
- **"Cache entries by key" is what each repository holds now.** It added up
  each ref's newest row anywhere in the range, and a ref whose caches GitHub
  evicted keeps its last row: jmrplens/gitlab-mcp-server's `golangci-lint`
  read 128 entries and 9.46 GiB over 108 refs, the oldest row from
  2026-09-18, more than `gh_actions_cache`, GitHub's own total, gave the whole
  repository, 87 entries and 9.96 GiB. The rows are stamped at the start of
  the UTC day and rewritten through it, and the panel now reads only those of
  the last day in the range the collector read a repository's caches: in
  InfluxDB and PostgreSQL the rows at each repository's newest timestamp, in
  Elasticsearch a terms bucket on the timestamp under each repository that
  keeps the newest, where it read each ref's newest document. Against
  production the query gives `golangci-lint` 44 entries and 3,312,061,861
  bytes over 24 refs, byte for byte what GitHub lists for its
  `golangci-lint-` keys; `?key=golangci-lint` matches by prefix and also
  lists the 20 entries of `golangci-lint.cache-Linux-2959` and `-2960`, 64
  and 3.94 GiB in all, which the table shows as caches of their own. Graphite
  cannot find each repository's newest day, so it reads the last UTC day of
  the range, and its table is empty from midnight UTC until the day's first
  `actions` pass; it used to carry each evicted ref to the end of the range.
  Prometheus holds the value last pushed for each ref, so an evicted one
  counts there until the exporter drops it a day later or, pushed over OTLP,
  until the process restarts, and the panel says so there.
  ([#91](https://github.com/jmrplens/ghchronicle/issues/91))
- **`-list` says what a sweep writes for an archived repository set aside.**
  It printed `(archived: the archive date only; a backfill collects it)`
  beside each, which stopped being true when 2.5.2 began writing its
  `gh_repo_total` row on every `totals` sweep, as the first production run of
  this release showed. It now prints
  `(archived: its archive date and lifetime totals; a backfill collects the rest)`.
- **The achievements are read every hour.** The family ran once a day because
  every pass walked the whole merged history, 18 to 24 MB. Since the
  co-authored count is kept, a pass is the profile page, 36 KB and off the
  budget, and two GraphQL points for the pull requests merged since the day
  before, about 48 points a day at the hour. At a day, a tier reached in the
  morning waited for the next night: on 2026-09-27 the account had 16 accepted
  answers and GitHub showed Galaxy Brain silver, while the dashboard showed
  bronze from the 15 of the night's pass. The whole history is still walked
  once a week, and the rows are still one a day, rewritten until it ends. Out
  of the families of six hours or more, it no longer takes turns, which is
  what brings the longest wait above to 2h30m.
  ([#90](https://github.com/jmrplens/ghchronicle/issues/90))

Each of the three panel fixes carries a test shown to fail against the
queries before it, in every store it holds: the statement or query each store
is sent, read offline, and for the archived rule an evaluation of the Graphite
targets over an account holding a repository nothing has written for nine
days. The containerised suite writes the three kinds of stale row into
InfluxDB 3.11.2 beside a sweep, and against the dashboards before the fixes it
read 91 stars for 83, listed the repository nobody collects, gave the set-aside
one 8 stars for 3 and a cache 9 entries for 4; after them, none of these.

Measured on 2026-09-26 against the live API with this account's token: the
five outbound searches cost a point a page with every new field and without
them, over 102 items in 51 repositories, the answer growing from 35.9 KB to
52.9 KB, and the three comment walks a point a page with `isPrivate` and
without it. `onlyAnswers` exists on github.com and in the schema of GHES 3.17,
the oldest published, lists oldest first like the unfiltered connection, and
costs a point a page, and the 14 answers inside the newest hundred came back
byte for byte the same from both queries. On jmrplens/Cloudflare-DNS-Updater
the `rel="last"` page of `per_page=1` reads 1,393 code scanning alerts, the
1,393 distinct alerts a backfill wrote; run live, two of the account's alert
lists fill their first page, both of their open lists are empty, and a second
read answered every extra request 304. In the proxy log the cadences were
costed from, a `core` request answered 304 left `x-ratelimit-used` where the
request before it in the same rate window had put it 11,692 times out of
11,771, and the star histories answered 304 to 184 of 185 conditional reads
and `activity` to 2,320 of 2,356. Against Loki 3.7.7 with its default limits,
a stream holding an entry five minutes old took one 55 minutes old and
refused one 75 minutes old; an entry two hours old into a stream with nothing
newer was taken, one six days old was taken and one eight days old refused
with "timestamp too old"; a line sent twice at the same instant came back
once, again after its chunk was flushed; and one push of entries from 23
hours, 12 hours and a minute ago into an empty stream was taken whole.
Against PostgreSQL 18.6: a `gh_external_contribution` table written by one
sink, then a second sink process writing two more fields, answered
`column "additions" of relation "gh_external_contribution" does not exist` and
wrote nothing, and with each field declared as a column of its own the same
sequence wrote the row. With a reader holding a table,
`CREATE TABLE IF NOT EXISTS` returned in 0.4 ms and the catalog read in 15 ms,
while an `ADD COLUMN IF NOT EXISTS` for a column already there waited until a
one second `lock_timeout` refused it and a `SELECT` behind it waited 3
seconds; a restarted sink with a `lock_timeout` of 500 ms wrote in 32 ms.

The audit counted the log of the proxy in front of the production service,
one line per GitHub request with its status, rate headers, GraphQL cost and
size, over one process of 2.5.1 from 2026-09-25 12:58Z to 2026-09-26 19:50Z:
25,857 requests, 4,426 of the 21,828 `core` ones charged, 4,786 GraphQL
points and 70.9 MB on the wire; the rows written are the journal's. Measured
live on 2026-09-27: all 28 of the account's forks answered their community
profile 404 and its 39 other repositories 200, and the owned listing and a
read of each repository agreed on the four flags for all 67; page 3 of
jmrplens/phonometry's artifact listing answered 502 after 10.5 seconds and
the same request two seconds later 200 in 1.6; jmrplens/mikroscope's cache
listing honoured `sort=created_at` and its direction, over 240 entries with
distinct creation times, and after the change jmrplens/jmrplens wrote two
cache rows, the CodeQL one with `caches` 15 and 57,894,432 bytes, and
mikroscope 116 over 232 entries with no identity shared. Against golang/go,
whose head was committed at 22:27:19Z and authored three days before,
`history(since:)` held the head from that second and nothing from the next.
The movement query took 5.2 to 7.8 seconds for fifty of the hundred most
recently updated repositories with more than twenty thousand stars and 2.9
to 4.8 for twenty-five, and a hundred cost 2 points and came back with
`RESOURCE_LIMITS_EXCEEDED` past the sixty-fifth alias. A `merged:` range held
a pull request merged at 00:05Z and one at 23:18Z each in its own date only.
One sweep of every family kept 1,065 answers in the cache file, 10.3 MB of
bodies and 1.6 MB of file, none over 404 KB, and the process before the
audited one, which lived five and a half days, held 6,695 URLs, about 99 MB,
of which the 2,517 asked for in its last 48 hours come to about 31 MB.

Each change in behaviour carries a test shown to fail against the code before
it: the draft's age, the promoted release, the Loki line and its lookback, the
answer past the newest hundred, the column an earlier process never wrote, the
exporter's reading of an upstream repository, the open alert behind a hundred
fixed ones, a day of ticks at the built-in cadences, which fails on all ten
against the old table, the entries of one cache on one ref and a listing that
changes while it is read, a 502 answered on its second asking and the
artifact total kept past one that is not, a fork asked for its community
profile once a day, six slow families due in one sweep, which the old loop
started together, the co-authored count added to across a restart, and a
repository nothing moved in, which the old runner asked all three families
about. Where such a test's file calls something the old code lacks, it was
run there with that call stubbed, or with the tests that need it set aside.
The binary against the fake GitHub holds the rest: a second process asks
with the validators the first one stored and is answered 304, a named fork
is asked nothing the listing answered, a second sweep leaves unread what did
not move, and the cache rows add up to the totals the fake declares with no
identity shared, each of which fails against the code before it. The
containerised suite now runs "Cache entries by key" against every store with
rows in it, InfluxDB and PostgreSQL no longer excused. The new fields are
held by the outbound golden file, and the release lookback by a test of the
binary against the fake GitHub as well as the sink's own.

Not verified, and worth saying plainly:

- Production has run it for hours, not days: long enough for the panels to be
  checked against GitHub, as above. The cost of the new cadences is projected
  from 2.5.1's request log, not read from 2.6.0 running them, and so is what
  the audit's fixes save: every saving above is that log with the waste
  counted out, and the first day after the upgrade is the first reading of
  both. The same is true of the release lines in Loki, the accepted answers
  and `gh_upstream_repo`.
- The upgrade is the one start with no cache file, so it pays for the first
  pass of each family in full once, and the first restart after it is the
  first reading of the file in production. Its bounds were measured on this
  account's 37 repositories; an account with more or larger answers was not
  tried, and one past 64 MB keeps the answers asked for most recently.
- One retry was seen to turn a 502 into a 200 once, by hand. How many of the
  gateway errors production meets a second asking two seconds later clears
  is for 2.6.0's own request log to say.
- The turns were seen in the loop's tests and in a simulated week, not in
  production, where the first day after the upgrade spreads the daily
  families over up to 3h. Whether they stay apart after that is read from
  the state file of the days that follow.
- A co-authored count that goes down, because a repository was made private
  or deleted, and a cache listing that loses an entry while it is read have
  been held to fixtures only; neither was seen live, and the weekly walk that
  notices the first has not run against GitHub.
- The release lookback was measured against Loki 3.7.7 with its default
  limits. A Loki with another `max_chunk_age`, or a
  `reject_old_samples_max_age` shorter than a week, was not tried, and the
  six-day cap assumes the week.
- An open alert behind a hundred fixed ones has been counted against the
  collector's fixtures only; the fake GitHub's alert lists are shorter than a
  page. On this account neither list that fills its page has an open alert,
  so the live reading is 0 either way.
- `private` true on a contribution or an upstream repository has been seen in
  fixtures only: none of the 51 repositories this account's searches reach is
  private, although one of its newest hundred issue comments sits in a private
  one.
- Whether GitHub gives a release taken back to a draft a new `published_at`
  when it is published again was not seen. If it does, the release has two
  rows and the sum counts it twice; the distinct tags of a repository are the
  exact count.
- A sweep reads the newest five hundred accepted answers. On an account with
  more, an older comment accepted late is still found only by a backfill; no
  such account was tried.
- Left out rather than unproven: Dependabot's `alerts` stays what a sweep
  read, since a total would take a walk of the whole list, and no panel reads
  `gh_release_published` yet, because a releases-per-month panel renumbers
  every later panel the containerised suite names by position. An `actions`
  pass with nothing new still writes the two rows per repository stamped at
  the sweep, 74 on this account, because keying a current state in the write
  ledger without its timestamp trades against panels whose range is shorter
  than the interval it would then be sent again at. And the daily whole page
  of `issues` stays on the first sweep of the UTC day rather than spread over
  the day by repository, as the audit offered: a day the family stopped
  before a repository's hour would lose rows of that day no later read can
  write, since a read stamps the day it happens on.

## 2.5.2 - 2026-09-26

Four things the store said that GitHub did not, each found by reading one
beside the other on the account this collects: a Loki line that called every
contribution merged, a count of threads commented elsewhere that was mostly
at home, five searches that stopped at a hundred, and archived repositories
whose stars froze at the last backfill. And the outbound family, which
costs next to nothing, now runs every hour, and every family runs at the
cadence it states, which about half the time it did not.

- **A Loki line says what happened to the contribution.** The rendering of
  `gh_external_contribution` read the user, the repository and the number and
  nothing else, so every line said `USER merged OWNER/REPO#N`: open issues,
  open pull requests and pull requests closed without merging included. An
  item still open is stamped at the start of each day it is seen open, so
  each of them added a false "merged" line a day, and production held 36 in
  26 hours, 23 of them for issues. The sentence now follows the `kind` and
  `state` tags and the `merged` field: `USER's pull request OWNER/REPO#N` is
  open, was merged or was closed without merging, and
  `USER's issue OWNER/REPO#N` is open or was closed. Merging and closing are
  said of the item rather than put in the account's name, because the row
  does not say who did either, and in someone else's repository it is
  usually a maintainer. An open item says it is open, not that it was
  opened, since its line comes back every day it stays open: still one a
  day, because the sink keeps no state. A combination where the state and
  the field disagree, which the five searches do not produce, reads
  `USER's contribution OWNER/REPO#N` and leaves the rest to the logfmt tail.
  Lines already in Loki keep what they said.
- **`commented_elsewhere` leaves out the account's own repositories, and
  drops on upgrade.** It was searched as `commenter:LOGIN -author:LOGIN`,
  which leaves out the threads the account opened but not the repositories
  it owns, so every issue it answered and every Dependabot pull request it
  commented on at home counted as work in other people's. Its two siblings,
  `pulls_merged_elsewhere` and `issues_elsewhere`, already meant outside the
  account's repositories, with `-user:LOGIN`, and the Lifetime panel
  described all three that way. The query is now
  `commenter:LOGIN -user:LOGIN`, the same rule. The field keeps its name, so
  in every store the series drops by the difference on the first `totals`
  sweep after the upgrade: from 125 to 55 on the account it was measured on,
  where 103 of the 125 were in its own repositories and 54 of those were
  Dependabot's. Search counts an issue or a pull request once however many
  comments the account left on it, so the Lifetime tile now reads "Threads
  commented elsewhere", and the panel's description says what the two
  outside numbers count.
- **The outbound searches read past their first hundred.** The five searches
  behind `gh_external_contribution` asked for one page of a hundred and never
  read a cursor, on a sweep or on a backfill. An account past a hundred items
  in a state kept the newest hundred by creation date, an old pull request
  merged later never got its merged row because it was no longer among them,
  and `gh_account_total.pulls_merged_elsewhere`, which is GitHub's own count,
  disagreed with the table beside it. Nothing failed, so nothing said so. The
  two open states are now read to the end on every sweep, newest created
  first, since each open item gets a row for every day it stays open. The
  three closed states are ordered by what moved last, `sort:updated-desc`,
  because a merge or a close moves an item to the top however old it is: a
  sweep reads each back to a cadence before the previous outbound sweep, and
  a backfill until the pages run out or reach `backfill.since`. A page count
  would not have done for a sweep, since a hundred later updates, a bot
  locking old threads or a relabel, carry the item that closed onto a page
  nobody reads. GitHub serves a thousand results of any search and no more,
  so an account past a thousand in one state keeps the thousand that moved
  most recently, and the log now says so at warning, once per count, with
  the kind, the state, the count and what was read. A search that fails part
  way keeps the pages that answered. It costs a GraphQL point a page, so a
  sweep still spends eight until an account has more than a hundred open of
  a kind or more than a hundred move between two sweeps. Open items come
  back on the first sweep after the upgrade; an item closed before it that
  2.5.1 never read takes a
  [backfill](https://jmrp.io/docs/ghchronicle/how/backfill/), since a sweep
  reads back only to the one before it.
- **`outbound` runs every hour, not every twelve.** A pass is about nine
  GraphQL points and no REST: 8 measured in production on 2026-09-26 (the
  starred list, the five searches, the two comment walks, about 126 KB), so
  the hour is some 200 points a day out of 5,000 an hour, where the busiest
  hour of that day spent 1,813. The rows it rewrites are skipped by the
  write ledger unless they changed, and an open item is stamped at the start
  of its day, so the extra passes write almost nothing. What they buy is
  time: on that day four answers were accepted after the one pass of the
  morning, and the dashboard showed 11 accepted answers for the rest of the
  day where GitHub showed 15. A configuration that already names
  `outbound` under `every.families` keeps what it names.
- **A family runs at its cadence, not a tick after it about half the time.**
  A family was due when its interval had elapsed to the nanosecond, and the
  loop reads the sweep's clock a few milliseconds after its ticker wakes it,
  by an amount that changes from tick to tick. Whenever one sweep was less
  late than the one before, the two were a hair less than a tick apart and
  every family whose cadence is a whole number of ticks waited a whole tick
  more. In production, over 30.85 hours and 122 sweeps before this release,
  the quarter hour families ran every 24 minutes on average, 41 of 77 gaps
  being 30 minutes, the half hour ones every 39 and the hourly ones every 69;
  `actions` ran 56 times in the 22 hours of 2026-09-26 it was watched where
  88 were due. A family is now due to within half a tick, which absorbs any
  such lateness and cannot let it run a tick early, and the inbox's daily
  full read takes the same margin. Running at the stated cadences costs what
  the cost tables already say, which is more than the service spent: about
  450 GraphQL points and 400 to 750 core requests a day more on the account
  measured, and some 20,000 InfluxDB rows a day more, most of them the rows
  `actions` stamps at every pass.
  ([#85](https://github.com/jmrplens/ghchronicle/issues/85))
- **Archived repositories' stars and forks reach the account's totals on
  every sweep.** With `include_archived` off, the default, a sweep sets
  archived repositories aside and wrote only their `gh_repo_archived` row.
  Their `gh_repo` and `gh_repo_total` came from a backfill, once, stamped at
  the backfill, so their stars and forks froze there and left every panel
  once that instant left the range, and an install that never ran a backfill
  never had them. It rested on the premise that nothing about an archived
  repository moves, and people still star, unstar and fork them: on
  2026-09-26 jmrplens/FFT2octave's only row, from the backfill of 2026-09-18,
  said 4 stars where GitHub said 3, and the seventeen archived repositories
  the default filter sets aside on that account held 80 stars and 24 forks
  the Overview left out. The query every `totals` sweep already sent for
  their archive dates now also asks for the fields `gh_repo_total` is made
  of, and each gets that row beside its `gh_repo_archived`: the tags and
  fields a collected repository's row has, `archived` true, stamped at the
  sweep. Their history is still not walked, and a sweep writes them no
  `gh_repo` and no `gh_repo_policy`. The counts cost the gateway time, so the
  query carries twenty five repositories rather than fifty: a GraphQL point
  per twenty five archived repositories per `totals` sweep.
- **The Overview and "Every repository, ever" count them, in all five
  stores.** The Overview's stars and forks read a live repository's newest
  `gh_repo`, as before, and an archived one's newest `gh_repo_total`, one row
  per full name, so two owners' repositories of the same name are two, and
  one archived while the collector runs is counted once rather than under
  both its live row and its archived one. Under All the sums include the
  archived repositories the picker does not list, so on upgrade the tiles
  rise by what those hold, 80 stars and 24 forks on the account above; with
  repositories picked, those alone are counted, and a range shorter than the
  `totals` cadence, twelve hours by default, can leave the archived rows out.
  "Every repository, ever" lists them under All with their current counts,
  and a repository archived inside the range is one row flagged archived in
  every store, where Elasticsearch, Graphite and Prometheus drew it twice.
  The picker still lists live repositories only, because it reads `gh_repo`;
  since the SQL stores' All expands to that list, their filter lets the
  archived rows through when the variable's text is "All". In
  Elasticsearch the two sums also gained the repository filter they lacked.

Measured on 2026-09-26. The 36 Loki lines are production's stream over the
26 hours before the fix, and the five searches on this account answered 33
merged pull requests, all with `mergedAt`, and 69 items in the other four
states, none with it. `commented_elsewhere` read 125 through REST and through
the GraphQL alias the collector sends, and 55 with `-user:`; of the 102
threads the account had opened elsewhere, 33 count, because the opening post
is not a comment. On the searches: GitHub's default order is newest created
first, the same hundred in the same order as `sort:created-desc`, and
`sort:updated-desc` is honoured; 53 of the first hundred of one account's
closed issues by `updated-desc` had been opened before the oldest of the
first hundred by creation and closed after it, one opened in 2014 and closed
on 1 September 2026; 2,860 merged pull requests answered ten pages of a
hundred, with no item twice, and then no next page; `closedAt` was not after
`updatedAt` on any of 1,000 merged pull requests, and was on one of 373
closed unmerged, by a day, in 2011. The index's copy of `updatedAt` can lag
the item's own by years, facebook/flow pull requests updated in 2019 sorting
among 2017, which only makes the bound read a page more. Against the fifty
most starred archived repositories of google and of microsoft, at cost 1
every time, the lifetime row of fifty at once answered once in 9.2 seconds
and was refused twice with the gateway's 502 after 10.7 and 11.1, twenty five
answered in 5.6 to 6.7, this account's eighteen archived repositories, its
one archived fork among them, in 3.6 to 4.1, and the same fifty asked for the
scalars and the watchers alone in about a second.

Every fix carries a test shown to fail against the code before it. The
containerised suite gained a case against InfluxDB 3: a sweep sets an
archived repository aside, and the Overview's own SQL counts its stars under
All and not with the live repositories picked, and "Every repository, ever"
lists it, archived, with its stars.

Not verified, and worth saying plainly:

- The cadences at the half tick, in production. The test sweeps a day of
  ticks whose lateness alternates by two milliseconds and counts the passes;
  the gaps the journal shows after the upgrade are the first reading of it.
- None of it has run in production. The Loki sentences, the step down in
  `commented_elsewhere` and the archived rows are what the tests and the
  readings above say they will be; the first sweep after this upgrade is the
  first reading of them in a store.
- The walk past a hundred, by the collector against GitHub. This account has
  33, 15, 11, 24 and 19 items in the five states, so its sweeps still read a
  page each. The pages were read with `gh` on other accounts, and the walk is
  held to them by unit tests and by the binary against the fake GitHub.
- The thousand is reported, not worked around. Splitting a search by
  `created:` ranges would reach past it and was not done, and the warning has
  fired against the fake GitHub only.
- An open state is walked by an offset cursor, so an item that leaves it
  while a walk of more than one page is under way moves every later item up
  by one, and one of them can miss that sweep and be read by the next. That
  is read from the cursor, not seen.
- That Grafana renders `${repo:text}` as "All" when All is selected, which the
  SQL stores' filter rests on, is read from `@grafana/scenes` and from
  `templateSrv` before it, not seen in a browser: the checkers and the
  containerised suite render the variables themselves. A Grafana that
  answered anything else would leave the archived rows out under All, as
  2.5.1 did, and count nothing twice.
- The Prometheus and Graphite sums were checked by evaluators of their query
  languages written for the test, over a made-up account with two owners'
  `.github`, a repository archived while the collector ran and one set aside
  after a backfill. The containerised suite runs them against the real
  stores, but only InfluxDB has counted an archived repository's stars
  there.
- Twenty five archived repositories to a query was measured on the heaviest
  of two organisations. A heavier batch meets the gateway's 502, which halves
  it and retries, so it costs a query and never a repository, but no account
  has been seen needing it.

## 2.5.1 - 2026-09-25

What releasing and deploying 2.5.0 turned up, fixed the same day: a publish
that gave up over one panel, release notes nobody could read, images nobody
had signed, and a handful of smaller things that said less than they should.

- **Publishing no longer gives up over the Loki datasource.** Since 2.4.0, a
  Grafana token that may publish dashboards and may not create datasources,
  the Editor the documentation recommends, abandoned every dashboard when a
  Loki sink was configured without `grafana.datasource.loki_uid`. The
  publisher looked for its own `ghchronicle-loki`, found none, was refused
  making it, and returned that refusal as the run's error, although Loki
  feeds one panel, the failed job output. In production the run said "could
  not publish the dashboard, carrying on without it" and published nothing.
  It now warns once, naming `ghchronicle-loki`, the permission the token
  lacks, `grafana.datasource.loki_uid`, and up to three Loki datasources
  Grafana already has with their addresses, and publishes every dashboard
  with that panel left as its note. The warning speaks for that panel alone,
  since it is printed before any store is tried. A `ghchronicle-loki` an
  earlier run made, which the token may read and may not rewrite, is read as
  it is, with a warning naming `datasources:write` and `loki_uid`. A sink
  with a `tenant_id` asks for that rewrite on every start, and so does a
  datasource whose address was changed by hand, so an Admin run followed by
  a token scoped down to an Editor met the refusal on every start after it.
- **A Loki datasource Grafana already has at the sink's address is adopted.**
  Before making `ghchronicle-loki`, the publisher lists what Grafana has and
  adopts a Loki datasource at the address it works out from the sink, which
  needs only `datasources:read` and writes nothing. Never for a sink with a
  `tenant_id`: the tenant travels in a secret Grafana does not hand back, so
  a datasource there could be reading another tenant. Store datasources are
  still made rather than adopted by address, because one InfluxDB, PostgreSQL
  or Elasticsearch serves many databases under credentials Grafana never
  shows, and an address does not say which of them a datasource can see. A
  health probe the token may not make now names `datasources:query` instead
  of advising `grafana.datasource.url`, a refused store datasource names the
  permission and `grafana.datasource.uid`, and a warning from a publish on
  start reaches the journal as a warning.
- **`-uninstall dashboard` removes `ghchronicle-loki`.** It removed only the
  datasources named after a store, so the Loki one stayed while the
  dashboards page said a datasource it created goes. One named in
  `loki_uid`, and one it adopted, are left, like any datasource it did not
  make.
- **The release page carries this file's section for the version** instead
  of GoReleaser's list of commits. That list filed all ten 2.5.0 commits
  under "Other", sorted alphabetically, each behind a forty-character SHA,
  because its groups expected conventional prefixes this repository does not
  use, and the section written for the release never reached its page. The
  preflight job now cuts the `## X.Y.Z - YYYY-MM-DD` section out and refuses
  a tag without one, with an empty one, or with a relative link, written
  inline, as a reference definition or in an HTML `href` or `src`, which the
  release page would resolve against `/releases/tag/`. GoReleaser publishes
  it above the pull lines, the verification commands and the compare link,
  which is where the commits still are.
- **The container images are signed, and `latest` waits for the check.** On
  ghcr.io and on Docker Hub, with cosign, keylessly, by the same release
  workflow identity as the checksum file, and the release job verifies each
  image against that identity at its exact tag before it runs it, so an
  unsigned image now fails the release. GoReleaser pushes only the version
  tag. `latest`, which every documented `docker run` pulls, is moved onto the
  same digest by the release job once both checks pass, so a release that
  fails leaves it on the previous one rather than on an image nobody
  verified; pushed with the version tag, it moved before the signing. Every
  image up to 2.5.0 is unsigned.
  [Verify the image](https://jmrp.io/docs/ghchronicle/install/docker/#verify-the-image)
  has the command, which needs cosign 3: cosign 2.6.1 finds the signature
  only with `--new-bundle-format`, cosign 2.5.0 not even then, and the
  release page's footer now says so too.
- **The Action takes `version` with or without its v.** `version: 2.5.0` went
  into the download URL as typed and failed with a 404, while `v2.5.0`
  worked. Both now install the same release. The major tag `v2` is refused by
  name before anything is fetched, since it is what `uses:` takes and no
  binaries hang from it, and a release that does not exist is reported as
  missing rather than as a gzip error.
- **`install.ps1` checks the signature too.** It verified the checksum and
  stopped, while `install.sh` also verifies `checksums.txt` with cosign when
  cosign is on PATH. It now does the same, with the identity and issuer
  `install.sh` uses, which a test holds the two scripts to, and both
  installers say when only the checksum was verified. Neither takes an old
  or unreachable cosign for a forged file any more. A cosign older than
  2.4.2 cannot read the bundle every release publishes and fails exactly as
  it would on a forged file, which `install.sh` reported as "Do not use what
  was downloaded"; both installers now say that cosign is too old and go on
  on the checksum, as they do without one. A newer cosign that fails still
  stops the install, and the refusal now quotes it, so "tuf refresh failed"
  from a machine that cannot reach Sigstore reads as what it is.
- **`install.sh` no longer ends with "/dev/tty: No such device or address"**
  when it runs without a controlling terminal: a CI job, a container build, a
  provisioning run. The probe's stderr redirection was made after the open it
  was meant to silence; it now covers the open.
- **A `go install` build says what it is.** It printed
  `ghchronicle 2.5.0 (commit unknown, built unknown)`, because a module
  download carries no checkout and so no commit or date. It now prints the
  module version the go command fetched and the Go release that compiled it,
  `ghchronicle 2.5.1 (module v2.5.1, built with go1.27.1)`. Every other
  build prints the line it printed before, byte for byte.
- **A Prometheus or OTLP mean is over the items that carried the field.** The
  count reduction divided every summed field by the number of points in the
  series, so a field a collector leaves out when it has no honest value
  counted as a zero there. `steps` on a job GitHub no longer serves steps
  for, which 2.5.0 stopped writing, and `queued_seconds` on a job with no
  start time pulled `github_workflow_jobs_steps_mean` and
  `github_workflow_jobs_queued_seconds_mean` down, as the 2.5.0 entry said,
  and so did every other field written only when it has a value, the wait
  for a first human review among them. Averaging over the items that carried
  the field is what AVG does with a null in the SQL stores. Three
  fields whose absence is itself the answer are still averaged over every
  item, so their means stay shares: `merged` on an outside contribution,
  `advanced` on a fork and `pull_requests` on a workflow run.
- **A first stargazer walk that fails is walked whole again, and a backfill
  walks every list whole.** The state file recorded a repository under
  `first_saw` before its one full walk of the stargazer list, so a first walk
  a 502 cut short retired the repository all the same: every later sweep read
  only its newest hundred, through the batch, and the older stars stayed
  unread for good, because a backfill read a recorded list by page one and
  the last page too. It is recorded now only once the walk came back without
  an error, as `history_read` already was, and a backfill walks every
  stargazer list whole, recorded or not, so running one recovers a repository
  an earlier release recorded after a walk that failed.
- **Every HTTP client has a connection pool of its own.** The Grafana client,
  the uninstall's store calls, the guided setup's probe and the containerised
  suite's harness sent through `http.DefaultClient`, whose pool a parallel
  test closing its httptest server empties under a request another test has
  in flight. The source test that holds every `http.Client` literal to a
  transport of its own now also refuses `http.DefaultClient` and the
  `http.Get`, `Head`, `Post` and `PostForm` that send through it, which is
  how these four went unnoticed.
- **Two checks of the containerised suite no longer depend on the clock.** The
  InfluxDB check that a second sweep adds no dated row counted `gh_star_day`
  whole, and a second sweep after a UTC midnight writes the new day by
  design; it now counts the days before the first sweep's own. The same
  midnight also moved the other four tables it counts: each sweep had a fake
  GitHub of its own on the live clock, so the second one dated every traffic
  day, run, commit and star in the fixtures a day later, onto timestamps the
  first never wrote. The second sweep's fake is now frozen at the first
  sweep's start. The PostgreSQL star-day check loads one sweep and compares
  exact sets, which a midnight cannot move, and now says so.
- **The release run ends by linking the Marketplace box.** Listing a
  release in the Marketplace's version menu takes a tick on its edit page,
  and no token can give it: GitHub asks for a 2FA confirmation only the web
  page performs, and the releases API has no parameter for it. 2.5.0 stayed
  out of the menu until it was ticked by hand, so the last job of the release
  run now leaves a notice and a line in the run's summary with that page's
  address.
- **Two things this file and the site said that were not so.** The 2.4.0
  entry had `-setup` serving whoever arrived through Homebrew, and there is
  no Homebrew channel; it now says a tarball. The stars screenshot's
  description on the panels page described the picture it replaced.
  `.github/ACTION.md` now also answers why the Marketplace listing offered
  only `v1`: no setting names a major version, and the listing's version
  menu is the releases ticked for the Marketplace one by one, which no
  numbered release had been.

Measured against a throwaway Grafana 13.2.1, with an Editor service account, a
Prometheus datasource named in `grafana.datasource.uid`, and a Loki sink at an
address Grafana has no datasource for: 2.5.0 ended with "Permissions needed:
datasources:create" and exit 1, and this release warned, named the Loki
datasource Grafana already had and its address, published the dashboard with
the panel as text, and exited 0. With the sink at the address of that
datasource it adopted it, the panel read it, and no `ghchronicle-loki` was
made. A service account with no role is refused `datasources:read` on the list
and `datasources:query` on the probe, and the run now ends naming the second.
A new case of the containerised suite mints an Editor on its own Grafana and
holds the publish to three outcomes: the note, the adoption, and a
`ghchronicle-loki` an Admin made with a tenant, read as it is. On the same
Grafana 13.2.1, a `ghchronicle-loki` an Admin token had made, for a sink with
a `tenant_id` and then again with its address changed by hand in Grafana, was
read as it was by an Editor: one warning naming `datasources:write`, exit 0,
and the panel drawing logs from it. With an Editor, a Loki sink and an
InfluxDB sink but no `grafana.datasource.uid`, the Loki warning is followed by
the store's refusal and exit 1, and no longer promises every dashboard first.

Measured with GoReleaser 2.18.1, in a full release of the 2.5.0 tree against a
local registry and a stand-in for the GitHub API: the body posted was the
2.5.0 section byte for byte above the footer, with no list of commits, and the
images were signed by digest after the push and before the release was
created, two signatures per digest while `latest` was still one of
GoReleaser's tags, which cosign 3.1.3 verifies and cosign 2.6.1 finds only
with `--new-bundle-format`. Moving `latest` from the version tag with
`docker buildx imagetools create`, as the release job now does, was measured
with buildx 0.37.0 against a local registry on a two-platform OCI index carrying
index annotations, as GoReleaser pushes one: `latest` came out under the same
digest, which is what lets the version tag's signature cover it.
`changelog.disable: true`, the tidier-looking setting, published the footer
and nothing above it, which is why the configuration keeps it false. The
preflight's cut of the 2.5.0 section matches its lines in this file under mawk
and gawk, and it refuses a missing section, an empty one and a relative link.
Under GNU grep 3.11 it refuses a relative inline link, reference definition,
`href` and `src`, and a bare `#fragment`, which points into this file and not
at the release page, and it lets through absolute and `mailto:` links and a
footnote definition. Against the published 2.5.0 release with cosign 3.1.3,
both installers answered "signature verified with cosign", and both refused a
copy whose `checksums.txt` had one line added, installing nothing. With cosign
2.4.0, which exits 1 on that bundle where 2.4.2 verifies it, both installed
2.5.0 on the checksum and said the cosign was too old to read the signature,
where `install.sh` had refused it; with cosign 3.1.3 and Sigstore's TUF CDN
unreachable, `install.sh` refused and quoted "tuf refresh failed". The
Action's install step, run as written against GitHub, installed 2.5.0 from
`2.5.0`, `v2.5.0` and `latest`, refused `v2`, and said there is no archive for
`2.9.9`. `go install` of v2.5.0 through the public proxy printed the unknowns,
a file proxy serving this tree as v2.5.1 printed the module line, and a
GoReleaser-stamped build, `make build`, the Dockerfile with and without its
build arguments and an unstamped build in a checkout print what they printed
before.

Not verified, and worth saying plainly:

- The keyless signing of an image, and the move of `latest` inside the
  release job. The first needs the Actions OIDC token, so the local release
  signed with a key; the first proof of both is this release's own job,
  which verifies each image before it runs it and checks the digest `latest`
  lands on.
- The production Grafana. It was fixed with `loki_uid` before any of this
  was written, and the warning and the adoption were measured on a throwaway
  one.
- A token that may create datasources still makes `ghchronicle-loki` at the
  sink's push address with the path dropped, which, where the collector
  pushes to a published port and Grafana reaches Loki on a container network,
  is an address Grafana may not reach, and nothing asks the Loki datasource
  whether it answers. `loki_uid` is the answer there.
- `install.ps1` ran under PowerShell 7.6.6 on Linux, not under Windows
  PowerShell 5.1, so its handling there of what cosign writes to stderr is
  reasoned rather than seen.
- The Marketplace. That ticking the box on a numbered release puts it in the
  listing's version menu is GitHub's documented behaviour; nobody has ticked
  one yet.
- How far the new divisor moves the Prometheus panels that read these means
  on this account. The unit tests pin the divisor; no exporter was read
  before and after.
- A backfill walking a recorded stargazer list whole, against GitHub. A unit
  test holds it to every page of a five-page list, where it read two; no
  backfill has run with it, and its cost is one request per hundred stars,
  the same as a repository's first sweep.
- The containerised InfluxDB check across a real UTC midnight. It passed with
  the second sweep's fake frozen, and the dates a frozen fake resolves do not
  depend on the hour, but no run has straddled one.

## 2.5.0 - 2026-09-25

`go install` reaches this release, the first one it can, and the stars of a
repository whose stargazers GitHub will not list are counted all the same.

- **The module path is `github.com/jmrplens/ghchronicle/v2`.** Every v2 tag
  from 2.0.0 to 2.4.0 carried a `go.mod` that said
  `github.com/jmrplens/ghchronicle`, and Go refuses a v2 or later tag whose
  path does not end in its major. The module mirror listed v1.0.0 and nothing
  else, and answered v2.4.0 with "module path must match major version", so
  the `go install ...@latest` on the home page, in the README and on every
  install page installed 1.0.0, the first public release, and said nothing.
  The command is now
  `go install github.com/jmrplens/ghchronicle/v2/cmd/ghchronicle@latest`.
  The old path still resolves, to 1.0.0, because a tag already pushed keeps
  the `go.mod` it was cut from; nothing can move it.
- **The release preflight holds the tag's major to the module path**, beside
  the VERSION check it already made, so a v3 tag with a v2 path is refused
  before anything is built.
- **`gh_star_day`, every repository's stars by day.** A new measurement in the
  `stars` family, read from `/repos/{owner}/{repo}/stargazers/history` for
  every repository a sweep collects: one row per repository and day, tagged
  `full_name`, `owner` and `repo`, with that day's stars in `stars`. Every
  repository, because since July 2026 GitHub serves the stargazer list only to
  a repository's admins and collaborators. Anyone else gets a 404 from REST and
  an empty list from GraphQL, which counts 46,395 stars on cli/cli and lists
  none of them, so a repository where the account is neither has written no
  new `gh_star` row since, and the two panels that count stars over time left
  it out. The history is served to anyone who can read the repository, so
  reading it for all of them needs nothing detected and nothing configured. It
  went unread until now because it was taken to hold only the last thirty
  weeks: that is its page size, and it pages back to the week the repository
  was created. `gh_star` stays, as the record of who starred and when to the
  second, wherever GitHub still lists them.
- **A day is GitHub's calendar day in Los Angeles.** GitHub labels each week
  Sunday 00:00 UTC but buckets its days by the calendar in
  America/Los_Angeles, daylight saving included. Each row is stamped at 00:00
  UTC of that date, the convention `gh_contribution_day` already follows, and
  anchored to GitHub's week rather than the clock, so a Tuesday sweep and a
  Friday one land on the same rows. No day after the sweep is written: GitHub
  fills the rest of the current week with zeros, and those are left out.
- **An unstar changes the past.** The history is the stargazers GitHub lists
  today, each counted on the day they starred, so an unstar takes a star off
  the day it was given, not the day it was withdrawn. Page one, the newest
  thirty weeks, is what every sweep reads, and it is written whole, zero days
  included, so an unstar there is applied. Older pages are read on a first
  walk and in a backfill and write only the days that have stars, so an older
  day that loses its only star keeps it, the way `gh_star` keeps every star it
  ever saw. Zeros stop at page one because InfluxDB 3 Core writes a file for
  every day a write touches and never compacts them, and zeros back to each
  repository's creation would have been thousands of files a backfill.
- **Two panels change meaning.** Stars gained over time counts `gh_star_day`
  in every store but Prometheus, and Stars over time climbs from it in
  InfluxDB and PostgreSQL; in Graphite and Elasticsearch that curve stays on
  the `gh_repo` snapshots it already drew. Where they read the history now,
  they counted `gh_star` rows before, and what they show moves in three ways.
  The bars are Pacific days, so a star given on a European morning can sit a
  day before the date Recent stars shows for it. The curve counts the
  stargazers GitHub lists when the history is read, so it has lost every star
  taken back before that first read, which the `gh_star` curve kept. It
  usually sits at or a little below the `gh_repo` count, which also counts
  accounts GitHub no longer lists: 25 against 26 on A-Lab, 7 against 8 on
  LoVE-BASS, 12 against 13 on mastodon_official_profiles. A star given more
  than thirty weeks ago and taken back after that read stays in it: only a
  backfill that reaches back to its day lowers that day, and only while the
  day holds another star, so one that was its day's only star stays for good
  and the curve can also sit above the `gh_repo` count. And both panels
  now hold the repositories whose list is hidden, which have stars there and
  no names under Recent stars, since names exist only in `gh_star`. No panel
  counts from both measurements, so no star is counted twice. Prometheus is
  unchanged: `gh_star_day` is not reduced for it, because a per-day history
  has no current value and an unstar lowering a past day would read as a
  counter reset, so its Stars gained still counts only the lists the token can
  read. Graphite's stand-in for Recent stars, a count per repository because
  Graphite keeps no names, reads the history as well.
- **It costs a request per repository a sweep, and usually nothing.** A sweep
  reads page one, which GitHub answers 304 unless a day of the last thirty
  weeks gained or lost a star or a new week began, and a 304 is not charged.
  The first sweep after upgrading reads each repository's history whole, once:
  a page per thirty weeks of its life, 180 pages for the 19 starred
  repositories of this account. The state file records that under
  `history_read`, set only after a walk has reached the end of the history, so
  a walk cut short is read again by the next sweep rather than left partial
  until a backfill: by a 502, and also by a later page answering 403 or 404,
  which is a secondary limit sent without its headers or a repository gone
  mid-walk, not the end of the history. What it does cost is time: a REST
  round trip per repository every sweep, which the GraphQL batch had removed
  for the lists.
- **GitHub Enterprise Server has no star history.** Its REST API, checked
  against 3.21 and 3.22, serves the stargazer list and not
  `stargazers/history`, so against it every repository answers 404, which is
  read as nothing to collect, and `gh_star_day` stays empty. The panels that
  count stars from it are empty with it: Stars gained over time and Stars over
  time in InfluxDB and the SQL stores, Stars gained over time in Graphite and
  Elasticsearch, and Graphite's Recent stars, all of which drew from `gh_star`
  before and showed stars there. `gh_star` is still collected, Recent stars
  still lists names from it in the other stores, and Prometheus still counts
  from it. A history that answered 404 is not recorded as read, so a server
  that starts serving it has each repository's history read whole on the
  next sweep.
- **A job whose steps GitHub no longer serves carries no `steps`.** GitHub
  keeps a run's jobs much longer than their steps. Every job of a run created
  before about 12 April came back with its times, its runner and its
  conclusion over an empty step list, and every job of a later run with its
  steps, so those jobs were written with `steps` at 0, a count nobody made, as
  far back as a backfill reached. A job that ended as success, failure or
  timed out and lists no steps is now written without the field: it ran, so
  it had steps, and in InfluxDB, the SQL stores and Elasticsearch anything that
  averages steps per job now averages the jobs that reported them. The
  Prometheus and OTLP `github_workflow_jobs_steps_mean` still divides by every
  job in the batch, as it already does for `queued_seconds`, so a batch that
  mixes old and new runs reads low there as it did before. A backfill that
  re-reads a job it saw when the run was new no longer writes a 0 over the
  count it wrote then. A skipped job keeps
  its 0, because it runs no steps, and so does a cancelled one, which may have
  stopped before its first. The zeros already stored stay: InfluxDB merges
  the fields of a point written again and the SQL upsert sets only the
  columns a point carries, so collecting a job again leaves its old 0, which
  in PostgreSQL
  `UPDATE gh_workflow_job SET steps = NULL WHERE steps = 0 AND conclusion IN ('success', 'failure', 'timed_out')`
  clears. Elasticsearch replaces a document whole, so there a job collected
  again loses its 0, and with it any count it was first written with.
- **A walk whose first page is answered from the ETag cache reads its
  second.** GitHub sends no Link header with a 304, and the client handed that
  missing header back as it came. Three walks find their next page there, the
  stargazer list by page number and the activity log and the Dependabot alerts
  by cursor, so any of them whose first page came from the cache ended after
  it, without an error. The cache now keeps the Link header beside the body and
  replays it with the 304. An ordinary sweep lost nothing to it: it reads the
  stargazer list only on first sight, one page of Dependabot alerts, and a
  second page of the activity log that has nothing new when the first has not
  changed. What it could cut short was a second request for the same first
  page in one process, which is what a `-backfill-retry` pass makes when it
  goes back for a walk that failed partway: that walk stopped at page one and
  was recorded as done.

Measured on a copy of the repository served to Go as its origin, with three
tags: the old path resolves `@latest` to v1.0.0 and refuses v2.98.0 with the
mirror's own error, and the new one resolves `@latest` to v2.99.0, builds, and
the binary reports that number.

Measured on this account on 24 and 25 September, against the full REST
stargazer list of each of its 19 starred repositories, 440 stars: the history
sums to the length of the list in all 19. Bucketed by Los Angeles days the two
agree on every star. Bucketed by UTC days, 38 of the 127 days compared on
phonometry disagree, and by a fixed UTC-7 one winter star does, which is what
says daylight saving is part of it. On the same endpoint a page is thirty
weeks, `per_page`'s default and its cap (a smaller one is honoured), the 200
for page one carries `rel="next"` and
`rel="last"`, and the 304 for it carries no Link at all and is not charged:
`x-ratelimit-used` read 297 before and after. The steps cutoff was read on 24
September across this account's runs, and a skipped job was measured listing
none.

Not verified, and worth saying plainly:

- The public mirror and pkg.go.dev picking up the first `/v2` tag, which the
  copy could not show. RELEASING.md now says how to check both after tagging.
- The day bucketing is measured, not documented. GitHub documents neither the
  Pacific days nor a week label that does not match them. If it moves to UTC
  days, a star shifts by at most a day and nothing breaks.
- Nobody has watched an unstar arrive. That it rewrites the day the star was
  given is read from the history always summing to the list GitHub serves
  today; none of these repositories lost a star while they were measured, and
  starring then unstarring to watch would have been a write.
- The steps cutoff is one snapshot. It cannot say whether GitHub keeps steps
  for a window, about five and a half months that day, that moves with the
  calendar, or dropped them before a fixed date; a second reading some weeks
  later would.
- The backfill the missing Link could cut short is read from the code. No
  store was searched for a walk it had stopped.
- That GitHub Enterprise Server has no star history is read from its REST
  documentation and its OpenAPI descriptions for 3.21 and 3.22, not from a
  running server.

## 2.4.0 - 2026-09-21

Installing this stopped being a reading exercise.

- **`ghchronicle -setup`**, a guided install that lives in the binary rather
  than in the install script, so it serves whoever arrived through a tarball,
  Docker or a zip on Windows just as well as whoever piped `install.sh` into a
  shell. It asks for a GitHub token, which account to collect, where to keep the
  data, whether to publish the dashboard, and whether to install a service, and
  it checks every answer against the real thing before writing anything: the
  token against `/user`, the store and Grafana against their own probes. The
  configuration it writes carries only `${VAR}` references; the credentials go
  beside it in a file only the account that ran it can read. It never replaces
  an existing service without asking.
- **Five compose files that come up on their own**, one per combination of
  store and Grafana, each carrying its own configuration inline so there is no
  second file to write, and each reachable from a picker on the Docker page.
  With Grafana in the stack the dashboard is already there: the collector
  publishes it at start-up and points it at the store beside it.
- **PostgreSQL as a connecting sink**, through pgx, beside the SQL file it
  could already write. With it, all five stores can now derive their own
  Grafana datasource.
- **The documentation reorganised by audience**: what somebody using the tool
  needs, what they look up, and what only matters to whoever edits the
  repository. The README became the front door, because it is what a reader
  sees first.

Measured here, on this server: every compose combination brought up against
the real images, with the dashboard drawing real data, not merely a container
that starts.

Not verified, and worth saying plainly: `-setup` has only ever been run
end to end on Linux. The launchd agent and the Windows scheduled task are built
and read by tests that run on all three systems in CI, and the code that writes
them is exercised there, but nobody has installed either on a real machine.

## 2.3.0 - 2026-09-19

- **The binary publishes its own dashboard.** Given a Grafana URL and a token,
  `ghchronicle -publish-dashboard` creates the datasource if it is missing and
  publishes the dashboard for every store it writes to, and the collector does
  the same at start-up. Importing JSON by hand became one of the ways in rather
  than the only one.
- A dashboard left behind by a store that is no longer configured is **named**
  rather than silently overwritten or silently kept.

## 2.2.0 - 2026-09-19

- **The version is stamped at build time** instead of being kept in step by
  hand in several files. A check fails the build when the places that mention
  it disagree.
- The installer says what it does now rather than what it used to do, and
  **warns on all three systems** when the binary it just installed is not the
  one the shell will find first.

## 2.1.0 - 2026-09-19

- **Install in one line**, and the installed binary behaves as a command on
  Linux, macOS and Windows.
- **The backfill can be watched, and goes back on its own.**
- Every HTTP client got **its own connection pool**. Sharing one meant a slow
  store could hold up the collector.

## 2.0.0 - 2026-09-18

The release that made a long backfill survivable.

- **A backfill that a kill interrupts is picked up where it left off.** The
  checkpoint covers the sinks in scope and carries no credentials.
- **What a collector gathered before it failed is kept**, and what failed is
  said, rather than the whole sweep being lost to one bad family.
- **A repository is named the same way in every measurement**, which a
  dashboard cannot work around once it is not.
- Every panel of every dashboard was drawn against a real account; three that
  the pictures showed to be wrong were fixed.

## 1.0.0 - 2026-09-15

First public release. MIT, one initial commit, twenty release artifacts with
SBOMs and keyless cosign signatures, images on ghcr.io and Docker Hub for amd64
and arm64, and the bilingual documentation on GitHub Pages.
