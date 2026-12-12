//go:build !conformanceext

package main

import (
	"github.com/sdougbrown/poo/wire"
)

// linkedExtension returns the wire extension `poo serve` links, or nil for the
// stock binary. The conformance build links one, so the suite proves the
// extension seam against a real binary.
func linkedExtension() wire.Extension {
	return nil
}
