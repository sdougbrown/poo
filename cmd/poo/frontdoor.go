package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
)

// The ui setting names the interface a bare invocation of the binary
// launches. A binary links the interfaces it offers, and the settings
// name the one to launch: `ui` in the settings file the command
// resolves. A binary with none linked, or a name it does not offer,
// refuses the bare invocation.
const defaultUI = "repl"

// frontDoors are the interfaces this binary links: the name a bare
// invocation may launch, and the command that launch dispatches.
//
// The two are one entry, so an interface cannot be declared without being
// launchable or launchable without being declared: the declaration in
// app.go takes its commands from this map.
var frontDoors = map[string]func(io.Writer) *clicontract.Command{
	"repl": replCommand,
	"tui":  tuiCommand,
}

// runUI executes a bare `poo`.
//
// The settings resolve the way every command's do: the explicit file, the
// environment's, the project's, or the user's. The interface the
// settings name — or, without them, the binary's default — runs with the
// settings file, so the session it opens reads what it read.
func runUI() int {
	path, settings, err := frontDoorSettings("", "", false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	if path == "" {
		// Nothing is configured, so the welcome flow asks for what a
		// session needs and writes the settings file that records it. A
		// run with no terminal to ask on is refused with the commands
		// that do the same work on their own. A repl that starts and
		// fails a moment later is no answer.
		if !interactive() {
			fmt.Fprintln(os.Stderr, "poo: nothing is configured yet: run `poo` from a terminal to set a sign-in and a chat model up, or `poo login` and a settings file on their own")
			return operationalExitCode
		}
		written, ok := runWelcome(settings, os.Stdout, os.Stderr)
		if !ok {
			return operationalExitCode
		}
		path = written
	}
	name, err := pickUI(settings, defaultUI, frontDoors)
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	return run(frontDoorLine(name, path, false, nil))
}

// runUIWith executes the front door with the words the invocation added
// to it: `poo -c` and `poo --resume <id>` are `poo repl --continue` and
// `poo repl --resume <id>`, `poo tui --continue` and `poo tui --resume <id>`
// when the settings name the fullscreen interface, and the rest of the line
// goes with them.
//
// The words are also where the settings come from: a line that names the
// settings file or the working directory launches the interface with it,
// so `poo -c --working-dir <dir>` reads the settings of the directory it
// continues the session in. The settings then choose the door the way a bare
// invocation does, so a settings file that names `tui` makes `poo -c` reopen
// the session there.
func runUIWith(extra []string) int {
	o, parsed := frontDoorOptions(extra)
	if !parsed {
		// A line the interface refuses, help included, goes to the
		// binary's default door as it stands and resolves nothing first,
		// so the person reads the door's own refusal rather than a
		// settings error from here.
		return run(append([]string{defaultUI}, extra...))
	}
	// The conflict is the front door's to refuse, before the settings
	// resolve: the doors refuse the same line for the same reason,
	// and a settings error would hide it.
	if o.cont && o.resume != "" {
		fmt.Fprintf(os.Stderr, "poo: %v\n", errContinueResume)
		return usageExitCode
	}
	path, settings, err := frontDoorSettings(o.settingsFile, o.workingDir, o.strictSettings)
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	name, err := pickUI(settings, defaultUI, frontDoors)
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	return run(frontDoorLine(name, path, o.settingsFile != "", extra))
}

// frontDoorSettings resolves the settings a front-door invocation runs
// under, honoring --strict-settings. As with other commands, the
// directory is resolved before the settings, so discovery walks up from
// where the line's own --working-dir points, not from this process's
// directory.
func frontDoorSettings(settingsFile, workingDir string, strictSettings bool) (string, *config.Settings, error) {
	wd, err := workingDirectory(workingDir)
	if err != nil {
		return "", nil, err
	}
	return resolveSettings(settingsFile, wd, strictSettings)
}

// frontDoorOptions reads the alias's words the way the repl reads them,
// so the front door and the interface agree on what a line says: one
// parser, every spelling it accepts — the single-dash long flags and the
// `=` forms included — and its refusal for a line it cannot read.
//
// A refused line comes back unread: the interface reports it, and the
// front door resolves nothing on its behalf.
func frontDoorOptions(extra []string) (replOptions, bool) {
	inv, err := clicontract.Parse(pooApp(io.Discard), append([]string{"repl"}, extra...))
	if err != nil {
		return replOptions{}, false
	}
	var o replOptions
	o.bind(inv)
	return o, true
}

// frontDoorAlias returns the words a front-door alias carries and
// whether the invocation is one: `poo -c`, `poo --continue` and `poo
// --resume <id>` open a logged session in the repl, and the rest of the
// line is the repl's flags. Every other leading flag is not the front
// door's, so it keeps the behaviour it has.
func frontDoorAlias(args []string) ([]string, bool) {
	switch args[0] {
	case "-c", "--continue", "--resume":
		return args, true
	}
	return nil, false
}

// frontDoorLine is the argv a bare invocation dispatches: the interface
// the settings named, and the settings file itself, so the session it
// opens reads what the settings said.
//
// The settings file is the one the invocation's own words do not name: a
// line that spells --settings carries it through, and one prepended here
// would be a second answer to a question the person already answered.
// explicitGiven reports the parse found one.
func frontDoorLine(name, discoveredPath string, explicitGiven bool, extra []string) []string {
	args := []string{name}
	if !explicitGiven && discoveredPath != "" {
		args = append(args, "--settings", discoveredPath)
	}
	return append(args, extra...)
}

// pickUI decides which interface a bare invocation launches.
//
// The settings' name wins when they name one; the binary's default
// covers everything else. A name the binary does not link is an
// error that lists what it does offer.
func pickUI(settings *config.Settings, fallback string, doors map[string]func(io.Writer) *clicontract.Command) (string, error) {
	name := settings.UI
	if name == "" {
		name = fallback
	}
	if _, ok := doors[name]; ok {
		return name, nil
	}
	known := make([]string, 0, len(doors))
	for door := range doors {
		known = append(known, door)
	}
	sort.Strings(known)
	return "", fmt.Errorf("no ui %q; this binary offers: %s", name, strings.Join(known, ", "))
}
