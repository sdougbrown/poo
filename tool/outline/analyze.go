// Package outline lists declarations from source files without running commands.
package outline

import (
	"context"
	"fmt"
	"sync/atomic"

	gts "github.com/odvcencio/gotreesitter"
)

// Analyzed is the outcome of one parse-and-query pass over a source file:
// the tree-sitter root, the match cursor over the declaration query, and
// whether the analysis is partial.
type Analyzed struct {
	Root    *gts.Node
	Cursor  *gts.QueryCursor
	partial bool
	release func()
}

// Partial reports whether the analysis is incomplete: the source did not
// parse cleanly, the tree holds error nodes, or the match budget ran out.
// A caller that reads the cursor judges every row against this.
func (a Analyzed) Partial() bool { return a.partial }

// Close releases the tree. The cursor and root are dead after it.
func (a Analyzed) Close() {
	if a.release != nil {
		a.release()
	}
}

// Analyze parses one source file with the extension's grammar and runs the
// declaration query over it. The parse pipeline, its cancellation, its
// match budget, and the partial rule have one owner here; outline and
// codegraph consume the same pass, so the same source reads as partial in
// both or in neither.
//
// The cursor must be read before Close; an error from the caller's context
// comes back as-is.
func Analyze(ctx context.Context, g Grammar, src []byte) (Analyzed, error) {
	parser := gts.NewParser(g.Language)
	var cancelled uint32
	parser.SetCancellationFlag(&cancelled)
	stop := context.AfterFunc(ctx, func() { atomic.StoreUint32(&cancelled, 1) })
	defer stop()
	tree, parseErr := parser.ParseStrict(src)
	if err := ctx.Err(); err != nil {
		if tree != nil {
			tree.Release()
		}
		return Analyzed{}, err
	}
	if tree == nil || tree.RootNode() == nil {
		return Analyzed{}, fmt.Errorf("could not parse source: %v", parseErr)
	}
	// The tree outlives this call: the caller reads the cursor and then
	// releases it through Close.
	root := tree.RootNode()
	// A collect-only grammar (Make) has no query: the cursor stays nil and
	// the caller reads the collect results alone.
	var cursor *gts.QueryCursor
	if g.Query != nil {
		cursor = g.Query.Exec(root, g.Language, src)
		cursor.SetMatchWorkBudget(100000)
	}
	partial := parseErr != nil || root.HasErrorOrMissing() || cursor != nil && cursor.DidExceedMatchLimit()
	return Analyzed{
		Root:    root,
		Cursor:  cursor,
		partial: partial,
		release: func() {
			stop()
			tree.Release()
		},
	}, nil
}
