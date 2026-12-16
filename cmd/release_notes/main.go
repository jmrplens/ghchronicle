// Command release_notes writes the body of a version's release page.
//
// The page used to be the version's CHANGELOG.md section word for word, and
// two things made it hard to read. CHANGELOG.md is wrapped at about eighty
// columns, and GitHub renders every newline of a release body as a line
// break, so every sentence broke where the file wraps. And a section is
// written for whoever maintains a store, long and exact, with nothing at the
// top that says in a few lines what changed and what to do.
//
// So the body is the section with each paragraph and list item on one line,
// and from 2.12.0 on a summary above it, kept in .github/release-notes/X.Y.Z.md
// beside the release workflow that reads it, with the section collapsed below.
// The checks the workflow made of the section are made here, of both: the
// section exists and is not empty, no link is relative, and the body fits in
// what GitHub accepts.
//
//	go run ./cmd/release_notes -version 2.12.0             # the body, to stdout
//	go run ./cmd/release_notes -version 2.12.0 -out notes.md
//	go run ./cmd/release_notes -check                      # every summary that is owed is there
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

func main() {
	os.Exit(run(os.Args, os.Stdout, os.Stderr))
}

// run is the whole command, with the arguments, the two streams and the exit
// status passed in and handed back rather than taken from the process, so a
// test can drive every way it ends. args[0] is the program name, as in os.Args.
//
// Each failure is one or more lines on stderr, each whole on its own, so the
// release workflow can turn every line into an annotation.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	version := flags.String("version", "", "the version whose release body to write, X.Y.Z")
	out := flags.String("out", "", "the file to write the body to; stdout when empty")
	checkAll := flags.Bool("check", false, "write nothing, and fail if a version from "+summaryFrom+" on lacks its summary")
	var p paths
	flags.StringVar(&p.changelog, "changelog", "CHANGELOG.md", "the changelog the sections are read from")
	flags.StringVar(&p.summaries, "summaries", filepath.Join(".github", "release-notes"), "the directory of the summaries")
	flags.StringVar(&p.goreleaser, "goreleaser", ".goreleaser.yaml", "the GoReleaser configuration whose footer follows the body")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *checkAll == (*version != "") {
		fmt.Fprintln(stderr, "give -version X.Y.Z to write a body, or -check to check every summary, and not both")
		return 2
	}

	if *checkAll {
		checked, err := check(p)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "the release page of each version with a summary builds: %s\n",
			strings.Join(checked, ", "))
		return 0
	}

	v := strings.TrimPrefix(*version, "v")
	body, err := build(p, v)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *out == "" {
		if _, err = fmt.Fprint(stdout, body); err != nil {
			// A body cut short in a redirection is a release page cut short.
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	//#nosec G703 -- the path is this command's own -out flag, given by whoever runs it
	if err = os.WriteFile(filepath.Clean(*out), []byte(body), 0o600); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	summary := "no summary"
	if _, has, _ := readSummary(p.summaries, v); has {
		summary = "its summary above it"
	}
	fmt.Fprintf(stdout, "release notes: %d characters from the %s section of %s, %s\n",
		utf8.RuneCountInString(body), v, p.changelog, summary)
	return 0
}
