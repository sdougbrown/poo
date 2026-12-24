package main

import (
	"context"
	"fmt"
	"io"
	"slices"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
)

// initLong is the help body of `poo init`.
const initLong = `The command writes a starter configuration into the user config directory:
settings.yaml, with roles.yaml and profiles.yaml beside it. At a terminal it
asks where models come from, which one chats, which interface opens and how
careful the session is. A flag answers its own question.

--yes asks nothing: the posture is balanced, the interface is tui, and the chat
model is --model or the first one a stored credential or environment key serves.
--model names a catalog model, or claude-agent/<id>. --dry-run prints the files
and writes nothing, and it does not sign in.

No existing file is overwritten without --force. A bare poo runs the same
questions when it finds no settings file.`

// initOptions are the answers the command line gives `poo init`.
type initOptions struct {
	posture, ui, model string
	dryRun, force, yes bool
}

// bind reads the init command's flags out of a parsed invocation.
func (o *initOptions) bind(inv clicontract.Invocation) {
	o.posture = inv.Flags["posture"]
	o.ui = inv.Flags["ui"]
	o.model = inv.Flags["model"]
	o.dryRun = inv.Bools["dry-run"]
	o.force = inv.Bools["force"]
	o.yes = inv.Bools["yes"]
}

func initCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "init",
		Short: "Write a starter configuration",
		Long:  initLong,
		Flags: []clicontract.Flag{
			{Name: "posture", Kind: clicontract.String, Usage: "Safety posture: careful, balanced or yolo (--yes default: balanced)"},
			{Name: "ui", Kind: clicontract.String, Usage: "Interface a bare poo opens: tui or repl (--yes default: tui)"},
			{Name: "dry-run", Kind: clicontract.Bool, Usage: "Print the files and write nothing"},
			{Name: "force", Kind: clicontract.Bool, Usage: "Overwrite existing settings, roles and profiles files"},
			{Name: "yes", Kind: clicontract.Bool, Usage: "Accept the defaults without asking"},
		},
		Handle: func(_ context.Context, inv clicontract.Invocation, cmdStderr io.Writer) (any, error) {
			return handleInit(inv, stdout, cmdStderr), nil
		},
	}
}

// handleInit executes `poo init`.
func handleInit(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var opts initOptions
	opts.bind(inv)
	usage := func(format string, args ...any) exit {
		fmt.Fprintf(stderr, "poo init: "+format+"\n", args...)
		return exit{usageExitCode}
	}
	if inv.Supplied["settings"] {
		return usage("--settings does not apply: the files go in the user config directory")
	}
	if opts.posture != "" && !slices.Contains([]string{postureCareful, postureBalanced, postureYolo}, opts.posture) {
		return usage("--posture %q is not careful, balanced or yolo", opts.posture)
	}
	if opts.ui != "" && !slices.Contains([]string{"tui", "repl"}, opts.ui) {
		return usage("--ui %q is not tui or repl", opts.ui)
	}
	if !opts.yes && !interactive() {
		return usage("there is no terminal to ask on: pass --yes, with --model, --posture and --ui as wanted")
	}
	if opts.yes {
		if opts.posture == "" {
			opts.posture = postureBalanced
		}
		if opts.ui == "" {
			opts.ui = "tui"
		}
	}
	// The defaults, not the discovered settings: the files being written
	// replace whatever discovery would find.
	settings, err := config.LoadDefaults()
	if err != nil {
		return usage("%v", err)
	}
	w := newWizard(settings, opts, stdout, stderr)
	path, err := w.run()
	if err != nil {
		fmt.Fprintf(stderr, "poo init: %v\n", err)
		return exit{operationalExitCode}
	}
	if path != "" {
		if found, err := config.FindSettings("", ""); err == nil && found != "" && found != path {
			fmt.Fprintf(stderr, "poo init: warning: %s takes precedence over the new settings here\n", found)
		}
	}
	return exit{}
}
