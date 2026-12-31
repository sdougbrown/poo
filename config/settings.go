// Package config loads poo's settings and turns them into the runtime
// pieces a session needs.
//
// The settings are a file: JSON, TOML or YAML, normalized to JSON and
// decoded into a Settings struct. Every key is optional unless the plan
// marks it required. A key the settings do not have is a warning, and a
// key that reads as a misspelling of one is an error; ParseStrict
// refuses every unknown key.
//
// The decoded settings are checked twice. The generated check knows the
// rules that cross fields, and the hand-written checks in checks.go know
// the rules that depend on the binary or on the shape of a value.
//
// The settings build options and nothing else: a consumer that wants a
// session gets the same pieces a Go consumer would build by hand.
package config

import (
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/safety/hook"
)

//go:generate go run github.com/umpire-tools/umpire-go-gen@v0.3.1 -i schema/settings.umpire.json -output-file settings_gen.go -pkg config

// Settings are the settings a configuration file holds.
//
// The struct is the file's shape: the keys are the keys the file uses,
// and the pointer fields say whether a key was there at all. A key that
// is absent takes the default the plan names; a key that is present
// says what the operator wants.
type Settings struct {
	// Version is the settings format version. It is 1.
	Version int             `json:"version"`
	Server  ServerSettings  `json:"server,omitzero"`
	Observe ObserveSettings `json:"observe,omitzero"`
	// Endpoints are the endpoints the models are served by, by name.
	Endpoints map[string]Endpoint `json:"endpoints,omitempty"`
	// Models are the models the operator configured, by name.
	Models map[string]Model `json:"models,omitempty"`
	// Roles assign a model to each role, by role name.
	Roles map[string]string `json:"roles,omitempty"`
	// RolesFile names a roles file: the launch defaults each role and the
	// chat reasoning level take, and the entries that apply to one exact
	// profile name. A relative path resolves against the settings file's
	// directory, and a leading ~/ is under the home directory. The
	// settings' own roles apply first, the file's defaults next, and the
	// file's entry for the active profile last.
	RolesFile string `json:"roles_file,omitempty"`
	// Decider are the decider's settings.
	Decider Decider `json:"decider,omitempty"`
	// Profile is the name of the profile a session is built from.
	Profile  string                     `json:"profile,omitempty"`
	Profiles map[string]ProfileSettings `json:"profiles,omitempty"`
	// ProfilesFiles name the files that hold profile definitions, read as
	// layers below the settings' own profiles. The settings' word on a
	// profile name wins over a file's, and the first file that names one
	// wins over the later files. Each file uses the settings' own
	// vocabulary under a `profiles` key. Its name's extension says its
	// format: YAML the shape an operator writes, with JSON read as an
	// alternative spelling of it. A relative path resolves against the
	// settings file's own directory. A prompt_file inside a file answers
	// to that file's own directory.
	ProfilesFiles []string `json:"profiles_files,omitempty"`
	// HooksFiles name the files that hold standalone hook specs, read as
	// layers below the settings' own hooks. The settings' word on a hook
	// name wins over a file's, and the first file that names one wins
	// over the later files. Each file uses the settings' own vocabulary
	// under a `hooks` key, in YAML or JSON. A relative path resolves
	// against the settings file's own directory.
	HooksFiles []string `json:"hooks_files,omitempty"`
	// Hooks are the standalone hooks the settings declare, by name. A hook
	// is a policy, not code: it names the point it runs at, the calls it
	// matches, the evidence it gathers, and the typed questions whose
	// answers pick its decision. Every hook is checked before a runtime
	// exists, so a spec that could not run is a load failure.
	Hooks map[string]hook.Spec `json:"hooks,omitempty"`
	// InteractiveProfile is the name of the profile both interactive
	// doors, the repl and the tui, run under when their command names
	// none and their own key (ReplProfile, TUIProfile) is absent or
	// empty. The same reopen and refusal rules as ReplProfile apply.
	InteractiveProfile *string `json:"interactive_profile,omitempty"`
	// TUIProfile is the tui's own profile key: ReplProfile's twin for
	// the fullscreen door, which ReplProfile does not reach.
	TUIProfile *string `json:"tui_profile,omitempty"`
	// ReplProfile is the name of the profile the repl runs under when
	// its command names none. The key is the repl's own word, not the
	// session's: run and serve keep the profile the command line or
	// Profile names, so the conversation the operator opens and the
	// sessions a consumer drives can follow different profiles. The
	// word reaches the repl's server only for a conversation the repl
	// starts: a reopened session runs under the profile its log
	// records. The name is one the binary links, and the build a
	// session runs under refuses one it does not.
	ReplProfile *string `json:"repl_profile,omitempty"`
	// Permission are the permission policy's settings.
	Permission Permission `json:"permission,omitempty"`
	// SystemPrompt are the system prompt's settings.
	SystemPrompt PromptSettings `json:"system_prompt,omitempty"`
	// Context are the context window's settings.
	Context Context `json:"context,omitempty"`
	Tools   Tools   `json:"tools,omitempty"`
	// Limits are the run's limits.
	Limits Limits `json:"limits,omitempty"`
	// Jobs are the background jobs' settings.
	Jobs Jobs `json:"jobs,omitempty"`
	// Scripts are the saved-scripts tool's settings.
	Scripts ScriptsSettings `json:"scripts,omitzero"`
	// Reasoning are the reasoning control's settings.
	Reasoning Reasoning `json:"reasoning,omitempty"`
	// Sampling are the per-model sampling overrides, by model name.
	Sampling map[string]Sampling `json:"sampling,omitempty"`
	// Finish are the typed result's settings.
	Finish Finish `json:"finish,omitempty"`
	// CLIRegistry are the cli registry's settings.
	CLIRegistry CLIRegistry `json:"cli_registry,omitempty"`
	// Feeds are the feed manifests' settings.
	Feeds Feeds `json:"feeds,omitempty"`
	// MCP are the mcp.json manifests' settings.
	MCP MCP `json:"mcp,omitempty"`
	// LSP are the lsp.json manifests' settings.
	LSP LSP `json:"lsp,omitempty"`
	// Skills are the skills' settings.
	Skills Skills `json:"skills,omitempty"`
	// Session are the session's settings.
	Session Session `json:"session,omitempty"`
	// UI is the name of the interface a bare invocation of the
	// binary launches. The name is one the binary links; a binary
	// without the named interface shows its usage.
	UI string `json:"ui,omitempty"`
	// UICopy is what a drag in the fullscreen interface copies: "source"
	// (the default) rejoins the rows the width wrapped, and "screen" takes
	// them as they read. It is the tui's, and the repl ignores it.
	UICopy string `json:"ui_copy,omitempty"`
	// ModelsFile names a models file — the endpoints that can be reached, each
	// with the models it serves — that the catalog reads as a layer below these
	// settings. A field the file sets is overridden field by field by the
	// settings, and a model in it is named provider/id, so a role can name one
	// the settings never mention.
	//
	// A relative path resolves against the settings file's own directory. With
	// none named, a models.yaml beside the settings file is read, and a
	// models.json beside it is imported: that is the file pi writes.
	ModelsFile string `json:"models_file,omitempty"`
	// AuthFile names poo's own credential file: a version, and the credential
	// of each provider under it. It is the file poo writes a credential to, and
	// the one it reads.
	//
	// A relative path resolves against the settings file's own directory, like
	// models_file. With neither this nor pi_auth_file named, an auth.json beside
	// the models file is used when it is there, and poo's own file in the user's
	// config directory otherwise.
	AuthFile string `json:"auth_file,omitempty"`
	// PiAuthFile names the auth.json pi keeps its credentials in. It is the
	// compat spelling of AuthFile: pi's file, read and written in pi's shape,
	// which is a file pi is still reading.
	//
	// A relative path resolves against the settings file's own directory, like
	// models_file.
	PiAuthFile string `json:"pi_auth_file,omitempty"`
	// AuthReadonly makes the credential file one poo reads and never writes:
	// no refresh is traded, and no sign-in, import or logout goes through. It
	// is the mode for a file another tool owns — the Codex CLI's auth.json,
	// shared with poo, the CLI keeping the credential alive — and it is the
	// operator's word that the other tool does. An access token past its
	// expiry is an error naming the tool that owns the file, not a trade.
	AuthReadonly *bool `json:"auth_readonly,omitempty"`
	// roleLayers is set on merged settings, whose role precedence the merged
	// maps alone cannot say.
	roleLayers *roleLayers
	// piKeyed are the endpoints a pi models file's literal key added.
	piKeyed map[string]bool
	// builtinEndpoints are the endpoints the built-in layer contributed that
	// no later file layer replaced, by name.
	builtinEndpoints map[string]bool
	// builtinModels are the models the built-in layer contributed that no
	// later file layer replaced, by name.
	builtinModels map[string]bool
	// credentialPath is the resolved path of the file the Codex credential is
	// read from, empty when a Settings built by hand named none.
	credentialPath string
	// profilesFileDirs are the directories the profiles files' own
	// relative paths answer to, by the profile name a file declared. The
	// settings' own profiles are not here: their prompt files answer to
	// the settings file's directory.
	profilesFileDirs map[string]string
	// modelsFileLayer is the catalog layer the models file declares, below the
	// settings: the built-in provider when a credential file is there, then what the
	// models file names folded over it, in either shape. It is empty when neither
	// contributed, so it says what the file added and not whether a file was read.
	modelsFileLayer catalog.FileSettings
	// warnings are the notes the load recorded: a key the settings do not
	// have, kept because a newer poo may name it.
	warnings []string
}

// Warnings returns the notes the load recorded about the settings.
//
// The notes name the keys the settings do not have, which the load
// ignored: an older binary reading a file a newer release wrote keeps
// loading it, and hears what it did not understand. A build forwards
// them to the runtime's own warnings, and a command that does not build
// prints them itself.
func (s *Settings) Warnings() []string { return s.warnings }

// AuthReadonlyEnabled reports whether the settings turn the read-only mode
// on. The flag is a pointer, so an absent key is not a false one: the mode is
// the operator's word, and only their true sets it.
func (s *Settings) AuthReadonlyEnabled() bool {
	return s.AuthReadonly != nil && *s.AuthReadonly
}

// Endpoint is one endpoint in the settings.
//
// The credential is read from the environment first: the settings name
// the variable that holds it, and the literal the endpoint carries is
// the fallback when that variable holds nothing.
type Endpoint struct {
	// Endpoint is the model's endpoint. It is empty for a command-backed endpoint.
	Endpoint string `json:"endpoint,omitempty"`
	// Command is the executable a command-backed endpoint runs.
	Command string `json:"command,omitempty"`
	// APIKeyEnv names the environment variable holding the key.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// APIKey is a key written in the settings themselves. An
	// environment variable is the better neighbor; the literal is
	// what a models file written for another tool imports as.
	APIKey string `json:"api_key,omitempty"`
	// SessionHeader is the name of a header that carries the session's id,
	// for an endpoint whose gateway routes one conversation's requests
	// together. Empty means the endpoint asks for none.
	SessionHeader string `json:"session_header,omitempty"`
	// SkipProbe says the endpoint is not asked what models it serves.
	//
	// An endpoint whose models are declared — the built-in Codex provider
	// is one — has no model list to answer with, and a probe would be a
	// request it does not understand.
	SkipProbe bool `json:"skip_probe,omitempty"`
	// InstructionsPerQuestion says the endpoint answers what each
	// question asks and rejects a request-level instructions field, so a
	// decision call folds its framing into the questions.
	InstructionsPerQuestion bool `json:"instructions_per_question,omitempty"`
}

// catalogEndpoint turns the settings endpoint into the catalog's view of it.
func (e Endpoint) catalogEndpoint() catalog.EndpointSettings {
	return catalog.EndpointSettings{
		Endpoint:      e.Endpoint,
		Command:       e.Command,
		APIKeyEnv:     e.APIKeyEnv,
		APIKey:        e.APIKey,
		SessionHeader: e.SessionHeader,
		// An endpoint whose models are declared is not asked what it serves:
		// it has no model list, and a probe would reach it with no
		// credential. The models file declares its own, and the built-in
		// Codex provider is one of them.
		SkipProbe:               e.SkipProbe,
		InstructionsPerQuestion: e.InstructionsPerQuestion,
	}
}

// Model is one model in the settings.
//
// A field the settings leave empty is not set: the catalog keeps what
// the curated layer and the discovery layer said.
type Model struct {
	// Endpoint names the endpoint that serves the model.
	Endpoint string `json:"endpoint"`
	// ModelID is what the endpoint calls the model.
	ModelID string `json:"model_id"`
	// API is the wire API the model is reached through. Empty means
	// chat completions.
	API string `json:"api,omitempty"`
	// ToolsMode is how the run asks for tool calls. Empty takes the
	// catalog default: native on the native wires, auto for other chat
	// models, none for a model without the chat op. Only an explicit
	// none sends no tools.
	ToolsMode core.ToolsMode `json:"tools_mode,omitempty"`
	// Ops are the operations the model serves.
	Ops []string `json:"ops,omitempty"`
	// Inputs are the modalities the model reads.
	Inputs []string `json:"inputs,omitempty"`
	// ContextLimit is the model's context window.
	ContextLimit int `json:"context_limit,omitempty"`
	// InputLimit is the largest prompt the endpoint accepts, for a model
	// whose endpoint takes less than its window.
	InputLimit int `json:"input_limit,omitempty"`
	// CompactAt triggers early compaction at this many estimated input tokens.
	CompactAt int `json:"compact_at,omitempty"`
	// MaxOutput is the most tokens the model writes in one response.
	MaxOutput int `json:"max_output,omitempty"`
	// EmbeddingPrefixes are the task prefixes used for search embeddings.
	EmbeddingPrefixes core.EmbeddingPrefixes `json:"embedding_prefixes,omitzero"`
	// Reasoning is how the model's reasoning is controlled.
	Reasoning *core.ReasoningControl `json:"reasoning,omitempty"`
	// ReasoningLevels are the reasoning levels the model accepts, lowest
	// first, e.g. off, minimal, low, medium, high, xhigh. A model that
	// names none is set by its reasoning control alone. A word the model
	// declares is sent as the model spells it, so an endpoint whose off
	// word is "none" is declared with none in the list.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	// Quirks are the transport's named adaptations this model needs, in the
	// order they apply, e.g. "audio_url" for a server that takes an audio part
	// as a URL. A name the transport does not ship is skipped with a warning.
	Quirks []string `json:"quirks,omitempty"`
	// PromptVariant selects the prompt sections' variant text the model
	// renders in, the model family's among them.
	PromptVariant string `json:"prompt_variant,omitempty"`
	// Retry overrides the transport's retry budget. Nil means the plan's
	// own.
	Retry *core.Retry `json:"retry,omitempty"`
}

// Decider are the decider's settings.
type Decider struct {
	// TimeoutMS is the per-call latency budget, in milliseconds.
	TimeoutMS *int `json:"timeout_ms,omitempty"`
}

// Permission are the permission policy's settings.
type Permission struct {
	// Unmatched is the action for a side-effecting call no rule
	// matches. The profile's own action applies when it is absent.
	Unmatched *string `json:"unmatched,omitempty"`
	// Fallback is the decision when the asker chain is exhausted.
	Fallback *string `json:"fallback,omitempty"`
	// DoomLoop are the doom loop's settings.
	DoomLoop DoomLoop `json:"doom_loop,omitempty"`
	// Rules are the policy's rules, in order. The first match wins.
	Rules []Rule `json:"rules,omitempty"`
	// Askers are the names of the askers in the chain, in order. An
	// empty list is a chain with no askers; an absent list takes the
	// binary's default chain.
	Askers []string `json:"askers,omitempty"`
	// askersNamed reports that the settings name the asker chain, even
	// an empty one.
	askersNamed bool
	// ChainTimeoutS bounds the whole chain, in seconds.
	ChainTimeoutS *int `json:"chain_timeout_s,omitempty"`
	// Decide are the decision asker's settings.
	Decide Decide `json:"decide,omitempty"`
}

// AskersNamed reports whether the settings name the asker chain.
//
// An empty list names a chain with no askers, so an ask goes straight
// to the fallback. An absent list names no chain, and the binary's own
// askers apply. A chain with names in it was named, whether or not the
// decode recorded the key.
func (p Permission) AskersNamed() bool {
	return p.askersNamed || len(p.Askers) > 0
}

// DoomLoop are the doom loop's settings.
type DoomLoop struct {
	// Threshold is the exact repeat count that triggers the action.
	Threshold *int `json:"threshold,omitempty"`
	// NearThreshold is the near repeat count that triggers the action.
	NearThreshold *int `json:"near_threshold,omitempty"`
	// Action is what a loop does: allow, ask or deny.
	Action *string `json:"action,omitempty"`
}

// Rule is one permission rule.
//
// A rule matches on the tool's name or on the tool's class, and a bash
// rule may match on the command's prefix or on substrings the command
// carries.
type Rule struct {
	// Tool is the name of the tool the rule matches.
	Tool string `json:"tool,omitempty"`
	// ToolAction restricts a named tool to one prepared action.
	ToolAction string `json:"tool_action,omitempty"`
	// Class is the effective class of the calls the rule matches: read_only or
	// side_effecting.
	Class string `json:"class,omitempty"`
	// CommandPrefix matches the prefix of the call's primary argument:
	// the command of a bash call, or the argument the tool names —
	// the fetch tool's URL, for one. A URL prefix that names no scheme
	// is a hostname rule: the call's scheme decides, so one hostname
	// holds for its http and https URLs alike. A prefix with a scheme
	// keeps holding the scheme it names.
	CommandPrefix string `json:"command_prefix,omitempty"`
	// CommandContains holds substrings the call's primary argument may
	// carry: the command of a bash call, for one. One substring matching
	// is enough, wherever it sits in the command. The substrings are a
	// tripwire and not a safety boundary: a command spelled around a
	// substring — extra spaces, split flags — matches nothing. A rule
	// carries a prefix or substrings, never both.
	CommandContains []string `json:"command_contains,omitempty"`
	// Action is what the rule does with a matching call.
	Action string `json:"action"`
}

// Decide are the decision asker's settings.
type Decide struct {
	// Allow is the probability at which a call is allowed.
	Allow *float64 `json:"allow,omitempty"`
	// Deny is the probability at which a call is refused.
	Deny *float64 `json:"deny,omitempty"`
	// TimeoutMS is the per-call latency budget, in milliseconds.
	TimeoutMS *int `json:"timeout_ms,omitempty"`
}

// ServerSettings controls attachment to the local shared server.
type ServerSettings struct {
	AutoAttach *bool  `json:"auto_attach,omitempty"` // Off unless explicitly enabled.
	Socket     string `json:"socket,omitempty"`
}

// ObserveSettings controls which sessions appear on the local observer socket.
type ObserveSettings struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// ProfileSettings defines a named variant of a linked profile or another
// defined profile.
type ProfileSettings struct {
	Workspaces *core.WorkspaceOptions `json:"workspaces,omitempty"`
	Base       string                 `json:"base"`
	Observe    ObserveSettings        `json:"observe,omitzero"`
	// MCPDefaults says whether the default mcp.json directory loads for a
	// session under this profile. The profile's word wins over the
	// settings' mcp.defaults; a key the profile does not name leaves the
	// settings' word standing.
	MCPDefaults *bool `json:"mcp_defaults,omitempty"`
	// SkillsDefaults says whether the settings' own skills catalog —
	// the skills.default directory and the skills.user_path one — loads
	// for a session under this profile. False turns the settings'
	// catalog sources off, and true restores them when a base profile
	// suppressed them; it never force-enables what the settings turned
	// off. The settings' global skills.paths load whatever the word
	// says.
	SkillsDefaults *bool `json:"skills_defaults,omitempty"`
	// UserPrompt says whether the operator's instructions fill the
	// prompt's user section for a session under this profile. False
	// turns the settings' sources off, and true restores them when a
	// base profile suppressed them; it never force-enables what the
	// settings turned off. An explicit --user-prompt-file on the
	// invocation still wins over the profile's word, and a user
	// section set through system_prompt.sections is not the word's to
	// drop.
	UserPrompt *bool `json:"user_prompt,omitempty"`
	// MCPServers are the MCP servers the profile's sessions start, by
	// server name. They add to the base's selection, kept once each, in
	// the order of first appearance. The settings' mcp.paths still
	// control which servers load, and a selected server the settings do
	// not load is skipped with a warning. Nothing starts without a
	// selection.
	MCPServers []string `json:"mcp_servers,omitempty"`
	// LSPServers are the language servers the profile's sessions may
	// resolve through, by server name. They add to the base's
	// selection, kept once each, in the order of first appearance. The
	// settings' lsp.paths still control which servers load, and a
	// selected server the settings do not load is skipped with a
	// warning. Nothing resolves without a selection.
	LSPServers []string `json:"lsp_servers,omitempty"`
	// Feeds are the feeds the profile declares it needs, by manifest
	// name. They add to the base's declared feeds, kept once each.
	// The settings' feeds.paths still control which feeds load, and
	// a declared feed the settings do not load is skipped with a
	// warning.
	Feeds      []string `json:"feeds,omitempty"`
	PromptFile string   `json:"prompt_file,omitempty"`
	// FeedsDefaults says whether the default feeds directory loads for a
	// session under this profile. The profile's word wins over the
	// settings' feeds.defaults; a key the profile does not name leaves
	// the settings' word standing.
	FeedsDefaults *bool `json:"feeds_defaults,omitempty"`
	// FeedsTimer says whether the core timer feed attaches for sessions
	// under this profile. Nil inherits the nearest ancestor, then
	// feeds.timer, then the linked profile's default.
	FeedsTimer *bool `json:"feeds_timer,omitempty"`
	// RegistryDefaults says the same of the default cli-registry
	// directory, against the settings' cli_registry.defaults.
	RegistryDefaults *bool `json:"cli_registry_defaults,omitempty"`
	// CLIRegistryPaths are extra cli-registry manifest paths for this
	// profile. They add to the base chain's paths and the settings'
	// cli_registry.paths, kept once each in order of first appearance, and
	// resolve like cli_registry.paths (~/ under home, relative paths
	// against the working directory).
	CLIRegistryPaths []string `json:"cli_registry_paths,omitempty"`
	// FeedsPaths are extra feed manifest paths for this profile, inherited
	// and resolved like cli_registry_paths.
	FeedsPaths []string `json:"feeds_paths,omitempty"`
	// CLIRegistryCommands are the commands whose standard output is this
	// profile's cli-registry manifests. An omitted key inherits the
	// nearest base's list, then the settings' cli_registry.commands; an
	// explicit empty list runs none; a list replaces the inherited one
	// whole. Commands never concatenate across a profile boundary, the
	// way permission rules never do.
	CLIRegistryCommands [][]string `json:"cli_registry_commands,omitzero"`
	// FeedsCommands are the commands whose standard output is this
	// profile's feed manifests, inherited and replaced the way
	// cli_registry_commands are.
	FeedsCommands [][]string `json:"feeds_commands,omitzero"`
	// PromptAppendFile is the file whose text the profile appends to the
	// profile section, in place of the inline prompt_append. The two are
	// mutually exclusive, and the path answers to the same directory the
	// prompt file does.
	PromptAppendFile string `json:"prompt_append_file,omitempty"`
	// PromptAppend is the text the profile appends to the profile
	// section, after the prose already there: the linked base's own, or
	// the file's when the profile also names a prompt file. The section
	// an explicit system_prompt setting owns is left alone, the way the
	// prompt file is.
	PromptAppend string                `json:"prompt_append,omitempty"`
	SystemPrompt ProfilePromptSettings `json:"system_prompt,omitzero"`
	// ModelFamily says whether the session's prompt carries the model
	// family's guidance: a text per family, keyed by the model's prompt
	// variant. It is off unless the profile names true, and a family the
	// prompt does not know leaves the prompt unchanged.
	ModelFamily *bool `json:"model_family,omitempty"`
	// Hooks are the hooks the profile runs, by name. They add to the
	// base's hooks, kept once each, in the order of first appearance.
	// A name the settings do not declare is a failure, not a hook that
	// silently never fires.
	Hooks []string `json:"hooks,omitempty"`
	// HooksDisabled are the hooks the profile turns off, by name: a hook
	// the base chain runs is dropped from this profile's chain. A name
	// the profile both runs and turns off is a failure.
	HooksDisabled []string          `json:"hooks_disabled,omitempty"`
	Tools         ProfileTools      `json:"tools,omitempty"`
	Permission    ProfilePermission `json:"permission,omitzero"`
	Jobs          ProfileJobs       `json:"jobs,omitzero"`
	Scripts       ScriptsSettings   `json:"scripts,omitzero"`
}

// ScriptsSettings controls the core saved-scripts tool.
type ScriptsSettings struct {
	// Enabled says whether the core scripts tool attaches when bash or
	// codemode is offered. Nil inherits the default (true unless a linked
	// profile defaults it off).
	Enabled *bool `json:"enabled,omitempty"`
}

// ProfileJobs holds the job and wait-guard settings a named profile may override.
type ProfileJobs struct {
	Enabled             *bool     `json:"enabled,omitempty"`
	AutoBackgroundS     *int      `json:"auto_background_s,omitempty"`
	BackgroundShorthand *bool     `json:"background_shorthand,omitempty"`
	WaitGuard           WaitGuard `json:"wait_guard,omitzero"`
}

type ProfileTools struct {
	Disabled []string `json:"disabled,omitempty"`
	// Defer replaces the inherited deferred tool patterns for this profile.
	// Nil inherits the nearest defining ancestor, then top-level tools.defer.
	// An explicit empty list clears inherited deferrals.
	Defer []string `json:"defer,omitzero"`
}

type ProfilePromptSettings struct {
	Sections map[string]string `json:"sections,omitempty"`
}

// ProfilePermission holds the permission settings a named profile may override.
type ProfilePermission struct {
	// Unmatched is the action for a side-effecting call no rule matches.
	// Nil inherits the nearest defining ancestor, then the top-level
	// permission.unmatched, then the linked profile's default.
	Unmatched *string `json:"unmatched,omitempty"`
	// Rules are the profile's permission rules, in order. The first match
	// wins. Nil inherits the nearest defining ancestor, then the top-level
	// permission.rules. An explicit
	// empty list replaces the inherited rules with none; rules never
	// concatenate across a profile boundary.
	Rules []Rule `json:"rules,omitzero"`
	// DoomLoop overrides doom-loop thresholds or action for this profile.
	// Each omitted field inherits from the nearest defining ancestor, then
	// top-level permission.doom_loop. Action also falls back to the linked
	// profile's default, while Threshold and NearThreshold fall back to the
	// policy's defaults.
	DoomLoop DoomLoop `json:"doom_loop,omitzero"`
}

// SystemPrompt are the system prompt's settings.
//
// The base file and the replacement text are mutually exclusive: the
// prompt is either the file's text or the replacement, never both.
type PromptSettings struct {
	// BaseFile is the file holding the prompt's base section. A relative
	// path is beside the settings file, and a leading ~/ is under the
	// home directory.
	BaseFile string `json:"base_file,omitempty"`
	// Replace is the text that takes the place of the whole prompt.
	Replace string `json:"replace,omitempty"`
	// Append is the text appended to the prompt.
	Append string `json:"append,omitempty"`
	// Sections are the sections the prompt carries, by name.
	Sections map[string]string `json:"sections,omitempty"`
	// Remove names the sections the prompt does not carry.
	Remove []string `json:"remove,omitempty"`
}

// Context are the context window's settings.
type Context struct {
	// NoticeRatio is removed and ignored: it no longer has any effect.
	NoticeRatio *float64 `json:"notice_ratio,omitempty"`
	// HardRatio is removed and ignored: it no longer has any effect.
	HardRatio *float64 `json:"hard_ratio,omitempty"`
	// Strategy is how the view is compacted: summary, mine, pointer,
	// handoff, native or none.
	Strategy *string `json:"strategy,omitempty"`
	// Handoff are the handoff strategy's settings.
	Handoff Handoff `json:"handoff,omitempty"`
	// Summary are the summary strategy's settings.
	Summary Summary `json:"summary,omitempty"`
	// Mine are the mine strategy's settings.
	Mine Mine `json:"mine,omitempty"`
	// Pointer are the pointer strategy's settings.
	Pointer Pointer `json:"pointer,omitempty"`
}

// Handoff are the handoff strategy's settings.
type Handoff struct {
	// Ratio is the share of the prompt limit at which the handoff
	// happens.
	Ratio *float64 `json:"ratio,omitempty"`
	// MaxTokens is the handoff's configured limit, in tokens.
	MaxTokens *int `json:"max_tokens,omitempty"`
}

// Summary are the summary strategy's settings.
type Summary struct {
	// Ratio is the share of the prompt limit at which the view is
	// summarized.
	Ratio *float64 `json:"ratio,omitempty"`
	// KeepRecentTokens is how much of the newest history stays verbatim.
	KeepRecentTokens *int `json:"keep_recent_tokens,omitempty"`
	// MaxTokens is the summary request's configured limit, in tokens.
	MaxTokens *int `json:"max_tokens,omitempty"`
}

// Mine are the mine strategy's settings.
type Mine struct {
	// Ratio is the share of the prompt limit at which the view is
	// mined.
	Ratio *float64 `json:"ratio,omitempty"`
	// KeepRecentTokens is how much of the newest history stays verbatim.
	KeepRecentTokens *int `json:"keep_recent_tokens,omitempty"`
	// MaxTokens is the mining request's configured limit, in tokens.
	MaxTokens *int `json:"max_tokens,omitempty"`
	// PointerMaxTokens is the pointer pass's configured limit, in
	// tokens.
	PointerMaxTokens *int `json:"pointer_max_tokens,omitempty"`
}

// Pointer are the pointer strategy's settings.
type Pointer struct {
	// Ratio is the share of the prompt limit at which the view is
	// reconstructed.
	Ratio *float64 `json:"ratio,omitempty"`
	// KeepRecentTokens is how much of the newest history stays verbatim.
	KeepRecentTokens *int `json:"keep_recent_tokens,omitempty"`
	// MaxTokens is the compose request's configured limit, in tokens.
	MaxTokens *int `json:"max_tokens,omitempty"`
	// PointerMaxTokens is the pointer pass's configured limit, in
	// tokens.
	PointerMaxTokens *int `json:"pointer_max_tokens,omitempty"`
	// SnippetBudget is the most text the queries may collect, in bytes.
	SnippetBudget *int `json:"snippet_budget,omitempty"`
	// EscalateAfter is the number of the strategy's own compactions a
	// session runs before the rest are the full-span fallback's.
	EscalateAfter *int `json:"escalate_after,omitempty"`
}

// Tools are the tools' settings.
type Tools struct {
	// Read, Grep, Edit, Write and Patch configure file-tool reach.
	Read  FileTool `json:"read,omitempty"`
	Grep  FileTool `json:"grep,omitempty"`
	Edit  FileTool `json:"edit,omitempty"`
	Write FileTool `json:"write,omitempty"`
	Patch FileTool `json:"patch,omitempty"`
	// Bash are the bash tool's settings.
	Bash Bash `json:"bash,omitempty"`
	// Codemode are the codemode tool's settings.
	Codemode  Codemode  `json:"codemode,omitempty"`
	Codegraph Codegraph `json:"codegraph,omitempty"`
	// Fetch are the fetch tool's settings.
	Fetch Fetch `json:"fetch,omitempty"`
	// Bwrap are the sandbox's settings, used when the executor is the
	// bubblewrap one.
	Bwrap Bwrap `json:"bwrap,omitempty"`
	// Env are the child environment's rules.
	Env ChildEnv `json:"env,omitempty"`
	// ProtectedPaths are the globs of the paths the tools must not
	// touch.
	ProtectedPaths []string `json:"protected_paths,omitempty"`
	// Disabled are the names of the tools the session does not offer,
	// whatever profile it runs under. A name the profile does not offer
	// is ignored; a name the binary does not link, or one the core adds
	// by itself, is an error.
	Disabled []string `json:"disabled,omitempty"`
	// Defer are tool names or path.Match globs whose full argument schema and
	// prompt guidance are deferred until loaded through find_tool. Flat
	// patterns (for example "codegraph", "avenor_*", or "*"/"all") match
	// built-in, core, and elevated CLI tools; qualified patterns containing
	// "/" (for example "avenor/*" or "*/*") defer matching MCP tools from
	// call_mcp's inline prompt catalog.
	Defer []string `json:"defer,omitempty"`
}

// Codegraph configures the codegraph tool.
type Codegraph struct {
	// Frozen enables parser reuse for an immutable working directory.
	Frozen *bool `json:"frozen,omitempty"`
}

// FileTool configures a file tool.
type FileTool struct {
	// RestrictToWorkingDir confines the tool to the working directory.
	RestrictToWorkingDir *bool `json:"restrict_to_working_dir,omitempty"`
	// AskOutsideWorkingDir routes a call whose target lies outside the
	// working directory through the permission asker.
	AskOutsideWorkingDir *bool `json:"ask_outside_working_dir,omitempty"`
}

// Bash are the bash tool's settings.
type Bash struct {
	// TimeoutS bounds one command, in seconds.
	TimeoutS *int `json:"timeout_s,omitempty"`
	// Executor is the executor the commands run through.
	Executor *string `json:"executor,omitempty"`
}

// DefaultCodemodeEngine is the engine a settings file gets when it names
// none.
//
// The check that refuses an engine's limits and the build that selects the
// engine both read it, so the validation path and the construction path
// cannot disagree about which engine an unset setting means.
const DefaultCodemodeEngine = "quickjs"

// Codemode are the codemode tool's settings.
type Codemode struct {
	// Engine selects the script runtime. Unset means the default engine.
	Engine *string `json:"engine,omitempty"`
	// TimeoutS is a script run's wall-clock limit, in seconds.
	TimeoutS *int `json:"timeout_s,omitempty"`
	// ScriptMaxBytes is the longest script a run accepts.
	ScriptMaxBytes *int `json:"script_max_bytes,omitempty"`
	// MaxScriptDepth bounds saved script nesting below the top-level script.
	MaxScriptDepth *int `json:"max_script_depth,omitempty"`
	// MaxScriptCalls bounds saved script calls per run.
	MaxScriptCalls *int `json:"max_script_calls,omitempty"`
	// OutputCapChars is the most printed text a run keeps.
	OutputCapChars *int `json:"output_cap_chars,omitempty"`
	// ExecSteps is the Starlark execution budget.
	ExecSteps *int `json:"exec_steps,omitempty"`
}

// Fetch are the fetch tool's settings.
type Fetch struct {
	// TimeoutS is how long one fetch waits, in seconds.
	TimeoutS *int `json:"timeout_s,omitempty"`
	// MaxBytes is the largest body one fetch reads.
	MaxBytes *int `json:"max_bytes,omitempty"`
	// UserAgent is the user agent a fetch sends. Empty means the
	// tool's own generic agent.
	UserAgent *string `json:"user_agent,omitempty"`
	// AllowPrivateHosts lifts the refusal of the loopback, link-local
	// and private addresses.
	AllowPrivateHosts *bool `json:"allow_private_hosts,omitempty"`
}

// Bwrap are the bubblewrap executor's settings.
type Bwrap struct {
	// Network reports whether the sandbox has the host's network.
	Network *bool `json:"network,omitempty"`
	// ROBinds are the host paths the sandbox mounts read-only.
	ROBinds []string `json:"ro_binds,omitempty"`
	// RWBinds are the host paths the sandbox mounts read-write.
	RWBinds []string `json:"rw_binds,omitempty"`
}

// ChildEnv are the child environment's rules.
//
// The environment a command gets is the session's environment minus the
// names the operator asked to keep out of it. A passthrough list limits
// the inherited names to exactly those on it. A set map adds literal
// variables after the filter: a name on neither list can still reach
// the child. The bash tool's editor defaults reach it the same way.
type ChildEnv struct {
	// Scrub are the names of the variables to remove.
	Scrub []string `json:"scrub,omitempty"`
	// Passthrough are the names the child keeps, and nothing else.
	Passthrough []string `json:"passthrough,omitempty"`
	// Set are the literal variables added to the child environment,
	// replacing a same-named entry the session held.
	Set map[string]string `json:"set,omitempty"`
}

// Limits are the run's limits. A limit of zero is off.
type Limits struct {
	// MaxTokensPerRun is the run's token limit.
	MaxTokensPerRun int `json:"max_tokens_per_run,omitempty"`
	// MaxDurationS is the run's wall-clock limit, in seconds.
	MaxDurationS int `json:"max_duration_s,omitempty"`
	// MaxTurns is the turn limit.
	MaxTurns int `json:"max_turns,omitempty"`
	// MaxContinuations is how many continuations a run may take.
	MaxContinuations int `json:"max_continuations,omitempty"`
	// TruncationRetries is how many consecutive truncated turns the run asks
	// the model to retry, more concisely, before settling output_truncated.
	// 0 turns the retry off; a settings file that names none gets
	// DefaultTruncationRetries.
	TruncationRetries *int `json:"truncation_retries,omitempty"`
}

// WaitGuard configures wait/poll refusal guards and automatic waiting while
// bounded background jobs run.
type WaitGuard struct {
	// Enabled turns wait/poll refusal guards and auto-wait on or off.
	Enabled *bool `json:"enabled,omitempty"`
	// SleepThresholdS is the minimum leading sleep duration refused in bash
	// while bounded jobs run, in seconds. 0 disables bash sleep/no-op refusal;
	// omitted uses the default (15s).
	SleepThresholdS *int `json:"sleep_threshold_s,omitempty"`
	// AutoWaitThreshold is the number of consecutive lone wait-refusal calls
	// before auto-entering StateWaiting. 0 disables auto-wait; omitted uses
	// the default (2).
	AutoWaitThreshold *int `json:"auto_wait_threshold,omitempty"`
}

// Jobs are the background jobs' settings.
type Jobs struct {
	// Enabled says whether background jobs are available. False omits the
	// background argument, bypasses shorthand and live promotion, and omits
	// the jobs tool unless feeds run.
	Enabled *bool `json:"enabled,omitempty"`
	// BackgroundShorthand says whether trailing-& and service shorthand
	// rewriting apply while jobs are enabled.
	BackgroundShorthand *bool `json:"background_shorthand,omitempty"`
	// WaitGuard configures wait/poll refusal guards and auto-wait.
	WaitGuard WaitGuard `json:"wait_guard,omitzero"`
	// MaxRunning is how many jobs may run at once.
	MaxRunning int `json:"max_running,omitempty"`
	// TimeoutS bounds one job, in seconds.
	TimeoutS int `json:"timeout_s,omitempty"`
	// AutoBackgroundS moves a running foreground backgroundable call into
	// a background job after this many seconds. 0 disables it; omitting it
	// uses poo.DefaultAutoBackground (120s).
	AutoBackgroundS *int `json:"auto_background_s,omitempty"`
	// OnIdle says what happens to a result that arrives while the
	// session is idle: wake or hold.
	OnIdle *string `json:"on_idle,omitempty"`
	// MaxUnattendedWakes caps the woken runs that follow one another
	// with no client input in between. Zero means no limit.
	MaxUnattendedWakes int `json:"max_unattended_wakes,omitempty"`
}

// Reasoning are the reasoning control's settings.
type Reasoning struct {
	// Chat is the reasoning level the chat model runs at: default,
	// minimal, low, medium, high, xhigh, max, off or a budget in tokens. The default
	// sends no reasoning field at all, and off asks the model not to
	// think.
	Chat *string `json:"chat,omitempty"`
}

// Sampling are one model's sampling overrides.
//
// A field the settings leave out is not sent: the model's own default
// applies.
type Sampling struct {
	// Temperature is the sampling temperature.
	Temperature *float64 `json:"temperature,omitempty"`
	// TopP is the nucleus sampling share.
	TopP *float64 `json:"top_p,omitempty"`
	// TopK is the number of tokens the sampler considers.
	TopK *float64 `json:"top_k,omitempty"`
	// MinP is the minimum probability a token needs.
	MinP *float64 `json:"min_p,omitempty"`
}

// Finish are the typed result's settings.
type Finish struct {
	// SchemaFile is the file holding the JSON schema the result is
	// validated against. A relative path is beside the settings file,
	// and a leading ~/ is under the home directory.
	SchemaFile string `json:"schema_file,omitempty"`
}

// CLIRegistry are the cli registry's settings.
type CLIRegistry struct {
	// Paths are the registry directories, resolved against the working
	// directory; a path that starts with ~/ is under the home directory
	// instead.
	Paths []string `json:"paths,omitempty"`
	// Commands are the commands that print a cli-registry manifest to
	// their standard output. They run once, when the session is built, in
	// the order they are named, beside the manifests the paths hold: a
	// command's output is a manifest in JSON, and the same checks apply to
	// it. A command that exits non-zero, or whose output does not load,
	// fails the build and is named by its own argv.
	Commands [][]string `json:"commands,omitempty"`
	// Defaults says whether the manifests in poo's default cli-registry
	// directory load beside the paths. They load when the key is absent
	// or true; a false turns them off, so a binary or a test runs with
	// exactly the manifests it names.
	Defaults *bool `json:"defaults,omitempty"`
}

// Feeds are the feed manifests' settings.
type Feeds struct {
	// MaxInstances limits concurrent model feed instances. Zero uses the core default.
	MaxInstances int        `json:"max_instances,omitempty"`
	Filter       FeedFilter `json:"filter,omitempty"`
	// AdHoc holds the operator's policy for agent-supplied feed
	// commands. It is off unless enabled here.
	AdHoc FeedAdHoc `json:"ad_hoc,omitempty"`
	// Paths are the feed manifest directories, resolved against the
	// working directory; a path that starts with ~/ is under the home
	// directory instead.
	Paths []string `json:"paths,omitempty"`
	// Commands are the commands that print a feed manifest to their
	// standard output, run and checked the way cli_registry.commands are.
	Commands [][]string `json:"commands,omitempty"`
	// Defaults says whether the manifests in poo's default feeds
	// directory load beside the paths. They load when the key is absent
	// or true; a false turns them off, so a binary or a test runs with
	// exactly the manifests it names.
	Defaults *bool `json:"defaults,omitempty"`
	// Timer says whether the built-in timer feed attaches to the session.
	// Nil inherits the default (true unless a linked profile defaults it off).
	Timer *bool `json:"timer,omitempty"`
}

// FeedFilter sets the decision state limit for a session's question filters.
type FeedFilter struct {
	MaxBytes *int `json:"max_bytes,omitempty"`
}

// FeedAdHoc is the operator's opt-in policy for agent-supplied feed
// commands.
type FeedAdHoc struct {
	// Enabled lets the model subscribe to a command it supplies. False
	// by default: only configured feeds are exposed.
	Enabled *bool `json:"enabled,omitempty"`
	// MaxDeliveries is a finite session delivery budget shared by all
	// ad-hoc sources, and zero takes the core default.
	MaxDeliveries *int `json:"max_deliveries,omitempty"`
	// MaxWakes is the session wake budget shared by all ad-hoc sources;
	// zero is unlimited.
	MaxWakes *int `json:"max_wakes,omitempty"`
	// LifetimeS caps one ad-hoc subscription's lifetime, in seconds;
	// zero is session-lived and a positive value is never clamped.
	LifetimeS *int `json:"lifetime_s,omitempty"`
}

// MCP are the mcp.json manifests' settings.
//
// A manifest declares the MCP servers a session may start. The settings
// name which files to read; the profile a session runs under selects the
// servers it starts, and nothing starts without a selection.
type MCP struct {
	// Paths are the manifest files and directories, resolved against the
	// working directory; a path that starts with ~/ is under the home
	// directory instead.
	Paths []string `json:"paths,omitempty"`
	// Defaults says whether the manifests in poo's default mcp directory
	// load beside the paths. They load when the key is absent or true; a
	// false turns them off, so a binary or a test runs with exactly the
	// manifests it names.
	Defaults *bool `json:"defaults,omitempty"`
}

// LSP are the lsp.json manifests' settings.
//
// A manifest declares the language servers codegraph may start. The
// settings name which files to read, and the servers load beside the
// manifest paths the way the mcp manifests do; nothing starts until a
// codegraph call needs one.
type LSP struct {
	// Paths are the manifest files and directories, resolved against the
	// working directory; a path that starts with ~/ is under the home
	// directory instead.
	Paths []string `json:"paths,omitempty"`
	// Defaults says whether the manifests in poo's default lsp directory
	// load beside the paths. They load when the key is absent or true; a
	// false turns them off, so a binary or a test runs with exactly the
	// manifests it names.
	Defaults *bool `json:"defaults,omitempty"`
}

// Skills are the skills' settings.
//
// A session names the skills it offers, and the prompt says what
// exists: each skill's name and what it does. The guidance itself is a
// file the model reads when the description fits, so the prompt pays
// for a catalog line and no more.
type Skills struct {
	// Default offers the skills in the directory the rest of the family
	// keeps them in, so a person who already has skills has them without
	// saying where. It is mutually exclusive with UserPath.
	Default *bool `json:"default,omitempty"`
	// UserPath is the directory the person's skills are in, when they
	// keep them somewhere of their own. It is mutually exclusive with
	// Default.
	UserPath *string `json:"user_path,omitempty"`
	// Paths are further directories of skills, resolved against the
	// working directory; a path that starts with ~/ is under the home
	// directory instead. A path that is not there is dropped with a
	// warning: skills are guidance a session offers, and a directory
	// that is missing leaves it with less to offer rather than broken.
	Paths []string `json:"paths,omitempty"`
}

// Session are the session's settings.
type Session struct {
	// Mode is the persistence mode: logged, ephemeral or durable.
	Mode *string `json:"mode,omitempty"`
	// Dir is the directory the session files live in.
	Dir *string `json:"dir,omitempty"`
	// ProjectPrompt includes the working directory's project
	// instructions — AGENTS.md, or CLAUDE.md when there is no
	// AGENTS.md — in the prompt. The loader reads the working
	// directory only; it never walks up to a parent.
	ProjectPrompt *bool `json:"project_prompt,omitempty"`
	// ResumeOnLimitReset has an open session continue by itself once the
	// provider limit that ended a run resets. The default is true.
	ResumeOnLimitReset *bool `json:"resume_on_limit_reset,omitempty"`
	// UserPrompt asks for the user's own instructions from the binary's
	// default path. It is the operator's guidance, not the project's:
	// the file is read with the build, not once per session.
	//
	// Naming a file in UserPromptFile asks for the same instructions
	// without this, the way the --user-prompt-file flag does.
	UserPrompt *bool `json:"user_prompt,omitempty"`
	// UserPromptFile is the file the user's instructions are read from.
	// Naming one asks for the instructions on its own. An empty value
	// leaves them to the binary's default path, which UserPrompt
	// reaches.
	UserPromptFile *string `json:"user_prompt_file,omitempty"`
	// Retention says which sessions a prune deletes.
	Retention Retention `json:"retention,omitempty"`
	// Durable are the durable mode's settings.
	Durable Durable `json:"durable,omitempty"`
}

// Retention says which sessions a prune deletes.
//
// Retention is opt-in: a policy with neither an age nor a count deletes
// nothing.
type Retention struct {
	// MaxAgeDays is how old a session's last activity must be.
	MaxAgeDays *int `json:"max_age_days,omitempty"`
	// MaxSessions is how many sessions the prune keeps.
	MaxSessions *int `json:"max_sessions,omitempty"`
}

// Durable are the durable mode's settings.
//
// The durable mode stores the session's records in a file and
// continues a run a crash left unsettled. The settings say how the
// continuation is planned, how the session's ownership is held, and
// which store the sessions live in.
type Durable struct {
	// MaxResumptions is how many times a run may be resumed before
	// the planner gives up on it. The default is 3.
	MaxResumptions *int `json:"max_resumptions,omitempty"`
	// LeaseTTL is how long a session's lease lasts before it
	// expires, in seconds. The default is 30.
	LeaseTTLS *int `json:"lease_ttl_s,omitempty"`
	// AutoResume says a loaded session resumes its run itself. The
	// default is false: the session holds the run, idle, until it is
	// asked.
	AutoResume *bool `json:"auto_resume,omitempty"`
	// Store is the store the sessions live in: "file", "sqlite" or
	// "remote". The default is "file".
	Store *string `json:"store,omitempty"`
	// Remote are the remote store's settings: the service's URL, and
	// the environment variable the bearer token is read from.
	Remote Remote `json:"remote,omitempty"`
}

// Remote are the remote store's settings.
//
// A remote store keeps its sessions in a service reached over HTTP(S).
// The URL names the service. The credential environment variable names
// the variable the bearer token is read from.
type Remote struct {
	// URL is the service's base URL: an http or https URL with a host.
	URL *string `json:"url,omitempty"`
	// CredentialEnv is the environment variable the bearer token is read
	// from.
	CredentialEnv *string `json:"credential_env,omitempty"`
}
