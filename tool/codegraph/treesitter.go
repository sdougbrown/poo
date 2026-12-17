package codegraph

import (
	"fmt"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/sdougbrown/poo/tool/outline"
)

// treeRefVocabulary is one language's walk vocabulary: the node types that
// introduce a named function scope, and the node types that can carry a call.
// Both are grammar spellings, so they live beside the walker.
type treeRefVocabulary struct {
	scopes  map[string]bool // nodes that may name a function scope
	idents  map[string]bool // node types that can name a symbol
	callers map[string]bool // call node types
	members map[string]bool // member node types whose parent may be a call
	// scopeNameField names the field a scope's name sits in; "name" almost
	// everywhere, "declarator" in C and C++, where the grammar folds the
	// name into a declarator node.
	scopeNameField string
	// declRoots lists the node types a declaration hangs from. When set,
	// an identifier whose ancestors reach a root before any statement is
	// a declaration; when empty, the parent's name field decides.
	declRoots map[string]bool
}

var treeRefVocabularies = map[string]treeRefVocabulary{
	"python": {
		scopes:  set("function_definition"),
		idents:  set("identifier"),
		callers: set("call"),
		members: set("attribute"),
	},
	"typescript": {
		scopes:  set("function_declaration", "method_definition", "generator_function_declaration", "variable_declarator"),
		idents:  set("identifier", "property_identifier", "type_identifier"),
		callers: set("call_expression"),
		members: set("member_expression"),
	},
	"javascript": {
		scopes:  set("function_declaration", "method_definition", "generator_function_declaration", "variable_declarator"),
		idents:  set("identifier", "property_identifier"),
		callers: set("call_expression"),
		members: set("member_expression"),
	},
	"rust": {
		scopes:  set("function_item"),
		idents:  set("identifier", "type_identifier"),
		callers: set("call_expression"),
		members: set("field_expression"),
	},
	"c": {
		scopes:         set("function_definition"),
		idents:         set("identifier", "field_identifier", "type_identifier"),
		callers:        set("call_expression"),
		members:        set("field_expression"),
		scopeNameField: "declarator",
		declRoots:      set("function_definition", "declaration", "type_definition", "struct_specifier", "union_specifier", "enum_specifier", "preproc_def", "preproc_function_def", "field_declaration"),
	},
	"cpp": {
		scopes:         set("function_definition"),
		idents:         set("identifier", "field_identifier", "type_identifier", "namespace_identifier"),
		callers:        set("call_expression"),
		members:        set("field_expression"),
		scopeNameField: "declarator",
		declRoots:      set("function_definition", "declaration", "type_definition", "struct_specifier", "union_specifier", "enum_specifier", "preproc_def", "preproc_function_def", "field_declaration", "class_specifier", "namespace_definition", "alias_declaration"),
	},
}

func set(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

func cppMemberIsMethod(n *gts.Node, lang *gts.Language) bool {
	method := false
	for n != nil {
		switch n.Type(lang) {
		case "function_declarator":
			method = true
			n = n.ChildByFieldName("declarator", lang)
		case "pointer_declarator", "reference_declarator", "array_declarator":
			method = false
			n = n.ChildByFieldName("declarator", lang)
		case "parenthesized_declarator":
			var child *gts.Node
			for i := 0; i < n.ChildCount(); i++ {
				c := n.Child(i)
				if c.Type(lang) != "(" && c.Type(lang) != ")" {
					child = c
					break
				}
			}
			n = child
		default:
			return method
		}
	}
	return method
}

// treeRefs answers refs and callers for one tree-sitter language file by
// walking the parse tree. Every row is a name-based candidate: the walk sees
// names, not bindings.
func treeRefsData(path, ext, symbol, verb, base string, data []byte) ([]row, error) {
	rel := displayPath(path, base)
	var rows []row
	_, err := visitTreeRefs(ext, symbol, data, func(_ string, r row) {
		if includeTreeRef(verb, r) {
			r.path = rel
			rows = append(rows, r)
		}
	})
	return dedup(rows), err
}

func includeTreeRef(verb string, r row) bool {
	return verb == "refs" || (r.kind == "call" && r.name != "-")
}

func visitTreeRefs(ext, symbol string, data []byte, emit func(string, row)) (complete bool, err error) {
	g, err := outline.LoadGrammar(ext)
	if err != nil {
		return false, err
	}
	vocab, ok := treeRefVocabularies[vocabKey(ext)]
	if !ok {
		return false, fmt.Errorf("no reference vocabulary for %s", ext)
	}
	parser := gts.NewParser(g.Language)
	tree, parseErr := parser.ParseStrict(data)
	if tree != nil {
		defer tree.Release()
	}
	if tree == nil || tree.RootNode() == nil {
		return false, fmt.Errorf("parse failed")
	}
	collectTreeRefs(tree.RootNode(), nil, g.Language, vocab, data, symbol, "-", emit)
	return parseErr == nil, nil
}

// collectTreeRefs walks one node. parent is the node's parent; fn names the
// function scope the node sits in, "-" at file level.
func collectTreeRefs(n, parent *gts.Node, lang *gts.Language, vocab treeRefVocabulary, src []byte, symbol, fn string, emit func(string, row)) {
	if n == nil {
		return
	}
	kind := n.Type(lang)

	// A scope node renames the current function scope when it names one of
	// its own. A declarator names a scope only when it initialises a
	// function value; an anonymous function or a plain initialiser keeps
	// the enclosing name.
	if vocab.scopes[kind] {
		field := vocab.scopeNameField
		if field == "" {
			field = "name"
		}
		if name := n.ChildByFieldName(field, lang); name != nil {
			switch {
			case kind == "variable_declarator":
				if isFunctionValueNode(n, lang) {
					fn = treeIdentText(name, lang, src)
				}
			case field == "declarator":
				fn = treeIdentText(name, lang, src)
			default:
				fn = name.Text(src)
			}
		}
	}

	if vocab.idents[kind] {
		name := n.Text(src)
		if (symbol == "" || name == symbol) && !isTreeDeclarationName(n, parent, lang, vocab) {
			emit(name, row{first: int(n.StartPoint().Row) + 1, kind: rowKind(treeCallPosition(n, parent, lang, vocab)), name: fn})
		}
	}

	for i := 0; i < n.ChildCount(); i++ {
		collectTreeRefs(n.Child(i), n, lang, vocab, src, symbol, fn, emit)
	}
}

func rowKind(called bool) string {
	if called {
		return "call"
	}
	return "ref"
}

// isFunctionValueNode reports whether the node's value child is a function,
// so the declarator names one.
func isFunctionValueNode(declarator *gts.Node, lang *gts.Language) bool {
	value := declarator.ChildByFieldName("value", lang)
	if value == nil {
		return false
	}
	switch value.Type(lang) {
	case "arrow_function", "function", "function_expression", "generator_function":
		return true
	}
	return false
}

// isTreeDeclarationName reports whether the identifier names its own
// declaration, so refs skip the defining site.
//
// Where the vocabulary declares roots (C, C++), the climb checks each
// ancestor's name field: an identifier inside the name subtree of a root is
// a declaration, and one inside any other field — a call's function, an
// initialiser's value, a body — is a use. Where it does not, the parent's
// name field decides, as the grammars point at declared names directly.
func isTreeDeclarationName(n, parent *gts.Node, lang *gts.Language, vocab treeRefVocabulary) bool {
	if len(vocab.declRoots) == 0 {
		if parent == nil {
			return false
		}
		name := parent.ChildByFieldName("name", lang)
		return name != nil && name == n
	}
	for cur := n.Parent(); cur != nil; cur = cur.Parent() {
		nameNode := cur.ChildByFieldName(vocab.scopeNameField, lang)
		if nameNode == nil {
			continue
		}
		if withinSubtree(nameNode, n) {
			return vocab.declRoots[cur.Type(lang)]
		}
		return false
	}
	return false
}

// withinSubtree reports whether node b's span sits inside node a's.
func withinSubtree(a, b *gts.Node) bool {
	return a.StartByte() <= b.StartByte() && b.EndByte() <= a.EndByte()
}

// treeCallPosition reports whether the identifier sits in call position:
// directly as its call's function child, or as the tail of a member
// expression that is one.
func treeCallPosition(n, parent *gts.Node, lang *gts.Language, vocab treeRefVocabulary) bool {
	if parent == nil {
		return false
	}
	if vocab.callers[parent.Type(lang)] && parent.ChildByFieldName("function", lang) == n {
		return true
	}
	if !vocab.members[parent.Type(lang)] {
		return false
	}
	grand := parent.Parent()
	if grand == nil {
		return false
	}
	return vocab.callers[grand.Type(lang)] && grand.ChildByFieldName("function", lang) == parent
}

// vocabKey maps a file extension to its reference vocabulary. The tree
// grammar keys are finer than the walk needs.
func vocabKey(ext string) string {
	switch ext {
	case ".py", ".pyi":
		return "python"
	case ".ts", ".mts", ".cts", ".tsx":
		return "typescript"
	case ".js", ".mjs", ".cjs", ".jsx":
		return "javascript"
	case ".rs":
		return "rust"
	case ".c":
		return "c"
	case ".C", ".h", ".cc", ".cpp", ".cxx", ".c++", ".hh", ".hpp", ".hxx", ".h++":
		return "cpp"
	}
	return ""
}
