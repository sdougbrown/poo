package codegraph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/embed"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/tool/outline"
)

// semanticMaxCandidates bounds the prefilter: the texts one embed call
// carries, chosen by simple name and content matching before any embedding.
const semanticMaxCandidates = 100
const semanticMaxRows = min(maxRows, 20)

func semanticTextBudget(client embed.Client) int {
	if limited, ok := client.(interface{ ContextLimit() int }); ok {
		if tokens := limited.ContextLimit(); tokens > 0 {
			return max(0, tokens-64)
		}
	}
	return 1500
}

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
func semanticAnswers(ctx context.Context, client embed.Client, p prepared, env core.PrepareEnv, protected *protect.Set, gate protect.Gate) (core.ToolResult, error) {
	if client == nil {
		return failure(fmt.Errorf("semantic needs an embed role in settings (roles: {embed: <model>}); this session names none"))
	}
	words := semanticWords(p.symbol)
	for word := range words {
		if len([]rune(word)) < 3 || semanticStopwords[word] {
			delete(words, word)
		}
	}
	if len(words) == 0 {
		return core.ToolResult{Text: fmt.Sprintf("[%s semantic %s · query has no usable words; rephrase with more specific terms]", Name, p.symbol)}, nil
	}
	budget := semanticTextBudget(client)
	if budget == 0 {
		return failure(fmt.Errorf("semantic embed model context_limit %d leaves no room for candidate text", client.(interface{ ContextLimit() int }).ContextLimit()))
	}
	cands, skipped, failed, err := collectCandidates(ctx, p, env, protected, words, budget, gate)
	if err != nil {
		return failure(err)
	}
	skipNote := protectedSkipNote(skipped) + failedParseNote(failed)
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
func collectCandidates(ctx context.Context, p prepared, env core.PrepareEnv, protected *protect.Set, words map[string]bool, budget int, gate protect.Gate) ([]semanticText, int, int, error) {
	var out []semanticText
	skipped, failed := 0, 0
	// A file the walk reaches twice, directly and through a link, is
	// read once.
	seen := map[string]bool{}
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
		// A file the gates cannot judge is not read. The gates match
		// the spelling the call reached as well as the resolved path.
		resolved, reachable, guarded := readGates(env, protected, p.reached(path))
		if !reachable {
			return nil
		}
		if guarded {
			skipped++
			return nil
		}
		if seen[resolved] {
			return nil
		}
		seen[resolved] = true
		ext := sourceExt(resolved)
		if ext != ".go" && ext != ".md" && outline.DeclarationQueries[ext] == "" {
			return nil
		}
		data, err := readCandidate(resolved, gate)
		if errors.Is(err, protect.ErrProtected) {
			skipped++
			return nil
		}
		if err != nil || len(data) > outline.MaxFileBytes {
			return nil
		}
		rel := displayPath(resolved, env.WorkingDir)
		lines := strings.Split(string(data), "\n")
		var declarations []row
		var parseErr error
		switch ext {
		case ".md":
			declarations = markdownSections(lines, rel)
		case ".go":
			declarations, parseErr = goSearchData(resolved, "", "defs", env.WorkingDir, data)
		default:
			declarations, parseErr = treeDefsData(ctx, resolved, ext, "", env.WorkingDir, data)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if parseErr != nil {
			failed++
		}
		declarations = semanticCandidates(dedup(declarations))
		starts := make([]int, len(declarations))
		owners := make([]int, len(lines))
		for i := range owners {
			owners[i] = -1
		}
		for i, decl := range declarations {
			if decl.first < 1 || decl.last < decl.first || decl.last > len(lines) {
				continue
			}
			first := decl.first - 1
			if ext != ".md" {
				first = semanticCommentStart(lines, first)
			}
			starts[i] = first
			for line := first; line < decl.last; line++ {
				other := owners[line]
				if other < 0 || semanticFunction(decl) && !semanticFunction(declarations[other]) || semanticFunction(decl) == semanticFunction(declarations[other]) && decl.last-decl.first < declarations[other].last-declarations[other].first {
					owners[line] = i
				}
			}
		}
		for i, decl := range declarations {
			if decl.first < 1 || decl.last < decl.first || decl.last > len(lines) {
				continue
			}
			decl.path = rel
			var parts []string
			for line := starts[i]; line < decl.last; line++ {
				if owners[line] == i || line == decl.first-1 && semanticFunction(decl) && owners[line] >= 0 && semanticFunction(declarations[owners[line]]) {
					parts = append(parts, lines[line])
				}
			}
			if len(parts) == 0 && semanticFunction(decl) {
				parts = append(parts, lines[decl.first-1])
			}
			text := semanticLimitText(strings.Join(parts, "\n"), budget)
			if strings.TrimSpace(text) == "" {
				continue
			}
			body, name := semanticWords(text), semanticWords(decl.name)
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
				out = append(out, semanticText{row: decl, text: text, rank: rank})
			}
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].rank != out[j].rank {
			return out[i].rank > out[j].rank
		}
		a, b := out[i].row, out[j].row
		if at, bt := semanticTestFile(a.path), semanticTestFile(b.path); at != bt {
			return !at
		}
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
	// A call cancelled during the last file sends nothing to the embedder.
	if err == nil {
		err = ctx.Err()
	}
	return out, skipped, failed, err
}

func readCandidate(path string, gate protect.Gate) ([]byte, error) {
	f, _, err := protect.OpenChecked(path, gate.Verify)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func semanticTestFile(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == "test" || part == "tests" || part == "__tests__" || part == "testdata" {
			return true
		}
	}
	name := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(name))
	return strings.HasSuffix(name, "_test.go") || ext == ".py" && (strings.HasPrefix(name, "test_") || strings.HasSuffix(name, "_test.py")) ||
		(ext == ".js" || ext == ".jsx" || ext == ".ts" || ext == ".tsx" || ext == ".mjs" || ext == ".cjs" || ext == ".mts" || ext == ".cts") && (strings.Contains(name, ".test.") || strings.Contains(name, ".spec."))
}

func semanticFunction(r row) bool {
	return r.kind == "func" || r.kind == "function" || r.kind == "method"
}

func semanticCandidates(rows []row) []row {
	var selected []row
	for _, candidate := range rows {
		contained := false
		if !semanticFunction(candidate) {
			for _, container := range rows {
				if container.first <= candidate.first && container.last >= candidate.last && (container.first < candidate.first || container.last > candidate.last) {
					contained = true
					break
				}
			}
		}
		if !contained {
			selected = append(selected, candidate)
		}
	}
	return selected
}

func semanticLimitText(text string, budget int) string {
	remaining := budget * 4
	for i, r := range text {
		cost := 4
		switch {
		case r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'):
			cost = 2
		case unicode.IsSpace(r):
			cost = 1
		}
		if cost > remaining {
			return text[:i]
		}
		remaining -= cost
	}
	return text
}

func semanticCommentStart(lines []string, first int) int {
	for first > 0 {
		line := strings.TrimSpace(lines[first-1])
		if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "@") {
			first--
			continue
		}
		if strings.HasSuffix(line, ")") {
			depth, end := 0, first
			for start := first - 1; start >= 0; start-- {
				var quote rune
				escaped := false
				for _, ch := range lines[start] {
					if quote != 0 {
						if escaped {
							escaped = false
						} else if ch == '\\' {
							escaped = true
						} else if ch == quote {
							quote = 0
						}
						continue
					}
					if ch == '#' {
						break
					}
					switch ch {
					case '\'', '"':
						quote = ch
					case ')':
						depth++
					case '(':
						depth--
					}
				}
				if depth <= 0 {
					if depth == 0 && strings.HasPrefix(strings.TrimSpace(lines[start]), "@") {
						first = start
					}
					break
				}
			}
			if first != end {
				continue
			}
		}
		if strings.HasSuffix(line, "*/") {
			start := first - 1
			for start > 0 && !strings.Contains(lines[start], "/*") {
				start--
			}
			if strings.HasPrefix(strings.TrimSpace(lines[start]), "/*") {
				first = start
				continue
			}
		}
		break
	}
	return first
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
	var fence byte
	fenceLen := 0
	flush := func(end int) {
		if start >= 0 && end > start {
			rows = append(rows, row{path: path, first: start + 1, last: end, kind: "chunk", name: name})
		}
	}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			n := 0
			for n < len(trimmed) && trimmed[n] == trimmed[0] {
				n++
			}
			if n >= 3 {
				if fence == 0 {
					fence, fenceLen = trimmed[0], n
				} else if fence == trimmed[0] && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					fence = 0
				}
			}
		}
		if fence == 0 && strings.HasPrefix(trimmed, "#") {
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
		if fence == 0 && name == "" && trimmed == "" {
			flush(i)
			start = -1
		}
	}
	flush(len(lines))
	return rows
}
