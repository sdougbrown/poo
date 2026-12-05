// Package markdown holds what the repl and the fullscreen interface share
// about a reply streaming in as markdown: where its source splits into the
// blocks that are done and the block still being written.
package markdown

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/sdougbrown/poo/internal/sanitize"
)

// streamParser reads the block structure of the open source. It is the
// same goldmark the markdown renderer depends on, so a stream commits on
// the boundaries the render will use.
var streamParser = goldmark.DefaultParser()

// Wrap breaks text into rows no wider than width, at word boundaries where
// the text has them and hard where a row has none, so a token longer than
// the width stays whole and every byte remains visible. Rows after the
// first carry a hang indent of hang spaces — the marker a line started
// under — and a hang at or past the width folds to none.
//
// The repl and the fullscreen interface wrap by this one rule: a fix to the
// wrap lands here for both doors. A tab stops at the column the terminal
// sees, by the one tab-stop rule the doors read: sanitize.ExpandTabsAt.
func Wrap(text string, width, hang int) []string {
	if width <= 0 {
		return []string{text}
	}
	if hang >= width {
		hang = 0
	}
	head := ansi.Cut(text, 0, hang)
	wrapped := strings.Split(ansi.Wrap(ansi.TruncateLeft(sanitize.ExpandTabsAt(text, hang), hang, ""), width-hang, ""), "\n")
	rows := make([]string, len(wrapped))
	for i, part := range wrapped {
		if i == 0 {
			rows[i] = head + part
			continue
		}
		rows[i] = strings.Repeat(" ", hang) + part
	}
	return rows
}

// SplitStream splits the open markdown source after its last completed
// paragraph, when another top-level block follows it. A paragraph's
// last line has a known end. Everything above the split is complete,
// fences and lists included. The block after it stays pending whole.
// Nothing is committed when no paragraph ends before the final block.
func SplitStream(source string) (done, rest string) {
	doc := streamParser.Parse(text.NewReader([]byte(source)))
	last := doc.LastChild()
	if last == nil {
		return "", source
	}
	var candidate ast.Node
	for n := last.PreviousSibling(); n != nil; n = n.PreviousSibling() {
		if _, ok := n.(*ast.Paragraph); ok {
			candidate = n
			break
		}
	}
	if candidate == nil {
		return "", source
	}
	end := streamParagraphEnd(candidate, source)
	if end <= 0 {
		return "", source
	}
	return source[:end], source[end:]
}

// streamParagraphEnd returns the offset just after the paragraph's last
// line, its newline included. A paragraph has no closing marker, so that
// line is where its source ends.
func streamParagraphEnd(n ast.Node, source string) int {
	lines := n.Lines()
	if lines == nil || lines.Len() == 0 {
		return -1
	}
	end := lines.At(lines.Len() - 1).Stop
	if end < len(source) && source[end] == '\n' {
		end++
	}
	return end
}
