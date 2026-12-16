# Releasing

A release is a tag. Everything else is a workflow, and the list below is what
is not.

## Before the tag

- [ ] `VERSION` holds the new number:

      ```sh
      echo X.Y.Z > VERSION
      ```

      That is the only place it is written. The install pages carry
      `__VERSION__` where they quote it, and the site build and `make docs`
      put the number in, so there is nothing else to edit and nothing to keep
      in step. Before this a release edited forty eight places by hand.

- [ ] `CHANGELOG.md` has a `## X.Y.Z - YYYY-MM-DD` heading for it, dated the
      day the tag is pushed. The site reads the release date from that heading
      for its structured data and its release history page, and the site build
      stops when VERSION has no heading to read.

      The section under it is the full text of the release notes, from the
      heading to the next `## ` one, and the release page carries it with
      each paragraph and list item put on one line, since GitHub breaks a
      release body's lines wherever the file is wrapped.

- [ ] `.github/release-notes/X.Y.Z.md` is the release page's summary, which
      every version from 2.12.0 on has: `## What's new` in a few plain
      bullets, and `## Upgrading` in numbered steps when the upgrade asks for
      anything. [The directory's README](release-notes/README.md) has the
      shape. The release workflow's preflight job builds the page with
      `cmd/release_notes`: the summary, then the section folded away under
      "Full changelog", and GoReleaser publishes it above the pull,
      verification and compare lines of `release.footer` in
      `.goreleaser.yaml`. There is no list of commits; the compare link is
      where they are. The preflight job refuses a tag whose section is missing
      or empty, whose summary is missing or not of that shape, whose page
      would pass the 125,000 characters GitHub accepts in a release with the
      footer, and one with a relative link in either, inline, as a reference
      definition or in an HTML `href` or `src`, which the release page would
      resolve against `/releases/tag/`. Links there are absolute, or
      `mailto:`. `make check-release-notes`, a step of CI, holds every version
      in `CHANGELOG.md` from 2.12.0 on to the same before there is a tag, and
      the page is seen before it is published with:

      ```sh
      go run ./cmd/release_notes -version X.Y.Z
      ```

- [ ] `VERSION` and the tag agree. The release workflow's preflight job refuses
      the tag otherwise, and it is the first thing it checks.
- [ ] A major bump changes the module path. It carries the major version,
      `module github.com/jmrplens/ghchronicle/v2` in `go.mod`, so a v3 tag
      needs `/v3` everywhere that path is written: every import, the
      `go build` targets of the e2e harnesses, the three module settings of
      `.golangci.yml`, the README's pkg.go.dev badge, and every documented
      `go install` command and quoted error, in both languages.
      `grep -rn 'jmrplens/ghchronicle/v2' --exclude-dir=node_modules .` lists
      them. Go refuses a v2 or later tag whose `go.mod` path does not end in
      that major, and `go install ...@latest` then settles quietly on the
      newest tag it can accept: until the path said `/v2`, that was v1.0.0.
      The preflight job now refuses such a tag. A tag already pushed keeps
      the `go.mod` it was cut from, so the first release under a new path is
      always a new tag.
- [ ] CI is green on the commit being tagged, every job of it. By hand, the
      same gates are:

      ```sh
      make build vet test-race golangci-lint
      make check-dashboards check-gallery check-layouts check-config-options check-compose check-config-cases check-release-notes
      make check-docs mdlint check-doc-links
      ```

      The targets name the packages rather than `./...`, which on the
      maintainer's machine also takes in the git-ignored `plan/`, and
      `make golangci-lint` includes the formatter's diff, which a plain
      `golangci-lint run` does not.

- [ ] Every panel has been run against a store holding a real account, not
      only against the fixture:

      ```sh
      GRAFANA_TOKEN=... make check-dashboards-live STORE=influxdb DS=<datasource-uid> RANGE=now-10y
      ```

      This is the one check the offline ones cannot stand in for. A column of
      InfluxDB, PostgreSQL or Elasticsearch exists once a point has carried it,
      and the fixture carries every field of every measurement while a real
      account only carries what has happened to it: a panel selecting a field
      nobody has ever had a reason to write is refused outright, and Grafana
      draws "No data" with a corner badge nobody notices. That is how "Time to
      resolve an alert" hid eight resolved alerts behind an empty panel for a
      release, on an account that had only ever fixed alerts and so had never
      written `dismissed_reason`.

      It exits 0 when no panel names a column the store has not created, so it
      is a gate and not a reading exercise. A panel over a family the store has
      not collected yet is reported as `WAIT` and counted on its own line,
      because that fills itself; `EMPTY` is not a failure either, a panel can
      be honestly empty. Anything under `FAIL` is the release's problem, with
      one kind that clears itself: a panel reading a field this release adds to
      a measurement the store already holds is `FAIL`, not `WAIT`, until the
      new binary has written that field, because the table is there and the
      column is not. Run it again after the new binary's first sweep before
      reading such a `FAIL` as a defect.

      Run it for each store you have a datasource for. It needs a Grafana, so
      CI can never do it.

      **It can only find a refused column on InfluxDB and PostgreSQL.** On
      Elasticsearch, Prometheus and Graphite a missing field is not an error:
      the query answers nothing, so the same defect arrives as `EMPTY` and the
      run passes. A green run against those three says every panel is
      answerable, not that every column exists. What covers them is the
      containerised suite, which runs every panel against stores where every
      family has been written and fails on any panel error not on an explicit
      allowlist (`test/e2e/docker`, behind the `dockere2e` tag); the release
      workflow calls `e2e.yml` as a job the release needs, so it has already
      run by the time a tag publishes anything.

      **The class is open, and this check only closes it for the account it is
      run against.** Some panels name a column the collector writes only when
      something has happened, and they draw here only because this account has
      done it. The whole list, with the condition each is written under, is
      `conditionalColumns` in
      `internal/dashboards/conditional_columns_test.go`, and a test keeps it
      complete: it parses every collector for a field written under a condition,
      intersects that with every column the two SQL dashboards name, and fails
      when the two agree on something the list does not carry. The ones an
      ordinary account meets, worth knowing by name:

      - `label_names` (`pulls.go`), in "Open the longest", "Open issues the
        longest" and "Largest merged pull requests": an account that has never
        labelled an issue or a pull request loses three tables, two of them the
        lists this dashboard's own round of fixes was about.
      - `seconds_to_merge` (`pulls.go`), in "Merged and closed in range" and
        three more: a fresh install, and anyone who pushes to main rather than
        merging, has never written it.
      - `seconds_to_first_human_review` (`pulls.go`), in "Merged and closed in
        range": fourteen rows in the whole of the store this was measured
        against, so an account that works alone loses that panel.
      - `never_used` and `days_to_expiry` in "Account keys"
        (`internal/collect/profile.go`), `days_since_use` in "Deploy keys"
        (`internal/collect/settings.go`), `environment_url` in "Deployments by
        environment" (`internal/collect/deployments.go`).
      - `cert_days_left` in "Pages sites"
        (`internal/collect/repoinventory.go`): a site under github.io is
        served on GitHub's own certificate and its answer names none, so an
        account whose every site is one loses the table.

      None of them has an unconditional column that says the same thing, the way
      `alert_state` replaced `dismissed_reason`, so they stay. If this check
      reports a refused column on somebody else's store, look at that list
      first. What would find them before a user does is a second end-to-end
      fixture for an account that has done none of the optional things; the one
      we have carries every field of every measurement, which is exactly why it
      cannot.

- [ ] `cd site && pnpm run build && pnpm run lint` is green, which also holds
      the published counts to the code.
- [ ] The documentation says what this version does, not what the last one did.
      A new family, a new sink or a new setting is on its pages in both
      languages, and `docs/` has been regenerated from them.
- [ ] `config.example.yaml` names every setting. A test enforces this; it is
      listed here because it is the one people forget.

## The tag

```sh
git tag -s vX.Y.Z -m "vX.Y.Z" && git verify-tag vX.Y.Z && git push origin vX.Y.Z
```

Every numbered tag is signed, `-s` and not `-a`: until this line said so, they
were signed only because `tag.gpgSign` is set on the maintainer's machine, and
a tag cut anywhere else would have gone out unsigned. The moving major tag `v2` is
unsigned by design, since the workflow moves it.

That runs `.github/workflows/release.yml`: the end-to-end and race suites, then
GoReleaser, which builds the binaries for the three operating systems and two
architectures, signs the checksums and the SBOMs with cosign keylessly, pushes
the image to `ghcr.io`, pushes it to Docker Hub when the two Docker Hub secrets
are set, signs each pushed image with the same keyless identity, and publishes
the release with the summary and the `CHANGELOG.md` section as its notes. GoReleaser pushes
only the version tag. The job then verifies each image's signature against that
identity at this exact tag, runs the image on both architectures, checking on
each that a new volume mounted at `/var/lib/ghchronicle` belongs to the
collector's uid 65532, and only then moves `latest` in each registry onto the
same digest, checking that it did.
Either check failing fails the release, and `latest` and the major tag stay on
the previous release. A prerelease never moves `latest`.

## After the tag

- [ ] The release page lists the archives, the checksums, the signatures and
      the SBOMs, and its notes are the summary, the `CHANGELOG.md` section
      under "Full changelog", and the pull, verification and compare lines,
      with no sentence broken across lines.
- [ ] `docker run --rm ghcr.io/jmrplens/ghchronicle:vX.Y.Z -version` prints the
      version. The workflow checks this too, and it is worth seeing once.
- [ ] The image verifies the way a user is told to verify it, from outside the
      workflow and with cosign 3:

      ```sh
      cosign verify \
        --certificate-identity-regexp 'https://github.com/jmrplens/ghchronicle/.github/workflows/release.yml@refs/tags/.*' \
        --certificate-oidc-issuer https://token.actions.githubusercontent.com \
        ghcr.io/jmrplens/ghchronicle:vX.Y.Z > /dev/null
      ```

      It must end with the list of checks performed, not "no signatures
      found"; the same for `docker.io/jmrplens/ghchronicle:vX.Y.Z` when Docker
      Hub was published, and for `:latest` in each, which must name the same
      digest. The workflow runs the same check with the exact identity. An
      older cosign answers "no signatures found" for an image cosign 3 signed:
      measured, cosign 2.6.1 finds the signature only with
      `--new-bundle-format`, 2.5.0 not even then, and 2.4.2 does not know the
      flag, so a failure here with anything but cosign 3 says nothing about
      the image. Every image up to 2.5.0 is unsigned.

- [ ] The checksums verify the way the release footer tells a user to, from
      outside the workflow. Cosign need not be installed; its own image runs
      the check:

      ```sh
      gh release download vX.Y.Z -p checksums.txt -p checksums.txt.sigstore.json
      docker run --rm -v "$PWD":/w:ro ghcr.io/sigstore/cosign/cosign:v2.6.1 verify-blob \
        --bundle /w/checksums.txt.sigstore.json \
        --certificate-identity-regexp 'https://github.com/jmrplens/ghchronicle/.github/workflows/release.yml@refs/tags/.*' \
        --certificate-oidc-issuer https://token.actions.githubusercontent.com \
        /w/checksums.txt
      ```

      It must print `Verified OK`, which it did for v2.6.0 on 2026-09-27.
      That is cosign 2.6.1 on purpose: for a blob's bundle any cosign from
      2.4.2 reads it, as the footer says, and only the image check above
      needs cosign 3.

- [ ] The installer takes the release. `install.sh` resolves GitHub's latest
      release, so until the release page is published and marked latest it
      installs the previous one:

      ```sh
      d="$(mktemp -d)" && curl -fsSL https://raw.githubusercontent.com/jmrplens/ghchronicle/main/install.sh | bash -s -- --dir "$d" && "$d/ghchronicle" -version
      ```

      The last line must print `ghchronicle X.Y.Z (commit ..., built ...)`.

- [ ] `go install` reaches the release. Asking the module mirror for the
      exact version makes it fetch the tag now, and pkg.go.dev with it,
      instead of whenever its cache of the last answer expires:

      ```sh
      GOPROXY=https://proxy.golang.org go list -m github.com/jmrplens/ghchronicle/v2@vX.Y.Z
      export GOBIN="$(mktemp -d)" && go install github.com/jmrplens/ghchronicle/v2/cmd/ghchronicle@latest && "$GOBIN/ghchronicle" -version
      ```

      The last line must print X.Y.Z. It is the check that would have caught
      five releases whose `go install ...@latest` installed 1.0.0.

- [ ] The major tag moved. The workflow's last job does it, after the release
      has published, so this is a check and not a step:

      ```sh
      git fetch --tags --force && git rev-parse v2^{} vX.Y.Z^{}
      ```

      Both must print the same commit. `uses: jmrplens/ghchronicle@v2` is an
      exact git lookup and not a semver range, so a stale major tag leaves
      every Action user on the previous release without telling them, and it
      was a manual step here until it was forgotten for the length of one.

      Pushing it starts nothing: the workflow listens for three-part tags. With
      one exception, met once: GitHub reads the workflow file at the ref being
      pushed, so a major tag moved by hand onto a commit that predates that
      filter runs the old file. The preflight job refuses it, before anything
      is published, which is what it is for.

- [ ] List the release in the Marketplace: open its edit page (the release
      run's summary links it), leave "Publish this Action to the GitHub
      Marketplace" ticked and press "Update release". Every release, not only
      the first: the listing's version menu holds only the releases ticked one
      by one, and no token can tick it, because GitHub asks for a 2FA
      confirmation only its web page performs. Never make a release of the
      major tag to get `v2` into that menu: releases here are immutable, and an
      immutable release locks its tag, so the major-tag job could never move
      `v2` again. [ACTION.md](ACTION.md) has the categories.
- [ ] Docker Hub: the description and the README of the repository there are
      not pushed by the workflow, so update them after the first tag and after
      any change to what the image expects.
- [ ] The Grafana directory: five listings, one per store, and a regeneration
      that changes panels is a new revision of the same five rather than five
      new ones. `dashboards/PUBLISHING.md` has the detail.
- [ ] The repository's `homepage` field points at
      <https://docs.jmrp.io/ghchronicle/>, and the topics are set. That is
      the URL Pages serves the site from and the one its canonical links
      name, so a fiche, a scrape or a citation carries the address the reader
      lands on.

## Putting it on a server

A machine that runs the service takes the release binary, never one built
locally, and keeps the one before it until the new one has swept. For the
systemd layout the install pages give, on linux/amd64:

```sh
cd "$(mktemp -d)" && chmod 0755 .   # the -list below runs as the service's user
gh release download vX.Y.Z -p 'ghchronicle_X.Y.Z_linux_amd64.tar.gz' -p checksums.txt -p checksums.txt.sigstore.json
sha256sum -c --ignore-missing checksums.txt
# the cosign verify-blob above, against this checksums.txt
tar -xzf ghchronicle_X.Y.Z_linux_amd64.tar.gz ghchronicle
sudo systemd-run --wait --pipe -p User=ghchronicle -p EnvironmentFile=/etc/ghchronicle/ghchronicle.env \
  "$PWD/ghchronicle" -config /etc/ghchronicle/config.yaml -list
sudo cp /usr/local/bin/ghchronicle /usr/local/bin/ghchronicle.bak-<previous version>
sudo install -m 0755 ghchronicle /usr/local/bin/ghchronicle
sudo systemctl restart ghchronicle
journalctl -u ghchronicle -f
```

`sha256sum -c` must say `OK` for the archive, and the `-list` run, as the
service's own user with its own environment, must list the repositories: a
configuration the new release refuses is found there rather than by a service
that will not start. Follow the journal until `sweep finished`. Going back is
the `.bak` copy installed the same way.

## When something goes wrong

A tag that failed halfway leaves images published that nothing announces, which
is why the release concurrency group does not cancel in progress. Fix forward
with a new patch tag rather than moving the failed one: a moved tag is a
different binary under a name somebody may already have pinned.

What a failure leaves depends on where it happened, and in every case `latest`
and the major tag stay on the previous release, so nobody who follows either is
sent to it:

- **Signing failed.** GoReleaser stops before the release page. `vX.Y.Z` is
  pushed to each registry and unsigned, and nothing names it. The next patch
  tag is the release; the failed version stays unsigned, and is the one
  exception to "every released image from 2.5.1 on is signed", which is why
  that sentence says released.
- **The verification or the run failed.** The release page is published and
  the images are signed; what failed is that the signature did not verify with
  the exact identity or an architecture did not start. Say so on the release
  page, then fix forward.
- **Moving `latest` failed.** Everything else passed. Move it by hand, with the
  same command the step runs, from a machine logged in to the registry:

  ```sh
  docker buildx imagetools create --tag ghcr.io/jmrplens/ghchronicle:latest ghcr.io/jmrplens/ghchronicle:vX.Y.Z
  ```

  and the same for `docker.io/jmrplens/ghchronicle` when Docker Hub was
  published, then check that `docker buildx imagetools inspect` prints the
  same digest for both tags. The major tag did not move either, because its
  job waits on this one: move it with the commands of the `major-tag` job in
  `release.yml`. This is the one case where re-pointing a tag is the fix:
  `latest` and `v2` promise nothing but the newest release.
