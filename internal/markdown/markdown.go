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
// sees — the styling a rendered row carries has no width, and passes
// through uncounted.
func Wrap(text string, width, hang int) []string {
	if width <= 0 {
		return []string{text}
	}
	if hang >= width {
		hang = 0
	}
	head := ansi.Cut(text, 0, hang)
	wrapped := strings.Split(ansi.Wrap(ansi.TruncateLeft(expandTabs(text, hang), hang, ""), width-hang, ""), "\n")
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

// expandTabs puts every tab in the text at its stop of the columns the
// terminal sees, counting from the column at starts at: the styling a
// rendered row carries has no width, and passes through uncounted. The stop
// reads the visible columns, so a tab beside styling aligns beside the
// styling, not beside its bytes.
func expandTabs(text string, at int) string {
	if !strings.ContainsRune(text, '\t') {
		return text
	}
	var b strings.Builder
	rest := text
	for {
		i := strings.IndexByte(rest, '\t')
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:i])
		w := at + ansi.StringWidth(rest[:i])
		for n := 8 - w%8; n > 0; n-- {
			b.WriteString(" ")
		}
		at = w + 8 - w%8
		rest = rest[i+1:]
	}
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
