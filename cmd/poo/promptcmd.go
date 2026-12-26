package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/skill"
)

func writeToolDefinitions(stdout, stderr io.Writer, data []byte) exit {
	if _, err := stdout.Write(append(data, '\n')); err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{operationalExitCode}
	}
	return exit{}
}

// promptOptions are the flags of `poo prompt`.
type promptOptions struct {
	sharedFlags
	// projectPrompt includes the working directory's project
	// instructions in the prompt.
	projectPrompt bool
	// pretty formats the prompt with section headers and summarized
	// skills for human reading instead of the raw wire prompt.
	pretty                  bool
	includeTools, toolsOnly bool
}

// bind reads the prompt command's flags out of a parsed invocation.
func (o *promptOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
	o.projectPrompt = inv.Bools["project-prompt"]
	o.pretty = inv.Bools["pretty"]
	o.includeTools = inv.Bools["include-tools"]
	o.toolsOnly = inv.Bools["tools-only"]
}

// handlePrompt executes `poo prompt`.
//
// By default it prints the rendered system prompt a session would send to
// the model, from the binary's and profile's tools. The core tools a session
// registers at construction (jobs, feeds, scripts) are
// not in the preview, and neither are their prompt sections. With --pretty
// it formats each section under a header and summarizes the skill catalog
// for reading.
func handlePrompt(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o promptOptions
	o.bind(inv)
	if o.toolsOnly && (o.includeTools || o.pretty) {
		fmt.Fprintln(stderr, "poo prompt: --tools-only cannot be combined with --include-tools or --pretty")
		return exit{usageExitCode}
	}
	if err := o.checkUnmatched(); err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{usageExitCode}
	}

	settings, err := o.settings("")
	if err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{usageExitCode}
	}
	workDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{operationalExitCode}
	}
	overrides, err := o.overrides()
	if err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{usageExitCode}
	}
	overrides.ProjectPrompt = o.projectPrompt
	opts := pooOptions(settings, config.EnvOverrides(overrides), workDir).BuildOptions()
	opts.Askers = []string{"decide"}
	opts.NoChatModel = true
	runtime, err := config.Build(opts)
	if err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{usageExitCode}
	}
	reportSettingsWarnings(stderr, "poo prompt", settings)
	var definitions []byte
	if o.toolsOnly || o.includeTools {
		specs, err := core.PreviewTools(runtime.Options)
		if err == nil {
			definitions, err = json.MarshalIndent(specs, "", "  ")
		}
		if err != nil {
			fmt.Fprintf(stderr, "poo prompt: %v\n", err)
			return exit{operationalExitCode}
		}
		if o.toolsOnly {
			return writeToolDefinitions(stdout, stderr, definitions)
		}
	}
	model := runtime.Options.Model
	edits, err := runtime.SessionPrompt(workDir)
	if err != nil {
		fmt.Fprintf(stderr, "poo prompt: %v\n", err)
		return exit{usageExitCode}
	}
	runtime.Options.Prompt = append(runtime.Options.Prompt, edits...)
	runtime.Options.Prompt = append(runtime.Options.Prompt, promptMutation(runtime, model))

	// The build rendered the prompt; the sections the command adds after
	// it are its own fixed templates, so the render cannot fail here.
	builder := core.PromptBuilder(runtime.Options)
	if !o.pretty {
		_, _ = io.WriteString(stdout, builder.Render())
	} else {
		writePrettyPrompt(stdout, builder.Sections(), runtime.Skills)
	}
	if o.includeTools {
		fmt.Fprintln(stdout, "\n--- tools ---")
		return writeToolDefinitions(stdout, stderr, definitions)
	}
	return exit{}
}

// writePrettyPrompt writes the sections under readable headers, replacing the
// default skills catalog XML with the skill set's compact summary.
func writePrettyPrompt(w io.Writer, sections []prompt.SectionText, skills *skill.Set) {
	for _, section := range sections {
		text := section.Text
		if section.Name == skill.SectionName && skills != nil && skills.Len() > 0 && text == skills.Section() {
			text = skills.Summary()
		}
		fmt.Fprintf(w, "--- %s ---\n%s\n", section.Name, text)
	}
}
