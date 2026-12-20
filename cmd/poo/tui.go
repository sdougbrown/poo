package main

import (
	"context"
	"io"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/ui/tui"
)

// tuiLong is the help body of `poo tui`.
const tuiLong = `The fullscreen interface takes the same flags as poo repl.
The transcript fills the terminal, the editor sits below it,
and the session's chrome — the model, its context, the jobs and feeds — is the
server's view surface when the binary links one.

Against a server with no view host the interface still works: it evaluates the
base intents itself, draws its own footer, and enter submits a prompt when the
session is idle and steers a run when it is active. The settings' ui: tui makes
this the interface a bare poo and poo -c launch.

The interface captures the mouse, so the wheel scrolls the transcript;
--mouse=false leaves the mouse to the terminal's own selection. --doctor runs
the interface's startup terminal queries, prints what answered and what falls
back, and exits without starting a server.`

// runTUI starts the fullscreen interface. The tests replace it to read the
// session a line resolved without a terminal to draw on.
var runTUI = tui.Run

// runDoctor prints the terminal report. The tests replace it to see that
// --doctor reaches it and nothing else.
var runDoctor = tui.Doctor

// tuiCommand declares `poo tui`, the binary's fullscreen front door.
func tuiCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "tui",
		Short: "A fullscreen session in the terminal (jobs panel, host chrome)",
		Long:  tuiLong,
		Flags: append(doorFlagSpecs(), tuiFlagSpecs()...),
		Handle: func(_ context.Context, inv clicontract.Invocation, cmdStderr io.Writer) (any, error) {
			return handleTUI(inv, stdout, cmdStderr), nil
		},
	}
}

// tuiFlagSpecs declares the flags only the fullscreen door takes: they say how
// it uses the terminal, so the server it starts never sees them.
func tuiFlagSpecs() []clicontract.Flag {
	return []clicontract.Flag{
		{Name: "mouse", Kind: clicontract.Bool, Default: true, Usage: "Capture the mouse, so the wheel scrolls the transcript; --mouse=false leaves it to the terminal"},
		{Name: "doctor", Kind: clicontract.Bool, Usage: "Print what the terminal answered and what falls back, then exit"},
	}
}

// handleTUI executes `poo tui`.
//
// The line is the repl's: the same flags, the same settings and the same two
// ways to reopen a session, resolved by the same code, so a line one door
// refuses is a line the other refuses in the same words.
//
// --doctor reads only the terminal: it starts no server, so the line's
// session flags are not resolved for it.
func handleTUI(inv clicontract.Invocation, _ io.Writer, stderr io.Writer) exit {
	if inv.Bools["doctor"] {
		return exit{runDoctor(tui.Options{Mouse: mouseCapture(inv)})}
	}
	o := replOptions{door: doorTUI}
	o.bind(inv)
	session, code, ok := o.resolve(inv, "poo tui", stderr)
	if !ok {
		return code
	}
	return exit{runTUI(tui.Options{
		ServerArgs:      session.serverArgs,
		StartServer:     session.startServer,
		Attached:        session.startServer != nil,
		ReconnectServer: session.reconnectServer,
		Continue:        session.cont,
		Profile:         session.profile,
		Model:           session.model,
		Mode:            session.mode,
		WorkingDir:      session.workingDir,
		VerifyResumeDir: session.verifyResumeDir,
		SettingsPath:    session.settingsPath,
		SessionDir:      session.sessionDir,
		ResumeID:        session.resumeID,
		Mouse:           mouseCapture(inv),
		CopyScreen:      session.copyScreen,
	})}
}

// mouseCapture reads --mouse, which is on unless the line turns it off.
func mouseCapture(inv clicontract.Invocation) bool {
	return !inv.Supplied["mouse"] || inv.Bools["mouse"]
}
