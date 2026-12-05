// Package schema holds the settings schema as data: the umpire schema the
// settings check is generated from, embedded so a reader outside config — a
// view host's settings form, a client in another language — evaluates the same
// rules without linking the settings package and everything it builds.
//
// The package embeds the file and nothing else, and imports the standard
// library only.
package schema

import _ "embed"

// Settings is the settings schema: one field per settings leaf, the conditions
// the rules turn on, and the rules themselves. config's generated check is
// built from the same file.
//
//go:embed settings.umpire.json
var Settings []byte
