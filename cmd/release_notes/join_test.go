package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestEveryConstructRendersAsWritten joins a section that holds every block
// Markdown has, wrapped the way CHANGELOG.md wraps, and compares it with the
// body it must become. That body was checked to render to the same HTML as
// the section, whitespace between words aside and every code block byte for
// byte, through micromark with its GFM extension, the parser the site already
// carries. Regenerate it, after checking the same again, with:
//
//	go run ./cmd/release_notes -version 1.9.9 -changelog cmd/release_notes/testdata/constructs.txt
func TestEveryConstructRendersAsWritten(t *testing.T) {
	t.Parallel()
	changelog, err := readLines(filepath.Join("testdata", "constructs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := section("constructs.txt", changelog, "1.9.9")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "constructs.joined.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(joinLines(sec.lines), "\n") + "\n"; got != string(want) {
		t.Errorf("joined =\n%s\nwant\n%s", got, want)
	}
}

// TestJoining holds each rule on its own, so a failure names the rule.
func TestJoining(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"a paragraph is one line", "one\ntwo\n  three", "one two three"},
		{"a blank line ends a paragraph", "one\ntwo\n\nthree\nfour", "one two\n\nthree four"},
		{"a list item is one line", "- one\n  two\n- three\n  four", "- one two\n- three four"},
		{"a nested item keeps its indentation", "- one\n  - two\n    three", "- one\n  - two three"},
		{"a second paragraph of an item", "- one\n\n  two\n  three", "- one\n\n  two three"},
		{"an ordered marker other than 1 does not interrupt", "in\n2026. That year", "in 2026. That year"},
		{"an ordered 1 interrupts", "in\n1. first", "in\n1. first"},
		{"a sibling ordered item is an item", "1. one\n   on\n2. two", "1. one on\n2. two"},
		{"an empty bullet does not interrupt", "in\n-\nout", "in\n-\nout"},
		{"two trailing spaces are a hard break", "one  \ntwo\nthree", "one  \ntwo three"},
		{"a backslash is a hard break", "one\\\ntwo", "one\\\ntwo"},
		{"an escaped backslash is not", "one\\\\\ntwo", "one\\\\ two"},
		{"a fence is kept", "text\n```\na\nb\n```\nafter\nit", "text\n```\na\nb\n```\nafter it"},
		{"a longer fence is closed only by as long a one", "````\n```\nx\n````\ny\nz", "````\n```\nx\n````\ny z"},
		{"a fenced block in an item is kept", "- x\n\n  ```\n  a\n  b\n  ```", "- x\n\n  ```\n  a\n  b\n  ```"},
		{"indented code is kept", "text\n\n    a\n    b\n\nc\nd", "text\n\n    a\n    b\n\nc d"},
		{"indentation under a paragraph is a continuation", "text\n    more", "text more"},
		{"a heading is its own line", "## Head\ntext\nmore", "## Head\ntext more"},
		{"a heading interrupts", "text\n# Head\nmore", "text\n# Head\nmore"},
		{"a setext heading keeps its underline", "a\nb\n---\nc", "a b\n---\nc"},
		{"a thematic break is kept", "a\n\n***\nb", "a\n\n***\nb"},
		{"a table is kept", "| a | b |\n| - | - |\n| 1\n| 2 |\n\nx\ny", "| a | b |\n| - | - |\n| 1\n| 2 |\n\nx y"},
		{"a table under a paragraph", "p\nq\n| a |\n|---|\n| 1 |", "p q\n| a |\n|---|\n| 1 |"},
		{"a block of HTML is kept", "<details>\n<summary>S</summary>\nx\ny\n\na\nb", "<details>\n<summary>S</summary>\nx\ny\n\na b"},
		{"inline HTML is text", "a <span>b\nc</span>", "a <span>b c</span>"},
		{"a comment runs to its end", "<!-- a\n\nb -->\nc\nd", "<!-- a\n\nb -->\nc d"},
		{"a comment on one line", "<!-- a -->\nc\nd", "<!-- a -->\nc d"},
		{"a pre runs to its closing tag", "<pre>\na\n\nb\n</pre>\nc\nd", "<pre>\na\n\nb\n</pre>\nc d"},
		{"a declaration runs to its end", "<!DOCTYPE\nhtml>\nc\nd", "<!DOCTYPE\nhtml>\nc d"},
		{"a processing instruction", "<?x\ny ?>\nc\nd", "<?x\ny ?>\nc d"},
		{"CDATA", "<![CDATA[\nx\n]]>\nc\nd", "<![CDATA[\nx\n]]>\nc d"},
		{"a quote is joined inside", "> a\n> b\n>\n> c\n> d", "> a b\n>\n> c d"},
		{"a lazy line joins the quote", "> a\nb", "> a b"},
		{"a quote interrupts", "a\n> b\n> c", "a\n> b c"},
		{"a fence in a quote is kept", "> ```\n> a\n> b\n> ```", "> ```\n> a\n> b\n> ```"},
		{"an item that opens with code", "-     code\n      more\n      still", "-     code\n      more\n      still"},
		{"an item that opens with a fence", "- ```\n  a\n  ```", "- ```\n  a\n  ```"},
		{"an item that opens with a tilde fence", "- ~~~\n  a\n  b\n  ~~~\nc\nd", "- ~~~\n  a\n  b\n  ~~~\nc d"},
		{"indented code after a heading", "# H\n    a\n    b", "# H\n    a\n    b"},
		{"indented code after a fence", "```\nx\n```\n    a\n    b", "```\nx\n```\n    a\n    b"},
		{"indentation after a hard break is a continuation", "one  \n    two\n    three", "one  \n    two three"},
		{"a complete tag alone opens a block of HTML", "<span>\na\nb\n\nc\nd", "<span>\na\nb\n\nc d"},
		{"a complete tag under a paragraph is text", "p\n<span>\nq", "p <span> q"},
		{"a fence indented four columns does not close", "~~~\na\n    ~~~\nb\nc\n~~~\nd\ne", "~~~\na\n    ~~~\nb\nc\n~~~\nd e"},
		{"a line after a quoted heading is outside", "> # H\noutside\nnext", "> # H\noutside next"},
		{"a line after a quoted fence is outside", "> ```\n> a\nb\nc", "> ```\n> a\nb c"},
		{"a lazy line joins a nested quote", "> > a\nb", "> > a b"},
		{"an item that opens with an item that opens with a fence", "- - ~~~\n    a\n    b\n    ~~~\n\nc\nd", "- - ~~~\n    a\n    b\n    ~~~\n\nc d"},
		{"an item that opens with an item", "- - a\n    b", "- - a b"},
		{"an item that opens with pre", "- <pre>\n  a\n  b\n  </pre>\nc\nd", "- <pre>\n  a\n  b\n  </pre>\nc d"},
		{"an item that opens with a complete tag", "- <span>\n  a\n  b\n\nc\nd", "- <span>\n  a\n  b\n\nc d"},
		{"an item that opens with a thematic break", "- * * *\nb", "- * * *\nb"},
		{"a heading ends a table", "| a |\n|---|\n| 1 |\n## H\ntext\nmore", "| a |\n|---|\n| 1 |\n## H\ntext more"},
		{"a row without a pipe stays in the table", "| a |\n|---|\nb\nc", "| a |\n|---|\nb\nc"},
		{"tabs after nested markers count in columns", "-\t-\t~~~\n\t\ta\n\t\tb\n\t\t~~~\n\t\tc\n\t\td", "-\t-\t~~~\n\t\ta\n\t\tb\n\t\t~~~\n\t\tc d"},
		{"a block an item opens ends with the item", "- <pre>\n  a\n\n## H\nx\ny", "- <pre>\n  a\n\n## H\nx y"},
		{"a fence an item opens ends with the item", "- ```\n  a\n\nout\nmore", "- ```\n  a\n\nout more"},
		{"two definitions stay apart", "[a]: https://x\n[b]: y\n\nSee [a] and [b].", "[a]: https://x\n[b]: y\n\nSee [a] and [b]."},
		{"a paragraph that opens with a definition is kept as written", "[a]: https://x\nSee [a]\nmore\n\nx\ny", "[a]: https://x\nSee [a]\nmore\n\nx y"},
		{"a line that opens like a title and goes on", "[a]: https://x\n\"T\" is the label.\nSee [a].", "[a]: https://x\n\"T\" is the label.\nSee [a]."},
		{"a title on its own line", "[a]: https://x\n\"T\"\nSee [a].", "[a]: https://x\n\"T\"\nSee [a]."},
		{"a title over two lines", "[a]: https://x\n\"multi\nline\"\nSee [a].", "[a]: https://x\n\"multi\nline\"\nSee [a]."},
		{"a second title", "[a]: https://x \"first\"\n\"second\"\nSee [a].", "[a]: https://x \"first\"\n\"second\"\nSee [a]."},
		{"a definition wrapped before its destination", "[a]:\n  https://x\n  \"t\"\nnext", "[a]:\n  https://x\n  \"t\"\nnext"},
		{"definitions in an item", "- [a]: https://x\n  [b]: y\n\nSee [a] and [b].", "- [a]: https://x\n  [b]: y\n\nSee [a] and [b]."},
		{"backticks with a backtick after them are inline code", "```x```\n## H\nx\ny", "```x```\n## H\nx y"},
		{"a tilde fence may hold a backtick in its info", "~~~ a`b\nc\nd\n~~~", "~~~ a`b\nc\nd\n~~~"},
		{"a fence indented by a tab in an item", "- Intro\n\n\t~~~\n\ta\n\tb\n\t~~~", "- Intro\n\n\t~~~\n\ta\n\tb\n\t~~~"},
		{"a tab indents as four", "- a\n\tb", "- a b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := strings.Join(joinLines(strings.Split(c.in, "\n")), "\n")
			if got != c.want {
				t.Errorf("joinLines(%q) =\n%q\nwant\n%q", c.in, got, c.want)
			}
		})
	}
}

// TestEverySectionKeepsEveryWord joins every section of the real CHANGELOG.md
// and holds it to the one thing joining may change, the whitespace between
// words: the same words in the same order. Whether a section gets shorter is
// not asked, since one written a line an item has nothing to join; that the
// wrapped lines are joined is held line by line below and by the cases above.
func TestEverySectionKeepsEveryWord(t *testing.T) {
	t.Parallel()
	path := filepath.Join("..", "..", "CHANGELOG.md")
	changelog, err := readLines(path)
	if err != nil {
		t.Fatal(err)
	}
	all := versions(changelog)
	if len(all) < 20 {
		t.Fatalf("CHANGELOG.md has %d versions, want every one since 1.0.0", len(all))
	}
	for _, v := range all {
		sec, cutErr := section(path, changelog, v)
		if cutErr != nil {
			t.Fatal(cutErr)
		}
		joined := joinLines(sec.lines)
		before := strings.Fields(strings.Join(sec.lines, "\n"))
		after := strings.Fields(strings.Join(joined, "\n"))
		if !slices.Equal(before, after) {
			t.Errorf("%s: joining changed the words", v)
		}
		// An indented line of paragraph text right under another line that
		// is not an item of its own is a continuation that was not joined.
		j := walk(sec.lines)
		for i, line := range joined {
			if i > 0 && joined[i-1] != "" && strings.HasPrefix(line, " ") && j.meta[i].text &&
				!strings.HasPrefix(strings.TrimLeft(line, " "), "- ") {
				t.Errorf("%s: a continuation was left on a line of its own: %q", v, line)
			}
		}
	}
}

func TestHardBreak(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]bool{
		"a  ": true, "a ": false, "a\\": true, "a\\\\": false, "a\\\\\\": true, "a": false, "": false,
	} {
		if got := hardBreak(line); got != want {
			t.Errorf("hardBreak(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestIndentOf(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]int{"a": 0, "  a": 2, "\ta": 4, "  \ta": 4, "    ": 4, " \t \ta": 8} {
		if got := indentOf(line); got != want {
			t.Errorf("indentOf(%q) = %d, want %d", line, got, want)
		}
	}
}
