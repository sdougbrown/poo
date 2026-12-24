package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config/schema"
)

// schemaLong is the help body of `poo schema`.
const schemaLong = `The command prints the settings schema embedded in the binary. It needs no
settings file, no network, and no model.

By default it prints the schema JSON. --keys prints the settings leaf keys,
one dotted key per line, sorted.`

// schemaCommand declares `poo schema`.
func schemaCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "schema",
		Short: "Print the embedded settings schema",
		Long:  schemaLong,
		Flags: []clicontract.Flag{
			{Name: "keys", Kind: clicontract.Bool, Usage: "Print the sorted settings leaf keys"},
		},
		Handle: func(_ context.Context, inv clicontract.Invocation, cmdStderr io.Writer) (any, error) {
			return handleSchema(inv, stdout, cmdStderr), nil
		},
	}
}

// handleSchema executes `poo schema`.
func handleSchema(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	if inv.Bools["keys"] {
		keys, err := schemaKeys(schema.Settings)
		if err != nil {
			fmt.Fprintf(stderr, "poo schema: %v\n", err)
			return exit{operationalExitCode}
		}
		for _, key := range keys {
			if _, err := fmt.Fprintln(stdout, key); err != nil {
				fmt.Fprintf(stderr, "poo schema: %v\n", err)
				return exit{operationalExitCode}
			}
		}
		return exit{}
	}
	if _, err := stdout.Write(schema.Settings); err != nil {
		fmt.Fprintf(stderr, "poo schema: %v\n", err)
		return exit{operationalExitCode}
	}
	if len(schema.Settings) == 0 || schema.Settings[len(schema.Settings)-1] != '\n' {
		if _, err := fmt.Fprintln(stdout); err != nil {
			fmt.Fprintf(stderr, "poo schema: %v\n", err)
			return exit{operationalExitCode}
		}
	}
	return exit{}
}

// schemaKeys parses the embedded schema and returns the sorted leaf keys its
// fields table declares.
func schemaKeys(raw []byte) ([]string, error) {
	var declared struct {
		Fields map[string]json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(raw, &declared); err != nil {
		return nil, err
	}
	if len(declared.Fields) == 0 {
		return nil, fmt.Errorf("the settings schema declares no fields")
	}
	keys := make([]string, 0, len(declared.Fields))
	for key := range declared.Fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}
