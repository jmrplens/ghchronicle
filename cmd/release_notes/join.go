package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// CHANGELOG.md is wrapped at about eighty columns so that it reads in a
// terminal and diffs a sentence at a time, and GitHub renders every newline of
// a release body as a line break of its own. So the body is the same Markdown
// with each paragraph and each list item put back on one line, and everything
// whose newlines mean something (a code block, a table, a block of HTML, a
// heading, a hard break) left exactly as it was. The rules below are
// CommonMark's for where a paragraph ends, since a joined line that GitHub
// reads as a different block would change the page, not only its wrapping.

var (
	// fenceOpen is a code fence: three or more backticks or tildes, after
	// spaces that fenceAt measures. A backtick fence is one only when its
	// info string holds no backtick, which fenceAt checks too.
	fenceOpen = regexp.MustCompile("^( *)(`{3,}|~{3,})")
	// heading is an ATX heading, which is one line by definition.
	heading = regexp.MustCompile(`^#{1,6}(?:[ \t]|$)`)
	// thematic is a thematic break, or under a paragraph a setext underline
	// made of dashes.
	thematic = regexp.MustCompile(`^(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	// setext is a setext underline, which is one only under a paragraph,
	// where a single dash is one too and not an empty list item.
	setext = regexp.MustCompile(`^(?:=+|-+)[ \t]*$`)
	// listItem is a bullet or an ordered marker and what follows it.
	listItem = regexp.MustCompile(`^( *)([-*+]|\d{1,9}[.)])([ \t]+|$)(.*)$`)
	// delimiterRow is the second line of a table, the one that makes the
	// line above it a header.
	delimiterRow = regexp.MustCompile(`^ *\|? *:?-+:? *(?:\| *:?-+:? *)*\|? *$`)
	// htmlRaw opens a block of HTML that runs to its closing tag, blank
	// lines included.
	htmlRaw = regexp.MustCompile(`(?i)^<(pre|script|style|textarea)(?:[ \t>]|$)`)
	// htmlBlock opens a block of HTML that a blank line ends: one of the
	// block-level tags CommonMark lists. Inline HTML is text.
	htmlBlock = regexp.MustCompile(`(?i)^</?(?:address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|div|dl|dt|fieldset|figcaption|figure|footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|link|main|menu|menuitem|nav|noframes|ol|optgroup|option|p|param|search|section|summary|table|tbody|td|tfoot|th|thead|title|tr|track|ul)(?:[ \t>]|/>|$)`)
	// refDef opens a link reference definition, once itemMarks, the list
	// markers in front of it on the line, are set aside. A paragraph that
	// opens with one is kept as it was written: whether its next line is a
	// title, the next definition or text after it decides what the page
	// renders, and the source's own lines render as written.
	refDef    = regexp.MustCompile(`^ {0,3}\[(?:[^\]\\]|\\.)+\]:`)
	itemMarks = regexp.MustCompile(`^(?:[ \t]{0,3}(?:[-*+]|\d{1,9}[.)])[ \t]+)*`)
	// htmlTag is a line that is one complete tag of any other name and
	// nothing else. It opens a block of HTML too, but one that cannot
	// interrupt a paragraph, so the same tag under paragraph text is text.
	htmlTag = regexp.MustCompile(`^(?:<[A-Za-z][A-Za-z0-9-]*(?:[ \t]+[A-Za-z_:][A-Za-z0-9_.:-]*(?:[ \t]*=[ \t]*(?:[^ \t"'=<>` + "`" + `]+|'[^']*'|"[^"]*"))?)*[ \t]*/?>|</[A-Za-z][A-Za-z0-9-]*[ \t]*>)[ \t]*$`)
)

// fence is an open code fence: the character, how many of it opened it, and
// how far a closing fence may be indented, three columns past the block it is
// in, since a fence indented further is a line of the code.
type fence struct {
	char   byte
	count  int
	indent int
}

// columnsAfter is the column text that starts at column from ends at, a tab
// to the next stop of four as CommonMark counts it.
func columnsAfter(text string, from int) int {
	col := from
	for _, r := range text {
		if r == '\t' {
			col += 4 - col%4
		} else {
			col++
		}
	}
	return col
}

// meta is what the joiner knows of a line it put out, which the checks of a
// release body read instead of parsing the text again their own way.
type meta struct {
	// code says the line belongs to a code block, its fences included.
	code bool
	// heading says the line is an ATX heading.
	heading bool
	// text says the line is paragraph text, an item's included, and cont
	// that it goes on the paragraph of the line before, kept apart from it
	// after a hard break or in a paragraph that opens with a definition.
	text, cont bool
	// from says where in the line each source line joined into it starts,
	// and which source line that was, in order.
	from []mark
}

// mark is where a source line starts in a line put out.
type mark struct{ at, line int }

// lineAt is the source line the text at offset at came from.
func (m meta) lineAt(at int) int {
	line := m.from[0].line
	for _, f := range m.from {
		if f.at <= at {
			line = f.line
		}
	}
	return line
}

// joiner walks the lines once, keeping what CommonMark needs to know about
// the block it is in.
type joiner struct {
	out  []string
	meta []meta
	// at is the index of the source line being taken.
	at int
	// open says the last line out is paragraph text that the next line, if
	// it starts no block of its own, continues.
	open bool
	// para says the last line out is paragraph text, open or ended by a hard
	// break: the one block an indented code block cannot follow directly.
	para bool
	// verbatim is a table or a block of HTML, copied line for line until a
	// blank line ends it, or the line holding until when that is set. A
	// table also ends where another block starts.
	verbatim bool
	table    bool
	until    string
	// fenced is the code fence the lines are inside, if any.
	fenced *fence
	// held is the content indentation of the list item that holds the fence
	// or the verbatim block, zero at the margin: a line indented less ends
	// the item, and the block with it.
	held int
	// def says the paragraph out opened with a link reference definition,
	// so none of its lines is joined.
	def bool
	// code is the indentation an indented code block holds its lines to,
	// zero outside one.
	code int
	// items is the content indentation of every list item the lines are
	// nested in, outermost first.
	items []int
}

// joinLines returns the lines with each paragraph and list item on one line.
func joinLines(lines []string) []string {
	return walk(lines).out
}

// walk joins the lines and hands back the joiner as the last line left it.
func walk(lines []string) *joiner {
	j := &joiner{}
	for i := 0; i < len(lines); {
		i += j.line(lines, i)
	}
	return j
}

// emit puts a line out. open says the next line may be joined onto it, which
// only paragraph text allows.
func (j *joiner) emit(line string, open bool) {
	j.out = append(j.out, line)
	j.meta = append(j.meta, meta{from: []mark{{0, j.at}}})
	j.open = open
	j.para = open
	j.def = false
}

// emitCode puts out a line of a code block.
func (j *joiner) emitCode(line string) {
	j.emit(line, false)
	j.meta[len(j.meta)-1].code = true
}

// text puts out a line of paragraph text, which a hard break leaves closed
// to joining and still a paragraph.
func (j *joiner) text(line string) {
	j.emit(line, !hardBreak(line))
	j.para = true
	j.meta[len(j.meta)-1].text = true
	j.def = refDef.MatchString(line[len(itemMarks.FindString(line)):])
}

// line takes the line at i and says how many lines it took: one, or every
// line of a block quote, which is joined as a whole.
func (j *joiner) line(lines []string, i int) int {
	line := lines[i]
	j.at = i
	if j.take(line, strings.TrimSpace(line) == "") {
		return 1
	}
	return j.block(lines, i)
}

// take copies a line inside a block that is kept as it is, and a blank line,
// which ends a table or a block of HTML, and says whether it did. Anything
// else it leaves to block, having closed an indented code block the line is
// not part of.
func (j *joiner) take(line string, blank bool) bool {
	if !blank && (j.fenced != nil || j.verbatim) && indentOf(line) < j.held {
		j.fenced, j.verbatim, j.table, j.until = nil, false, false, ""
	}
	if j.table && !blank && startsBlock(strings.TrimLeft(line, " \t")) {
		j.verbatim, j.table = false, false
	}
	switch {
	case j.fenced != nil:
		j.emitCode(line)
		if closesFence(line, *j.fenced) {
			j.fenced = nil
		}
	case j.code > 0 && (blank || indentOf(line) >= j.code):
		j.emitCode(line)
	case j.code > 0:
		j.code = 0
		return j.take(line, blank)
	case j.verbatim && j.until != "":
		j.emit(line, false)
		j.verbatim = !strings.Contains(strings.ToLower(line), j.until)
	case blank:
		j.emit("", false)
		j.verbatim, j.table = false, false
	case j.verbatim:
		j.emit(line, false)
	default:
		return false
	}
	return true
}

// block takes a line that starts a block or continues a paragraph.
func (j *joiner) block(lines []string, i int) int {
	line := lines[i]
	if j.indentedCode(line) {
		return 1
	}
	if n := j.leaf(lines, i); n > 0 {
		return n
	}
	if m := listItem.FindStringSubmatch(line); m != nil && j.startsItem(m) {
		j.item(line, m)
		return 1
	}
	if j.def {
		j.text(line)
		j.def = true
		j.meta[len(j.meta)-1].cont = true
		return 1
	}
	if j.open {
		last := len(j.out) - 1
		joined := strings.TrimRight(j.out[last], " \t") + " "
		j.meta[last].from = append(j.meta[last].from, mark{len(joined), i})
		j.out[last] = joined + strings.TrimLeft(line, " \t")
		j.open = !hardBreak(line)
		return 1
	}
	cont := j.para
	j.text(line)
	j.meta[len(j.meta)-1].cont = cont
	return 1
}

// indentedCode takes a line that opens an indented code block, and says
// whether it did. A line that does not continue a paragraph belongs to the
// list items it is indented into and to no deeper one, and four columns past
// the innermost of them it is code, after any block but a paragraph.
func (j *joiner) indentedCode(line string) bool {
	if j.para {
		return false
	}
	indent := indentOf(line)
	for len(j.items) > 0 && indent < j.items[len(j.items)-1] {
		j.items = j.items[:len(j.items)-1]
	}
	if indent < j.container(indent)+4 {
		return false
	}
	j.code = j.container(indent) + 4
	j.emitCode(line)
	return true
}

// container is the content indentation of the innermost list item a line
// indented this far belongs to, zero outside every item.
func (j *joiner) container(indent int) int {
	for _, width := range slices.Backward(j.items) {
		if width <= indent {
			return width
		}
	}
	return 0
}

// leaf takes a line that opens a block no paragraph continues into, and says
// how many lines it took, none when the line opens no such block.
func (j *joiner) leaf(lines []string, i int) int {
	line := lines[i]
	trimmed := strings.TrimLeft(line, " \t")
	next := ""
	if i+1 < len(lines) {
		next = lines[i+1]
	}
	switch {
	case strings.HasPrefix(trimmed, ">"):
		return j.quote(lines, i)
	case fenceAt(trimmed) != nil && indentOf(line)-j.container(indentOf(line)) <= 3:
		f := fenceAt(trimmed)
		j.held = j.container(indentOf(line))
		j.fenced = &fence{char: f[2][0], count: len(f[2]), indent: j.held + 3}
		j.emitCode(line)
		return 1
	case heading.MatchString(trimmed):
		j.emit(line, false)
		j.meta[len(j.meta)-1].heading = true
		return 1
	case j.open && setext.MatchString(trimmed),
		thematic.MatchString(trimmed):
	case htmlEnd(trimmed) != "":
		// Before the tags a blank line ends, as CommonMark orders them: a
		// line holding only <pre> is a complete tag too.
		j.until = htmlEnd(trimmed)
		j.verbatim = !strings.Contains(strings.ToLower(trimmed[1:]), j.until)
		j.held = j.container(indentOf(line))
	case htmlBlock.MatchString(trimmed),
		!j.para && htmlTag.MatchString(trimmed):
		j.verbatim, j.until, j.held = true, "", j.container(indentOf(line))
	case strings.Contains(line, "|") && strings.Contains(next, "-") && delimiterRow.MatchString(next):
		j.verbatim, j.table, j.until, j.held = true, true, "", j.container(indentOf(line))
	default:
		return 0
	}
	j.emit(line, false)
	return 1
}

// item takes a line that starts a list item.
func (j *joiner) item(line string, m []string) {
	markerEnd := len(m[1]) + len(m[2])
	gap := columnsAfter(m[3], markerEnd) - markerEnd
	width := markerEnd + gap
	if gap > 4 || m[4] == "" {
		// Past four columns the content is indented code inside the item,
		// and the item's own indentation is one column.
		width = markerEnd + 1
	}
	for len(j.items) > 0 && j.items[len(j.items)-1] > len(m[1]) {
		j.items = j.items[:len(j.items)-1]
	}
	j.items = append(j.items, width)
	content := m[4]
	if content != "" && gap <= 4 && !thematic.MatchString(content) {
		// "- - x" is an item that opens with an item of its own, whose
		// content is what the line opens.
		if inner := listItem.FindStringSubmatch(strings.Repeat(" ", width) + content); inner != nil {
			j.item(line, inner)
			return
		}
	}
	switch {
	case gap > 4 && content != "":
		// An item that opens with code keeps the code's lines as they are,
		// and so does one that opens with a fence, up to the fence's end,
		// or with a block of HTML, up to the blank line or tag that ends it.
		j.emitCode(line)
		j.code = width + 4
	case fenceAt(content) != nil:
		f := fenceAt(content)
		j.emitCode(line)
		j.fenced = &fence{char: f[2][0], count: len(f[2]), indent: width + 3}
		j.held = width
	case htmlEnd(content) != "":
		j.emit(line, false)
		j.until = htmlEnd(content)
		j.verbatim = !strings.Contains(strings.ToLower(content[1:]), j.until)
		j.held = width
	case htmlBlock.MatchString(content), htmlTag.MatchString(content):
		j.emit(line, false)
		j.verbatim, j.until, j.held = true, "", width
	case content == "" || opensBlock(content):
		// An item that opens with a heading or another block has no
		// paragraph for the next line to continue.
		j.emit(line, false)
	default:
		j.text(line)
	}
}

// quote takes a block quote whole: its lines without their marker are joined
// as a document of their own and given the marker back, so a quote keeps its
// paragraphs, lists and code as the rest of the body does. A line without the
// marker that continues the quote's paragraph, a lazy continuation, is part
// of it; after a heading, a fence or anything else it is outside.
func (j *joiner) quote(lines []string, i int) int {
	prefix := lines[i][:indentPrefix(lines[i])] + ">"
	var inner []string
	n := 0
	for k := i; k < len(lines); k++ {
		line := lines[k]
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case strings.HasPrefix(trimmed, ">"):
			inner = append(inner, strings.TrimPrefix(trimmed[1:], " "))
		case trimmed != "" && n > 0 && !opensBlock(trimmed) && walk(inner).para:
			inner = append(inner, trimmed)
		default:
			return j.quoted(prefix, inner, i)
		}
		n++
	}
	return j.quoted(prefix, inner, i)
}

// quoted puts the joined lines of a quote out under its marker, and says how
// many lines the quote took. first is the index of the quote's first line.
func (j *joiner) quoted(prefix string, inner []string, first int) int {
	in := walk(inner)
	for k, out := range in.out {
		marker := prefix + " "
		if out == "" {
			marker = prefix
		}
		m := in.meta[k]
		from := make([]mark, len(m.from))
		for n, f := range m.from {
			from[n] = mark{f.at + len(marker), f.line + first}
		}
		j.out = append(j.out, marker+out)
		j.meta = append(j.meta, meta{code: m.code, heading: m.heading, text: m.text, cont: m.cont, from: from})
	}
	// A quote that ends in paragraph text, its own or a nested quote's,
	// still takes a lazy line, so the quote around it does too.
	j.open, j.para = false, in.para
	return len(inner)
}

// startsItem says whether a line with a list marker starts an item. Inside
// the paragraph it would interrupt, it does only if the item has content, and
// an ordered one only if it counts from 1: CommonMark's rule, so that "2026.
// That year" wrapped onto a line of its own stays in its sentence. A marker
// left of the item the paragraph is in starts a sibling, which no rule holds.
func (j *joiner) startsItem(m []string) bool {
	if !j.open || len(j.items) > 0 && len(m[1]) < j.items[len(j.items)-1] {
		return true
	}
	if m[4] == "" {
		return false
	}
	marker := m[2]
	if c := marker[len(marker)-1]; c == '.' || c == ')' {
		n, err := strconv.Atoi(marker[:len(marker)-1])
		return err == nil && n == 1
	}
	return true
}

// htmlEnd is what ends a block of HTML that the line opens and a blank line
// does not end: a comment, a processing instruction, a declaration, CDATA, or
// a tag whose content is raw. It is empty for a line that opens none.
func htmlEnd(s string) string {
	switch {
	case strings.HasPrefix(s, "<!--"):
		return "-->"
	case strings.HasPrefix(s, "<?"):
		return "?>"
	case strings.HasPrefix(s, "<![CDATA["):
		return "]]>"
	case len(s) > 2 && strings.HasPrefix(s, "<!") && unicode.IsLetter(rune(s[2])):
		return ">"
	}
	if m := htmlRaw.FindStringSubmatch(s); m != nil {
		return "</" + strings.ToLower(m[1]) + ">"
	}
	return ""
}

// opensBlock says whether text at the left margin starts a block that a
// paragraph cannot continue into, a table row included.
func opensBlock(s string) bool {
	return startsBlock(s) || strings.HasPrefix(s, "|")
}

// startsBlock says whether text at the left margin starts a block other than
// a table row, which is what ends a table without a blank line.
func startsBlock(s string) bool {
	return fenceAt(s) != nil || heading.MatchString(s) || thematic.MatchString(s) ||
		htmlBlock.MatchString(s) || htmlEnd(s) != "" || strings.HasPrefix(s, ">") || listItem.MatchString(s)
}

// fenceAt is the opening fence text at the left margin starts with, nil when
// it starts none: a backtick fence whose info string holds a backtick is
// inline code, as "```x```" is.
func fenceAt(s string) []string {
	m := fenceOpen.FindStringSubmatch(s)
	if len(m) < 3 {
		return nil
	}
	if m[2][0] == '`' && strings.Contains(s[len(m[0]):], "`") {
		return nil
	}
	return m
}

// closesFence says whether a line closes the fence: indented no further than
// the fence allows, the same character, at least as many of it, and nothing
// after them but spaces.
func closesFence(line string, f fence) bool {
	if indentOf(line) > f.indent {
		return false
	}
	s := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(s) && s[n] == f.char {
		n++
	}
	return n >= f.count && strings.TrimSpace(s[n:]) == ""
}

// hardBreak says whether a line ends in one of Markdown's two hard breaks:
// two spaces, or a backslash that is not itself escaped.
func hardBreak(line string) bool {
	if strings.HasSuffix(line, "  ") {
		return true
	}
	n := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// indentPrefix is the length of a line's leading spaces and tabs.
func indentPrefix(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

// indentOf counts a line's indentation in columns, a tab to the next stop
// of four as CommonMark counts it.
func indentOf(line string) int {
	col := 0
	for _, r := range line {
		switch r {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return col
		}
	}
	return col
}
