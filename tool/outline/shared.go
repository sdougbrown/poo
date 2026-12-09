// Package outline lists declarations from source files without running commands.
package outline

import (
	"sync"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/c"
	"github.com/odvcencio/gotreesitter/grammars/cpp"
	"github.com/odvcencio/gotreesitter/grammars/javascript"
	"github.com/odvcencio/gotreesitter/grammars/python"
	"github.com/odvcencio/gotreesitter/grammars/rust"
	"github.com/odvcencio/gotreesitter/grammars/tsx"
	"github.com/odvcencio/gotreesitter/grammars/typescript"
)

// DeclarationQueries are the tree-sitter declaration queries the
// declaration readers share, keyed by file extension. codegraph reads
// them to trace one symbol across the tree, and its outline verb reads
// them to list one file's declarations. One table, so the two verbs
// answer the same defs question the same way.
//
// The queries capture the declared name as @name and the declaration node
// as @function, @class, and the other kind names. A grammar that folds a
// declaration's name into a declarator (C, C++) captures the whole
// declarator; the consumer resolves the identifier inside it.
// MaxFileBytes is the largest source file the declaration readers read.
const MaxFileBytes = 1 << 20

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

const javascriptDeclarations = `
(function_declaration name: (identifier) @name) @function
(generator_function_declaration name: (identifier) @name) @function
(variable_declarator name: (identifier) @name
  value: [(arrow_function) (function_expression)]) @function
(class_declaration name: (identifier) @name) @class
(method_definition name: (property_identifier) @name) @method
`

const rustDeclarations = `
(function_item name: (identifier) @name) @function
(function_signature_item name: (identifier) @name) @prototype
(impl_item type: (_) @name) @impl
(trait_item name: (type_identifier) @name) @trait
(struct_item name: (type_identifier) @name) @struct
(enum_item name: (type_identifier) @name) @enum
(union_item name: (type_identifier) @name) @union
(type_item name: (type_identifier) @name) @type
(mod_item name: (identifier) @name) @module
(foreign_mod_item (extern_modifier (string_literal) @name)) @extern
`

const cDeclarations = `
(function_definition declarator: (_) @declarator) @function
(declaration declarator: (_) @declarator) @prototype
(type_definition declarator: (_) @declarator) @type
(struct_specifier name: (type_identifier) @name body: (_)) @struct
(union_specifier name: (type_identifier) @name body: (_)) @union
(enum_specifier name: (type_identifier) @name body: (_)) @enum
(field_declaration declarator: (_) @declarator) @field
(preproc_def name: (identifier) @name) @macro
(preproc_function_def name: (identifier) @name) @macro
`

const cppDeclarations = cDeclarations + `
(field_declaration declarator: (_) @declarator) @method
(class_specifier name: (_) @name body: (_)) @class
(namespace_definition name: (_) @name body: (_)) @namespace
(alias_declaration name: (type_identifier) @name) @type
`

var DeclarationQueries = map[string]string{
	".ts":  typescriptDeclarations,
	".mts": typescriptDeclarations,
	".cts": typescriptDeclarations,
	".tsx": typescriptDeclarations,
	".js":  javascriptDeclarations,
	".mjs": javascriptDeclarations,
	".cjs": javascriptDeclarations,
	".jsx": javascriptDeclarations,
	".py":  pythonDeclarations,
	".pyi": pythonDeclarations,
	".rs":  rustDeclarations,
	".c":   cDeclarations,
	".h":   cppDeclarations,
	".C":   cppDeclarations, ".cc": cppDeclarations, ".cpp": cppDeclarations,
	".cxx": cppDeclarations, ".c++": cppDeclarations,
	".hh": cppDeclarations, ".hpp": cppDeclarations, ".hxx": cppDeclarations,
	".h++": cppDeclarations,
}

// languages loads the grammar a query compiles against, by file extension.
var languages = map[string]func() *gts.Language{
	".ts": typescript.Language, ".mts": typescript.Language, ".cts": typescript.Language,
	".tsx": tsx.Language,
	".js":  javascript.Language, ".mjs": javascript.Language,
	".cjs": javascript.Language, ".jsx": javascript.Language,
	".py": python.Language, ".pyi": python.Language,
	".rs": rust.Language,
	".c":  c.Language,
	".h":  cpp.Language,
	".C":  cpp.Language, ".cc": cpp.Language, ".cpp": cpp.Language,
	".cxx": cpp.Language, ".c++": cpp.Language,
	".hh": cpp.Language, ".hpp": cpp.Language, ".hxx": cpp.Language,
	".h++": cpp.Language,
}

// Grammar is one language's parser and compiled declaration query.
type Grammar struct {
	Language *gts.Language
	Query    *gts.Query
}

// compiled holds one OnceValues loader per extension.
var compiled = func() map[string]func() (Grammar, error) {
	out := make(map[string]func() (Grammar, error), len(DeclarationQueries))
	for ext, definitions := range DeclarationQueries {
		load := languages[ext]
		def := definitions
		out[ext] = sync.OnceValues(func() (Grammar, error) {
			lang := load()
			query, err := gts.NewQuery(def, lang)
			return Grammar{Language: lang, Query: query}, err
		})
	}
	return out
}()

// LoadGrammar compiles the extension's declaration query against its
// grammar, once per extension per process. A query that fails to compile
// returns the error on every call, so a broken table is loud, not silent.
func LoadGrammar(ext string) (Grammar, error) {
	load, ok := compiled[ext]
	if !ok {
		return Grammar{}, &UnknownExtensionError{Extension: ext}
	}
	return load()
}

// UnknownExtensionError names an extension the table does not carry.
type UnknownExtensionError struct{ Extension string }

func (e *UnknownExtensionError) Error() string {
	return "outline: no declaration query for " + e.Extension
}
