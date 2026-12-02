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
// declaration tools share, keyed by file extension. outline reads them to
// list one file's declarations; codegraph reads them to trace one symbol
// across the tree. One table, so the two tools answer the same defs
// question the same way.
//
// The queries capture the declared name as @name and the declaration node
// as @function, @class, and the other kind names. A grammar that folds a
// declaration's name into a declarator (C, C++) captures the whole
// declarator; the consumer resolves the identifier inside it.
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
