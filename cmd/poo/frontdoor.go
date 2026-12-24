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

// frontDoorNames returns the linked interfaces in display order: tui first
// when linked, followed by the remaining linked doors sorted by name.
func frontDoorNames() []string {
	names := make([]string, 0, len(frontDoors))
	if _, ok := frontDoors["tui"]; ok {
		names = append(names, "tui")
	}
	var rest []string
	for name := range frontDoors {
		if name != "tui" {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append(names, rest...)
}

// runUI executes a bare `poo`.
//
// The settings resolve the way every command's do: the explicit file, the
// environment's, or the user's and the project's merged. The interface the
// settings name — or, without them, the binary's default — resolves them the
// same way, so the session it opens reads what was read here.
func runUI() int {
	return runUIWith(nil)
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
	if err := o.transportConflict(); err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	if o.cont && o.resume != "" {
		fmt.Fprintf(os.Stderr, "poo: %v\n", errContinueResume)
		return usageExitCode
	}
	paths, settings, err := frontDoorSettings(o.settingsFile, o.workingDir, o.strictSettings)
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	// The interface discovers the settings on its own: a --settings added
	// here would load one file where discovery merges two, and would ask an
	// attaching interface to configure a running server. Only a file the
	// welcome flow writes is named.
	var written string
	if !o.mayAttach(settings) && len(extra) == 0 && len(paths) == 0 {
		// Nothing is configured, so the welcome flow asks for what a
		// session needs and writes the settings file that records it. A
		// run with no terminal to ask on is refused with the commands
		// that do the same work on their own. A repl that starts and
		// fails a moment later is no answer.
		if !interactive() {
			fmt.Fprintln(os.Stderr, "poo: nothing is configured yet: run `poo` from a terminal to set it up, or `poo login` and then `poo init --yes`")
			return operationalExitCode
		}
		var ok bool
		written, ok = runWelcome(settings, os.Stdout, os.Stderr)
		if !ok {
			return operationalExitCode
		}
		// The interface is the one the new file names, not the one the
		// settings resolved before it existed.
		if settings, err = config.LoadMerged([]string{written}, o.strictSettings); err != nil {
			fmt.Fprintf(os.Stderr, "poo: %v\n", err)
			return usageExitCode
		}
	}
	name, err := pickUI(settings, defaultUI, frontDoors)
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo: %v\n", err)
		return usageExitCode
	}
	return run(frontDoorLine(name, written, o.settingsFile != "", extra))
}

// frontDoorSettings resolves the settings a front-door invocation runs
// under, honoring --strict-settings. As with other commands, the
// directory is resolved before the settings, so discovery walks up from
// where the line's own --working-dir points, not from this process's
// directory.
func frontDoorSettings(settingsFile, workingDir string, strictSettings bool) ([]string, *config.Settings, error) {
	wd, err := workingDirectory(workingDir)
	if err != nil {
		return nil, nil, err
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

// Session and transport flags select the configured interactive interface.
func frontDoorAlias(args []string) ([]string, bool) {
	flag, _, _ := strings.Cut(args[0], "=")
	switch flag {
	case "-c", "--continue", "--resume", "--attach", "--server", "--standalone":
		return args, true
	}
	return nil, false
}

// frontDoorLine is the argv a bare invocation dispatches: the interface
// the settings named, and the settings file when the front door wrote one.
//
// A line that spells --settings carries it through, and one prepended here
// would be a second answer to a question the person already answered.
// explicitGiven reports the parse found one.
func frontDoorLine(name, writtenPath string, explicitGiven bool, extra []string) []string {
	args := []string{name}
	if !explicitGiven && writtenPath != "" {
		args = append(args, "--settings", writtenPath)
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
