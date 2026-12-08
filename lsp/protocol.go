package lsp

import (
	"net/url"
	"path/filepath"
	"strings"
)

// Location is the protocol's location: a file, and a range in it.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// Range is a start and end position in one document.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Position is a zero-based line and character offset.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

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

// pathToURI renders a filesystem path as a file URI the way the
// protocol's examples show them.
func pathToURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path}
	return u.String()
}

// URIToPath resolves a file URI back to a filesystem path, and whether
// it names one. A non-file URI is not a file the tree holds.
func URIToPath(uri string) (string, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	return u.Path, true
}
