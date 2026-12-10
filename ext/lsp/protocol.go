package lsp

import (
	"encoding/json"

	"github.com/sdougbrown/poo/ext/lsp/wire"
)

// Location is the protocol's location: a file, and a range in it. The
// shapes here are the wire package's own — the vocabulary every reader
// of the answers names — aliased so the package's spellings stand.
type Location = wire.Location

// Range is a start and end position in one document.
type Range = wire.Range

// Position is a zero-based line and character offset.
type Position = wire.Position

// Answer is one resolved row the locator returns: a location, the
// protocol's symbol kind, and the symbol's own name.
type Answer = wire.Answer

// pathToURI renders a filesystem path as a file URI the way the
// protocol's examples show them.
var pathToURI = wire.PathToURI

// URIToPath resolves a file URI back to a filesystem path, and whether
// it names one. A non-file URI is not a file the tree holds.
var URIToPath = wire.URIToPath

// symbolInformation is the workspace/symbol result row.
type symbolInformation struct {
	Name     string   `json:"name"`
	Kind     int      `json:"kind"`
	Location Location `json:"location"`
}

// callHierarchyItem is one side of a call-hierarchy edge. Its URI and
// Range are the location.
type callHierarchyItem struct {
	Name           string `json:"name"`
	Kind           int    `json:"kind"`
	URI            string `json:"uri"`
	Range          Range  `json:"range"`
	SelectionRange Range  `json:"selectionRange"`
}

// documentSymbol is the spec's hierarchical outline row: its range
// spans the declaration, and its children nest inside it. The union's
// flat half is SymbolInformation, which carries the location instead.
type documentSymbol struct {
	Name           string            `json:"name"`
	Kind           int               `json:"kind"`
	Range          Range             `json:"range"`
	SelectionRange Range             `json:"selectionRange"`
	Children       []json.RawMessage `json:"children"`
}

// LocationOf returns the item's location.
func (item callHierarchyItem) LocationOf() Location {
	return Location{URI: item.URI, Range: item.Range}
}

// incomingCall is one callHierarchy/incomingCalls row. From holds the
// caller's name and range directly: the protocol folds the location
// into the item.
type incomingCall struct {
	From callHierarchyItem `json:"from"`
}
