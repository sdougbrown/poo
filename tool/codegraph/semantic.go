package codegraph

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/embed"
	"github.com/sdougbrown/poo/tool/outline"
)

// semanticMaxCandidates bounds the prefilter: the texts one embed call
// carries, chosen by simple name and content matching before any embedding.
const semanticMaxCandidates = 100
const semanticMaxRows = 20
const semanticMaxTextRunes = 8000

// semanticText is one candidate's scored text: a function, type, or
// declaration chunk lifted from a source file.
type semanticText struct {
	row  row
	text string
	rank int
}

// semanticAnswers answers the semantic verb: a prefilter picks candidates,
// one embed call scores them against the query, and the top rows come back
// ordered by cosine. The verb is rerank-only: recall comes from the
// prefilter, and the header says so.
func semanticAnswers(ctx context.Context, client embed.Client, p prepared, env core.PrepareEnv) (core.ToolResult, error) {
	if client == nil {
		return failure(fmt.Errorf("semantic needs an embed role in settings (roles: {embed: <model>}); this session names none"))
	}
	cands, skipped, err := collectCandidates(ctx, p, env, p.symbol)
	if err != nil {
		return failure(err)
	}
	skipNote := ""
	if skipped > 0 {
		skipNote = fmt.Sprintf(" · %d protected file%s skipped", skipped, pluralS(skipped))
	}
	if len(cands) == 0 {
		return core.ToolResult{Text: fmt.Sprintf("[%s semantic %s · 0 candidates matched the prefilter%s]", Name, p.symbol, skipNote)}, nil
	}
	texts := make([]string, 0, len(cands)+1)
	texts = append(texts, p.symbol)
	for _, c := range cands {
		texts = append(texts, c.text)
	}
	vectors, err := embed.EmbedSearch(ctx, client, texts[0], texts[1:])
	if err != nil {
		return failure(fmt.Errorf("semantic embed failed: %w", err))
	}
	query := vectors[0]
	type scored struct {
		index int
		score float32
	}
	order := make([]scored, 0, len(cands))
	for i, v := range vectors[1:] {
		order = append(order, scored{index: i, score: embed.Cosine(query, v)})
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].score > order[j].score })
	shown := order
	if len(shown) > semanticMaxRows {
		shown = shown[:semanticMaxRows]
	}
	rows := make([]string, 0, len(shown))
	for _, s := range shown {
		c := cands[s.index]
		location := fmt.Sprintf("%s:%d", c.row.path, c.row.first)
		if c.row.last > c.row.first {
			location = fmt.Sprintf("%s:%d-%d", c.row.path, c.row.first, c.row.last)
		}
		rows = append(rows, fmt.Sprintf("%.3f %s %s %s", s.score, location, c.row.kind, c.row.name))
	}
	header := fmt.Sprintf("[%s semantic %s · %d candidates scored · %d shown · rerank-only: recall is the prefilter's",
		Name, p.symbol, len(cands), len(shown))
	return core.ToolResult{Text: render(header+skipNote+"]", rows, 0)}, nil
}

// collectCandidates ranks gated declarations and Markdown sections before
// limiting the texts sent to the embedder.
func collectCandidates(p prepared, env core.PrepareEnv, query string) ([]semanticText, int, error) {
	words := semanticWords(query)
	for word := range words {
		if len([]rune(word)) < 3 || semanticStopwords[word] {
			delete(words, word)
		}
	}
	if len(words) == 0 {
		return nil, 0, nil
	}
	var out []semanticText
	skipped := 0
	err := filepath.WalkDir(p.canonicalPath(), func(path string, d os.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		resolved, reachable, guarded, gerr := readGates(env, env.ProtectedPaths, path)
		if gerr != nil || !reachable {
			return nil
		}
		if guarded {
			skipped++
			return nil
		}
		ext := filepath.Ext(resolved)
		if ext != ".C" {
			ext = strings.ToLower(ext)
		}
		if ext != ".go" && ext != ".md" && outline.DeclarationQueries[ext] == "" {
			return nil
		}
		data, err := os.ReadFile(resolved)
		if err != nil || len(data) > outline.MaxFileBytes {
			return nil
		}
		rel := displayPath(resolved, env.WorkingDir)
		lines := strings.Split(string(data), "\n")
		var declarations []row
		switch ext {
		case ".md":
			declarations = markdownSections(lines, rel)
		case ".go":
			declarations, _ = goSearch(resolved, "", "defs", env.WorkingDir)
		default:
			declarations, _ = treeDefs(context.Background(), resolved, ext, "", env.WorkingDir)
		}
		for _, decl := range dedup(declarations) {
			if decl.first < 1 || decl.last < decl.first || decl.last > len(lines) {
				continue
			}
			decl.path = rel
			text := []rune(strings.Join(lines[decl.first-1:decl.last], "\n"))
			body, name := semanticWords(string(text)), semanticWords(decl.name)
			if len(text) > semanticMaxTextRunes {
				text = text[:semanticMaxTextRunes]
			}
			rank := 0
			for word := range words {
				if body[word] || name[word] {
					rank++
				}
				if name[word] {
					rank++
				}
			}
			if rank > 0 {
				out = append(out, semanticText{row: decl, text: string(text), rank: rank})
			}
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].rank != out[j].rank {
			return out[i].rank > out[j].rank
		}
		a, b := out[i].row, out[j].row
		if a.path != b.path {
			return a.path < b.path
		}
		if a.first != b.first {
			return a.first < b.first
		}
		if a.last != b.last {
			return a.last < b.last
		}
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return a.name < b.name
	})
	if len(out) > semanticMaxCandidates {
		out = out[:semanticMaxCandidates]
	}
	return out, skipped, err
}

var semanticStopwords = map[string]bool{"the": true, "and": true, "for": true, "with": true, "how": true, "what": true, "where": true, "does": true, "are": true, "from": true, "that": true, "this": true, "our": true}

func semanticWords(s string) map[string]bool {
	out := map[string]bool{}
	runes := []rune(s)
	start := -1
	flush := func(end int) {
		if start >= 0 {
			out[strings.ToLower(string(runes[start:end]))] = true
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			start = -1
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		if unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsUpper(runes[i-1]) && unicode.IsLower(runes[i+1]))) {
			flush(i)
			start = i
		}
	}
	flush(len(runes))
	return out
}

func markdownSections(lines []string, path string) []row {
	var rows []row
	start, name := -1, ""
	flush := func(end int) {
		if start >= 0 && end > start {
			rows = append(rows, row{path: path, first: start + 1, last: end, kind: "chunk", name: name})
		}
	}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			heading := strings.TrimLeft(trimmed, "#")
			if len(heading) < len(trimmed) && strings.HasPrefix(heading, " ") {
				flush(i)
				start = i
				name = strings.TrimSpace(heading)
				continue
			}
		}
		if start < 0 && trimmed != "" {
			start = i
			name = ""
		}
		if name == "" && trimmed == "" {
			flush(i)
			start = -1
		}
	}
	flush(len(lines))
	return rows
}
