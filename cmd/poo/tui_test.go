package main

import (
	"io"
	"slices"
	"strings"
	"testing"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/repl"
)

// TestTheTUIBindsTheReplsFlags covers the fullscreen door's line: it is the
// repl's flag set, so the flags that reopen a session bind, and the server argv
// the interface is handed is the serve subcommand with the flags the line
// spelled.
func TestTheTUIBindsTheReplsFlags(t *testing.T) {
	inv, err := clicontract.Parse(pooApp(io.Discard), []string{
		"tui",
		"--continue",
		"--working-dir", "/work",
		"--ephemeral",
		"--endpoint", "http://localhost:4000/v1",
		"--model-id", "test-model",
		"--context-limit", "8192",
	})
	if err != nil {
		t.Fatalf("parsing the tui's flags: %v", err)
	}
	var o replOptions
	o.bind(inv)
	if !o.cont {
		t.Error("--continue did not bind")
	}
	if o.workingDir != "/work" {
		t.Errorf("--working-dir bound %q, want /work", o.workingDir)
	}
	if !o.ephemeral {
		t.Error("--ephemeral did not bind")
	}

	argv := o.serverArgs(inv, nil)
	if len(argv) == 0 || argv[0] != repl.ServeSubcommand {
		t.Fatalf("the server argv is %q, want the serve subcommand first", argv)
	}
	for _, want := range []string{"--ephemeral", "--endpoint=", "--model-id=", "--context-limit="} {
		found := slices.ContainsFunc(argv, func(arg string) bool { return strings.HasPrefix(arg, want) })
		if !found {
			t.Errorf("the server argv %q does not carry %s", argv, want)
		}
	}
}
