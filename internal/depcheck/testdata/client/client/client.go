// Package client is a fixture: it imports a package beside it, which breaks
// the rule that the client package holds the standard library and the wire
// contract and nothing else of the module.
package client

import "example.com/poo/depcheck/client/client/extra"

// Name is the extra's value.
var Name = extra.Name
