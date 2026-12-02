package codegraph

import (
	"fmt"
	"os"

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
}

func set(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

// treeRefs answers refs and callers for one tree-sitter language file by
// walking the parse tree. Every row is a name-based candidate: the walk sees
// names, not bindings.
func treeRefs(path, ext, symbol, verb, base string) ([]row, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > outline.MaxFileBytes {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", outline.MaxFileBytes, displayPath(path, base))
	}
	g, err := outline.LoadGrammar(ext)
	if err != nil {
		return nil, err
	}
	vocab, ok := treeRefVocabularies[vocabKey(ext)]
	if !ok {
		return nil, fmt.Errorf("no reference vocabulary for %s", ext)
	}
	parser := gts.NewParser(g.Language)
	tree, _ := parser.ParseStrict(data)
	if tree != nil {
		defer tree.Release()
	}
	if tree == nil || tree.RootNode() == nil {
		return nil, fmt.Errorf("parse failed")
	}
	rel := displayPath(path, base)
	var rows []row
	collectTreeRefs(tree.RootNode(), nil, g.Language, vocab, data, symbol, verb, rel, "-", &rows)
	return dedup(rows), nil
}

// collectTreeRefs walks one node. parent is the node's parent; fn names the
// function scope the node sits in, "-" at file level.
func collectTreeRefs(n, parent *gts.Node, lang *gts.Language, vocab treeRefVocabulary, src []byte, symbol, verb, rel, fn string, rows *[]row) {
	if n == nil {
		return
	}
	kind := n.Type(lang)

	// A scope node renames the current function scope when it names one of
	// its own. A declarator names a scope only when it initialises a
	// function value; an anonymous function or a plain initialiser keeps
	// the enclosing name.
	if vocab.scopes[kind] {
		if name := n.ChildByFieldName("name", lang); name != nil {
			if kind != "variable_declarator" || isFunctionValueNode(n, lang) {
				fn = name.Text(src)
			}
		}
	}

	if vocab.idents[kind] && n.Text(src) == symbol && !isTreeDeclarationName(n, parent, lang) {
		called := treeCallPosition(n, parent, lang, vocab)
		switch verb {
		case "refs":
			*rows = append(*rows, row{path: rel, first: int(n.StartPoint().Row) + 1, kind: rowKind(called), name: fn})
		case "callers":
			if called && fn != "-" {
				*rows = append(*rows, row{path: rel, first: int(n.StartPoint().Row) + 1, kind: "call", name: fn})
			}
		}
	}

	for i := 0; i < n.ChildCount(); i++ {
		collectTreeRefs(n.Child(i), n, lang, vocab, src, symbol, verb, rel, fn, rows)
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
// declaration, so refs skip the defining site. A grammar points at its
// declared name with the parent's name field.
func isTreeDeclarationName(n, parent *gts.Node, lang *gts.Language) bool {
	if parent == nil {
		return false
	}
	name := parent.ChildByFieldName("name", lang)
	return name != nil && name == n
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
	}
	return ""
}
