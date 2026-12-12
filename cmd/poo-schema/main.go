// Command poo-schema regenerates the published JSON Schema of the wire
// protocol at docs/public/schema/poo-protocol-v1.schema.json.
//
// The schema is generated from the types in wire/protocol, and the
// test in internal/genschema fails when the checked-in file drifts
// from them, so a protocol change runs this command in the same change.
package main

import (
	"fmt"
	"os"

	"github.com/sdougbrown/poo/internal/genschema"
)

func main() {
	schema, err := genschema.Generate()
	if err != nil {
		fmt.Fprintln(os.Stderr, "poo-schema:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(genschema.SchemaPath, schema, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "poo-schema:", err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s\n", genschema.SchemaPath)
}
