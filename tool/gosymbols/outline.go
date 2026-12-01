package gosymbols

import (
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"strings"
)

func outline(q query, rel string, fset *token.FileSet, file *ast.File, partial bool) (string, []string) {
	var rows []string
	span := func(node ast.Node) (int, int, bool) {
		start := fset.PositionFor(node.Pos(), false).Line
		end := fset.PositionFor(node.End(), false).Line
		return start, end, start > 0 && (q.Line == 0 || start <= q.EndLine && end >= q.Line)
	}
	for _, decl := range file.Decls {
		switch node := decl.(type) {
		case *ast.FuncDecl:
			start, end, include := span(node)
			if !include || node.Name.Name == "_" {
				continue
			}
			signature := *node
			signature.Body = nil
			var text strings.Builder
			if err := printer.Fprint(&text, fset, &signature); err != nil {
				continue
			}
			rows = append(rows, fmt.Sprintf("%d-%d %s", start, end, strings.Join(strings.Fields(text.String()), " ")))
		case *ast.GenDecl:
			for _, spec := range node.Specs {
				start, end, include := span(spec)
				if !include {
					continue
				}
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					rows = append(rows, fmt.Sprintf("%d-%d type %s", start, end, spec.Name.Name))
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						if name.Name != "_" {
							rows = append(rows, fmt.Sprintf("%d-%d %s %s", start, end, node.Tok, name.Name))
						}
					}
				}
			}
		}
	}
	header := fmt.Sprintf("[%s · %s · %d declarations", Name, displayPath(rel), len(rows))
	if partial {
		header += " · partial: syntax errors"
	}
	return header + "]", rows
}
