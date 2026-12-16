package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// summaryFrom is the first version whose release page must open with a
// summary. The releases before it were published without one, and a summary
// written for some of them afterwards is used when it is there.
const summaryFrom = "2.12.0"

// bodyLimit is the most characters GitHub accepts in a release body. The
// footer GoReleaser appends counts against it too.
const bodyLimit = 125000

// readmeName is the file in the summary directory that says what a summary
// holds, and the one file there that is not a summary.
const readmeName = "README.md"

var (
	// versionHeading is a section's heading: the version and the day its tag
	// was pushed.
	versionHeading = regexp.MustCompile(`^## (\d+\.\d+\.\d+\S*) - \d{4}-\d{2}-\d{2}$`)
	// fenceToggle is the line that opens or closes a code fence, which the
	// section's end is never looked for inside of.
	fenceToggle = regexp.MustCompile("^[ \t]*(```|~~~)")
	// links is every way Markdown writes a link: inline, as a reference
	// definition, and as an HTML href or src. A footnote definition, [^1]:,
	// is not a link.
	links = regexp.MustCompile(`\]\(<?[^)>\s]+|^\s{0,3}\[[^]^][^]]*\]:\s*<?[^>\s]+|(?:href|src)=(?:"[^"]*|'[^']*)`)
	// absolute is a link that resolves the same from the release page as
	// from the repository.
	absolute = regexp.MustCompile(`(?:\]\(<?|\]:\s*<?|(?:href|src)=["'])(?:https?://|mailto:)`)
	// summaryName is a summary's file name.
	summaryName = regexp.MustCompile(`^(\d+\.\d+\.\d+\S*)\.md$`)
	// bullet and step are the items the summary's two parts are made of.
	bullet = regexp.MustCompile(`^- \S`)
	step   = regexp.MustCompile(`^\d{1,9}\. \S`)
)

// source is text read from a file, kept with the file's name and the line
// each piece starts on, so a refusal names where to look.
type source struct {
	path  string
	first int // the line number of lines[0]
	lines []string
}

// readLines reads a file as lines, without the newline that ends the last.
func readLines(path string) ([]string, error) {
	//#nosec G304 -- the paths are this command's own flags, given by whoever runs it on this repository
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n"), nil
}

// versions lists the versions CHANGELOG.md has a section for, newest first as
// the file keeps them.
func versions(changelog []string) []string {
	var out []string
	inFence := false
	for _, line := range changelog {
		if fenceToggle.MatchString(line) {
			inFence = !inFence
		}
		if m := versionHeading.FindStringSubmatch(line); !inFence && m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

// section cuts the version's section out of CHANGELOG.md: from its heading to
// the next "## " heading outside a code fence. The heading stays behind,
// since the release is already titled vX.Y.Z and GitHub dates it, and so do
// the blank lines at either end.
func section(path string, changelog []string, version string) (source, error) {
	start, end := -1, len(changelog)
	inFence := false
	for i, line := range changelog {
		if fenceToggle.MatchString(line) {
			inFence = !inFence
		}
		if inFence || !strings.HasPrefix(line, "## ") {
			continue
		}
		if start >= 0 {
			end = i
			break
		}
		if m := versionHeading.FindStringSubmatch(line); len(m) > 1 && m[1] == version {
			start = i + 1
		}
	}
	if start < 0 {
		return source{}, fmt.Errorf("%s has no section under '## %s - YYYY-MM-DD', and that section is the release notes. "+
			"Write it, or tag the version it was written for", path, version)
	}
	for start < end && strings.TrimSpace(changelog[start]) == "" {
		start++
	}
	for end > start && strings.TrimSpace(changelog[end-1]) == "" {
		end--
	}
	if start == end {
		return source{}, fmt.Errorf("the %s section of %s is empty, and that section is the release notes. Write it",
			version, path)
	}
	return source{path: path, first: start + 1, lines: changelog[start:end]}, nil
}

// summaryPath is where a version's summary is kept.
func summaryPath(dir, version string) string {
	return filepath.Join(dir, version+".md")
}

// readSummary reads the version's summary, and says whether there is one.
func readSummary(dir, version string) (source, bool, error) {
	path := summaryPath(dir, version)
	lines, err := readLines(path)
	if errors.Is(err, fs.ErrNotExist) {
		return source{}, false, nil
	}
	if err != nil {
		return source{}, false, err
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return source{path: path, first: 1, lines: lines}, true, nil
}

// checkSummary holds a summary to its shape: "## What's new" first, with
// bullets under it, then optionally "## Upgrading" with numbered steps, and
// no other heading. A reader who opens a release page learns what changed in
// a few lines and what to do before the upgrade, and the long section below
// it is there for whoever wants the detail.
func checkSummary(s source) error {
	const news, upgrading = "## What's new", "## Upgrading"
	var problems []string
	part := ""
	items := map[string]int{}
	for i, line := range s.lines {
		at := fmt.Sprintf("%s:%d", s.path, s.first+i)
		if strings.HasPrefix(line, "#") {
			switch {
			case line == news && part == "":
				part = news
			case line == upgrading && part == news:
				part = upgrading
			default:
				problems = append(problems, fmt.Sprintf("%s: %q is not where a summary has a heading: "+
					"it opens with %q, and only %q may follow it", at, line, news, upgrading))
			}
			continue
		}
		if part == "" && strings.TrimSpace(line) != "" {
			problems = append(problems, fmt.Sprintf("%s: text before %q", at, news))
		}
		if (part == news && bullet.MatchString(line)) || (part == upgrading && step.MatchString(line)) {
			items[part]++
		}
	}
	if part == "" {
		problems = append(problems, fmt.Sprintf("%s has no %q heading", s.path, news))
	}
	if part != "" && items[news] == 0 {
		problems = append(problems, fmt.Sprintf("%s: %q lists nothing; it is a few \"- \" bullets", s.path, news))
	}
	if part == upgrading && items[upgrading] == 0 {
		problems = append(problems, fmt.Sprintf("%s: %q has no step; it is numbered steps, \"1. \", "+
			"and a release that needs none leaves the heading out", s.path, upgrading))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

// relativeLinks lists every relative link in the text, each with its file
// and line. A relative link on the release page resolves against
// /releases/tag/, where nothing in this repository lives, and a bare
// #fragment points into the file it was written in, not into the release
// page, so both are refused.
func relativeLinks(s source) []string {
	var found []string
	inFence := false
	for i, line := range s.lines {
		if fenceToggle.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, link := range links.FindAllString(line, -1) {
			if !absolute.MatchString(link) {
				found = append(found, fmt.Sprintf("%s:%d: %s", s.path, s.first+i, link))
			}
		}
	}
	return found
}

// owesSummary says whether version is summaryFrom or later. A pre-release
// counts as the release it leads to, which is the page it will become.
func owesSummary(version string) bool {
	a, b := numbers(version), numbers(summaryFrom)
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

// numbers is a version's major, minor and patch.
func numbers(version string) [3]int {
	var n [3]int
	core, _, _ := strings.Cut(version, "-")
	for i, part := range strings.SplitN(core, ".", 3) {
		n[i], _ = strconv.Atoi(part)
	}
	return n
}

// footerLength is how many characters the footer in .goreleaser.yaml takes
// of the body's limit. It counts the template as written, whose placeholders
// are longer than what they become, so it never counts short.
func footerLength(path string) (int, error) {
	//#nosec G304 -- the path is this command's own flag, given by whoever runs it on this repository
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var config struct {
		Release struct {
			Footer string `yaml:"footer"`
		} `yaml:"release"`
	}
	if err = yaml.Unmarshal(data, &config); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	// GoReleaser puts a blank line between the notes and the footer.
	return utf8.RuneCountInString(config.Release.Footer) + 2, nil
}

// paths are the files a body is built from.
type paths struct {
	changelog  string
	summaries  string
	goreleaser string
}

// build is the release body for the version: its summary, when there is one,
// above the section inside a collapsed block, or the section alone. Every
// paragraph and list item of both is on one line. A version from summaryFrom
// on without a summary is refused.
func build(p paths, version string) (string, error) {
	changelog, err := readLines(p.changelog)
	if err != nil {
		return "", err
	}
	sec, err := section(p.changelog, changelog, version)
	if err != nil {
		return "", err
	}
	sum, hasSummary, err := readSummary(p.summaries, version)
	if err != nil {
		return "", err
	}
	if !hasSummary && owesSummary(version) {
		return "", fmt.Errorf("%s is missing: from %s on a release page opens with a summary, "+
			"\"## What's new\" in a few bullets and, when the upgrade needs a step, \"## Upgrading\" in numbered steps. "+
			"Write it (%s says how), or tag the version it was written for",
			summaryPath(p.summaries, version), summaryFrom, filepath.Join(p.summaries, readmeName))
	}

	var problems []string
	if hasSummary {
		if err = checkSummary(sum); err != nil {
			problems = append(problems, err.Error())
		}
	}
	var relative []string
	for _, s := range []source{sum, sec} {
		relative = append(relative, relativeLinks(s)...)
	}
	if len(relative) > 0 {
		problems = append(problems, fmt.Sprintf("the %s release notes have relative links, which the release page "+
			"would resolve against /releases/tag/. Make them absolute:\n%s", version, strings.Join(relative, "\n")))
	}
	if len(problems) > 0 {
		return "", errors.New(strings.Join(problems, "\n"))
	}

	body := strings.Join(joinLines(sec.lines), "\n") + "\n"
	if hasSummary {
		body = strings.Join(joinLines(sum.lines), "\n") + "\n\n" +
			"<details>\n<summary>Full changelog</summary>\n\n" + body + "\n</details>\n"
	}

	footer, err := footerLength(p.goreleaser)
	if err != nil {
		return "", err
	}
	if n := utf8.RuneCountInString(body); n+footer > bodyLimit {
		return "", fmt.Errorf("the %s release notes are %d characters and the footer of %s %d more, "+
			"past the %d GitHub accepts in a release. Shorten the %s section of %s",
			version, n, p.goreleaser, footer, bodyLimit, version, p.changelog)
	}
	return body, nil
}

// check holds the repository to the rule the release workflow applies at the
// tag: every version from summaryFrom on in CHANGELOG.md builds, summary
// included, and every summary is of a version CHANGELOG.md has. Caught here, a
// missing summary is a failed pull request rather than a failed release.
func check(p paths) ([]string, error) {
	changelog, err := readLines(p.changelog)
	if err != nil {
		return nil, err
	}
	all := versions(changelog)
	known := map[string]bool{}
	var problems, checked []string
	for _, v := range all {
		known[v] = true
		if !owesSummary(v) {
			continue
		}
		if _, err = build(p, v); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		checked = append(checked, v)
	}

	entries, err := os.ReadDir(p.summaries)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if name == readmeName {
			continue
		}
		m := summaryName.FindStringSubmatch(name)
		switch {
		case e.IsDir() || m == nil:
			problems = append(problems, fmt.Sprintf("%s is not a summary: the directory holds %s and X.Y.Z.md alone",
				filepath.Join(p.summaries, name), readmeName))
		case !known[m[1]]:
			problems = append(problems, fmt.Sprintf("%s is the summary of %s, which %s has no section for",
				filepath.Join(p.summaries, name), m[1], p.changelog))
		case !owesSummary(m[1]):
			// An older release's summary is only read when its page is
			// written again, so it is held to the same rules here.
			if _, err = build(p, m[1]); err != nil {
				problems = append(problems, err.Error())
			} else {
				checked = append(checked, m[1])
			}
		}
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return checked, nil
}
