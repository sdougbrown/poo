// Package wire holds the language-server protocol's answer vocabulary:
// the locations and rows the answers travel in, and the URI conversion
// between the protocol's spellings and the filesystem's.
//
// The client copies the server's values into these shapes, and the
// readers over them — the settings layer's locator seam among them —
// name the same ones. The package imports the standard library alone,
// so a reader of the answers names them without linking the client
// that speaks the protocol.
package wire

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

// Answer is one resolved row the locator returns: a location, the
// protocol's symbol kind, and the symbol's own name.
type Answer struct {
	Loc  Location
	Kind int
	Name string
	// Server is the manifest name of the server that resolved the row.
	Server string
}

// PathToURI renders a filesystem path as a file URI the way the
// protocol's examples show them.
func PathToURI(path string) string {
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
