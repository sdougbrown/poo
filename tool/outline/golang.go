package outline

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
)

func goDeclarations(path string, src []byte) ([]declaration, bool) {
	fset := token.NewFileSet()
	file, parseErr := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if file == nil {
		return nil, true
	}
	var decls []declaration
	add := func(node ast.Node, label string) {
		first := fset.PositionFor(node.Pos(), false).Line
		last := fset.PositionFor(node.End(), false).Line
		if first > 0 && last >= first {
			decls = append(decls, declaration{first: first, last: last, label: label})
		}
	}
	for _, decl := range file.Decls {
		switch node := decl.(type) {
		case *ast.FuncDecl:
			if node.Name.Name == "_" {
				continue
			}
			signature := *node
			signature.Body = nil
			var text strings.Builder
			if err := printer.Fprint(&text, fset, &signature); err == nil {
				add(node, strings.Join(strings.Fields(text.String()), " "))
			}
		case *ast.GenDecl:
			for _, spec := range node.Specs {
				var span ast.Node = spec
				if !node.Lparen.IsValid() {
					span = node
				}
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Name.Name != "_" {
						add(span, "type "+spec.Name.Name)
					}
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						if name.Name != "_" {
							add(span, node.Tok.String()+" "+name.Name)
						}
					}
				}
			}
		}
	}
	return decls, parseErr != nil
}
