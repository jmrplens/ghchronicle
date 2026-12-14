package dashboards

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// retiredTitle is what became of a panel title a release changed.
type retiredTitle struct {
	now      string   // the title the panel has today
	constant string   // the Go constant that holds now, which a comment may name instead
	since    string   // the release that retired the old title
	en       []string // how the English prose worded the old title otherwise
	es       []string // how the Spanish pages translated the old title
}

// retiredTitles is every panel title a release renamed, by the old title. A
// rename that grepped for the old title found it in the prose of the panels
// pages and missed the rest: 2.9.0's left the old name in a screenshot's alt
// text in both languages, translated in the Spanish one, and in three Go
// comments that no longer said what the panel is called now, beside a fourth
// that 2.8.1's rename had left the same way. The captures test sends a
// rename here: a title its record lists that is no panel of the section any
// more is either retired or a mistake.
//
// en and es are every other wording the pages shipped for the old title, each
// found with git log -S in the release that retired it, lower case.
var retiredTitles = map[string]retiredTitle{
	"Workflow runs, ever": {
		now: lifetimeRunsHeld, constant: "lifetimeRunsHeld", since: "2.12.0",
		// The alt text's wording, cut where "workflow runs every fifteen
		// minutes", which three pages say, stops matching it.
		en: []string{"workflow runs ever as"},
		es: []string{"ejecuciones de workflow de siempre"},
	},
	"Minutes spent on failed runs": {
		now: ciWastedTitle, constant: "ciWastedTitle", since: "2.9.0",
		en: []string{"minutes spent on runs that failed"},
		es: []string{
			"minutos gastados en ejecuciones fallidas",
			"minutos gastados en ejecuciones que fallaron",
		},
	},
	"Workflows that never ran": {
		now: idleInRange, constant: "idleInRange", since: "2.8.1",
		es: []string{
			"workflows que nunca se ejecutaron",
			"workflows que nunca se habían ejecutado",
			"workflows declarados que nunca se han ejecutado",
		},
	},
}

// names is every wording of old a page in that language may use, lower case.
func (r retiredTitle) names(old string, spanish bool) []string {
	out := append([]string{strings.ToLower(old)}, r.en...)
	if spanish {
		out = append(out, r.es...)
	}
	return out
}

// imageAlt is a Markdown image's alt text, which may hold brackets one deep.
var imageAlt = regexp.MustCompile(`!\[((?:[^\[\]]|\[[^\[\]]*\])*)\]\(`)

// imageStart is where a Markdown image begins, whether or not imageAlt can
// read its alt.
var imageStart = regexp.MustCompile(`!\[`)

// spaces is any run of white space, which a paragraph's line breaks become.
var spaces = regexp.MustCompile(`\s+`)

// paragraphIssues says what is wrong with one paragraph of prose, comment or
// panel text: an old title named without what it is called now, which tells
// the reader of a page, or of the code, about a panel they cannot find. A
// paragraph that names both is the history of the rename and stays. Under
// es/ the Spanish translations of the old title count too.
func paragraphIssues(text string, spanish bool) []string {
	flat := strings.ToLower(spaces.ReplaceAllString(text, " "))
	var out []string
	for _, old := range sortedRetired() {
		r := retiredTitles[old]
		if strings.Contains(flat, strings.ToLower(r.now)) || strings.Contains(text, r.constant) {
			continue
		}
		for _, name := range r.names(old, spanish) {
			if strings.Contains(flat, name) {
				out = append(out, "names "+quote(name)+", "+quote(old)+" retired in "+r.since+", without "+quote(r.now))
			}
		}
	}
	return out
}

// altIssues holds an image's alt text stricter than a paragraph: an image
// shows the dashboard as it was when it was taken, so an alt naming a retired
// title describes a panel the dashboard no longer has, successor or not.
func altIssues(alt string, spanish bool) []string {
	flat := strings.ToLower(spaces.ReplaceAllString(alt, " "))
	var out []string
	for _, old := range sortedRetired() {
		r := retiredTitles[old]
		for _, name := range r.names(old, spanish) {
			if strings.Contains(flat, name) {
				out = append(out, "an image's alt names "+quote(name)+", retired in "+r.since+": the image shows a panel the dashboard no longer has")
			}
		}
	}
	return out
}

func sortedRetired() []string {
	out := make([]string, 0, len(retiredTitles))
	for old := range retiredTitles {
		out = append(out, old)
	}
	slices.Sort(out)
	return out
}

func quote(s string) string { return `"` + s + `"` }

// markdownParagraphs splits a page into its paragraphs, the lines up to a
// blank line, and takes every image's alt out into a list of its own. An
// image whose alt it cannot read is returned in unread, since left in its
// paragraph that alt would be held only to the paragraph's looser rule.
func markdownParagraphs(body string) (paragraphs, alts, unread []string) {
	for _, block := range regexp.MustCompile(`\n[ \t]*\n`).Split(body, -1) {
		for _, m := range imageAlt.FindAllStringSubmatch(block, -1) {
			alts = append(alts, m[1])
		}
		rest := imageAlt.ReplaceAllString(block, "](")
		if imageStart.MatchString(rest) {
			unread = append(unread, block)
		}
		paragraphs = append(paragraphs, rest)
	}
	return paragraphs, alts, unread
}

// goCommentParagraphs is every comment of a Go file, split into paragraphs:
// a comment group, the run of comment lines go/parser keeps together until
// code or a blank line, ends a paragraph at a line that is only `//`.
func goCommentParagraphs(path string, src any) ([]string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, group := range file.Comments {
		var current []string
		flush := func() {
			if len(current) > 0 {
				out = append(out, strings.Join(current, " "))
				current = nil
			}
		}
		for _, c := range group.List {
			for line := range strings.SplitSeq(c.Text, "\n") {
				line = strings.TrimSpace(line)
				line = strings.TrimPrefix(line, "//")
				line = strings.TrimPrefix(line, "/*")
				line = strings.TrimSuffix(line, "*/")
				if strings.TrimSpace(line) == "" {
					flush()
					continue
				}
				current = append(current, line)
			}
		}
		flush()
	}
	return out, nil
}

// TestNoRetiredPanelTitleOutsideItsHistory reads every place a panel is
// called by its name: the dashboards each store renders (titles, panel
// descriptions and text panels), the Go comments of internal/, cmd/ and test/,
// and the documentation's pages, English and Spanish, with the README. A
// paragraph that names a retired title has to name what it became as well,
// and an image's alt may not name one at all. CHANGELOG.md, the exported
// dashboards and plan/ are history and are not read; docs/ is generated from
// the English pages and held to them by make check-docs.
//
// The Spanish pages are known only through the phrases each entry gives, so
// a translation worded otherwise passes.
func TestNoRetiredPanelTitleOutsideItsHistory(t *testing.T) {
	t.Parallel()
	read := retiredInDashboards(t) + retiredInGoComments(t) + retiredInPages(t)
	if read < 1000 {
		t.Fatalf("read %d paragraphs, which is too few to have read the repository", read)
	}
}

// reportRetired fails the test once per issue found at where.
func reportRetired(t *testing.T, where string, issues []string) {
	t.Helper()
	for _, issue := range issues {
		t.Errorf("%s %s", where, issue)
	}
}

// panelText is the prose a rendered panel carries: its description, and a
// text panel's content.
func panelText(t *testing.T, p map[string]any) []string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var generic struct {
		Description string `json:"description"`
		Options     struct {
			Content string `json:"content"`
		} `json:"options"`
	}
	if err = json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	return []string{generic.Description, generic.Options.Content}
}

// retiredInDashboards holds every store's dashboard, rendered both ways the
// binary renders it: bound to its metrics store alone, as the exported files
// are, and beside a log store, where a text panel gives way to a Loki panel
// with a description of its own. No panel keeps a retired title, every
// successor is a panel, and no panel's own text names a retired title alone.
// It returns the paragraphs it read.
func retiredInDashboards(t *testing.T) int {
	t.Helper()
	read, logPanels := 0, 0
	for _, store := range Names() {
		for _, logs := range []any{nil, "logs"} {
			r, l := retiredInDashboard(t, store, Render(store, "ds", logs))
			read += r
			logPanels += l
		}
	}
	if logPanels == 0 {
		t.Error("no dashboard rendered beside a log store drew a logs panel, so their descriptions went unread")
	}
	return read
}

// retiredInDashboard holds one rendered dashboard of one store. It returns
// the paragraphs it read and the logs panels it drew.
func retiredInDashboard(t *testing.T, store string, rendered []map[string]any) (read, logPanels int) {
	t.Helper()
	titles := map[string]bool{}
	for _, p := range renderedPanelsOf(t, rendered) {
		title, _ := p["title"].(string)
		titles[title] = true
		if p["type"] == "logs" {
			logPanels++
		}
		for _, text := range panelText(t, p) {
			read += reportRetiredMarkdown(t, store+": the panel "+quote(title), text, false)
		}
	}
	for old, r := range retiredTitles {
		if titles[old] {
			t.Errorf("%s: a panel is still titled %q, retired in %s", store, old, r.since)
		}
		if !titles[r.now] {
			t.Errorf("%s: no panel is titled %q, which %q became; if it was renamed again, retire that title too", store, r.now, old)
		}
	}
	return read, logPanels
}

// reportRetiredMarkdown holds one text, a page or a panel's, to the rules
// above, paragraph by paragraph and alt by alt, and fails on an image whose
// alt it could not read. It returns the paragraphs and alts it read.
func reportRetiredMarkdown(t *testing.T, where, text string, spanish bool) int {
	t.Helper()
	paragraphs, alts, unread := markdownParagraphs(text)
	for _, para := range paragraphs {
		reportRetired(t, where, paragraphIssues(para, spanish))
	}
	for _, alt := range alts {
		reportRetired(t, where, altIssues(alt, spanish))
	}
	for _, block := range unread {
		t.Errorf("%s has an image whose alt this check cannot read, so a retired title in it would pass: %.120q", where, block)
	}
	return len(paragraphs) + len(alts)
}

// retiredInGoComments holds every comment under internal/, cmd/ and test/.
func retiredInGoComments(t *testing.T) int {
	t.Helper()
	read := 0
	for _, root := range []string{"../../internal", "../../cmd", "../../test"} {
		walked := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			paragraphs, perr := goCommentParagraphs(path, nil)
			if perr != nil {
				return perr
			}
			for _, para := range paragraphs {
				read++
				reportRetired(t, path+": a comment", paragraphIssues(para, false))
			}
			return nil
		})
		if walked != nil {
			t.Fatal(walked)
		}
	}
	return read
}

// retiredInPages holds the README and every page of the site, English and
// Spanish, their paragraphs and their images' alt texts.
func retiredInPages(t *testing.T) int {
	t.Helper()
	pages := []string{"../../README.md"}
	walked := filepath.WalkDir("../../site/src/content/docs", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(path, ".md") || strings.HasSuffix(path, ".mdx")) {
			pages = append(pages, path)
		}
		return err
	})
	if walked != nil {
		t.Fatal(walked)
	}
	read := 0
	for _, path := range pages {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		spanish := strings.Contains(filepath.ToSlash(path), "/docs/es/")
		read += reportRetiredMarkdown(t, path+":", string(body), spanish)
	}
	return read
}

// TestTheRetiredTitleCheckReadsWhatItMeans runs the checks above on the texts
// that made them: the alt texts 2.9.0 shipped, which name the retired title
// in each language, and the sentence that tells the rename, which names both.
func TestTheRetiredTitleCheckReadsWhatItMeans(t *testing.T) {
	t.Parallel()
	const english29 = "The Continuous integration section: a tile group reading 1.51 thousand runs, a 90.2 percent success rate, 84 undecided runs, 15.2 minutes per run, 34 seconds of queue wait, 141 mebibytes of artifacts and 3.08 gibibytes of cache, runs per day by outcome, run duration and queue wait over time, artifact storage over time with a line per repository, and the workflows, slowest jobs, slowest steps, minutes spent on failed runs, repeatedly failing workflows, failing steps and artifact tables"
	const spanish29 = "La sección Continuous integration: un grupo de tarjetas con 1,51 mil ejecuciones, un 90,2 por ciento de éxito, 84 ejecuciones sin resolver, 15,2 minutos por ejecución, 34 segundos de espera en cola, 141 mebibytes de artefactos y 3,08 gibibytes de caché; ejecuciones por día según su resultado; duración y espera en cola en el tiempo; almacenamiento de artefactos en el tiempo con una línea por repositorio; y las tablas de workflows, jobs más lentos, pasos más lentos, minutos gastados en ejecuciones fallidas, workflows que fallan una y otra vez, pasos que fallan y artefactos"
	if len(altIssues(english29, false)) == 0 {
		t.Error("the English alt of 2.9.0 passes")
	}
	if len(altIssues(spanish29, true)) == 0 {
		t.Error("the Spanish alt of 2.9.0 passes")
	}
	if len(paragraphIssues(spanish29, true)) == 0 {
		t.Error("a Spanish paragraph naming the old title in Spanish, and not the new one, passes")
	}
	if issues := paragraphIssues("\"Time on unsuccessful runs\" was \"Minutes spent on failed runs\" until 2.9.0,\nand it counts a canceled run as wasted.", false); len(issues) != 0 {
		t.Errorf("the sentence that tells the rename fails: %v", issues)
	}
	if issues := paragraphIssues("The table, idleInRange since 2.8.1, was called \"Workflows that never ran\".", false); len(issues) != 0 {
		t.Errorf("a comment naming the constant fails: %v", issues)
	}

	// Spanish and English wordings the pages shipped before each rename,
	// none of which is the old title word for word.
	for _, shipped := range []struct {
		text    string
		spanish bool
	}{
		{"  repositorios archivados, todos los workflows que nunca se habían ejecutado\n  estaban en uno archivado", true},
		{"en vez del job, los workflows declarados que nunca se han ejecutado, los", true},
		{"pasos más lentos, los pasos que fallan, los workflows que nunca se ejecutaron,", true},
		{"más lentos, y luego los seis que dicen qué hacer al respecto: minutos gastados\nen ejecuciones que fallaron, los workflows que fallan siempre", true},
		{"six that say what to do about it: minutes spent on runs that failed, the", false},
		{"the single archived repository and workflow runs ever as a bar per repository", false},
		{"el único repositorio archivado y las ejecuciones de workflow de siempre como una barra por repositorio", true},
	} {
		if len(paragraphIssues(shipped.text, shipped.spanish)) == 0 {
			t.Errorf("a sentence a page shipped before the rename passes: %q", shipped.text)
		}
	}

	bracketed := "![The [CI] section with minutes spent on failed runs](x.png)"
	if _, alts, _ := markdownParagraphs(bracketed); len(alts) != 1 || len(altIssues(alts[0], false)) == 0 {
		t.Errorf("an alt holding brackets is not read as an alt: %q", alts)
	}
	if _, _, unread := markdownParagraphs("![an alt [with [nested] brackets] and the new Time on unsuccessful runs](x.png)"); len(unread) != 1 {
		t.Errorf("an image whose alt cannot be read is not reported: %q", unread)
	}

	page := "The panel was \"Minutes spent on failed runs\".\n\nIt is \"Time on unsuccessful runs\" now.\n"
	paragraphs, _, _ := markdownParagraphs(page)
	if len(paragraphs) != 2 || len(paragraphIssues(paragraphs[0], false)) == 0 {
		t.Errorf("a blank line does not end a page's paragraph: %q", paragraphs)
	}

	src := "package p\n\n// Minutes spent on failed runs was the title.\n//\n// Time on unsuccessful runs is the title.\nvar x = 1\n"
	comments, err := goCommentParagraphs("p.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 2 {
		t.Fatalf("a comment split by a bare // is %d paragraphs, want 2: %q", len(comments), comments)
	}
	if len(paragraphIssues(comments[0], false)) == 0 {
		t.Error("the paragraph before the bare // borrowed the new title from the one after it")
	}
}
