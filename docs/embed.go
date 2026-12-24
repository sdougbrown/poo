// Package docs embeds poo's own markdown documentation for offline reading
// from the binary.
//
// The package imports the standard library only. It parses each page's YAML
// frontmatter and returns the markdown body without it, so a caller reads the
// same pages the documentation site builds from.
package docs

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed getting-started/*.md configuration/*.md capabilities/*.md operations/*.md extending/*.md reference/*.md
var content embed.FS

// Page is one embedded documentation page.
type Page struct {
	Path        string `json:"path"`
	Section     string `json:"section"`
	Slug        string `json:"slug"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Body        string `json:"body"`
}

// Match is one search hit: either a page metadata hit (Line zero) or a body
// line hit with its nearest heading context.
type Match struct {
	Path    string `json:"path"`
	Section string `json:"section"`
	Slug    string `json:"slug"`
	Title   string `json:"title"`
	Heading string `json:"heading,omitempty"`
	Line    int    `json:"line,omitempty"`
	Snippet string `json:"snippet"`
}

// ErrNotFound reports that no embedded page matches a topic.
var ErrNotFound = errors.New("documentation topic not found")

// AmbiguousError reports that a short topic matches more than one page.
type AmbiguousError struct {
	Topic   string
	Matches []string
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("topic %q matches multiple pages: %s; pass a full path to `poo docs`", e.Topic, strings.Join(e.Matches, ", "))
}

type sectionSpec struct {
	name  string
	title string
}

var sections = []sectionSpec{
	{name: "getting-started", title: "Getting Started"},
	{name: "configuration", title: "Configuration"},
	{name: "capabilities", title: "Capabilities"},
	{name: "operations", title: "Operations"},
	{name: "extending", title: "Extending"},
	{name: "reference", title: "Reference"},
}

// aliases resolves short names whose slug word is shared by more than one
// page, or that name the page's subject rather than its filename.
var aliases = map[string]string{
	"profiles":    "configuration/profiles-and-prompts",
	"permissions": "operations/permissions-and-safety",
	"models":      "configuration/models-and-catalog",
	"feeds":       "capabilities/feeds-and-daemon",
	"mcp":         "capabilities/mcp-servers",
	"lsp":         "capabilities/lsp-servers",
	"hooks":       "capabilities/decision-hooks",
	"sessions":    "operations/sessions-and-durability",
	"auth":        "configuration/providers-and-auth",
	"providers":   "configuration/providers-and-auth",
	"reasoning":   "configuration/reasoning-and-sampling",
	"discovery":   "configuration/settings-discovery",
}

var (
	loadOnce sync.Once
	loaded   []Page
)

// SectionTitle returns the display title of a docs section.
func SectionTitle(section string) string {
	for _, s := range sections {
		if s.name == section {
			return s.title
		}
	}
	return section
}

// List returns every embedded page in section and path order.
func List() []Page {
	return append([]Page(nil), pages()...)
}

// Lookup resolves a topic to a page by exact path, exact slug, a short alias,
// or an unambiguous slug prefix or word.
func Lookup(topic string) (Page, error) {
	q := normalizeTopic(topic)
	if q == "" {
		return Page{}, fmt.Errorf("%w: no topic given; run `poo docs` to list topics", ErrNotFound)
	}
	pages := pages()
	for _, page := range pages {
		if strings.EqualFold(page.Path, q) {
			return page, nil
		}
	}
	for _, page := range pages {
		if strings.EqualFold(page.Slug, q) {
			return page, nil
		}
	}
	if target, ok := aliases[q]; ok {
		for _, page := range pages {
			if page.Path == target {
				return page, nil
			}
		}
	}
	var matches []Page
	for _, page := range pages {
		if slugMatches(page.Slug, q) {
			matches = append(matches, page)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return Page{}, fmt.Errorf("%w: %q; run `poo docs` to list topics", ErrNotFound, topic)
	default:
		paths := make([]string, len(matches))
		for i, page := range matches {
			paths[i] = page.Path
		}
		sort.Strings(paths)
		return Page{}, &AmbiguousError{Topic: topic, Matches: paths}
	}
}

// Search finds query in page titles, slugs, descriptions, headings and body
// lines. Title and slug hits come first, then descriptions, headings and body
// lines; each hit carries a concise snippet and its nearest heading.
func Search(query string) []Match {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	var metaHits, descHits, headingHits, bodyHits []Match
	for _, page := range pages() {
		base := Match{Path: page.Path, Section: page.Section, Slug: page.Slug, Title: page.Title}
		title := strings.ToLower(page.Title)
		slug := strings.ToLower(page.Slug)
		description := strings.ToLower(page.Description)
		if strings.Contains(title, q) || strings.Contains(slug, q) {
			match := base
			match.Snippet = truncate(page.Description, 200)
			if match.Snippet == "" {
				match.Snippet = page.Title
			}
			metaHits = append(metaHits, match)
		} else if strings.Contains(description, q) {
			match := base
			match.Snippet = truncate(page.Description, 200)
			descHits = append(descHits, match)
		}

		heading := ""
		inCode := false
		count := 0
		for i, raw := range strings.Split(page.Body, "\n") {
			line := strings.TrimSpace(raw)
			if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
				inCode = !inCode
				continue
			}
			if line == "" {
				continue
			}
			if !inCode && strings.HasPrefix(line, "#") {
				if text, level, ok := headingLine(line); ok {
					heading = text
					if level == 1 {
						continue
					}
					if count < maxLineMatchesPerPage && strings.Contains(strings.ToLower(text), q) {
						match := base
						match.Heading = heading
						match.Line = i + 1
						match.Snippet = truncate(text, 200)
						headingHits = append(headingHits, match)
						count++
					}
					continue
				}
			}
			if count < maxLineMatchesPerPage && strings.Contains(strings.ToLower(line), q) {
				match := base
				match.Heading = heading
				match.Line = i + 1
				match.Snippet = truncate(line, 200)
				bodyHits = append(bodyHits, match)
				count++
			}
		}
	}
	out := make([]Match, 0, len(metaHits)+len(descHits)+len(headingHits)+len(bodyHits))
	out = append(out, metaHits...)
	out = append(out, descHits...)
	out = append(out, headingHits...)
	out = append(out, bodyHits...)
	return out
}

const maxLineMatchesPerPage = 5

func pages() []Page {
	loadOnce.Do(func() {
		for _, section := range sections {
			entries, err := fs.ReadDir(content, section.name)
			if err != nil {
				continue
			}
			var paths []string
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
					continue
				}
				paths = append(paths, path.Join(section.name, entry.Name()))
			}
			sort.Strings(paths)
			for _, rel := range paths {
				raw, err := fs.ReadFile(content, rel)
				if err != nil {
					continue
				}
				loaded = append(loaded, parsePage(rel, string(raw)))
			}
		}
	})
	return loaded
}

func normalizeTopic(topic string) string {
	t := strings.ToLower(strings.TrimSpace(topic))
	t = strings.TrimPrefix(t, "/")
	t = strings.TrimSuffix(t, ".md")
	return strings.TrimSpace(t)
}

func slugMatches(slug, query string) bool {
	slug = strings.ToLower(slug)
	if strings.HasPrefix(slug, query) {
		return true
	}
	for _, word := range strings.Split(slug, "-") {
		if strings.HasPrefix(word, query) {
			return true
		}
	}
	return false
}

func parsePage(rel, raw string) Page {
	body, meta := splitFrontmatter(raw)
	body = strings.TrimSpace(body)
	slug := strings.TrimSuffix(path.Base(rel), ".md")
	page := Page{
		Path:        strings.TrimSuffix(rel, ".md"),
		Section:     path.Dir(rel),
		Slug:        slug,
		Title:       meta["title"],
		Description: meta["description"],
		Body:        body,
	}
	if page.Title == "" {
		page.Title = firstHeading(body)
	}
	if page.Title == "" {
		page.Title = slug
	}
	if page.Description == "" {
		page.Description = firstParagraph(body)
	}
	return page
}

func splitFrontmatter(raw string) (string, map[string]string) {
	meta := map[string]string{}
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return text, meta
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return text, meta
	}
	for _, line := range lines[1:end] {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		meta[key] = unquoteMeta(strings.TrimSpace(value))
	}
	return strings.Join(lines[end+1:], "\n"), meta
}

func unquoteMeta(value string) string {
	if len(value) >= 2 {
		if value[0] == '"' && value[len(value)-1] == '"' {
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted
			}
			return strings.ReplaceAll(value[1:len(value)-1], `\"`, `"`)
		}
		if value[0] == '\'' && value[len(value)-1] == '\'' {
			return strings.ReplaceAll(value[1:len(value)-1], "''", "'")
		}
	}
	return value
}

func firstHeading(body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		}
	}
	return ""
}

func firstParagraph(body string) string {
	var para []string
	inCode := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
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
	return truncate(strings.Join(para, " "), 220)
}

func headingLine(line string) (string, int, bool) {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return "", 0, false
	}
	if level < len(line) && line[level] != ' ' && line[level] != '\t' {
		return "", 0, false
	}
	text := strings.TrimSpace(line[level:])
	if text == "" {
		return "", 0, false
	}
	return text, level, true
}

func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:max])) + "…"
}
