package codegraph

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/embed"
	"github.com/sdougbrown/poo/tool/outline"
)

// semanticMaxCandidates bounds the prefilter: the texts one embed call
// carries, chosen by simple name and content matching before any embedding.
const semanticMaxCandidates = 100

// semanticText is one candidate's scored text: a function, type, or
// declaration chunk lifted from a source file.
type semanticText struct {
	row  row
	text string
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
	sort.Slice(order, func(i, j int) bool { return order[i].score > order[j].score })
	shown := order
	if len(shown) > maxRows {
		shown = shown[:maxRows]
	}
	rows := make([]string, 0, len(shown))
	for _, s := range shown {
		c := cands[s.index]
		rows = append(rows, fmt.Sprintf("%.3f %s:%d %s %s", s.score, c.row.path, c.row.first, c.row.kind, c.row.name))
	}
	header := fmt.Sprintf("[%s semantic %s · %d of %d candidates scored · rerank-only: recall is the prefilter's",
		Name, p.symbol, len(shown), len(cands))
	return core.ToolResult{Text: render(header+skipNote+"]", rows, 0)}, nil
}

// collectCandidates walks the root and lifts the texts the prefilter keeps:
// lines whose source mentions the query's words, capped at
// semanticMaxCandidates.
func collectCandidates(ctx context.Context, p prepared, env core.PrepareEnv, query string) ([]semanticText, int, error) {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return nil, 0, nil
	}
	var out []semanticText
	skipped := 0
	// A file the walk reaches twice, directly and through a link, is
	// read once.
	seen := map[string]bool{}
	// A call that named one file walks that file alone.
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
		// A file the gates cannot judge is not read.
		resolved, reachable, guarded, gerr := readGates(env, env.ProtectedPaths, path)
		if gerr != nil || !reachable {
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
		// The extension is the resolved target's: a link's name does not
		// make its target a source file.
		ext := sourceExt(resolved)
		if ext != ".go" && ext != ".md" && outline.DeclarationQueries[ext] == "" {
			return nil
		}
		data, err := os.ReadFile(resolved)
		if err != nil || len(data) > outline.MaxFileBytes {
			return nil
		}
		rel := displayPath(resolved, env.WorkingDir)
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			low := strings.ToLower(line)
			matched := 0
			for _, w := range words {
				if strings.Contains(low, w) {
					matched++
				}
			}
			if matched == 0 {
				continue
			}
			// A candidate is the line plus its next two, a small chunk with
			// its immediate context.
			end := i + 3
			if end > len(lines) {
				end = len(lines)
			}
			out = append(out, semanticText{
				row:  row{path: rel, first: i + 1, kind: "chunk"},
				text: strings.Join(lines[i:end], "\n"),
			})
			if len(out) >= semanticMaxCandidates {
				return filepath.SkipAll
			}
		}
		return nil
	})
	// A call cancelled during the last file sends nothing to the embedder.
	if err == nil {
		err = ctx.Err()
	}
	return out, skipped, err
}
