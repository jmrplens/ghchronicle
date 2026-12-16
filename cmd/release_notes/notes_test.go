package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// footerYAML stands in for .goreleaser.yaml: a release block with a footer,
// which is all the command reads of it.
const footerYAML = "release:\n  footer: |\n    ---\n    **Full changelog:** {{ .Tag }}\n"

// summaryText is a summary of the shape a release page opens with.
const summaryText = "## What's new\n\n- One thing\n  wrapped.\n- Another.\n\n## Upgrading\n\n1. Stop the\n   service.\n2. Start it.\n"

// repo is a repository with a CHANGELOG.md, a summary directory and a
// GoReleaser configuration, in a directory of the test's own.
type repo struct {
	t *testing.T
	p paths
}

func newRepo(t *testing.T, changelog string) repo {
	t.Helper()
	dir := t.TempDir()
	r := repo{t: t, p: paths{
		changelog:  filepath.Join(dir, "CHANGELOG.md"),
		summaries:  filepath.Join(dir, "release-notes"),
		goreleaser: filepath.Join(dir, ".goreleaser.yaml"),
	}}
	r.write(r.p.changelog, changelog)
	r.write(r.p.goreleaser, footerYAML)
	if err := os.Mkdir(r.p.summaries, 0o750); err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.p.summaries, readmeName), "# Summaries\n")
	return r
}

func (r repo) write(path, text string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r repo) summary(version, text string) {
	r.t.Helper()
	r.write(summaryPath(r.p.summaries, version), text)
}

// changelogOf is a CHANGELOG.md with a section per version, newest first.
func changelogOf(sections ...string) string {
	return "# Changelog\n\nIntro\nwrapped.\n\n" + strings.Join(sections, "\n")
}

const (
	newSection = "## 2.12.0 - 2026-12-14\n\n- **New.** Wrapped\n  here.\n"
	oldSection = "## 2.1.0 - 2026-09-19\n\n- **Old.** Wrapped\n  there.\n\n"
)

func TestASectionIsCutFromItsHeadingToTheNext(t *testing.T) {
	t.Parallel()
	lines := strings.Split(changelogOf(
		"## 2.1.0 - 2026-09-19\n\n\nFirst\n```\n## 2.0.0 - 2026-09-18\n```\nlast\n\n\n",
		"## 2.0.0 - 2026-09-18\n\n- older\n",
	), "\n")
	sec, err := section("CHANGELOG.md", lines, "2.1.0")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"First", "```", "## 2.0.0 - 2026-09-18", "```", "last"}
	if strings.Join(sec.lines, "\n") != strings.Join(want, "\n") || sec.first != 9 {
		t.Errorf("section = %q from line %d, want %q from line 9: the blank lines at either end trimmed, "+
			"and a heading inside a fence not taken for the next section", sec.lines, sec.first, want)
	}
	if got := versions(lines); strings.Join(got, " ") != "2.1.0 2.0.0" {
		t.Errorf("versions = %q, want the two headings outside the fence", got)
	}
}

func TestAMissingOrEmptySectionIsRefused(t *testing.T) {
	t.Parallel()
	lines := strings.Split(changelogOf("## 2.1.0 - 2026-09-19\n\n\n", "## 2.0.0 - 2026-09-18\n- x\n", "## 1.0.0\n- undated\n"), "\n")
	for version, want := range map[string]string{
		"2.1.0": "section of CHANGELOG.md is empty",
		"9.9.9": "has no section under '## 9.9.9 - YYYY-MM-DD'",
		"1.0.0": "has no section under '## 1.0.0 - YYYY-MM-DD'",
		"2.0":   "has no section under",
	} {
		if _, err := section("CHANGELOG.md", lines, version); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("section(%s) = %v, want an error saying %q", version, err, want)
		}
	}
}

func TestEveryRelativeLinkIsRefused(t *testing.T) {
	t.Parallel()
	// Each sample is a block of its own, as it would be in a section: a
	// reference definition under paragraph text is text, not a definition.
	samples := []string{
		"[inline](docs/page.md) and [fragment](#anchor)", // 10
		"[absolute](https://example.com/x) and [mail](mailto:a@example.com) and [plain](http://example.com)",
		"[angle](<docs/a b.md>)", // 14
		"[ref]: docs/ref.md",
		"   [ref2]: <https://example.com/ok>",
		"[^1]: a footnote, not a link",
		`<a href="docs/x.html">x</a> <img src='img/y.png'> <a href="https://example.com/">ok</a>`, // 22
		"```\n[in a fence](not/a/link.md)\n```",
		"See [wrapped](\n  docs/wrapped.md) and [also](\n  https://example.com/ok).", // 28
		"<a href=../bare>x</a> <a href = \"../spaced\">y</a> <a href=https://example.com/>ok</a>",
		"`[code](docs/code.md)` and ``a `[x](y.md)` b`` are code; a lone ` is not, [after](z.md)",
		"````\n```\n[in a longer fence](not/a/link.md)\n````",
		"Escaped \\` before [escaped](e.md), then `code`; \\\\`[in code](c.md)` after an escaped backslash.", // 41
		"- ~~~\n  [in an item's fence](not/a/link.md)\n  ~~~\n\n- After it, [item](docs/item.md)",            // 43
		"- A literal ` marker.\n- See [guide](docs/guide.md) and `code`.",                                    // 49
		"Out of the list again.",                                                                        // 52
		"   ~~~\n    ~~~\n[still code](not/a/link.md)\n~~~",                                             // 54: four columns close no top-level fence
		"[first]: https://example.com/ok\n[second]: docs/second.md",                                     // 59
		"-\t-\t~~~\n\t\t[in a tabbed fence](not/a/link.md)\n\t\t~~~\n\t\tSee [tabbed](docs/tabbed.md).", // 62
		"> [quoted]: docs/quoted.md",                                                                    // 67
		"- [listed]: docs/listed.md",                                                                    // 69
		"[wrappedref]:\n  docs/wrappedref.md",                                                           // 71
		"- [ok]: https://example.com/ok\n  [initem]: docs/initem.md",                                    // 74
		"[a]: https://example.com\nSee [guide](\ndocs/guide2.md).",                                      // 77
		"> [g]:\n>   https://example.com/guide",                                                         // 81
		"> [h]:\n>   docs/h.md",                                                                         // 84
		"The literal href=\"https://example.com ends here.  \nSee [late](docs/late.md).",                // 87
		"> [a]: https://example.com\n> See [quotedwrap](\n> docs/quotedwrap.md).",                       // 90
	}
	text := strings.Join(samples, "\n\n")
	found := relativeLinks(source{path: "N.md", first: 10, lines: strings.Split(text, "\n")})
	want := []string{
		"N.md:10: ](docs/page.md",
		"N.md:10: ](#anchor",
		"N.md:14: ](<docs/a",
		"N.md:16: [ref]: docs/ref.md",
		`N.md:22: href="docs/x.html`,
		"N.md:22: src='img/y.png",
		"N.md:28: ]( docs/wrapped.md",
		"N.md:32: href=../bare",
		`N.md:32: href = "../spaced`,
		"N.md:34: ](z.md",
		"N.md:41: ](e.md",
		"N.md:47: ](docs/item.md",
		"N.md:50: ](docs/guide.md",
		"N.md:60: [second]: docs/second.md",
		"N.md:65: ](docs/tabbed.md",
		"N.md:67: [quoted]: docs/quoted.md",
		"N.md:69: [listed]: docs/listed.md",
		"N.md:72: [wrappedref]: docs/wrappedref.md",
		"N.md:75: [initem]: docs/initem.md",
		"N.md:78: ]( docs/guide2.md",
		"N.md:85: [h]: docs/h.md",
		"N.md:88: ](docs/late.md",
		"N.md:91: ]( docs/quotedwrap.md",
	}
	if strings.Join(found, "\n") != strings.Join(want, "\n") {
		t.Errorf("relative links =\n%s\nwant\n%s", strings.Join(found, "\n"), strings.Join(want, "\n"))
	}
}

func TestASummaryHasItsShape(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"## What's new\n\n- one\n": "",
		summaryText:                "",
		"## What's new\n\n- a\n\n## Upgrading\n\n- not a step\n":                `"## Upgrading" has no step`,
		"## What's new\n\nprose alone\n":                                        `"## What's new" lists nothing`,
		"Intro\n\n## What's new\n\n- a\n":                                       `text before "## What's new"`,
		"- a\n":                                                                 `has no "## What's new" heading`,
		"## Upgrading\n\n1. a\n":                                                `"## Upgrading" is not where a summary has a heading`,
		"## What's new\n\n- a\n\n### Detail\n":                                  `"### Detail" is not where`,
		"## What's new\n\n- a\n\n## What's new\n\n- b\n":                        `"## What's new" is not where`,
		"## What's new\n\n- one\n  wrapped\n- two\nlazy\n":                      "",
		"## What's new\n\n- a\n\n## Upgrading\n\n1. Stop.\n\n- Another step.\n": `"- Another step." is not a numbered step`,
		"## What's new\n\n- a\n\nprose after\n":                                 `"prose after" is not a "- " bullet`,
		"## What's new\n\n- a\n  ## nested\n":                                   `"  ## nested" is not a "- " bullet`,
		"## What's new\n\n- a\n  - nested\n":                                    `"  - nested" is not a "- " bullet`,
		"## What's new\n\n- # Nested heading\n":                                 `"- # Nested heading" opens a heading`,
		"## What's new\n\n- - Nested\n":                                         `"- - Nested" opens a heading`,
		"## What's new\n\n- | is now accepted as a separator.\n":                "",
		"## What's new\n\n- a\n\n## Upgrading\n\n1. > quoted\n":                 `"1. > quoted" opens a heading`,
	}
	for text, want := range cases {
		err := checkSummary(source{path: "S.md", first: 1, lines: strings.Split(strings.TrimSuffix(text, "\n"), "\n")})
		switch {
		case want == "" && err != nil:
			t.Errorf("checkSummary(%q) = %v, want it accepted", text, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("checkSummary(%q) = %v, want an error saying %s", text, err, want)
		}
	}
}

func TestOwesSummary(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		v    string
		want bool
	}{
		{"2.12.0", true},
		{"2.12.1", true},
		{"2.13.0", true},
		{"3.0.0", true},
		{"10.0.0", true},
		{"2.12.0-rc.1", true},
		{"2.11.0", false},
		{"2.9.9", false},
		{"1.99.99", false},
	} {
		if got := owesSummary(c.v); got != c.want {
			t.Errorf("owesSummary(%s) = %v, want %v", c.v, got, c.want)
		}
	}
}

func TestAVersionWithoutASummaryIsItsSectionJoined(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	body, err := build(r.p, "2.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if want := "- **Old.** Wrapped there.\n"; body != want {
		t.Errorf("body = %q, want %q", body, want)
	}
}

func TestASummaryOpensTheBodyAndTheSectionFollowsCollapsed(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	r.summary("2.12.0", summaryText)
	r.summary("2.1.0", "## What's new\n\n- Older,\n  summed up.\n")
	body, err := build(r.p, "2.12.0")
	if err != nil {
		t.Fatal(err)
	}
	want := "## What's new\n\n- One thing wrapped.\n- Another.\n\n## Upgrading\n\n1. Stop the service.\n2. Start it.\n\n" +
		"<details>\n<summary>Full changelog</summary>\n\n- **New.** Wrapped here.\n\n</details>\n"
	if body != want {
		t.Errorf("body =\n%s\nwant\n%s", body, want)
	}
	// A summary written afterwards for a release from before summaryFrom is
	// used, which is how an older page is written again with one.
	if body, err = build(r.p, "2.1.0"); err != nil || !strings.HasPrefix(body, "## What's new\n\n- Older, summed up.\n\n<details>") {
		t.Errorf("body of 2.1.0 = %q, %v, want its summary above its section", body, err)
	}
}

func TestAVersionThatOwesASummaryIsRefusedWithoutOne(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	_, err := build(r.p, "2.12.0")
	if err == nil || !strings.Contains(err.Error(), filepath.Join("release-notes", "2.12.0.md")+" is missing") ||
		!strings.Contains(err.Error(), "## Upgrading") {
		t.Errorf("build without a summary = %v, want the file named and its shape said", err)
	}
}

func TestEveryProblemIsSaidAtOnce(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf("## 2.12.0 - 2026-12-14\n\n- See [the page](docs/x.md).\n"))
	r.summary("2.12.0", "## What's new\n\n- [Rel](../y.md)\n\n## Elsewhere\n")
	_, err := build(r.p, "2.12.0")
	if err == nil {
		t.Fatal("a summary of the wrong shape with relative links was accepted")
	}
	for _, want := range []string{`"## Elsewhere" is not where`, "2.12.0.md:3: ](../y.md", "CHANGELOG.md:8: ](docs/x.md", "/releases/tag/"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to say %q", err, want)
		}
	}
	for line := range strings.SplitSeq(err.Error(), "\n") {
		if strings.TrimSpace(line) == "" {
			t.Errorf("error has an empty line, which the workflow would turn into an empty annotation: %q", err)
		}
	}
}

func TestABodyPastGitHubsLimitIsRefused(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("- "+strings.Repeat("word ", 20)+"\n", bodyLimit/100)
	r := newRepo(t, changelogOf("## 2.1.0 - 2026-09-19\n\n"+long))
	_, err := build(r.p, "2.1.0")
	if err == nil || !strings.Contains(err.Error(), "past the 125000 GitHub accepts") {
		t.Errorf("build of a long section = %v, want the limit named", err)
	}

	// The footer counts: a body that fits alone does not with it.
	footer, err := footerLength(r.p.goreleaser)
	if err != nil {
		t.Fatal(err)
	}
	fits := strings.Repeat("x", bodyLimit-footer-1)
	r.write(r.p.changelog, changelogOf("## 2.1.0 - 2026-09-19\n\n"+fits))
	if _, err = build(r.p, "2.1.0"); err != nil {
		t.Errorf("a body that fits with the footer was refused: %v", err)
	}
	r.write(r.p.changelog, changelogOf("## 2.1.0 - 2026-09-19\n\n"+fits+"xx"))
	if _, err = build(r.p, "2.1.0"); err == nil {
		t.Error("a body that fits only without the footer was accepted")
	}
}

func TestTheFooterIsReadFromGoReleaser(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(oldSection))
	n, err := footerLength(r.p.goreleaser)
	if want := len("---\n**Full changelog:** {{ .Tag }}\n") + 2; err != nil || n != want {
		t.Errorf("footerLength = %d, %v, want %d", n, err, want)
	}
	committed, err := footerLength(filepath.Join("..", "..", ".goreleaser.yaml"))
	if err != nil || committed < 500 {
		t.Errorf("footer of the repository's .goreleaser.yaml = %d, %v, want the footer it has", committed, err)
	}

	r.write(r.p.goreleaser, "release: [\n")
	if _, err = build(r.p, "2.1.0"); err == nil {
		t.Error("a GoReleaser configuration that does not parse was accepted")
	}
	r.write(r.p.goreleaser, "")
	if err = os.Remove(r.p.goreleaser); err != nil {
		t.Fatal(err)
	}
	if _, err = build(r.p, "2.1.0"); err == nil {
		t.Error("a missing GoReleaser configuration was accepted")
	}
}

func TestUnreadableInputsAreRefused(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(oldSection))
	missing := r.p
	missing.changelog = filepath.Join(t.TempDir(), "none.md")
	if _, err := build(missing, "2.1.0"); err == nil {
		t.Error("a missing CHANGELOG.md was accepted")
	}
	if _, err := check(missing); err == nil {
		t.Error("check of a missing CHANGELOG.md passed")
	}
	if _, err := build(r.p, "9.9.9"); err == nil {
		t.Error("a version with no section was accepted")
	}
	// A summary that is a directory cannot be read.
	if err := os.Mkdir(summaryPath(r.p.summaries, "2.1.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := build(r.p, "2.1.0"); err == nil {
		t.Error("an unreadable summary was taken for none")
	}
}

func TestTheCheckHoldsEverySummaryOwed(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf("## 2.13.0 - 2026-12-20\n\n- Newer.\n", newSection, oldSection))
	_, err := check(r.p)
	if err == nil || !strings.Contains(err.Error(), "2.13.0.md is missing") || !strings.Contains(err.Error(), "2.12.0.md is missing") {
		t.Fatalf("check without summaries = %v, want both owed named", err)
	}
	r.summary("2.13.0", summaryText)
	r.summary("2.12.0", summaryText)
	checked, err := check(r.p)
	if err != nil || strings.Join(checked, " ") != "2.13.0 2.12.0" {
		t.Errorf("check = %q, %v, want both versions built", checked, err)
	}

	// An older release's summary is held to the same rules.
	r.summary("2.1.0", "- no heading\n")
	if _, err = check(r.p); err == nil || !strings.Contains(err.Error(), `no "## What's new" heading`) {
		t.Errorf("check with a bad older summary = %v, want it refused", err)
	}
	r.summary("2.1.0", summaryText)
	if checked, err = check(r.p); err != nil || strings.Join(checked, " ") != "2.13.0 2.12.0 2.1.0" {
		t.Errorf("check = %q, %v, want the older summary built too", checked, err)
	}

	// Nothing else lives there.
	r.summary("2.5.0", summaryText)
	r.write(filepath.Join(r.p.summaries, "notes.txt"), "x")
	if err = os.Mkdir(filepath.Join(r.p.summaries, "drafts"), 0o750); err != nil {
		t.Fatal(err)
	}
	_, err = check(r.p)
	for _, want := range []string{"summary of 2.5.0, which", "notes.txt is not a summary", "drafts is not a summary"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("check = %v, want it to say %q", err, want)
		}
	}
}

func TestTheCheckNeedsTheDirectory(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(oldSection))
	r.p.summaries = filepath.Join(t.TempDir(), "none")
	if _, err := check(r.p); err == nil {
		t.Error("check passed without a summary directory")
	}
}

// TestAShorterFenceInsideALongerOneClosesNothing holds the cut to the fence
// that opened: a line of three backticks inside a block of four is code, and
// the headings after the block's own close are sections again.
func TestAShorterFenceInsideALongerOneClosesNothing(t *testing.T) {
	t.Parallel()
	lines := strings.Split(changelogOf(
		"## 2.1.0 - 2026-09-19\n\n````\n```\n## 2.0.9 - 2026-09-18\n````\nend\n",
		"## 2.0.0 - 2026-09-18\n\n- older\n",
	), "\n")
	if got := versions(lines); strings.Join(got, " ") != "2.1.0 2.0.0" {
		t.Errorf("versions = %q, want the two headings outside the fence", got)
	}
	sec, err := section("CHANGELOG.md", lines, "2.1.0")
	if err != nil || sec.lines[len(sec.lines)-1] != "end" {
		t.Errorf("section = %q, %v, want it to run past the fence to its last line", sec.lines, err)
	}
}

// TestAFenceClosesWhereCommonMarkClosesIt holds the cut to the fences the page
// has: a closer indented four columns is a line of the code whatever the
// opener's indentation, and a fence a list item opens is closed by its own
// closer, so what follows is outside it.
func TestAFenceClosesWhereCommonMarkClosesIt(t *testing.T) {
	t.Parallel()
	lines := strings.Split(changelogOf(
		"## 2.1.0 - 2026-09-19\n\n   ~~~\n    ~~~\n## 9.9.9 - 2026-12-13\n~~~\n\n- ~~~\n  ## 9.9.8 - 2026-12-13\n  ~~~\n",
		"## 2.0.0 - 2026-09-18\n\n- <pre>\n  older\n\n| a |\n|---|\n| 1 |",
		"## 1.0.0 - 2026-09-15\n\n- oldest\n",
	), "\n")
	if got := versions(lines); strings.Join(got, " ") != "2.1.0 2.0.0 1.0.0" {
		t.Errorf("versions = %q, want the headings outside the fences, and each after an item's block or a table", got)
	}
	sec, err := section("CHANGELOG.md", lines, "2.1.0")
	if err != nil || sec.lines[len(sec.lines)-1] != "  ~~~" {
		t.Errorf("section = %q, %v, want it to run past both fences", sec.lines, err)
	}
}
