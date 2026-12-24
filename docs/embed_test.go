package docs_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/docs"
)

// TestEmbeddedDocsCoverEverySection covers the embedded tree: every docs
// section is present in the documented order, and every page carries a title,
// a description and a body with its frontmatter stripped.
func TestEmbeddedDocsCoverEverySection(t *testing.T) {
	pages := docs.List()
	if len(pages) < 30 {
		t.Fatalf("List returned %d pages, want the full documentation tree", len(pages))
	}

	var sections []string
	seen := map[string]bool{}
	for _, page := range pages {
		if !seen[page.Section] {
			seen[page.Section] = true
			sections = append(sections, page.Section)
		}
		if page.Path == "" || page.Slug == "" {
			t.Errorf("page %+v has an empty path or slug", page)
		}
		if page.Title == "" {
			t.Errorf("page %s has an empty title", page.Path)
		}
		if page.Description == "" {
			t.Errorf("page %s has an empty description", page.Path)
		}
		if strings.TrimSpace(page.Body) == "" {
			t.Errorf("page %s has an empty body", page.Path)
		}
		if strings.HasPrefix(strings.TrimSpace(page.Body), "---") {
			t.Errorf("page %s keeps its frontmatter in the body", page.Path)
		}
	}
	wantSections := []string{
		"getting-started",
		"configuration",
		"capabilities",
		"operations",
		"extending",
		"reference",
	}
	if !slices.Equal(sections, wantSections) {
		t.Errorf("sections are %v, want %v", sections, wantSections)
	}

	for _, path := range []string{
		"getting-started/quickstart",
		"configuration/profiles-and-prompts",
		"capabilities/compaction",
		"operations/permissions-and-safety",
		"extending/architecture",
		"reference/settings",
		"reference/cli",
	} {
		found := false
		for _, page := range pages {
			if page.Path == path {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("List does not hold %s", path)
		}
	}

	again := docs.List()
	if !slices.Equal(pages, again) {
		t.Error("List is not deterministic")
	}
}

// TestLookupResolvesPathsSlugsAndAliases covers the topic resolution order:
// an exact path, an exact slug, and a unique short alias.
func TestLookupResolvesPathsSlugsAndAliases(t *testing.T) {
	cases := []struct {
		topic string
		want  string
	}{
		{"configuration/profiles-and-prompts", "configuration/profiles-and-prompts"},
		{"/configuration/profiles-and-prompts.md", "configuration/profiles-and-prompts"},
		{"Configuration/Profiles-And-Prompts", "configuration/profiles-and-prompts"},
		{"profiles-and-prompts", "configuration/profiles-and-prompts"},
		{"settings", "reference/settings"},
		{"cli", "reference/cli"},
		{"profiles", "configuration/profiles-and-prompts"},
		{"permissions", "operations/permissions-and-safety"},
		{"models", "configuration/models-and-catalog"},
		{"feeds", "capabilities/feeds-and-daemon"},
		{"mcp", "capabilities/mcp-servers"},
		{"lsp", "capabilities/lsp-servers"},
		{"hooks", "capabilities/decision-hooks"},
		{"sessions", "operations/sessions-and-durability"},
		{"auth", "configuration/providers-and-auth"},
		{"providers", "configuration/providers-and-auth"},
		{"reasoning", "configuration/reasoning-and-sampling"},
		{"discovery", "configuration/settings-discovery"},
	}
	for _, tc := range cases {
		t.Run(tc.topic, func(t *testing.T) {
			page, err := docs.Lookup(tc.topic)
			if err != nil {
				t.Fatalf("Lookup(%q): %v", tc.topic, err)
			}
			if page.Path != tc.want {
				t.Errorf("Lookup(%q) resolved %s, want %s", tc.topic, page.Path, tc.want)
			}
			if page.Title == "" || page.Description == "" || strings.TrimSpace(page.Body) == "" {
				t.Errorf("Lookup(%q) returned an incomplete page: %+v", tc.topic, page)
			}
			if strings.HasPrefix(strings.TrimSpace(page.Body), "---") {
				t.Errorf("Lookup(%q) kept the frontmatter in the body", tc.topic)
			}
			if page.Section != strings.Split(tc.want, "/")[0] {
				t.Errorf("Lookup(%q) section is %q, want the path's section", tc.topic, page.Section)
			}
			if page.Slug != strings.Split(tc.want, "/")[1] {
				t.Errorf("Lookup(%q) slug is %q, want the path's slug", tc.topic, page.Slug)
			}
		})
	}
}

// TestLookupAmbiguousTopicListsPaths covers the ambiguous short alias: the
// error names every matching path.
func TestLookupAmbiguousTopicListsPaths(t *testing.T) {
	_, err := docs.Lookup("custom")
	if err == nil {
		t.Fatal("Lookup(custom) returned no error, want an ambiguity error")
	}
	var ambiguous *docs.AmbiguousError
	if !errors.As(err, &ambiguous) {
		t.Fatalf("Lookup(custom) returned %T, want *docs.AmbiguousError", err)
	}
	want := []string{"extending/custom-binary", "extending/custom-tools-and-prompts"}
	if !slices.Equal(ambiguous.Matches, want) {
		t.Errorf("ambiguous matches are %v, want %v", ambiguous.Matches, want)
	}
	for _, path := range want {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error %q does not list %s", err, path)
		}
	}
}

// TestLookupUnknownTopicSuggestsDocs covers the not-found error: it names the
// topic and points at `poo docs`.
func TestLookupUnknownTopicSuggestsDocs(t *testing.T) {
	_, err := docs.Lookup("no-such-topic")
	if err == nil {
		t.Fatal("Lookup returned no error for a bogus topic")
	}
	if !errors.Is(err, docs.ErrNotFound) {
		t.Errorf("error %v does not wrap ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "poo docs") {
		t.Errorf("error %q does not suggest poo docs", err)
	}
}

// TestSearchRanksTitleHitsAndReturnsSnippets covers the ranking: a title or
// slug hit comes first, and body hits carry their snippet and nearest heading.
func TestSearchRanksTitleHitsAndReturnsSnippets(t *testing.T) {
	matches := docs.Search("compaction")
	if len(matches) == 0 {
		t.Fatal("Search(compaction) returned no matches")
	}
	first := matches[0]
	if first.Path != "capabilities/compaction" {
		t.Errorf("first match is %s, want capabilities/compaction", first.Path)
	}
	if first.Line != 0 {
		t.Errorf("first match line is %d, want the metadata hit (0)", first.Line)
	}
	if first.Snippet == "" {
		t.Error("first match has no snippet")
	}
	if first.Title != "Context Compaction" {
		t.Errorf("first match title is %q, want Context Compaction", first.Title)
	}

	upper := docs.Search("COMPACTION")
	if len(upper) == 0 || upper[0].Path != "capabilities/compaction" {
		t.Errorf("case-insensitive Search returned %v, want the compaction page first", upper)
	}

	bodyHit := false
	for _, match := range matches {
		if match.Path == "capabilities/compaction" && match.Line > 0 {
			bodyHit = true
			if match.Snippet == "" {
				t.Error("a body match has an empty snippet")
			}
			if match.Heading == "" {
				t.Error("a body match in the compaction page has no heading context")
			}
			if !strings.Contains(strings.ToLower(match.Snippet), "compaction") &&
				!strings.Contains(strings.ToLower(match.Heading), "compaction") {
				t.Errorf("body match snippet %q and heading %q do not hold the query", match.Snippet, match.Heading)
			}
			break
		}
	}
	if !bodyHit {
		t.Error("Search(compaction) returned no body hit for the compaction page")
	}

	headingMatches := docs.Search("Transparent history")
	if len(headingMatches) == 0 {
		t.Fatal("Search(Transparent history) returned no matches")
	}
	foundHeading := false
	for _, match := range headingMatches {
		if match.Path == "capabilities/compaction" && match.Heading == "Transparent history" {
			foundHeading = true
			break
		}
	}
	if !foundHeading {
		t.Errorf("Search(Transparent history) returned %+v, want the heading with context", headingMatches)
	}
}

// TestSearchNoMatchReturnsNothing covers a query no page holds.
func TestSearchNoMatchReturnsNothing(t *testing.T) {
	if matches := docs.Search("xyzzy-no-such-term"); len(matches) != 0 {
		t.Errorf("Search returned %d matches for a missing term, want none", len(matches))
	}
}

// TestEmbeddedCatalogMatchesDiskAndSectionTitles ensures catalog.json stays in
// sync with the markdown files on disk and preserves the docs site's section
// titles.
func TestEmbeddedCatalogMatchesDiskAndSectionTitles(t *testing.T) {
	wantTitles := map[string]string{
		"getting-started": "Getting Started",
		"configuration":   "Configuration & Models",
		"capabilities":    "Capabilities",
		"operations":      "Safety & Operations",
		"extending":       "Extending & Embedding",
		"reference":       "Reference",
	}
	for section, want := range wantTitles {
		if got := docs.SectionTitle(section); got != want {
			t.Errorf("SectionTitle(%q) = %q, want %q", section, got, want)
		}
	}

	var onDisk []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".vitepress", "public", "scripts":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".md") && path != "index.md" {
			onDisk = append(onDisk, strings.TrimSuffix(filepath.ToSlash(path), ".md"))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking docs directory: %v", err)
	}
	slices.Sort(onDisk)

	var embedded []string
	for _, page := range docs.List() {
		embedded = append(embedded, page.Path)
	}
	slices.Sort(embedded)

	if !slices.Equal(embedded, onDisk) {
		t.Errorf("embedded docs %v != on-disk docs %v", embedded, onDisk)
	}

	// Verify each page's title and description in catalog.json still match its
	// on-disk markdown file, so frontmatter edits cannot leave catalog.json stale.
	for _, page := range docs.List() {
		raw, err := os.ReadFile(filepath.FromSlash(page.Path + ".md"))
		if err != nil {
			t.Fatalf("reading %s.md: %v", page.Path, err)
		}
		wantTitle, wantDesc := parseDiskMeta(string(raw), page.Slug)
		if page.Title != wantTitle {
			t.Errorf("%s: catalog title = %q, on-disk = %q (run `npm --prefix docs run docs:build`)", page.Path, page.Title, wantTitle)
		}
		if page.Description != wantDesc {
			t.Errorf("%s: catalog description = %q, on-disk = %q (run `npm --prefix docs run docs:build`)", page.Path, page.Description, wantDesc)
		}
	}
}

// parseDiskMeta extracts title and description using the same rules as
// docs/scripts/generate-llms.mjs.
func parseDiskMeta(raw, slug string) (title, desc string) {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	body := text
	fm := map[string]string{}
	if strings.HasPrefix(text, "---\n") {
		if end := strings.Index(text[4:], "\n---\n"); end >= 0 {
			for _, line := range strings.Split(text[4:4+end], "\n") {
				if k, v, ok := strings.Cut(line, ":"); ok {
					k = strings.TrimSpace(k)
					v = strings.TrimSpace(v)
					if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
						v = v[1 : len(v)-1]
					}
					fm[k] = v
				}
			}
			body = strings.TrimLeft(text[4+end+5:], " \t\n")
		}
	}
	title = fm["title"]
	if title == "" {
		for _, line := range strings.Split(body, "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
				title = strings.TrimSpace(rest)
				break
			}
		}
	}
	if title == "" {
		title = slug
	}
	desc = fm["description"]
	if desc == "" {
		var para []string
		inCode := false
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") {
				inCode = !inCode
				continue
			}
			if inCode {
				continue
			}
			if trimmed == "" {
				if len(para) > 0 {
					break
				}
				continue
			}
			if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ">") ||
				strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, ":::") {
				if len(para) > 0 {
					break
				}
				continue
			}
			para = append(para, trimmed)
		}
		joined := strings.Join(para, " ")
		if len(joined) > 220 {
			joined = joined[:220]
		}
		desc = joined
	}
	return title, desc
}
