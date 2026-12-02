package outline

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	gts "github.com/odvcencio/gotreesitter"
	makefile "github.com/odvcencio/gotreesitter/grammars/make"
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
	ext      string
	language *gts.Language
	query    *gts.Query
	// collect replaces the query when a language's outline is not a list of named declarations, as Make's rules are.
	collect func(*gts.Node, *gts.Language, []byte) []syntaxDeclaration
}

type grammarLoader func() (grammar, error)

func loadMakeGrammar() (grammar, error) {
	lang := makefile.Language()
	return grammar{language: lang, collect: makeOutline}, nil
}

var treeLanguages = func() map[string]grammarLoader {
	out := make(map[string]grammarLoader, len(DeclarationQueries)+1)
	for ext := range DeclarationQueries {
		ext := ext
		out[ext] = func() (grammar, error) {
			g, err := LoadGrammar(ext)
			return grammar{ext: ext, language: g.Language, query: g.Query}, err
		}
	}
	out[".mk"] = sync.OnceValues(loadMakeGrammar)
	return out
}()

func treeDeclarations(ctx context.Context, g grammarLoader, src []byte) ([]declaration, bool, error) {
	loaded, err := g()
	if err != nil {
		return nil, false, err
	}
	analyzed, err := Analyze(ctx, Grammar{Language: loaded.language, Query: loaded.query}, src)
	if err != nil {
		return nil, false, err
	}
	defer analyzed.Close()
	root, lang, cursor := analyzed.Root, loaded.language, analyzed.Cursor
	var found []syntaxDeclaration
	if loaded.collect != nil {
		found = loaded.collect(root, lang, src)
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
	return nestDeclarations(found), analyzed.Partial(), nil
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
	// One declaration, two queries: the field arm and the method arm can
	// both match the same declarator. The later kind (method) wins, and the
	// duplicate span renders once.
	deduped := make([]syntaxDeclaration, 0, len(found))
	type spanName struct {
		lo, hi int
		name   string
	}
	seen := make(map[spanName]bool, len(found))
	for _, d := range found {
		key := spanName{int(d.span.StartByte), int(d.span.EndByte), d.name}
		if seen[key] {
			// The same declaration matched two arms (a field arm and a
			// method arm on the same declarator); the later kind wins.
			deduped[len(deduped)-1] = d
			continue
		}
		seen[key] = true
		deduped = append(deduped, d)
	}
	found = deduped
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
