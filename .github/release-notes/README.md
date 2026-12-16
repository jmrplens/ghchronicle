# Release summaries

A file here, named for its version, `X.Y.Z.md`, opens that version's release
page. `cmd/release_notes` writes the page: this summary first, then the
version's `CHANGELOG.md` section inside a collapsed "Full changelog" block,
with every paragraph and list item of both on one line, since GitHub breaks a
release body's lines wherever the file does.

Every version from 2.12.0 on has one. The release workflow refuses a tag
without it, and `make check-release-notes`, a step of CI, fails on a version
in `CHANGELOG.md` whose summary is missing. A release before 2.12.0 may have
one too, written afterwards, and its page is then written again with it.

A summary has this shape, and the builder refuses any other:

```markdown
## What's new

- A few plain bullets, one thing each, said for somebody who runs the
  collector and has not read the code.

## Upgrading

1. Each step the upgrade needs, numbered, in the order it is done.
```

`## What's new` comes first and holds bullets. `## Upgrading` follows only
when the upgrade asks for something, and holds numbered steps. No other
heading, and nothing before the first. The changelog section says what changed
in full, why and on what it was measured; the summary says what a reader needs
to decide whether and how to upgrade, and points to the section or to the
documentation for the rest. Links are absolute, as in the changelog: a relative
one would resolve against the release page, where nothing of this repository
lives.

To see a page before its tag:

```sh
go run ./cmd/release_notes -version X.Y.Z
```
