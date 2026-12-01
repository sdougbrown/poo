package outline

import (
	"bytes"
	"strings"

	gts "github.com/odvcencio/gotreesitter"
)

// makeOutline names each rule by its target and prerequisites as written, so a reader can pick a target without running make.
func makeOutline(root *gts.Node, lang *gts.Language, src []byte) []syntaxDeclaration {
	var found []syntaxDeclaration
	for i := 0; i < root.NamedChildCount(); i++ {
		rule := root.NamedChild(i)
		if rule == nil || rule.Type(lang) != "rule" {
			continue
		}
		head := rule.Text(src)
		if end := strings.IndexByte(head, '\n'); end >= 0 {
			head = head[:end]
		}
		if end := bytes.IndexByte([]byte(head), ';'); end >= 0 {
			head = head[:end]
		}
		if label := compact(head); label != "" {
			found = append(found, syntaxDeclaration{
				span: contentSpan(rule.Range(), src), kind: "target", name: label, nameStart: rule.StartByte(),
			})
		}
	}
	return found
}

// contentSpan ends a rule at its last recipe character, keeping the recipe lines in range and the blank line after it out.
func contentSpan(span gts.Range, src []byte) gts.Range {
	end := span.EndByte
	for end > span.StartByte && (src[end-1] == '\n' || src[end-1] == '\r' || src[end-1] == ' ' || src[end-1] == '\t') {
		end--
	}
	row, column := span.StartPoint.Row, span.StartPoint.Column
	for i := span.StartByte; i < end; i++ {
		if src[i] == '\n' {
			row, column = row+1, 0
		} else {
			column++
		}
	}
	return gts.Range{StartByte: span.StartByte, EndByte: end, StartPoint: span.StartPoint, EndPoint: gts.Point{Row: row, Column: column}}
}
