package outline

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/python"
	"github.com/odvcencio/gotreesitter/grammars/tsx"
	"github.com/odvcencio/gotreesitter/grammars/typescript"
)

const typescriptDeclarations = `
(function_declaration name: (identifier) @name) @function
(generator_function_declaration name: (identifier) @name) @function
(variable_declarator name: (identifier) @name
  value: [(arrow_function) (function_expression)]) @function
(class_declaration name: (type_identifier) @name) @class
(abstract_class_declaration name: (type_identifier) @name) @class
(method_definition name: (_) @name) @method
(abstract_method_signature name: (_) @name) @method
(method_signature name: (_) @name) @method
(interface_declaration name: (type_identifier) @name) @interface
(type_alias_declaration name: (type_identifier) @name) @type
(enum_declaration name: (identifier) @name) @enum
`

const pythonDeclarations = `
(function_definition name: (identifier) @name) @function
(class_definition name: (identifier) @name) @class
`

type grammar struct {
	language *gts.Language
	query    *gts.Query
}

type grammarLoader func() (grammar, error)

func loadGrammar(load func() *gts.Language, definitions string) grammarLoader {
	return sync.OnceValues(func() (grammar, error) {
		lang := load()
		query, err := gts.NewQuery(definitions, lang)
		return grammar{language: lang, query: query}, err
	})
}

var treeLanguages = func() map[string]grammarLoader {
	ts := loadGrammar(typescript.Language, typescriptDeclarations)
	py := loadGrammar(python.Language, pythonDeclarations)
	return map[string]grammarLoader{
		".ts": ts, ".mts": ts, ".cts": ts,
		".tsx": loadGrammar(tsx.Language, typescriptDeclarations),
		".py":  py, ".pyi": py,
	}
}()

func treeDeclarations(ctx context.Context, g grammarLoader, src []byte) ([]declaration, bool, error) {
	grammar, err := g()
	if err != nil {
		return nil, false, fmt.Errorf("loading declaration query: %w", err)
	}
	lang := grammar.language
	parser := gts.NewParser(lang)
	var cancelled uint32
	parser.SetCancellationFlag(&cancelled)
	stop := context.AfterFunc(ctx, func() { atomic.StoreUint32(&cancelled, 1) })
	defer stop()
	tree, parseErr := parser.ParseStrict(src)
	if tree != nil {
		defer tree.Release()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if tree == nil || tree.RootNode() == nil {
		return nil, false, fmt.Errorf("could not parse source: %v", parseErr)
	}
	root := tree.RootNode()
	cursor := grammar.query.Exec(root, lang, src)
	cursor.SetMatchWorkBudget(100000)
	var found []syntaxDeclaration
	for match, ok := cursor.NextMatch(); ok; match, ok = cursor.NextMatch() {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		var name string
		var node *gts.Node
		var kind string
		for _, cap := range match.Captures {
			if cap.Name == "name" {
				name = strings.Join(strings.Fields(cap.Text(src)), " ")
			} else {
				node, kind = cap.Node, cap.Name
			}
		}
		if node == nil || name == "" {
			continue
		}
		params := ""
		if kind == "function" || kind == "method" {
			params = declarationParameters(node, lang, src)
		}
		found = append(found, syntaxDeclaration{
			span: declarationRange(node, lang), kind: kind, name: name + params,
			pythonFunction: node.Type(lang) == "function_definition",
		})
	}
	partial := parseErr != nil || root.HasErrorOrMissing() || cursor.DidExceedMatchLimit()
	return nestDeclarations(found), partial, nil
}

type syntaxDeclaration struct {
	span           gts.Range
	kind           string
	name           string
	pythonFunction bool
}

func nestDeclarations(found []syntaxDeclaration) []declaration {
	slices.SortStableFunc(found, func(a, b syntaxDeclaration) int {
		if order := cmp.Compare(a.span.StartByte, b.span.StartByte); order != 0 {
			return order
		}
		return cmp.Compare(b.span.EndByte, a.span.EndByte)
	})
	var parents []syntaxDeclaration
	decls := make([]declaration, 0, len(found))
	for _, d := range found {
		for len(parents) > 0 && d.span.EndByte > parents[len(parents)-1].span.EndByte {
			parents = parents[:len(parents)-1]
		}
		if d.pythonFunction && len(parents) > 0 && parents[len(parents)-1].kind == "class" {
			d.kind = "method"
		}
		first, last := int(d.span.StartPoint.Row)+1, int(d.span.EndPoint.Row)+1
		if d.span.EndPoint.Column == 0 && last > first {
			last--
		}
		decls = append(decls, declaration{first: first, last: last, depth: len(parents), label: d.kind + " " + d.name})
		parents = append(parents, d)
	}
	return decls
}

func declarationParameters(node *gts.Node, lang *gts.Language, src []byte) string {
	if node.Type(lang) == "variable_declarator" {
		node = node.ChildByFieldName("value", lang)
		if node == nil {
			return ""
		}
	}
	if params := node.ChildByFieldName("parameters", lang); params != nil {
		return strings.Join(strings.Fields(params.Text(src)), " ")
	}
	if param := node.ChildByFieldName("parameter", lang); param != nil {
		return "(" + param.Text(src) + ")"
	}
	return ""
}

func declarationRange(node *gts.Node, lang *gts.Language) gts.Range {
	if parent := node.Parent(); parent != nil {
		switch parent.Type(lang) {
		case "decorated_definition", "export_statement":
			return parent.Range()
		case "lexical_declaration", "variable_declaration":
			if parent.NamedChildCount() == 1 {
				return declarationRange(parent, lang)
			}
		}
	}
	return node.Range()
}
