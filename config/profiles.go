package config

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/safety/exec"
)

// HasProfile reports whether the runtime knows the name, even if settings
// make that profile unavailable to run.
func (r *Runtime) HasProfile(name string) bool {
	_, err := profile.Find(r.profileDefinitions, name)
	return err == nil
}

// Observable resolves visibility for the profile that opened the session.
// The settings decide when they say; otherwise a feed that names
// `session:observe_socket` opts the session in.
func (r *Runtime) Observable(name string) bool {
	enabled := r.resolvedProfiles[name].observe
	if enabled == nil {
		enabled = r.Settings.Observe.Enabled
	}
	if enabled != nil {
		return *enabled
	}
	return r.feedsNameObserveSocket()
}

func (r *Runtime) feedsNameObserveSocket() bool {
	if r.Feeds == nil {
		return false
	}
	for _, spec := range r.Feeds.Specs() {
		for _, binding := range spec.Env {
			if binding.Reference && binding.Scope == "session" && binding.From == exec.ObserveSocketReference {
				return true
			}
		}
	}
	return false
}

type profilePromptStep struct {
	// profileName is the custom profile that declared this step, so a
	// read failure names the field that asked for the file.
	profileName string
	// promptFile replaces the profile section when non-empty.
	promptFile string
	// promptAppendFile or promptAppend appends to the profile section.
	promptAppendFile string
	promptAppend     string
}

type resolvedProfile struct {
	workspaces       *core.WorkspaceOptions
	observe          *bool
	FeedsDefaults    *bool
	FeedsTimer       *bool
	RegistryDefaults *bool
	ModelFamily      *bool
	scriptsEnabled   *bool
	jobs             ProfileJobs
	doomLoop         DoomLoop
	// skillsDefaults is the profile chain's word on the settings' own
	// skills catalog, or nil when no profile in it sets one.
	skillsDefaults *bool
	// userPrompt is the profile chain's word on the operator's
	// instructions, or nil when no profile in it sets one.
	userPrompt    *bool
	DisabledTools []string
	// DeferredTools is the profile chain's deferred tool list, or nil when
	// no profile in it sets one. A non-nil empty slice is an explicit empty
	// list that clears top-level or inherited deferrals.
	DeferredTools      []string
	deferredToolsField string
	// mcpServers are the MCP servers the profile selects: its base
	// chain's selection followed by its own, each name once, in the order
	// of first appearance.
	mcpServers []string
	// mcpDefaults is the profile's word on the default mcp directory, or
	// nil when the chain names none.
	mcpDefaults *bool
	// lspServers are the language servers the profile selects: its base
	// chain's selection followed by its own, each name once, in the
	// order of first appearance.
	lspServers []string
	// hooks are the hooks the profile runs: its base chain's hooks
	// followed by its own, each name once, in the order of first
	// appearance, with the names the profile turned off removed.
	hooks          []string
	promptSteps    []profilePromptStep
	promptSections map[string]string
	// permissionUnmatched is the profile chain's unmatched action, or
	// nil when no profile in it sets one. A nil value inherits the
	// top-level permission.unmatched, then the linked profile's default.
	permissionUnmatched *string
	// permissionRules are the profile chain's rules, or nil when no
	// profile in it sets rules. A non-nil empty slice is the explicit
	// empty list that clears the inherited rules. Rules replace, never
	// concatenate, so the nearest profile that sets them owns the whole
	// list.
	permissionRules []Rule
	// permissionRulesField names the profile key the rules came from, so
	// a rule the build refuses names the profile that declared it.
	permissionRulesField string
	// registryPaths are the extra cli-registry manifest paths the profile
	// chain adds to cli_registry.paths, kept once each in order of first
	// appearance.
	registryPaths []string
	// feedsPaths are the extra feed manifest paths the profile chain adds
	// to feeds.paths, kept once each in order of first appearance.
	feedsPaths []string
	// registryCommands are the commands whose output is the profile's
	// cli-registry manifests, or nil when no profile in the chain names
	// any. A non-nil empty list is the explicit empty list that clears
	// the inherited commands.
	registryCommands [][]string
	// feedsCommands are the commands whose output is the profile's feed
	// manifests, resolved the way registryCommands are.
	feedsCommands [][]string
}

func (r *Runtime) resolveProfileDefinitions(opts BuildOptions) ([]profile.Profile, map[string]resolvedProfile, error) {
	names := slices.Sorted(maps.Keys(r.Settings.Profiles))
	for _, name := range names {
		field := "profiles." + name
		if name == "" {
			return nil, nil, &Error{Code: CodeInvalid, Field: "profiles", Message: "a profile name cannot be empty"}
		}
		if _, err := profile.Find(opts.Profiles, name); err == nil {
			return nil, nil, &Error{Code: CodeInvalid, Field: field, Message: "the name is already used by a linked profile"}
		}
		definition := r.Settings.Profiles[name]
		if err := validateDisabledTools(opts, field+".tools.disabled", definition.Tools.Disabled); err != nil {
			return nil, nil, err
		}
		if err := validateDeferredTools(opts, field+".tools.defer", definition.Tools.Defer); err != nil {
			return nil, nil, err
		}
		if definition.PromptAppend != "" && definition.PromptAppendFile != "" {
			return nil, nil, &Error{
				Code:    CodeInvalid,
				Field:   field + ".prompt_append_file",
				Message: "prompt_append and prompt_append_file are mutually exclusive: the append is the inline text or the file's, never both",
			}
		}
		for _, feed := range definition.Feeds {
			if feed == "" {
				return nil, nil, &Error{Code: CodeInvalid, Field: field + ".feeds", Message: "a declared feed name cannot be empty"}
			}
		}
		for _, server := range definition.MCPServers {
			if server == "" {
				return nil, nil, &Error{Code: CodeInvalid, Field: field + ".mcp_servers", Message: "a selected server name cannot be empty"}
			}
		}
		for _, server := range definition.LSPServers {
			if server == "" {
				return nil, nil, &Error{Code: CodeInvalid, Field: field + ".lsp_servers", Message: "a selected server name cannot be empty"}
			}
		}
		if err := r.checkProfileHooks(field, definition); err != nil {
			return nil, nil, err
		}
		// The settings were checked when they were loaded, but a consumer
		// may change them between the load and the build. The same checks
		// run here so a profile policy is never silently ignored.
		if err := checkPermissionUnmatched(field+".permission.unmatched", definition.Permission.Unmatched); err != nil {
			return nil, nil, err
		}
		if err := checkPermissionRules(field+".permission.rules", definition.Permission.Rules); err != nil {
			return nil, nil, err
		}
		if err := checkDoomLoop(field+".permission.doom_loop", definition.Permission.DoomLoop); err != nil {
			return nil, nil, err
		}
		if err := checkProfileJobs(field+".jobs", definition.Jobs); err != nil {
			return nil, nil, err
		}
		if err := checkPaths(field+".cli_registry_paths", definition.CLIRegistryPaths); err != nil {
			return nil, nil, err
		}
		if err := checkPaths(field+".feeds_paths", definition.FeedsPaths); err != nil {
			return nil, nil, err
		}
		if err := checkCommands(field+".cli_registry_commands", definition.CLIRegistryCommands); err != nil {
			return nil, nil, err
		}
		if err := checkCommands(field+".feeds_commands", definition.FeedsCommands); err != nil {
			return nil, nil, err
		}
	}

	resolvedDefs := make(map[string]profile.Profile, len(names))
	resolvedSettings := make(map[string]resolvedProfile, len(names))
	visiting := make(map[string]bool, len(names))

	var resolve func(name string) (profile.Profile, resolvedProfile, error)
	resolve = func(name string) (profile.Profile, resolvedProfile, error) {
		if def, ok := resolvedDefs[name]; ok {
			return def, resolvedSettings[name], nil
		}
		definition := r.Settings.Profiles[name]
		field := "profiles." + name

		var base profile.Profile
		var parent resolvedProfile
		if linked, err := profile.Find(opts.Profiles, definition.Base); err == nil {
			base = linked
		} else if _, custom := r.Settings.Profiles[definition.Base]; custom {
			visiting[name] = true
			if visiting[definition.Base] {
				delete(visiting, name)
				return profile.Profile{}, resolvedProfile{}, &Error{
					Code:    CodeInvalid,
					Field:   field + ".base",
					Message: fmt.Sprintf("profile inheritance forms a cycle through %q", definition.Base),
				}
			}
			var err error
			base, parent, err = resolve(definition.Base)
			delete(visiting, name)
			if err != nil {
				return profile.Profile{}, resolvedProfile{}, err
			}
		} else {
			return profile.Profile{}, resolvedProfile{}, &Error{
				Code:    CodeInvalid,
				Field:   field + ".base",
				Message: fmt.Sprintf("%q is not a linked or defined profile", definition.Base),
			}
		}

		base.Name = name
		// Clone the base's feeds before appending. This prevents
		// mutating the parent slice when it has spare capacity.
		base.Feeds = slices.Clone(base.Feeds)
		// The variant's feeds add to the base's declaration: a
		// specialization asserts more, never less. A name the base
		// already declares is kept once, so a restatement warns
		// about nothing twice.
		for _, feed := range definition.Feeds {
			if !slices.Contains(base.Feeds, feed) {
				base.Feeds = append(base.Feeds, feed)
			}
		}

		merged := resolvedProfile{
			observe:              parent.observe,
			FeedsDefaults:        parent.FeedsDefaults,
			FeedsTimer:           cloneBool(parent.FeedsTimer),
			RegistryDefaults:     parent.RegistryDefaults,
			ModelFamily:          parent.ModelFamily,
			scriptsEnabled:       cloneBool(parent.scriptsEnabled),
			jobs:                 cloneProfileJobs(parent.jobs),
			doomLoop:             cloneDoomLoop(parent.doomLoop),
			workspaces:           parent.workspaces,
			skillsDefaults:       parent.skillsDefaults,
			userPrompt:           parent.userPrompt,
			DisabledTools:        slices.Clone(parent.DisabledTools),
			DeferredTools:        cloneStringList(parent.DeferredTools),
			deferredToolsField:   parent.deferredToolsField,
			mcpServers:           slices.Clone(parent.mcpServers),
			mcpDefaults:          parent.mcpDefaults,
			lspServers:           slices.Clone(parent.lspServers),
			hooks:                slices.Clone(parent.hooks),
			permissionUnmatched:  cloneAction(parent.permissionUnmatched),
			permissionRules:      cloneRules(parent.permissionRules),
			permissionRulesField: parent.permissionRulesField,
			registryPaths:        slices.Clone(parent.registryPaths),
			feedsPaths:           slices.Clone(parent.feedsPaths),
			registryCommands:     cloneCommands(parent.registryCommands),
			feedsCommands:        cloneCommands(parent.feedsCommands),
		}
		if definition.Observe.Enabled != nil {
			merged.observe = definition.Observe.Enabled
		}
		if definition.FeedsDefaults != nil {
			merged.FeedsDefaults = definition.FeedsDefaults
		}
		if definition.FeedsTimer != nil {
			merged.FeedsTimer = cloneBool(definition.FeedsTimer)
		}
		if definition.Scripts.Enabled != nil {
			merged.scriptsEnabled = cloneBool(definition.Scripts.Enabled)
		}
		merged.jobs = overlayProfileJobs(merged.jobs, definition.Jobs)
		merged.doomLoop = overlayDoomLoop(merged.doomLoop, definition.Permission.DoomLoop)
		if definition.RegistryDefaults != nil {
			merged.RegistryDefaults = definition.RegistryDefaults
		}
		if definition.MCPDefaults != nil {
			merged.mcpDefaults = definition.MCPDefaults
		}
		if definition.Workspaces != nil {
			merged.workspaces = definition.Workspaces
		}
		if definition.SkillsDefaults != nil {
			merged.skillsDefaults = definition.SkillsDefaults
		}
		if definition.UserPrompt != nil {
			merged.userPrompt = definition.UserPrompt
		}
		if definition.ModelFamily != nil {
			merged.ModelFamily = definition.ModelFamily
		}
		// Permission fields replace the inherited value whole. An omitted
		// field keeps the nearest ancestor's word; an explicit empty rule
		// list is a word of its own and clears the inherited rules.
		if definition.Permission.Unmatched != nil {
			merged.permissionUnmatched = cloneAction(definition.Permission.Unmatched)
		}
		if definition.Permission.Rules != nil {
			merged.permissionRules = cloneRules(definition.Permission.Rules)
			merged.permissionRulesField = field + ".permission.rules"
		}
		merged.registryPaths = appendUniqueStrings(merged.registryPaths, definition.CLIRegistryPaths)
		merged.feedsPaths = appendUniqueStrings(merged.feedsPaths, definition.FeedsPaths)
		// The command lists replace the inherited ones whole, the way the
		// permission rules do: an omitted list keeps the nearest
		// ancestor's, and an explicit empty list runs no command.
		if definition.CLIRegistryCommands != nil {
			merged.registryCommands = cloneCommands(definition.CLIRegistryCommands)
		}
		if definition.FeedsCommands != nil {
			merged.feedsCommands = cloneCommands(definition.FeedsCommands)
		}
		// The selection adds to the base chain's, the way the declared feeds
		// do: a specialization starts at least the servers its base starts.
		// A name the chain already selects is kept once, in the order the
		// chain first names it.
		for _, server := range definition.MCPServers {
			if !slices.Contains(merged.mcpServers, server) {
				merged.mcpServers = append(merged.mcpServers, server)
			}
		}
		// The language servers the profile names add to the base chain's
		// selection the way the mcp servers do: a specialization starts
		// at least the servers its base starts.
		for _, server := range definition.LSPServers {
			if !slices.Contains(merged.lspServers, server) {
				merged.lspServers = append(merged.lspServers, server)
			}
		}
		// The hooks a profile names add to its base chain's, the way the
		// servers do, and the ones it turns off leave the chain. A hook the
		// base runs and the profile also names is kept once.
		for _, name := range definition.Hooks {
			if !slices.Contains(merged.hooks, name) {
				merged.hooks = append(merged.hooks, name)
			}
		}
		merged.hooks = slices.DeleteFunc(merged.hooks, func(name string) bool {
			return slices.Contains(definition.HooksDisabled, name)
		})
		for _, tool := range definition.Tools.Disabled {
			canonical := canonicalToolName(tool)
			if !slices.Contains(merged.DisabledTools, canonical) {
				merged.DisabledTools = append(merged.DisabledTools, canonical)
			}
		}
		if definition.Tools.Defer != nil {
			merged.DeferredTools = cloneStringList(definition.Tools.Defer)
			merged.deferredToolsField = field + ".tools.defer"
		}
		merged.promptSections = make(map[string]string, len(parent.promptSections)+len(definition.SystemPrompt.Sections))
		maps.Copy(merged.promptSections, parent.promptSections)
		maps.Copy(merged.promptSections, definition.SystemPrompt.Sections)
		if definition.PromptFile != "" {
			// A prompt file replaces the profile section wholesale, so
			// ancestor prompt files and appends no longer apply.
			merged.promptSteps = []profilePromptStep{{
				profileName:      name,
				promptFile:       definition.PromptFile,
				promptAppendFile: definition.PromptAppendFile,
				promptAppend:     definition.PromptAppend,
			}}
		} else {
			merged.promptSteps = slices.Clone(parent.promptSteps)
			if definition.PromptAppendFile != "" || definition.PromptAppend != "" {
				merged.promptSteps = append(merged.promptSteps, profilePromptStep{
					profileName:      name,
					promptAppendFile: definition.PromptAppendFile,
					promptAppend:     definition.PromptAppend,
				})
			}
		}

		resolvedDefs[name] = base
		resolvedSettings[name] = merged
		return base, merged, nil
	}

	definitions := slices.Clone(opts.Profiles)
	for _, name := range names {
		def, _, err := resolve(name)
		if err != nil {
			return nil, nil, err
		}
		definitions = append(definitions, def)
	}
	return definitions, resolvedSettings, nil
}

// checkProfileHooks checks the hooks a profile names.
//
// A profile selects hooks the settings declare: a name nothing
// declares is a failure, not a hook that never fires. A name the same
// profile both runs and turns off has no answer, so it is refused
// rather than resolved by order.
func (r *Runtime) checkProfileHooks(field string, definition ProfileSettings) error {
	for _, name := range definition.Hooks {
		if name == "" {
			return &Error{Code: CodeInvalid, Field: field + ".hooks", Message: "a selected hook name cannot be empty"}
		}
		if _, declared := r.Settings.Hooks[name]; !declared {
			return &Error{Code: CodeInvalid, Field: field + ".hooks", Message: fmt.Sprintf("the settings declare no %q hook", name)}
		}
	}
	for _, name := range definition.HooksDisabled {
		if name == "" {
			return &Error{Code: CodeInvalid, Field: field + ".hooks_disabled", Message: "a disabled hook name cannot be empty"}
		}
		if _, declared := r.Settings.Hooks[name]; !declared {
			return &Error{Code: CodeInvalid, Field: field + ".hooks_disabled", Message: fmt.Sprintf("the settings declare no %q hook", name)}
		}
		if slices.Contains(definition.Hooks, name) {
			return &Error{Code: CodeInvalid, Field: field + ".hooks_disabled", Message: fmt.Sprintf("the profile both runs and turns off the %q hook", name)}
		}
	}
	return nil
}

// cloneAction copies an action pointer, so a resolved profile never
// shares the settings' storage. A nil pointer stays nil, which is the
// field's "inherit" word.
func cloneAction(value *string) *string {
	if value == nil {
		return nil
	}
	action := *value
	return &action
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	v := *value
	return &v
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	v := *value
	return &v
}

func cloneDoomLoop(d DoomLoop) DoomLoop {
	return DoomLoop{
		Threshold:     cloneInt(d.Threshold),
		NearThreshold: cloneInt(d.NearThreshold),
		Action:        cloneAction(d.Action),
	}
}

func overlayDoomLoop(base, over DoomLoop) DoomLoop {
	out := cloneDoomLoop(base)
	if over.Threshold != nil {
		out.Threshold = cloneInt(over.Threshold)
	}
	if over.NearThreshold != nil {
		out.NearThreshold = cloneInt(over.NearThreshold)
	}
	if over.Action != nil {
		out.Action = cloneAction(over.Action)
	}
	return out
}

func cloneWaitGuard(w WaitGuard) WaitGuard {
	return WaitGuard{
		Enabled:           cloneBool(w.Enabled),
		SleepThresholdS:   cloneInt(w.SleepThresholdS),
		AutoWaitThreshold: cloneInt(w.AutoWaitThreshold),
	}
}

func cloneProfileJobs(j ProfileJobs) ProfileJobs {
	return ProfileJobs{
		Enabled:             cloneBool(j.Enabled),
		AutoBackgroundS:     cloneInt(j.AutoBackgroundS),
		BackgroundShorthand: cloneBool(j.BackgroundShorthand),
		WaitGuard:           cloneWaitGuard(j.WaitGuard),
	}
}

func overlayProfileJobs(base, over ProfileJobs) ProfileJobs {
	out := cloneProfileJobs(base)
	if over.Enabled != nil {
		out.Enabled = cloneBool(over.Enabled)
	}
	if over.AutoBackgroundS != nil {
		out.AutoBackgroundS = cloneInt(over.AutoBackgroundS)
	}
	if over.BackgroundShorthand != nil {
		out.BackgroundShorthand = cloneBool(over.BackgroundShorthand)
	}
	if over.WaitGuard.Enabled != nil {
		out.WaitGuard.Enabled = cloneBool(over.WaitGuard.Enabled)
	}
	if over.WaitGuard.SleepThresholdS != nil {
		out.WaitGuard.SleepThresholdS = cloneInt(over.WaitGuard.SleepThresholdS)
	}
	if over.WaitGuard.AutoWaitThreshold != nil {
		out.WaitGuard.AutoWaitThreshold = cloneInt(over.WaitGuard.AutoWaitThreshold)
	}
	return out
}

// cloneRules copies rules, including their command substrings. A nil
// slice stays nil, which is the field's "inherit" word; an empty
// non-nil slice stays non-nil, which is the explicit clearing word.
func cloneRules(rules []Rule) []Rule {
	if rules == nil {
		return nil
	}
	out := make([]Rule, len(rules))
	for i, rule := range rules {
		rule.CommandContains = slices.Clone(rule.CommandContains)
		out[i] = rule
	}
	return out
}

// appendUniqueStrings returns base followed by the elements of extra not
// already present, keeping first-appearance order without mutating base.
func appendUniqueStrings(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := slices.Clone(base)
	for _, item := range extra {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// cloneCommands copies a command list, including each argv. A nil slice
// stays nil, which is the field's "inherit" word; an empty non-nil slice
// stays non-nil, which is the explicit clearing word.
func cloneCommands(commands [][]string) [][]string {
	if commands == nil {
		return nil
	}
	out := make([][]string, len(commands))
	for i, argv := range commands {
		out[i] = slices.Clone(argv)
	}
	return out
}

func (r *Runtime) profileUnmatched(definition profile.Profile) string {
	if action := r.resolvedProfiles[definition.Name].permissionUnmatched; action != nil {
		return *action
	}
	if action := r.Settings.Permission.Unmatched; action != nil {
		return *action
	}
	return definition.Unmatched
}

func (r *Runtime) disabledTools(name string) []string {
	local := r.resolvedProfiles[name].DisabledTools
	out := make([]string, 0, len(r.Settings.Tools.Disabled)+len(local))
	for _, tool := range r.Settings.Tools.Disabled {
		out = append(out, canonicalToolName(tool))
	}
	out = append(out, local...)
	return out
}

func (r *Runtime) deferredTools(name string) []string {
	raw := r.resolvedProfiles[name].DeferredTools
	if raw == nil {
		raw = r.Settings.Tools.Defer
	}
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "*" || strings.EqualFold(trimmed, "all") {
			out = append(out, strings.ToLower(trimmed))
			continue
		}
		out = append(out, canonicalToolName(trimmed))
	}
	return out
}

func cloneStringList(list []string) []string {
	if list == nil {
		return nil
	}
	out := make([]string, len(list))
	copy(out, list)
	return out
}

func (r *Runtime) profileSectionOwned() bool {
	settings := r.Settings.SystemPrompt
	_, global := settings.Sections[prompt.ProfileSection]
	_, local := r.resolvedProfiles[r.Profile.Name].promptSections[prompt.ProfileSection]
	return global || local || settings.Replace != "" || slices.Contains(settings.Remove, prompt.ProfileSection)
}

// profilePrompt returns the prompt edits for a new session's profile
// section. Each prompt file replaces the section, and each append
// follows it in ancestor-to-leaf order. Both compose with the linked
// base's prose, which the build set earlier. An explicit system_prompt
// setting owns the section and skips all profile prompt sources.
func (r *Runtime) profilePrompt() ([]func(*prompt.Builder), error) {
	if r.profileSectionOwned() {
		return nil, nil
	}
	var edits []func(*prompt.Builder)
	for _, step := range r.resolvedProfiles[r.Profile.Name].promptSteps {
		if step.promptFile != "" {
			text, err := os.ReadFile(step.promptFile)
			if err != nil {
				return nil, &Error{Code: CodeInvalid, Field: "profiles." + step.profileName + ".prompt_file", Err: err}
			}
			body := string(text)
			edits = append(edits, func(b *prompt.Builder) { b.Set(prompt.ProfileSection, body) })
		}
		var appendText string
		if step.promptAppendFile != "" {
			text, err := os.ReadFile(step.promptAppendFile)
			if err != nil {
				return nil, &Error{Code: CodeInvalid, Field: "profiles." + step.profileName + ".prompt_append_file", Err: err}
			}
			appendText = string(text)
		} else {
			appendText = step.promptAppend
		}
		if appendText != "" {
			body := appendText
			edits = append(edits, func(b *prompt.Builder) { b.Append(prompt.ProfileSection, body) })
		}
	}
	return edits, nil
}

// SessionPrompt reads the prompt sections that belong to a new session rather
// than to the shared runtime. The sources that hold nothing contribute no
// edit: the composition appends each source's edits to one slice.
func (r *Runtime) SessionPrompt(dir string) ([]func(*prompt.Builder), error) {
	role, err := r.profilePrompt()
	if err != nil {
		return nil, err
	}
	project, err := r.ProjectInstructions(dir)
	if err != nil {
		return nil, err
	}
	edits := append([]func(*prompt.Builder){}, role...)
	if project != nil {
		edits = append(edits, project)
	}
	return edits, nil
}
