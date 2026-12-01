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
	"github.com/odvcencio/gotreesitter/grammars/c"
	"github.com/odvcencio/gotreesitter/grammars/cpp"
	"github.com/odvcencio/gotreesitter/grammars/javascript"
	makefile "github.com/odvcencio/gotreesitter/grammars/make"
	"github.com/odvcencio/gotreesitter/grammars/python"
	"github.com/odvcencio/gotreesitter/grammars/rust"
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
	// collect replaces the query when a language's outline is not a list of named declarations, as Make's rules are.
	collect func(*gts.Node, *gts.Language, []byte) []syntaxDeclaration
}

type grammarLoader func() (grammar, error)

func loadGrammar(load func() *gts.Language, definitions string) grammarLoader {
	return sync.OnceValues(func() (grammar, error) {
		lang := load()
		query, err := gts.NewQuery(definitions, lang)
		return grammar{language: lang, query: query}, err
	})
}

func loadMakeGrammar() (grammar, error) {
	lang := makefile.Language()
	return grammar{language: lang, collect: makeOutline}, nil
}

var treeLanguages = func() map[string]grammarLoader {
	ts := loadGrammar(typescript.Language, typescriptDeclarations)
	py := loadGrammar(python.Language, pythonDeclarations)
	cxx := loadGrammar(cpp.Language, cppDeclarations)
	js := loadGrammar(javascript.Language, javascriptDeclarations)
	return map[string]grammarLoader{
		".ts": ts, ".mts": ts, ".cts": ts,
		".tsx": loadGrammar(tsx.Language, typescriptDeclarations),
		".js":  js, ".mjs": js, ".cjs": js, ".jsx": js,
		".py": py, ".pyi": py,
		".rs": loadGrammar(rust.Language, rustDeclarations),
		".c":  loadGrammar(c.Language, cDeclarations),
		".mk": sync.OnceValues(loadMakeGrammar),
		".C":  cxx, ".cc": cxx, ".cpp": cxx, ".cxx": cxx, ".c++": cxx,
		".hh": cxx, ".hpp": cxx, ".hxx": cxx, ".h++": cxx,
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
	var found []syntaxDeclaration
	if grammar.collect != nil {
		found = grammar.collect(root, lang, src)
	}
	var cursor *gts.QueryCursor
	if grammar.query != nil {
		cursor = grammar.query.Exec(root, lang, src)
		cursor.SetMatchWorkBudget(100000)
	}
	for more := cursor != nil; more; {
		var match gts.QueryMatch
		match, more = cursor.NextMatch()
		if !more {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		d, ok := syntaxMatch(match, lang, src)
		if ok {
			found = append(found, d)
		}
	}
	partial := parseErr != nil || root.HasErrorOrMissing() || cursor != nil && cursor.DidExceedMatchLimit()
	return nestDeclarations(found), partial, nil
}

type syntaxDeclaration struct {
	span            gts.Range
	kind            string
	name            string
	methodCandidate bool
	nameStart       uint32
}

func syntaxMatch(match gts.QueryMatch, lang *gts.Language, src []byte) (syntaxDeclaration, bool) {
	var node, name, declarator *gts.Node
	var kind string
	for _, capture := range match.Captures {
		switch capture.Name {
		case "name":
			name = capture.Node
		case "declarator":
			declarator = capture.Node
		default:
			node, kind = capture.Node, capture.Name
		}
	}
	if node == nil {
		return syntaxDeclaration{}, false
	}
	var params string
	if declarator != nil {
		var parameters *gts.Node
		name, parameters = cDeclarator(declarator, lang)
		if kind != "type" {
			if parameters == nil {
				return syntaxDeclaration{}, false
			}
			params = compact(parameters.Text(src))
		}
	} else if kind == "function" || kind == "method" || kind == "prototype" {
		params = declarationParameters(node, lang, src)
	}
	if name == nil || name.IsMissing() || name.StartByte() == name.EndByte() {
		return syntaxDeclaration{}, false
	}
	label := compact(name.Text(src))
	if kind == "impl" {
		if trait := node.ChildByFieldName("trait", lang); trait != nil {
			label = compact(trait.Text(src)) + " for " + label
		}
	}
	methodCandidate := false
	switch node.Type(lang) {
	case "function_definition", "function_item", "function_signature_item":
		methodCandidate = true
	}
	return syntaxDeclaration{
		span: declarationRange(node, lang), kind: kind, name: label + params,
		methodCandidate: methodCandidate, nameStart: name.StartByte(),
	}, true
}

func nestDeclarations(found []syntaxDeclaration) []declaration {
	slices.SortStableFunc(found, func(a, b syntaxDeclaration) int {
		if order := cmp.Compare(a.span.StartByte, b.span.StartByte); order != 0 {
			return order
		}
		if order := cmp.Compare(b.span.EndByte, a.span.EndByte); order != 0 {
			return order
		}
		return cmp.Compare(a.nameStart, b.nameStart)
	})
	var parents []syntaxDeclaration
	decls := make([]declaration, 0, len(found))
	for _, d := range found {
		for len(parents) > 0 {
			parent := parents[len(parents)-1]
			if parent.span.EndByte > d.span.EndByte || parent.span.EndByte == d.span.EndByte && parent.span.StartByte < d.span.StartByte {
				break
			}
			parents = parents[:len(parents)-1]
		}
		if len(parents) > 0 {
			switch parents[len(parents)-1].kind {
			case "class", "struct", "union", "impl", "trait":
				// A signature inside a type body is that type's method, whichever pattern matched it.
				if d.methodCandidate || d.kind == "prototype" {
					d.kind = "method"
				}
			}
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
		return compact(params.Text(src))
	}
	if param := node.ChildByFieldName("parameter", lang); param != nil {
		return "(" + param.Text(src) + ")"
	}
	return ""
}

func compact(text string) string { return strings.Join(strings.Fields(text), " ") }

func declarationRange(node *gts.Node, lang *gts.Language) gts.Range {
	if lang.Name == "rust" {
		return rustDeclarationRange(node, lang)
	}
	if parent := node.Parent(); parent != nil {
		switch parent.Type(lang) {
		case "decorated_definition", "export_statement", "linkage_specification", "template_declaration":
			return parent.Range()
		case "lexical_declaration", "variable_declaration":
			if parent.NamedChildCount() == 1 {
				return declarationRange(parent, lang)
			}
		}
	}
	return node.Range()
}
