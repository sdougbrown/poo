package main

import (
	"context"
	"io"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/tui"
)

// tuiLong is the help body of `poo tui`.
const tuiLong = `The fullscreen interface takes the same flags as poo repl, and starts a poo
serve with them. The transcript fills the terminal, the editor sits below it,
and the session's chrome — the model, its context, the jobs and feeds — is the
server's view surface when the binary links one.

Against a server with no view host the interface still works: it evaluates the
base intents itself, draws its own footer, and enter submits a prompt when the
session is idle and steers a run when it is active. The settings' ui: tui makes
this the interface a bare poo and poo -c launch.`

// runTUI starts the fullscreen interface. The tests replace it to read the
// session a line resolved without a terminal to draw on.
var runTUI = tui.Run

// tuiCommand declares `poo tui`, the binary's fullscreen front door.
func tuiCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "tui",
		Short: "A fullscreen session in the terminal (jobs panel, host chrome)",
		Long:  tuiLong,
		Flags: append(serveFlagSpecs(), reopenFlagSpecs()...),
		Handle: func(_ context.Context, inv clicontract.Invocation, cmdStderr io.Writer) (any, error) {
			return handleTUI(inv, stdout, cmdStderr), nil
		},
	}
}

// handleTUI executes `poo tui`.
//
// The line is the repl's: the same flags, the same settings and the same two
// ways to reopen a session, resolved by the same code, so a line one door
// refuses is a line the other refuses in the same words.
func handleTUI(inv clicontract.Invocation, _ io.Writer, stderr io.Writer) exit {
	var o replOptions
	o.bind(inv)
	session, code, ok := o.resolve(inv, "poo tui", stderr)
	if !ok {
		return code
	}
	return exit{runTUI(tui.Options{
		ServerArgs: session.serverArgs,
		WorkingDir: session.workingDir,
		ResumeID:   session.resumeID,
	})}
}
