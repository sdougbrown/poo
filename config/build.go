package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sdougbrown/poo/config/profile"
	poo "github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/core/prompt/agentsmd"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/ext/compact/handoff"
	"github.com/sdougbrown/poo/ext/compact/mine"
	"github.com/sdougbrown/poo/ext/compact/native"
	pointerstrategy "github.com/sdougbrown/poo/ext/compact/pointer"
	"github.com/sdougbrown/poo/ext/compact/summary"
	"github.com/sdougbrown/poo/ext/feed"
	lspmanifest "github.com/sdougbrown/poo/ext/lsp/manifest"
	lspwire "github.com/sdougbrown/poo/ext/lsp/wire"
	"github.com/sdougbrown/poo/ext/mcp/manifest"
	"github.com/sdougbrown/poo/ext/mcp/wire"
	"github.com/sdougbrown/poo/ext/skill"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/provider/anthropic"
	"github.com/sdougbrown/poo/provider/auth"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/provider/claudeagent"
	"github.com/sdougbrown/poo/provider/embed"
	"github.com/sdougbrown/poo/provider/ollamacloud"
	"github.com/sdougbrown/poo/provider/openai"
	"github.com/sdougbrown/poo/provider/responses"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/safety/perm"
	permissive "github.com/sdougbrown/poo/safety/perm/decide"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/session"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// The names the settings and the profiles use.
const (
	// BaseSection is the name of the prompt's base section.
	BaseSection = "base"
	// ProjectSection is the name of the prompt's project section: the
	// working directory's instructions the model reads.
	ProjectSection = "project"
	// UserSection is the name of the prompt's user section: the
	// operator's own instructions, which the project's follow.
	UserSection = "user"
	// ToolBash is the name of the bash tool.
	ToolBash = "bash"
	// ToolCallMCP is the name of the tool that calls a session's MCP
	// tools.
	ToolCallMCP = cli.CallMCPToolName
	// ToolCodegraph is the name of the tool that answers symbol
	// questions, through a session's language servers when one runs.
	ToolCodegraph = "codegraph"
)

// The defaults the settings take when they do not say otherwise.
const (
	// DefaultSessionDir is where the session files live when the
	// settings do not say.
	DefaultSessionDir = "~/.local/state/poo/sessions"
	// DefaultSessionMode is the persistence mode a session runs in
	// when the settings do not say.
	DefaultSessionMode = "logged"
	// DefaultContextStrategy is how the view is compacted when the
	// settings do not say. A run that hits the window composes the
	// working context from pointers over the retained history instead
	// of rereading the covered transcript whole, and carries on; a
	// consumer that wants the run to stop instead names handoff.
	DefaultContextStrategy = "pointer"
	// DefaultExecutor is the executor the commands run through when
	// the settings do not say.
	DefaultExecutor = "local"
	// DefaultTruncationRetries is how many times a run asks the model to
	// say less when the settings do not say. A model that overruns its
	// output limit usually finishes on the retry. A run that does not
	// retry settles output_truncated on the first overrun.
	DefaultTruncationRetries = 1
)

// The overrides a command line makes.
//
// The precedence is the profile, then the settings file, then these:
// the last one that says something wins, except manifest paths add to
// the settings' paths.
type Overrides struct {
	// Profile is the name of the profile the session is built from.
	Profile string
	// RolesFile is the roles file the command line names, replacing the
	// settings' own. Its path is already resolved against the invocation's
	// working directory.
	RolesFile string
	// Model is the chat model the command line names. It overrides the
	// chat role only, and it is set above the launch defaults.
	Model string
	// ModelSource names where Model came from. An empty source reads as "model".
	ModelSource string
	// Reasoning is the chat reasoning level the command line names. It is
	// set only when the caller supplied the flag, so an absent value leaves
	// the launch's own level standing.
	Reasoning string
	// PermissionUnmatched is the action for a side-effecting call no
	// rule covers.
	PermissionUnmatched string
	// PermissionFallback is the decision when the asker chain is
	// exhausted.
	PermissionFallback string
	// SessionDir is the directory the session files live in.
	SessionDir string
	// SessionMode is the persistence mode: logged or ephemeral.
	SessionMode string
	// SystemPrompt is the file holding the prompt's base section.
	SystemPrompt string
	// AppendSystemPrompt is the text appended to the prompt's base
	// section.
	AppendSystemPrompt string
	// FeedsPaths are additional feed manifest paths.
	FeedsPaths []string
	// MCPPaths are additional mcp manifest paths.
	MCPPaths []string
	// LSPPaths are additional lsp manifest paths.
	LSPPaths []string
	// CLIRegistryPaths are additional cli registry manifest paths.
	CLIRegistryPaths []string
	// SkillsPaths are additional directories of skills.
	SkillsPaths []string
	// CredentialEnvNames are environment names a launcher provisions for
	// poo's own subsystems. They stay in the session environment, which the
	// feed and a cli entry's bindings read, and are removed from the
	// environment a model-invoked tool subprocess receives.
	CredentialEnvNames []string
	// ProjectPrompt asks for the working directory's project
	// instructions, whatever the settings say.
	ProjectPrompt bool
	// UserPromptFile names the file the user's instructions are read
	// from, whatever the settings say.
	UserPromptFile string
}

// The environment variables a shell or a launcher names a build's
// manifests and credentials by.
const (
	// EnvFeedsPath names the feed manifest paths.
	EnvFeedsPath = "POO_FEEDS_PATH"
	// EnvMCPPath names the mcp manifest paths.
	EnvMCPPath = "POO_MCP_PATH"
	// EnvLSPPath names the lsp manifest paths.
	EnvLSPPath = "POO_LSP_PATH"
	// EnvCLIRegistryPath names the cli registry manifest paths.
	EnvCLIRegistryPath = "POO_CLI_REGISTRY_PATH"
	// EnvCredentialEnv names the environment names a launcher declares
	// for poo's own subsystems.
	EnvCredentialEnv = "POO_CREDENTIAL_ENV"
	// EnvSkillsPath names the directories a session offers skills from.
	EnvSkillsPath = "POO_SKILLS_PATH"
)

// EnvOverrideNames are the variables EnvOverrides reads, in the order it
// reads them. The same names are kept out of a tool's child environment.
var EnvOverrideNames = []string{EnvFeedsPath, EnvMCPPath, EnvLSPPath, EnvCLIRegistryPath, EnvCredentialEnv, EnvSkillsPath}

// EnvOverrides adds what the environment names after the caller's own values.
//
// POO_FEEDS_PATH, POO_MCP_PATH, POO_CLI_REGISTRY_PATH and POO_SKILLS_PATH are
// path lists, and POO_CREDENTIAL_ENV is a list of environment names a launcher
// declares for poo's own subsystems. The returned overrides hold fresh slices,
// so appending to them never writes into the caller's.
func EnvOverrides(o Overrides) Overrides {
	paths := func(existing []string, name string) []string {
		result := append([]string{}, existing...)
		if value, ok := os.LookupEnv(name); ok {
			for _, path := range filepath.SplitList(value) {
				if path != "" {
					result = append(result, path)
				}
			}
		}
		return result
	}
	o.FeedsPaths = paths(o.FeedsPaths, EnvFeedsPath)
	o.MCPPaths = paths(o.MCPPaths, EnvMCPPath)
	o.LSPPaths = paths(o.LSPPaths, EnvLSPPath)
	o.CLIRegistryPaths = paths(o.CLIRegistryPaths, EnvCLIRegistryPath)
	o.CredentialEnvNames = paths(o.CredentialEnvNames, EnvCredentialEnv)
	o.SkillsPaths = paths(o.SkillsPaths, EnvSkillsPath)
	return o
}

// BuildOptions are what a build needs.
//
// The binary says what it has: the tools it links, the executors it
// links, the profiles it offers and the askers it can ask. The
// settings say what the operator wants. The build puts the two
// together.
type BuildOptions struct {
	// Settings are the loaded settings.
	Settings *Settings
	// Overrides are the settings a command line changed.
	Overrides Overrides
	// WorkingDir is the directory the session works in.
	WorkingDir string
	// DefaultProfile is the profile a session runs under when neither
	// the command line nor the settings name one.
	DefaultProfile string
	// Tools are the tools the binary links, by name.
	Tools map[string]ToolFactory
	// LSPLauncher builds the language-server locator a session's
	// profile selected. The seam is the MCP launcher's: a profile that
	// selects a server on a build with no launcher fails the build,
	// because a session of that build could not start what its
	// profile selected.
	LSPLauncher LSPLauncher
	// WorkspaceDialer opens remote workspace clients. A build whose
	// active workspace options bind a remote workspace needs it. A nil
	// dialer fails the build naming the workspace rather than running
	// against the local directory.
	WorkspaceDialer poo.WorkspaceDialer
	// MCPLauncher starts the MCP servers a session's profile selected.
	//
	// The settings and the profiles stay free of the client: the
	// launcher is the binary's one seam to it, so a binary that links
	// no launcher never links the client at all. A profile that selects
	// a server on a build with no launcher fails the build, because a
	// session of that build could not start what its profile selected.
	MCPLauncher MCPLauncher
	// ObserveSocket opens the process's observer socket, if it is not open
	// yet, and reports its path. A feed that names `session:observe_socket`
	// resolves through it; nil means the binary serves no observers.
	ObserveSocket func() (string, error)
	// Profiles are the profiles the binary links.
	Profiles []profile.Profile
	// Executors are the executors the binary links.
	Executors *exec.Registry
	// Askers are the names of the askers the binary can ask, in the
	// order the chain asks them when the settings do not say.
	Askers []string
	// Wire is the client the wire asker asks. Nil when the binary has
	// no wire.
	Wire perm.Client
	// Logger receives the catalog's warnings.
	Logger *slog.Logger
	// HTTPClient is the client the transports use.
	HTTPClient *http.Client
	// BaseRuntime supplies a shared HTTP client and, only for identical
	// effective model inputs, its live catalog.
	BaseRuntime *Runtime
	// ProjectSkills includes the working directory's .agents/skills if present.
	ProjectSkills bool
	// Build names the binary that owns the sessions.
	Build poo.BuildInfo
	// NoChatModel lets the build succeed without a chat model.
	//
	// A command that only shows the prompt does not need a model: the
	// prompt names the model, and a name may be empty. Discovery is cache-only.
	NoChatModel bool
	// DeferCommandDiscovery limits startup probes to endpoints used by launch roles.
	DeferCommandDiscovery bool
	// UserPromptFile is the file the binary reads the user's
	// instructions from when the settings name none. An empty value
	// leaves the feature with no default path.
	UserPromptFile string
	// PromptFS is the prompt directory the binary embeds.
	//
	// The files replace the sections they name after the binary's
	// embedded defaults and before the settings, so an operator's
	// `system_prompt` settings keep the last word. A nil FS keeps the
	// embedded defaults alone.
	PromptFS fs.FS
}

// LSPLauncher builds the locator a live session resolves through.
//
// The seam is the MCP launcher's: the build holds the requirement, the
// binary links the client, and an attach starts the servers over the
// session's own words — its id, its working directory, its close. The
// locator starts a server on the first call that needs one, so a
// launch here starts none; it hands back a locator wired to the
// session, and the session's end stops what it started.
type LSPLauncher func(ctx context.Context, launch LSPLaunchSelection) (LSPLocator, error)

// LSPLocator is the locator a live session resolves through: the
// surface the codegraph tool reads. The lsp package's own locator
// satisfies it, and the answers its methods trade are the wire
// vocabulary's — the settings and the profiles name the vocabulary
// and launch nothing, the way the MCP launcher's seam keeps them free
// of the client.
type LSPLocator interface {
	// SymbolAnswers answers a name-addressed verb for every selected
	// server: the declaration sites first, then the verb's rows from
	// each. Rows outside the searched base are dropped. It reports
	// whether any server answered, and the note a failed server wants
	// in the header. A base that names a file scopes the dispatch to
	// the server claiming that file's extension.
	SymbolAnswers(ctx context.Context, verb, symbol, base, dir, sessionID string) ([]lspwire.Answer, bool, string)
	// Outline answers the file's shape for one file: the declarations
	// the server claiming the file's extension resolves in it. It
	// reports whether a server answered, and the note a failed server
	// wants in the header.
	Outline(ctx context.Context, path, dir, sessionID string) ([]lspwire.Answer, bool, string)
	// AnsweredExtensions returns the extensions of the servers that
	// answered in the last SymbolAnswers or Outline call: the set a
	// caller may skip its own walk for. A server that failed leaves
	// its extension out, so the caller's fallback stands.
	AnsweredExtensions() map[string]bool
	// Stop shuts every server the locator started. The session's close
	// calls it; the locator is not usable after.
	Stop()
}

// LSPLaunchSelection is the words a session's locator resolves with.
type LSPLaunchSelection struct {
	// SessionID is the session's own identifier: the value a
	// manifest's ${session:id} resolves to.
	SessionID string
	// WorkingDir is the directory the session works in, and the root
	// the servers resolve against.
	WorkingDir string
	// Scrub is the rule the host environment is scrubbed with.
	Scrub exec.Scrub
	// Set is the selected servers' set: the declarations the session
	// resolves through, with the templates their launch resolves.
	Set *lspmanifest.Set
}

// MCPLauncher starts the selected MCP servers for a live session.
//
// The launcher is the binary's link to the client: the settings hold
// the declarations and the selection, and this is what turns the
// selection into the processes the session owns. It runs once per
// session, under the session's own lifetime context, and returns what
// that session closes when it ends. The launch is the launcher's
// transaction: a launcher that fails has started nothing of its own —
// whatever it started before the failure stops — and the failure names
// the server that did not start.
type MCPLauncher func(ctx context.Context, launch MCPLaunchSelection) (MCPRunning, error)

// MCPLaunchSelection is what one session's launch needs from the
// session that asked for it.
type MCPLaunchSelection struct {
	// SessionID is the session's own identifier: the value a
	// manifest's ${session:id} resolves to.
	SessionID string
	// WorkingDir is the directory the session works in, and the
	// directory the servers run in.
	WorkingDir string
	// Scrub is the rule the host environment is scrubbed with. The
	// servers run with the scrubbed environment plus the manifests'
	// own entries, and a manifest's explicit ${NAME} still resolves
	// through the environment lookup the scrub leaves alone.
	Scrub exec.Scrub
	// Servers are the selected servers' declarations, with their
	// templates unresolved: the launch resolves them from the values
	// here.
	Servers []manifest.Server
}

// MCPServer is one server a session started, as the tools over the servers
// read it.
//
// config does not import the tool packages, so the seam is structural: the
// per-server views the binary's call tool dispatches through answer to this,
// the way the generated toolset does. The settings read the same views for
// the session's snapshot, so what a handle lists is what the call reaches,
// and no second list stands between them.
type MCPServer interface {
	// Name is the server's declared name.
	Name() string
	// Tools returns the tools the server listed at startup.
	Tools() []wire.Tool
	// CallTool calls one of them, by the server's own name for it.
	CallTool(ctx context.Context, tool string, args json.RawMessage) (wire.CallResult, error)
}

// MCPRunning is what a launcher started for a session.
//
// The session closes it when it ends. Close is idempotent, and the
// processes it owns are stopped by it — nothing else reaps the
// servers.
type MCPRunning interface {
	// Close stops the server and waits for its process to end.
	Close() error
	// Servers returns the per-server views the tools over the servers read:
	// one per server the launch started, in the selection's order. The
	// snapshot and the dispatch read the same views, so a tool the handle
	// lists is one the call reaches.
	Servers() []MCPServer
	// Subscribes reports whether the named server advertised resource
	// subscriptions at startup: a feed over one of the server's declared
	// resources needs the capability to subscribe to it.
	Subscribes(server string) bool
	// ResourceFeed returns the runner of one resource the named server
	// holds: the feed drains the resource's reads through the filters the
	// feed's manifest declares.
	ResourceFeed(server, uri string) poo.FeedRunner
	// Offered returns the tools the servers listed at startup, as the
	// entries the model reaches through the MCP call: one per tool,
	// qualified with the server's name, naming the call that runs it and
	// the argument that names it. It is the entries of the views Servers
	// returns, derived the way the dispatch's own tool derives them, so the
	// session's search and its prompt list the same value the call
	// dispatches. The build reads them once, at attach.
	Offered() []cli.Offered
}

// Runtime is what a build produced.
//
// It holds everything a session needs: the options, the store, the
// catalog, the policy and the askers, and the profiles the binary
// offers.
type Runtime struct {
	// Options are the session's options.
	Options poo.Options
	// Store is the store the session's records go to. It is nil in
	// the ephemeral mode, where nothing is written.
	Store *session.FileStore
	// Catalog is the model catalog the roles are resolved in.
	Catalog *catalog.Catalog
	// LaunchRoles is the role and reasoning resolution the runtime was
	// built from. It reports the source of each value.
	LaunchRoles *RoleResolution
	// Registry is the cli registry the settings name, or nil when they name none.
	// Availability narrows it to the entries the profile may call. A profile that
	// earns no catalog leaves it as the manifests loaded it, and no tool or
	// prompt section reads it.
	Registry *cli.Catalog
	// Skills are the skills the session offers — the catalog's and the
	// hidden ones, each invocable by name — or nil when it offers none.
	Skills *skill.Set
	// loaded is the registry as the manifests loaded it, before availability
	// narrows what a profile offers. The profiles the binary lists are judged
	// against it, each under its own profile fact.
	loaded *cli.Catalog
	// registryOffered reports whether the session offers tools over the
	// catalog. A binary may link them, and a profile may name them, without the
	// session offering any.
	registryOffered bool
	// elevatedTools are the catalog's entries the session offers as tools of
	// their own, in name order. It is empty when the session offers the call
	// tool over the catalog instead, and the prompt carries the catalog's
	// section beside it.
	elevatedTools []poo.ToolInfo
	// registryFromDefaults and feedsFromDefaults report that the only
	// manifest paths the build loaded came from the default directories.
	// An error that would say "the settings" names the real source.
	registryFromDefaults bool
	feedsFromDefaults    bool
	// chatModelResolved reports whether the build resolved a chat
	// model: a build that runs without one says so when a profile's
	// opt-in cannot render, instead of naming a model that is not
	// there.
	chatModelResolved bool
	// Feeds are the feed manifests the settings name, or nil when the
	// settings name none.
	Feeds *feed.Set
	// observeSocket is BuildOptions.ObserveSocket.
	observeSocket func() (string, error)
	// MCPServers are the MCP servers the chosen profile selects, in
	// selection order. Nothing starts without one: the manifests load
	// the declarations, and the selection is what a session starts.
	MCPServers []string
	// LSPServers are the language servers the chosen profile selects,
	// in selection order. Nothing resolves without one: the manifests
	// load the declarations, and the selection is what a codegraph
	// call resolves through.
	LSPServers []string
	// mcpSet are the MCP servers the manifests declare, or nil when the
	// settings name no manifest. The selection reads it, and a session
	// starts the servers its profile selects from it.
	mcpSet *manifest.Set
	// mcpLauncher starts one selected server for a live session. It is
	// the binary's link to the client, and nil when the binary links
	// none: a profile that selects a server on such a binary fails the
	// build rather than a session that cannot start what it selected.
	mcpLauncher MCPLauncher
	// lspLauncher builds the locator a live session resolves through.
	// It is the binary's link to the lsp client, and nil when the
	// binary links none: a profile that selects a server on such a
	// binary fails the build rather than a session that cannot start
	// what it selected.
	lspLauncher LSPLauncher
	// toolFactories are the tools the binary links, and toolOptions the
	// settings' own options for them. The attach builds the tools over the
	// servers a session started a second time, from the same two values, so
	// the offering a session reaches is the one it launched and never a
	// second wiring.
	toolFactories map[string]ToolFactory
	toolOptions   ToolOptions
	// envScrub is the rule the MCP servers a session starts are launched
	// with: the tools' scrub, and the names a launcher declared, which a
	// server reaches only through an explicit manifest reference.
	envScrub exec.Scrub
	// executor is the executor the commands run through: the tools
	// that run one, the feeds, and the command a hook's probe runs. It
	// is nil when nothing runs a command.
	executor exec.Executor
	// viewExecutorErr is why view feeds cannot run when the binary links
	// no executor for them. A negotiated opening reports this error on
	// each view feed's faulted row instead of failing the build.
	viewExecutorErr string
	// hooks are the hooks the chosen profile runs, compiled once. Each
	// session builds its own runners from them, so the policy is
	// shared read-only and the firing counts are the session's.
	hooks []*hook.Compiled
	// deciderModel is the model the session's decider asks, when there
	// is one.
	deciderModel poo.ModelInfo
	// decider is the decider the session and the tools over the
	// registry share. It is nil when the settings name no decider.
	decider decide.Decider
	// deciderErr is why the session has no decider.
	deciderErr error
	// embedModel, embedClient and embedErr are the embed role's resolution,
	// read once; embedClient is nil when the settings name no embed role.
	embedModel  poo.ModelInfo
	embedClient embed.Client
	embedErr    error
	embedOnce   sync.Once
	// lspSet is the manifest set the lsp manifests loaded: the
	// declarations a session's locator resolves through. No locator is
	// built here — the attach builds it per session, the way the MCP
	// launcher builds per-session handles.
	lspSet *lspmanifest.Set
	// Policy is the permission policy.
	Policy *perm.Policy
	// Askers are the asker chain, in order.
	Askers []perm.Asker
	// Profiles are the profiles the binary offers.
	Profiles           []poo.Profile
	profileDefinitions []profile.Profile
	resolvedProfiles   map[string]resolvedProfile
	// Profile is the profile the session is built from.
	Profile poo.Profile
	// Models are the models the settings offer, by name.
	Models map[string]poo.ModelInfo
	// Settings are the settings the runtime was built from.
	Settings *Settings
	// Warning is the warning a load prints. It is empty when there is
	// nothing to warn about.
	Warning string
	// Prompt is the prompt the settings ask for.
	Prompt []func(*prompt.Builder)
	// FinishSchema is the JSON schema a finish result is validated
	// against. It is nil when the settings name no schema.
	FinishSchema json.RawMessage
	// SessionDir is the directory the session files live in.
	SessionDir string
	// SessionMode is the persistence mode the session runs in.
	SessionMode string
	// Build names the binary that owns the sessions.
	Build poo.BuildInfo
	// Env is the base a tool's child environment is built from, not that
	// environment: each tool scrubs it with the rules it was built with, so a
	// launcher's credential can stay here for the feed and a cli entry's
	// bindings while a model-invoked child never sees it.
	Env []string
	// DeclaredCredentialEnvNames are the environment names a launcher declared
	// for poo's own subsystems. They are the opposite of the endpoint
	// credentials above: those are removed from Env itself, while these stay
	// in Env so the feed and a cli entry's bindings can resolve them, and are
	// removed only from the environment a model-invoked tool receives.
	DeclaredCredentialEnvNames []string
	// ProtectedPaths are the paths the tools must not touch.
	ProtectedPaths []string
	// toolNames are the names of the tools the session offers, in
	// offer order.
	toolNames []string
	// httpClient is the client the transports and the probes use.
	httpClient *http.Client
	// catalogOptions and catalogCredFile record the catalog inputs used to build
	// Catalog so a child runtime can reuse it only for identical catalog options.
	catalogOptions           catalog.Options
	catalogCredFile          string
	deferredCommandDiscovery bool
	// projectPromptField names what asked for the working directory's
	// project instructions, and is empty when nothing did.
	projectPromptField string
}

// WithOverrides returns a copy of the settings with the command line's
// changes applied.
//
// The copy is the effective configuration a command runs with: the
// profile, the permission actions, the session directory and mode, and
// the prompt changes the flags name. The manifest paths are the
// settings' paths followed by the overrides', in fresh lists. The other
// maps and lists are shared, and only the fields an override names are
// replaced.
func WithOverrides(settings *Settings, overrides Overrides) *Settings {
	if settings == nil {
		return nil
	}
	effective := *settings
	if overrides.Profile != "" {
		effective.Profile = overrides.Profile
	}
	if overrides.RolesFile != "" {
		effective.RolesFile = overrides.RolesFile
	}
	if overrides.PermissionUnmatched != "" {
		value := overrides.PermissionUnmatched
		effective.Permission.Unmatched = &value
	}
	if overrides.PermissionFallback != "" {
		value := overrides.PermissionFallback
		effective.Permission.Fallback = &value
	}
	if overrides.SessionDir != "" {
		value := overrides.SessionDir
		effective.Session.Dir = &value
	}
	if overrides.SessionMode != "" {
		value := overrides.SessionMode
		effective.Session.Mode = &value
	}
	if overrides.UserPromptFile != "" {
		value := overrides.UserPromptFile
		effective.Session.UserPromptFile = &value
	}
	if overrides.SystemPrompt != "" {
		effective.SystemPrompt.BaseFile = overrides.SystemPrompt
	}
	if overrides.AppendSystemPrompt != "" {
		effective.SystemPrompt.Append = overrides.AppendSystemPrompt
	}
	if len(overrides.FeedsPaths) > 0 {
		effective.Feeds.Paths = append(append([]string(nil), settings.Feeds.Paths...), overrides.FeedsPaths...)
	}
	if len(overrides.MCPPaths) > 0 {
		effective.MCP.Paths = append(append([]string(nil), settings.MCP.Paths...), overrides.MCPPaths...)
	}
	if len(overrides.LSPPaths) > 0 {
		effective.LSP.Paths = append(append([]string(nil), settings.LSP.Paths...), overrides.LSPPaths...)
	}
	if len(overrides.CLIRegistryPaths) > 0 {
		effective.CLIRegistry.Paths = append(append([]string(nil), settings.CLIRegistry.Paths...), overrides.CLIRegistryPaths...)
	}
	return &effective
}

// ToolFactory builds a tool from the settings.
//
// The factory is the binary's: the binary knows what a tool is, and
// the settings know how it is set up. A tool that needs nothing from
// the settings ignores the options.
type ToolFactory func(ToolOptions) poo.Tool

// ToolOptions are the settings' options for the tools.
type ToolOptions struct {
	// Executor is the executor the tools that run a command use:
	// bash, and the registered tools.
	Executor exec.Executor
	// Scrub is the rules for the child environment.
	Scrub exec.Scrub
	// ProtectedPaths are the paths the tools must not touch.
	ProtectedPaths *protect.Set
	// Registry is the cli registry the registry's tools call. It is nil
	// when the settings name no registry, and when the session's profile
	// earns none of the catalog the manifests loaded.
	Registry *cli.Catalog
	// Search reports that the session searches the catalog instead of
	// listing it, so call_tool points an unknown name at the search.
	Search bool
	// Inputs are the modalities the session's model reads, so a tool that can
	// return one does, rather than refusing what the model cannot see.
	Inputs []poo.Modality
	// CodemodeEngine is the engine selected for the codemode tool.
	CodemodeEngine string
	// CodegraphFrozen enables per-session parser reuse for codegraph.
	CodegraphFrozen bool
	// Embedder is the client the tools that embed share. It is nil when
	// the settings name no embed role, and a tool that reads nil degrades
	// to its no-embed behavior.
	Embedder embed.Client
	// ToolNames are the names of the tools the session offers. A tool
	// whose refusal points at another tool offers that tool only when
	// this list holds its name.
	ToolNames []string
	// DeferredTools are the effective deferred tool patterns for the session
	// (built-in/elevated globs and qualified "<server>/<tool>" MCP globs).
	DeferredTools []string
	// Offered reads the entries the session's models reach through a tool
	// that calls them, as they are now: the catalog's registered commands,
	// which the call tool runs, and the MCP tools the session's servers
	// listed, which the MCP call runs. One read is one snapshot, so a
	// search hit, a refusal's naming and the prompt's catalog line read
	// the same dispatcher and the same argument — and a server that
	// relaunches is read on the generation the session runs, for the
	// handles the offering closes over read the group's current one.
	// A build's offering holds no MCP entry, because a build starts no
	// server; the attach the build set rebuilds the tools over the
	// servers with the session's own.
	Offered cli.Offerings
	// LSP is the language-server locator the codegraph tool reads. The
	// build carries none: the session's attach builds one and rebuilds
	// this tool over it, the way the MCP attach does over its running
	// servers. A session with no selection keeps the nil locator, and
	// the tool answers entirely from its own parsers.
	LSP LSPLocator
	// MCP are the MCP servers a live session started, in selection order:
	// the handles the binary's own launcher returned, which the binary's own
	// tools over them read. The settings pass them through and never read
	// them, because the settings hold no MCP client; a build has none, since
	// a build starts no server. The attach the build set replaces the tools
	// over the servers with per-session instances, so a tool built here
	// describes the offering and the session's own describes what it can
	// reach.
	MCP []MCPRunning
}

// Build turns the settings into the runtime a session is built from.
//
// The build is the whole mapping: the profile's tools, the catalog,
// the policy and its askers, the executor, the prompt and the store.
// It builds options and nothing else: every piece it returns is a
// thing a Go consumer could build by hand.
func Build(opts BuildOptions) (*Runtime, error) {
	if opts.BaseRuntime != nil && opts.HTTPClient == nil {
		opts.HTTPClient = opts.BaseRuntime.httpClient
	}
	settings := opts.Settings
	if settings == nil {
		return nil, &Error{Code: CodeInvalid, Message: "the build has no settings"}
	}
	workingDir := opts.WorkingDir
	if workingDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("config: reading the working directory: %w", err)
		}
		workingDir = wd
	}

	activeProfile := profileNameOf(settings, opts)
	launchRoles, err := settings.ResolveLaunchRoles(opts.Overrides, activeProfile)
	if err != nil {
		return nil, err
	}
	settings = launchRoles.Apply(settings)

	runtime := &Runtime{Settings: settings, httpClient: opts.HTTPClient, LaunchRoles: launchRoles, observeSocket: opts.ObserveSocket}
	// The build's own name is what the runtime's requests call themselves,
	// and the catalog is the first thing built: the probes it carries name
	// the client from the first one, not from the transports alone.
	runtime.Build = opts.Build
	runtime.mcpLauncher = opts.MCPLauncher
	runtime.lspLauncher = opts.LSPLauncher
	// The load's notes are the runtime's: a command prints them with the
	// rest, and the ones the decode kept name the keys it ignored.
	for _, warning := range settings.Warnings() {
		runtime.warn(warning)
	}

	definitions, resolvedProfiles, err := runtime.resolveProfileDefinitions(opts)
	if err != nil {
		return nil, err
	}
	runtime.profileDefinitions = definitions
	runtime.resolvedProfiles = resolvedProfiles

	if err := runtime.resolveRegistry(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolveSkills(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolveFeeds(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolveMCP(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolveLSP(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolveModels(opts); err != nil {
		return nil, err
	}
	runtime.resolveDecider()
	if err := runtime.resolveHooks(opts); err != nil {
		return nil, err
	}
	if err := runtime.resolveProfile(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.checkWorkspaceClient(opts); err != nil {
		return nil, err
	}
	if err := runtime.checkWorkspaceCredentialBindings(); err != nil {
		return nil, err
	}
	if err := runtime.resolveTools(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.checkHookCommandMatches(); err != nil {
		return nil, err
	}
	if err := runtime.checkHookProbes(); err != nil {
		return nil, err
	}
	if err := runtime.resolveLSPLauncher(opts); err != nil {
		return nil, err
	}
	if err := runtime.resolveMCPLauncher(opts); err != nil {
		return nil, err
	}
	if err := runtime.resolveFeedRuns(opts); err != nil {
		return nil, err
	}
	if err := runtime.resolvePolicy(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolveSession(opts, workingDir); err != nil {
		return nil, err
	}
	if err := runtime.resolvePrompt(opts, workingDir); err != nil {
		return nil, err
	}
	// The prompt renders once here, so a loaded file that cannot render on
	// this build's own model, tools, directory and settings fails the
	// build rather than a session.
	if err := poo.CheckPrompt(runtime.Options); err != nil {
		return nil, PromptRenderError(err)
	}
	return runtime, nil
}

// PromptRenderError returns the build failure for a prompt that did not
// render.
//
// The prompt's prose is what is wrong, so the failure names the setting
// the prose came through, and the error underneath names the file.
func PromptRenderError(err error) *Error {
	return &Error{
		Code:  CodeInvalid,
		Field: "system_prompt",
		Err:   err,
	}
}

// resolveProfile picks the profile the session is built from.
//
// The command line names the profile, and the settings do, and the
// binary has a default. The profile names the tools the session
// offers, and every tool it names must be one the binary links.
func (r *Runtime) resolveProfile(opts BuildOptions, workingDir string) error {
	// The manifest resolvers read the same profile the session runs
	// under: the name comes from the one resolution they share.
	name := r.profileName(opts)
	if name == "" {
		return &Error{Code: CodeUnsupported, Message: "the build has no profile to run under"}
	}
	definitions := r.profileDefinitions
	chosen, err := profile.Find(definitions, name)
	if err != nil {
		return &Error{
			Code:    CodeUnsupported,
			Field:   "profile",
			Message: err.Error(),
			Err:     err,
		}
	}
	unmatched := r.profileUnmatched(chosen)
	if opts.Overrides.PermissionUnmatched != "" {
		unmatched = opts.Overrides.PermissionUnmatched
	}
	r.Profile = poo.Profile{Name: chosen.Name, Unmatched: unmatched, Feeds: slices.Clone(chosen.Feeds)}
	// The declared feeds are a presence assertion, not a switch: the
	// operator's feeds.paths still control which feeds run. A
	// declared feed the settings do not load is skipped with a
	// warning, never a failure. A selected MCP server's resource feed is
	// a feed the session runs, so its name answers the assertion too.
	for _, feedName := range chosen.Feeds {
		if !r.hasFeed(feedName) {
			r.warn(poo.MissingFeedWarning(chosen.Name, feedName))
		}
	}
	// The profile's own prompt section is the profile's, so it goes in
	// before the binary's directory and the settings: a later layer
	// still wins over it.
	if chosen.Prompt != "" {
		text := chosen.Prompt
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.Set(prompt.ProfileSection, text)
		})
	}
	for _, tool := range chosen.Tools {
		if !linksTool(opts, tool) {
			return &Error{
				Code:    CodeUnsupported,
				Field:   "profile",
				Message: fmt.Sprintf("the profile %q offers the tool %q, and this binary does not link it", chosen.Name, tool),
			}
		}
		r.Profile.Tools = append(r.Profile.Tools, toolInfo(opts.Tools[tool]))
		r.toolNames = append(r.toolNames, tool)
	}
	// The disabled list is the operator's, so it comes off the profile
	// before the registry joins: a profile whose only side-effecting tool
	// is disabled earns no registry tool, and a disabled registry tool
	// does not come back.
	if err := r.disableTools(opts); err != nil {
		return err
	}
	// The profile's named tools are the operator's choice as well, and the
	// listing does not offer a profile the settings empty, so selecting
	// one cannot run.
	if len(chosen.Tools) > 0 && len(r.Profile.Tools) == 0 {
		return &Error{
			Code:    CodeUnsupported,
			Field:   "tools.disabled",
			Message: fmt.Sprintf("the settings disable every tool the profile %q offers", chosen.Name),
		}
	}
	// The registry is the settings' opt-in: a session whose settings name
	// a registry offers its tools as well.
	if err := r.addRegistryTools(opts); err != nil {
		return err
	}
	// The MCP servers a profile selects are the session's own processes, and
	// the model reaches their tools through one call beside the registry's.
	if err := r.addMCPTools(opts); err != nil {
		return err
	}
	// The core adds the job tools on its own whenever a linked tool may
	// run in the background or the session runs feeds, and the profile
	// offers them with it; the tool that starts an optional feed comes
	// with them.
	r.Profile.Tools = r.applyCoreTools(r.Profile, r.hasFeeds(), r.hasScriptEngine())
	// Deferred tool schemas require find_tool when at least one offered tool
	// or selected MCP server matches.
	if err := r.addDeferredTools(opts); err != nil {
		return err
	}
	profiles, err := r.resolveProfiles(opts, definitions, workingDir)
	if err != nil {
		return err
	}
	r.Profiles = profiles
	return nil
}

// applyCoreTools attaches the core-owned tools (jobs, feeds, scripts,
// workspace) to a profile's tool list using the profile's feature toggles.
func (r *Runtime) applyCoreTools(profile poo.Profile, feeds, hasScriptEngine bool) []poo.ToolInfo {
	// The ad-hoc listing follows the same gate the session uses: the
	// profile must offer bash, whose executor runs the command.
	if r.Settings.Feeds.AdHoc.Enabled != nil && *r.Settings.Feeds.AdHoc.Enabled &&
		slices.ContainsFunc(profile.Tools, func(tool poo.ToolInfo) bool { return tool.Name == ToolBash }) {
		feeds = true
	}
	jobsOn := r.jobsEnabled(profile.Name)
	if !jobsOn {
		profile.Tools = withoutBackground(profile.Tools)
	}
	profile.Tools = withJobTools(profile.Tools, feeds, jobsOn)
	profile.Tools = withFeedsTool(profile.Tools, feeds)
	profile.Tools = withScriptsTool(profile.Tools, r.scriptsEnabled(profile.Name) && hasScriptEngine)
	return r.withWorkspaceTool(profile)
}

// resolveHooks compiles the hooks the chosen profile runs.
//
// The chain is the profile's own, in its order, and each name is
// compiled here rather than at its firing: a hook a runner could not
// execute fails the build, before any session exists. The capability
// the chain needs is asked for in the same place, so a profile that
// runs hooks on a binary without a decision model or an executor is a
// build failure and not a hook that fails open at every call.
func (r *Runtime) resolveHooks(opts BuildOptions) error {
	profile := r.profileName(opts)
	chain := r.chosenProfile(opts).hooks
	if len(chain) == 0 {
		return nil
	}
	compiled := make([]*hook.Compiled, 0, len(chain))
	for _, name := range chain {
		// A name the settings do not declare is refused by
		// checkProfileHooks, which reads every profile definition before
		// a chain is resolved; the entry is read here as the name it is.
		spec := r.Settings.Hooks[name]
		checked, err := hook.Validate(name, spec)
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "hooks." + name,
				Message: fmt.Sprintf("the profile %q runs a hook that does not compile", profile),
				Err:     err,
			}
		}
		compiled = append(compiled, checked)
	}
	if r.decider == nil {
		return &Error{
			Code:    CodeUnavailable,
			Field:   "roles.decider",
			Message: fmt.Sprintf("the profile %q runs hooks, and a hook asks the decision model the role decides", profile),
			Err:     r.deciderErr,
		}
	}
	r.hooks = compiled
	return nil
}

// checkHookCommandMatches holds a command matcher to the tool it
// matches.
//
// A command matcher reads the call's primary argument, and a tool that
// has none has nothing for it to read: every call would be unmatched and
// the hook would never fire, which is a policy the operator believes is
// running. perm refuses the same rule for the same reason.
func (r *Runtime) checkHookCommandMatches() error {
	for _, one := range r.hooks {
		match := one.Match
		if match.Tool == "" || (match.CommandPrefix == "" && len(match.CommandContains) == 0) {
			continue
		}
		tool, offered := r.Options.Tools[match.Tool]
		if !offered || tool == nil || tool.Spec().PrimaryArg != "" {
			continue
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   "hooks." + one.Name,
			Message: fmt.Sprintf("the profile %q runs the hook %q, which matches the tool %q by its command, and the tool has no primary argument to match", r.Profile.Name, one.Name, match.Tool),
		}
	}
	return nil
}

// checkHookProbes holds a tool probe to the tools this session offers.
//
// A probe reaches the session's own tool, so the tool has to be one the
// built session offers — a disabled tool is a tool the probe cannot
// call — and one a hook may read with. A probe that names anything else
// is refused by name rather than failing open at every firing.
func (r *Runtime) checkHookProbes() error {
	for _, one := range r.hooks {
		for _, probe := range one.Context.Probes {
			if probe.Tool == nil {
				continue
			}
			tool, offered := r.Options.Tools[probe.Tool.Name]
			if !offered || tool == nil {
				return &Error{
					Code:    CodeInvalid,
					Field:   "hooks." + one.Name,
					Message: fmt.Sprintf("the profile %q runs the hook %q, whose probe %q calls the tool %q, which this session does not offer", r.Profile.Name, one.Name, probe.Name, probe.Tool.Name),
				}
			}
			if spec := tool.Spec(); !poo.HookReadOnlyToolAllowed(probe.Tool.Name, spec) {
				return &Error{
					Code:    CodeInvalid,
					Field:   "hooks." + one.Name,
					Message: fmt.Sprintf("the profile %q runs the hook %q, whose probe %q calls the tool %q, which cannot run as a read-only probe", r.Profile.Name, one.Name, probe.Name, probe.Tool.Name),
				}
			}
		}
	}
	return nil
}

// coreFeed is one feed the core itself may offer a session when the
// active profile enables it.
type coreFeed struct {
	// spec is the feed's declaration.
	spec poo.FeedSpec
	// command reports that the feed starts a process or a server, so the
	// session needs an executor for it. The timer is native.
	command bool
}

// coreFeedSpecs returns the feeds the core itself offers the active profile.
//
// The list is the single owner of a core feed. The session's feed names,
// the feed specs the session runs, and the executor requirement all derive
// from it. A future core feed is added here once. feeds_timer gates every
// core feed this function returns, not just the timer; give a second core
// feed its own setting before adding it.
func (r *Runtime) coreFeedSpecs() []coreFeed {
	return r.coreFeedSpecsFor(r.Profile.Name)
}

func (r *Runtime) coreFeedSpecsFor(name string) []coreFeed {
	if !r.feedsTimerEnabled(name) {
		return nil
	}
	return []coreFeed{{spec: poo.TimerFeed(), command: false}}
}

// coreFeeds returns the feeds the core itself offers the active profile, by
// name and whether the model may start them.
func (r *Runtime) coreFeeds() map[string]bool {
	return r.coreFeedsFor(r.Profile.Name)
}

func (r *Runtime) coreFeedsFor(name string) map[string]bool {
	feeds := make(map[string]bool)
	for _, core := range r.coreFeedSpecsFor(name) {
		feeds[core.spec.Name] = core.spec.Optional
	}
	return feeds
}

func (r *Runtime) profileDefaults(name string) profile.Defaults {
	if def, err := profile.Find(r.profileDefinitions, name); err == nil {
		return def.Defaults
	}
	return profile.Defaults{}
}

func (r *Runtime) jobsEnabled(name string) bool {
	if v := r.resolvedProfiles[name].jobs.Enabled; v != nil {
		return *v
	}
	if v := r.Settings.Jobs.Enabled; v != nil {
		return *v
	}
	if v := r.profileDefaults(name).JobsEnabled; v != nil {
		return *v
	}
	return true
}

func (r *Runtime) feedsTimerEnabled(name string) bool {
	if v := r.resolvedProfiles[name].FeedsTimer; v != nil {
		return *v
	}
	if v := r.Settings.Feeds.Timer; v != nil {
		return *v
	}
	if v := r.profileDefaults(name).FeedsTimer; v != nil {
		return *v
	}
	return true
}

func (r *Runtime) scriptsEnabled(name string) bool {
	if v := r.resolvedProfiles[name].scriptsEnabled; v != nil {
		return *v
	}
	if v := r.Settings.Scripts.Enabled; v != nil {
		return *v
	}
	if v := r.profileDefaults(name).ScriptsEnabled; v != nil {
		return *v
	}
	return true
}

func (r *Runtime) jobOptions(name string) poo.JobOptions {
	prof := r.resolvedProfiles[name].jobs
	top := r.Settings.Jobs

	enabled := r.jobsEnabled(name)

	shorthand := true
	switch {
	case prof.BackgroundShorthand != nil:
		shorthand = *prof.BackgroundShorthand
	case top.BackgroundShorthand != nil:
		shorthand = *top.BackgroundShorthand
	}

	autoBackground := poo.DefaultAutoBackground
	switch {
	case prof.AutoBackgroundS != nil:
		autoBackground = time.Duration(*prof.AutoBackgroundS) * time.Second
	case top.AutoBackgroundS != nil:
		autoBackground = time.Duration(*top.AutoBackgroundS) * time.Second
	}

	wgEnabled := true
	switch {
	case prof.WaitGuard.Enabled != nil:
		wgEnabled = *prof.WaitGuard.Enabled
	case top.WaitGuard.Enabled != nil:
		wgEnabled = *top.WaitGuard.Enabled
	}

	var sleepThreshold time.Duration
	if s := firstInt(prof.WaitGuard.SleepThresholdS, top.WaitGuard.SleepThresholdS); s != nil {
		if *s == 0 {
			sleepThreshold = -1
		} else {
			sleepThreshold = time.Duration(*s) * time.Second
		}
	}

	var autoWaitThreshold int
	if n := firstInt(prof.WaitGuard.AutoWaitThreshold, top.WaitGuard.AutoWaitThreshold); n != nil {
		if *n == 0 {
			autoWaitThreshold = -1
		} else {
			autoWaitThreshold = *n
		}
	}

	opts := poo.JobOptions{
		Disabled:         !enabled,
		DisableShorthand: !shorthand,
		WaitGuard: poo.WaitGuardOptions{
			Disabled:          !wgEnabled,
			SleepThreshold:    sleepThreshold,
			AutoWaitThreshold: autoWaitThreshold,
		},
		MaxRunning:         top.MaxRunning,
		Timeout:            time.Duration(top.TimeoutS) * time.Second,
		AutoBackground:     autoBackground,
		MaxUnattendedWakes: top.MaxUnattendedWakes,
	}
	if top.OnIdle != nil {
		opts.OnIdle = poo.OnIdle(*top.OnIdle)
	}
	return opts
}

func (r *Runtime) profileDoomLoop(name string) perm.DoomLoop {
	prof := r.resolvedProfiles[name].doomLoop
	top := r.Settings.Permission.DoomLoop
	out := perm.DoomLoop{}
	if v := firstInt(prof.Threshold, top.Threshold); v != nil {
		out.Threshold = *v
	}
	if v := firstInt(prof.NearThreshold, top.NearThreshold); v != nil {
		out.NearThreshold = *v
	}
	switch {
	case prof.Action != nil:
		out.Action = perm.Action(*prof.Action)
	case top.Action != nil:
		out.Action = perm.Action(*top.Action)
	case r.profileDefaults(name).DoomLoopAction != "":
		out.Action = perm.Action(r.profileDefaults(name).DoomLoopAction)
	}
	return out
}

func firstInt(values ...*int) *int {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

// sessionFeeds returns the feeds the session runs. They are the feed
// manifests' feeds, the resource feeds the selected MCP servers declare,
// and the core's own feeds, including the timer when enabled. A resource
// feed is a feed the session runs.
//
// Each entry is the feed's name and whether the model may start it. A
// manifest's feed follows its own word. A core feed follows the core. A
// resource feed is never optional, for the session starts it beside
// itself.
func (r *Runtime) sessionFeeds() map[string]bool {
	feeds := r.coreFeeds()
	for _, spec := range r.Feeds.Specs() {
		if !spec.TargetsModel() {
			continue
		}
		feeds[spec.Name] = spec.Optional
	}
	for _, server := range r.MCPServers {
		for _, decl := range r.mcpSet.Feeds(server) {
			feeds[decl.Name] = false
		}
	}
	return feeds
}

// hasFeed reports whether the session runs a feed by the name.
func (r *Runtime) hasFeed(name string) bool {
	_, ok := r.sessionFeeds()[name]
	return ok
}

// hasFeeds reports whether the session offers feeds. It is false when the
// profile disables the core's timer feed and no manifest or resource feed
// runs; a check that needs a feed to run a command or a server must use
// hasCommandFeeds instead.
func (r *Runtime) hasFeeds() bool {
	return len(r.sessionFeeds()) > 0
}

// hasCommandFeeds reports whether the session runs a model-targeted feed that
// starts a command or a server. A core feed says whether it does; the timer is
// native. View-only feeds activate per opening and do not force an executor at
// build time.
func (r *Runtime) hasCommandFeeds() bool {
	for _, core := range r.coreFeedSpecs() {
		if core.command {
			return true
		}
	}
	for _, spec := range r.Feeds.Specs() {
		if spec.TargetsModel() {
			return true
		}
	}
	if r.mcpSet == nil {
		return false
	}
	for _, server := range r.MCPServers {
		if len(r.mcpSet.Feeds(server)) > 0 {
			return true
		}
	}
	return false
}

// hasViewCommandFeeds reports whether the loaded feed manifests declare at
// least one view-targeted command feed.
func (r *Runtime) hasViewCommandFeeds() bool {
	for _, spec := range r.Feeds.Specs() {
		if spec.TargetsView() {
			return true
		}
	}
	return false
}

// resolveSkills loads the skills the settings name.
//
// The directories are the person's own — the default one, or the one
// they name — and then the paths beside them, resolved by againstDir. A
// directory that is not there is dropped with a
// warning rather than failing the build: skills are guidance a session
// offers, and a tree without the directory is not a tree a session
// cannot work in. A SKILL.md that is there and does not parse is an
// error, because the directory was offered on purpose.
func (r *Runtime) resolveSkills(opts BuildOptions, workingDir string) error {
	settings := r.Settings.Skills
	// The profile's word turns the settings' own catalog off: the
	// default directory, the person's user_path, and project-local
	// .agents/skills all stay off while explicit skills.paths still load.
	skillsDefaults := true
	if chosen := r.chosenProfile(opts); chosen.skillsDefaults != nil && !*chosen.skillsDefaults {
		settings.Default, settings.UserPath = nil, nil
		skillsDefaults = false
	}
	dirs := make([]string, 0, len(settings.Paths)+1)
	switch {
	case settings.UserPath != nil && *settings.UserPath != "":
		path, err := r.skillDir("skills.user_path", *settings.UserPath, false)
		if err != nil {
			return err
		}
		if path != "" {
			dirs = append(dirs, path)
		}
	case settings.Default != nil && *settings.Default:
		// The default is a convention, not a promise: a person who has no
		// skills directory is not told about it every session.
		path, err := r.skillDir("skills.default", skill.DefaultDir, true)
		if err != nil {
			return err
		}
		if path != "" {
			dirs = append(dirs, path)
		}
	}
	paths := append(append([]string{}, settings.Paths...), opts.Overrides.SkillsPaths...)
	resolved, err := againstDir(paths, workingDir)
	if err != nil {
		return &Error{
			Code:    CodeInvalid,
			Field:   "skills.paths",
			Message: "the skills paths cannot be resolved",
			Err:     err,
		}
	}
	if opts.ProjectSkills && skillsDefaults {
		project := filepath.Join(workingDir, ".agents", "skills")
		if info, err := os.Stat(project); err == nil && info.IsDir() && !slices.Contains(resolved, project) {
			resolved = append(resolved, project)
		}
	}
	for _, path := range resolved {
		// A directory that is not there, and a file named where a
		// directory belongs, are both dropped with a warning: skills are
		// guidance a session offers, and a path that is not a directory
		// of them leaves it with less to offer rather than broken.
		info, err := os.Stat(path)
		if err != nil {
			r.warn(fmt.Sprintf("skills.paths: %s holds no skills: %v", path, err))
			continue
		}
		if !info.IsDir() {
			r.warn(fmt.Sprintf("skills.paths: %s is not a directory", path))
			continue
		}
		dirs = append(dirs, path)
	}
	if len(dirs) == 0 {
		return nil
	}
	set, err := skill.Load(dirs...)
	if err != nil {
		return &Error{
			Code:    CodeInvalid,
			Field:   "skills",
			Message: "the skills do not load",
			Err:     err,
		}
	}
	// The read tool reaches the directories that loaded, whatever the
	// catalog shows: a skill the model may not invoke is still one the
	// person may ask it to follow.
	r.Options.ReadRoots = append(r.Options.ReadRoots, set.Dirs()...)
	if set.Len() == 0 {
		return nil
	}
	// Every skill answers to its name, hidden or not: the person's
	// invocation is how a skill the catalog leaves out is followed.
	r.Skills = set
	r.Options.ExpandInput = set.Expand
	if len(set.Catalog()) == 0 {
		return nil
	}
	r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
		b.SetTemplate(skill.SectionName, set.Template())
	})
	return nil
}

// skillDir resolves one skills directory the settings named, and reports
// whether it holds anything to read.
//
// A named directory that is not there is dropped rather than failing the
// build, the rule the paths follow. quiet keeps a convention's absence
// out of the warnings: the default directory is not a promise.
func (r *Runtime) skillDir(field, named string, quiet bool) (string, error) {
	path, err := expandHome(named)
	if err != nil {
		return "", &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the skills directory cannot be read",
			Err:     err,
		}
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		if !quiet {
			r.warn(fmt.Sprintf("%s: %s holds no skills", field, path))
		}
		return "", nil
	}
	return path, nil
}

// warn adds a warning to the runtime's own, so a command prints it with
// the rest.
func (r *Runtime) warn(text string) {
	if text == "" {
		return
	}
	if r.Warning == "" {
		r.Warning = text
		return
	}
	r.Warning += "; " + text
}

// defaultsOn decides whether the default manifest directories load. The
// settings' key speaks first: absent or true means they load. A profile
// that names the toggle speaks last, and its word wins.
func defaultsOn(settingsDefault, profileDefault *bool) bool {
	if profileDefault != nil {
		return *profileDefault
	}
	return settingsDefault == nil || *settingsDefault
}

// manifestWords holds the words the session's own profile resolves for
// the manifest defaults.
type manifestWords struct {
	feeds    bool
	mcp      bool
	registry bool
}

// chosenWords resolves the manifest defaults words the session's own
// profile runs under: the settings' key speaks first, the chosen
// profile's word wins. resolveRegistry, resolveFeeds, resolveMCP and the
// listing's cache seed read this one resolution, so what the session
// loaded and what the seed keys agree by construction.
func (r *Runtime) chosenWords(opts BuildOptions) manifestWords {
	chosen := r.chosenProfile(opts)
	return manifestWords{
		feeds:    defaultsOn(r.Settings.Feeds.Defaults, chosen.FeedsDefaults),
		mcp:      defaultsOn(r.Settings.MCP.Defaults, chosen.mcpDefaults),
		registry: defaultsOn(r.Settings.CLIRegistry.Defaults, chosen.RegistryDefaults),
	}
}

// profileName returns the name of the profile the session runs under:
// the command line's, the settings', the binary's default, or the first
// linked profile's. The resolution is resolveProfile's own, so the
// manifest resolvers read the same profile the session will run under.
func (r *Runtime) profileName(opts BuildOptions) string {
	return profileNameOf(r.Settings, opts)
}

// ResolveProfileName selects a profile without building a session.
// The settings and linked profiles must be the ones supplied to Build.
func ResolveProfileName(opts BuildOptions) (string, error) {
	name := profileNameOf(opts.Settings, opts)
	if _, ok := opts.Settings.Profiles[name]; ok {
		return name, nil
	}
	if _, err := profile.Find(opts.Profiles, name); err != nil {
		// The candidate name comes back beside the error: a reader that
		// filters rather than builds still wants the name the resolution
		// picked, even when the build it would fail.
		return name, &Error{Code: CodeUnsupported, Field: "profile", Message: err.Error(), Err: err}
	}
	return name, nil
}

// profileNameOf resolves the name of the profile a session runs under:
// the command line's, the settings', the binary's default, or the first
// linked profile's.
//
// The build and the roles resolution read this one answer, so the
// profile whose roles file entry applies is the profile the session runs
// under.
func profileNameOf(settings *Settings, opts BuildOptions) string {
	if opts.Overrides.Profile != "" {
		return opts.Overrides.Profile
	}
	if settings.Profile != "" {
		return settings.Profile
	}
	if opts.DefaultProfile != "" {
		return opts.DefaultProfile
	}
	if len(opts.Profiles) > 0 {
		return opts.Profiles[0].Name
	}
	return ""
}

// chosenProfile returns the resolved settings of the profile the
// session runs under, or the zero value when the name is a linked
// profile alone.
func (r *Runtime) chosenProfile(opts BuildOptions) resolvedProfile {
	return r.resolvedProfiles[r.profileName(opts)]
}

// manifestPaths joins the paths one manifest kind loads with the kind's
// default directory, when the kind's word turns the defaults on. It
// reports whether the default directory was the only source: the empty
// set it produces is then nothing at all, and the errors name it rather
// than the settings.
func manifestPaths(paths []string, settingsKey string, on bool) ([]string, bool) {
	out := append([]string(nil), paths...)
	fromDefaultsOnly := false
	if on {
		if dir, ok := defaultManifestDir(settingsKey); ok {
			out = append([]string{dir}, out...)
			fromDefaultsOnly = len(paths) == 0
		}
	}
	return out, fromDefaultsOnly
}

// pathSetKey names a manifest path list the pair cache keys by.
func pathSetKey(paths []string) string {
	parts := make([]string, len(paths))
	for i, path := range paths {
		parts[i] = fmt.Sprintf("%q", path)
	}
	return strings.Join(parts, ",")
}

// commandSetKey names a command list the pair cache keys by. A nil list and
// an empty one are different words — nil inherits the top-level's, an empty
// list clears it — so the key keeps them apart, and a list's argv names it
// so two different lists never share a pair.
func commandSetKey(commands [][]string) string {
	if commands == nil {
		return "inherit"
	}
	parts := make([]string, len(commands))
	for i, argv := range commands {
		parts[i] = fmt.Sprintf("%q", argv)
	}
	return strings.Join(parts, ",")
}

// loadFeeds loads the feed manifests the kind's word on the defaults
// selects, enforcing view-feed provenance (the user feeds directory and the
// paths the operator names), and the ones the commands print. The commands are the caller's own resolved
// list — the chosen profile's for a session, a variant's for the listing —
// with the top-level list standing in when the caller has none. A failure
// names the settings' key even when the list is a profile's: the profile's
// own list was checked under its own name before any command ran. No path
// and no command is no set: the resolver returns nil, and the session runs
// none. It reports any provenance warnings and whether the default
// directory was the only source.
func (r *Runtime) loadFeeds(opts BuildOptions, workingDir string, on bool, feedsPaths []string, feedsCommands [][]string) (*feed.Set, []string, bool, error) {
	paths, fromDefaultsOnly := manifestPaths(
		appendUniqueStrings(appendUniqueStrings(r.Settings.Feeds.Paths, feedsPaths), opts.Overrides.FeedsPaths), "feeds", on)
	if feedsCommands == nil {
		feedsCommands = r.Settings.Feeds.Commands
	}
	if err := checkCommands("feeds.commands", feedsCommands); err != nil {
		return nil, nil, fromDefaultsOnly, err
	}
	printed, err := runManifestCommands(feedsCommands)
	if err != nil {
		return nil, nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   "feeds.commands",
			Message: "the feeds commands do not produce their manifests",
			Err:     err,
		}
	}
	// A command is a source the operator named, so the default directory is
	// not the only one: a failure that would say "the default directory" says
	// the settings instead.
	if len(printed) > 0 {
		fromDefaultsOnly = false
	}
	if len(paths) == 0 && len(printed) == 0 {
		return nil, nil, fromDefaultsOnly, nil
	}
	resolved, err := againstDir(paths, workingDir)
	if err != nil {
		return nil, nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   "feeds.paths",
			Message: "the feeds paths cannot be resolved",
			Err:     err,
		}
	}
	// The user feeds directory and every path the operator named are trusted
	// to declare view-targeted feeds: naming a path is the operator's own
	// choice, and a command's manifest is still not.
	userDir, _ := defaultManifestDir("feeds")
	trusted := append([]string{userDir}, resolved...)
	set, warnings, err := feed.LoadFromSources(trusted, append(pathSources(resolved), printed...)...)
	if err != nil {
		field := "feeds.paths"
		message := "the feeds do not load"
		if errorFromCommand(err, printed) {
			field, message = "feeds.commands", "a command's feed manifest does not load"
		}
		return nil, nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: message,
			Err:     err,
		}
	}
	return set, warnings, fromDefaultsOnly, nil
}

// loadMCP loads the mcp.json manifests the kind's word on the defaults
// selects. No paths is no set: the resolver returns nil, and no server can be
// selected. It reports whether the default directory was the only source.
func (r *Runtime) loadMCP(opts BuildOptions, workingDir string, on bool) (*manifest.Set, bool, error) {
	// The one resolution the session and the mcp commands share; the
	// word is the caller's own, the one chosenWords resolved.
	paths, fromDefaultsOnly, err := MCPManifestPaths(r.Settings, workingDir, opts.Overrides.MCPPaths, on)
	if err != nil {
		return nil, false, &Error{
			Code:    CodeInvalid,
			Field:   "mcp.paths",
			Message: "the mcp paths cannot be resolved",
			Err:     err,
		}
	}
	set, err := manifest.Load(paths...)
	if err != nil {
		return nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   "mcp.paths",
			Message: "the mcp manifests do not load",
			Err:     err,
		}
	}
	return set, fromDefaultsOnly, nil
}

// loadRegistry loads the cli catalog the kind's word on the defaults
// selects, and the one the commands print, with the checks the session's
// own load carries: a session reference the session scope does not carry
// fails the build, and the conditions the manifests declare must be ones poo
// can supply. The commands are the caller's own resolved list — the chosen
// profile's for a session, a variant's for the listing — with the top-level
// list standing in when the caller has none. A failure names the settings'
// key even when the list is a profile's: the profile's own list was checked
// under its own name before any command ran.
func (r *Runtime) loadRegistry(opts BuildOptions, workingDir string, on bool, registryPaths []string, registryCommands [][]string) (*cli.Catalog, bool, error) {
	paths, fromDefaultsOnly := manifestPaths(
		appendUniqueStrings(appendUniqueStrings(r.Settings.CLIRegistry.Paths, registryPaths), opts.Overrides.CLIRegistryPaths), "cli_registry", on)
	if registryCommands == nil {
		registryCommands = r.Settings.CLIRegistry.Commands
	}
	if err := checkCommands("cli_registry.commands", registryCommands); err != nil {
		return nil, fromDefaultsOnly, err
	}
	printed, err := runManifestCommands(registryCommands)
	if err != nil {
		return nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   "cli_registry.commands",
			Message: "the cli registry commands do not produce their manifests",
			Err:     err,
		}
	}
	if len(printed) > 0 {
		fromDefaultsOnly = false
	}
	if len(paths) == 0 && len(printed) == 0 {
		return nil, fromDefaultsOnly, nil
	}
	resolved, err := againstDir(paths, workingDir)
	if err != nil {
		return nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   "cli_registry.paths",
			Message: "the cli registry paths cannot be resolved",
			Err:     err,
		}
	}
	catalog, err := cli.LoadSources(append(pathSources(resolved), printed...)...)
	if err != nil {
		field := "cli_registry.paths"
		message := "the cli registry does not load"
		if errorFromCommand(err, printed) {
			field, message = "cli_registry.commands", "a command's cli registry manifest does not load"
		}
		return nil, fromDefaultsOnly, &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: message,
			Err:     err,
		}
	}
	// A session reference the session scope does not carry fails the
	// build, the way a feed's does: the error would otherwise reach the
	// model one call at a time instead of the operator once, at the
	// manifest.
	for _, entry := range catalog.Entries() {
		bindings, _ := catalog.EnvBindings(entry.Name)
		for _, binding := range bindings {
			if !binding.Reference || binding.Scope == "" {
				continue
			}
			if err := exec.ValidSessionReference(binding.Scope, binding.From); err != nil {
				return nil, fromDefaultsOnly, &Error{
					Code:    CodeInvalid,
					Field:   "cli_registry.paths",
					Message: fmt.Sprintf("the tool %q declares an unknown session reference", entry.Name),
					Err:     err,
				}
			}
		}
	}
	if err := checkRegistryConditions(catalog.AvailabilityInputs()); err != nil {
		return nil, fromDefaultsOnly, err
	}
	return catalog, fromDefaultsOnly, nil
}

// resolveRegistry loads the cli registries the kind's word on the
// defaults selects. The catalog is loaded here,
// once: the commands a session may call are the ones its registry holds
// when the session is built, and a session does not reload one.
func (r *Runtime) resolveRegistry(opts BuildOptions, workingDir string) error {
	chosen := r.chosenProfile(opts)
	catalog, fromDefaultsOnly, err := r.loadRegistry(opts, workingDir, r.chosenWords(opts).registry, chosen.registryPaths, chosen.registryCommands)
	if err != nil {
		return err
	}
	// The default directories are the build's own suggestion, so an
	// empty one is no registry at all: a person who created the
	// directory but holds no manifests left the build exactly where it
	// was. Paths the settings or the overrides named keep the behavior
	// those paths have always had.
	if catalog != nil && catalog.Len() == 0 && fromDefaultsOnly {
		catalog = nil
	}
	r.registryFromDefaults = catalog != nil && fromDefaultsOnly
	r.Registry = catalog
	r.loaded = catalog
	return nil
}

// DefaultManifest describes one manifest kind that loads from a default
// directory.
type DefaultManifest struct {
	// Kind is the default directory's name under poo's config directory.
	Kind string
	// SettingsKey is the settings block whose defaults switch turns the
	// kind off.
	SettingsKey string
}

// defaultManifests are the manifest kinds that load from the default
// directories. The list is the kinds' single owner: the resolvers read
// their kinds here, and anything that turns the defaults off turns off
// everything the list names, so a kind added here is isolated with the
// others or loaded nowhere.
var defaultManifests = []DefaultManifest{
	{Kind: "feeds", SettingsKey: "feeds"},
	{Kind: "mcp", SettingsKey: "mcp"},
	{Kind: "lsp", SettingsKey: "lsp"},
	{Kind: "cli-registry", SettingsKey: "cli_registry"},
}

// DefaultManifests returns the manifest kinds that load from the default
// directories, and the settings block each kind turns off. A suite that
// writes settings turns off everything this list names.
func DefaultManifests() []DefaultManifest {
	out := make([]DefaultManifest, len(defaultManifests))
	copy(out, defaultManifests)
	return out
}

// defaultManifestDir returns poo's default directory for the manifest
// kind whose settings block is the named key, when the directory is
// there. A missing directory is not an error: a person with no defaults
// sees no change, the way the skills' default directory is a convention
// and not a promise.
func defaultManifestDir(settingsKey string) (string, bool) {
	kind := ""
	for _, m := range defaultManifests {
		if m.SettingsKey == settingsKey {
			kind = m.Kind
			break
		}
	}
	if kind == "" {
		return "", false
	}
	if dir, err := UserConfigDir(); err == nil {
		path := filepath.Join(dir, kind)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return path, true
		}
	}
	// The macOS fallback the settings and credentials read: a person
	// whose poo lives under ~/.config keeps their manifests beside
	// them, or the feature is dead for them with nothing said.
	if fallback, ok := userConfigFallbackDir(); ok {
		path := filepath.Join(fallback, kind)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return path, true
		}
	}
	return "", false
}

// againstDir resolves each path. ~ and a path that starts with ~/ are
// under the home directory. Any other relative path, ~user included, is
// under dir. An absolute path is kept.
func againstDir(paths []string, dir string) ([]string, error) {
	resolved := make([]string, 0, len(paths))
	for _, path := range paths {
		path, err := resolvePath(path, dir, false)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, path)
	}
	return resolved, nil
}

// resolveFeeds loads the feed manifests the settings and overrides name.
//
// The paths are resolved by againstDir, and every manifest reachable
// from them joins one set. The set is loaded
// once, when the session is built; a session never reloads it. Nothing
// starts a feed here.
func (r *Runtime) resolveFeeds(opts BuildOptions, workingDir string) error {
	chosen := r.chosenProfile(opts)
	set, warnings, fromDefaultsOnly, err := r.loadFeeds(opts, workingDir, r.chosenWords(opts).feeds, chosen.feedsPaths, chosen.feedsCommands)
	if err != nil {
		return err
	}
	for _, warning := range warnings {
		r.warn(warning)
	}
	// An empty set the defaults alone produced is no feed set at all:
	// the session runs nothing, and the build says nothing.
	if set != nil && set.Len() == 0 && fromDefaultsOnly {
		set = nil
	}
	r.feedsFromDefaults = set != nil && fromDefaultsOnly
	r.Feeds = set
	return nil
}

// resolveLSP loads the lsp.json manifests the defaults word selects and
// holds the servers the profile selected.
//
// A selection narrows the set to the named servers, the way the MCP
// selection does; nothing starts here — a build starts no server, and
// a session's attach launches one on the first call that needs it.
func (r *Runtime) resolveLSP(opts BuildOptions, workingDir string) error {
	paths, fromDefaultsOnly, err := LSPManifestPaths(r.Settings, workingDir, opts.Overrides.LSPPaths,
		LSPDefaultsOn(r.Settings.LSP.Defaults))
	if err != nil {
		return &Error{
			Code:    CodeInvalid,
			Field:   "lsp.paths",
			Message: "the lsp paths cannot be resolved",
			Err:     err,
		}
	}
	var set *lspmanifest.Set
	if len(paths) > 0 {
		set, err = lspmanifest.Load(paths...)
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "lsp.paths",
				Message: "the lsp manifests do not load",
				Err:     err,
			}
		}
		for _, warning := range set.Warnings() {
			r.warn(warning)
		}
		// An empty set the defaults alone produced is no server set at
		// all: a person who created the directory and holds no manifest
		// left the build where it was. Its warnings are already the
		// session's, so the set itself says nothing more.
		if len(set.Names()) == 0 && fromDefaultsOnly {
			set = nil
		}
	}
	// The profile's selection, like the mcp servers': nothing resolves
	// without one, and a name the manifests do not load — or no
	// manifest configured at all — is skipped with a warning, the way a
	// selected mcp server the manifests do not load is one. The
	// selection and its warnings land before any early return, so a
	// profile that selects servers the settings never configure says
	// so.
	profile := r.profileName(opts)
	r.LSPServers = append([]string(nil), r.chosenProfile(opts).lspServers...)
	for _, server := range r.LSPServers {
		if set == nil {
			r.warn(missingLSPServerWarning(profile, server))
			continue
		}
		if _, ok := set.Lookup(server); !ok {
			r.warn(missingLSPServerWarning(profile, server))
		}
	}
	if len(r.LSPServers) == 0 || set == nil {
		// Nothing resolves without a selection, or without a set to
		// resolve one through: the missing pieces warned above, and no
		// server starts.
		return nil
	}
	// A selection names the servers a session may resolve through: the
	// set keeps only those, so a manifest entry no profile selects
	// never starts.
	keep := map[string]bool{}
	for _, server := range r.LSPServers {
		keep[server] = true
	}
	r.lspSet = set.Select(keep)
	return nil
}

// missingLSPServerWarning is what the build says when a profile selects
// a language server the manifests do not load.
func missingLSPServerWarning(profile, server string) string {
	return fmt.Sprintf("the profile %q selects the lsp server %q, and the settings load no server by that name", profile, server)
}

// resolveMCP loads the mcp.json manifests the kind's word on the defaults
// selects, and takes the servers the chosen profile selects from them.
//
// The paths are resolved by againstDir, the warnings the load produced are the
// session's, and nothing starts: the manifests declare the servers a session
// may start, and the profile's selection is what starts one.
func (r *Runtime) resolveMCP(opts BuildOptions, workingDir string) error {
	set, fromDefaultsOnly, err := r.loadMCP(opts, workingDir, r.chosenWords(opts).mcp)
	if err != nil {
		return err
	}
	for _, warning := range set.Warnings() {
		r.warn(warning)
	}
	// An empty set the defaults alone produced is no server set at all: a
	// person who created the directory and holds no manifest left the build
	// where it was. Its warnings are already the session's, so the set itself
	// says nothing more.
	if set != nil && len(set.Names()) == 0 && fromDefaultsOnly {
		set = nil
	}
	r.mcpSet = set
	profile := r.profileName(opts)
	r.MCPServers = append([]string(nil), r.chosenProfile(opts).mcpServers...)
	for _, server := range r.MCPServers {
		if _, ok := set.Lookup(server); ok {
			continue
		}
		r.warn(missingMCPServerWarning(profile, server))
	}
	// The feed names are the settings' own authoring, and their
	// failure is settled before the binary's capability is asked
	// about: a manifest that cannot run says so whatever the binary
	// links.
	if err := r.checkMCPFeedNames(); err != nil {
		return err
	}
	return nil
}

// resolveLSPLauncher holds the launcher requirement a selection
// carries: starting the servers a live session starts is the
// launcher's job, and the requirement is the build's, not the
// session's — the session-building entry points link the launcher, so
// a profile that selects a server builds everywhere the binary runs,
// and an inspection command that never builds a session still passes
// because it builds the same runtime. It runs after the tools
// resolve, so a binary that fails on both counts names the executor
// it lacks first: the session's own commands need the executor.
func (r *Runtime) resolveLSPLauncher(opts BuildOptions) error {
	if len(r.LSPServers) == 0 {
		return nil
	}
	if opts.LSPLauncher == nil {
		return &Error{
			Code:  CodeUnsupported,
			Field: "lsp.paths",
			Message: fmt.Sprintf("the profile %q selects the lsp servers [%s], and this binary links no lsp client to start them",
				r.profileName(opts), strings.Join(r.LSPServers, ", ")),
		}
	}
	// The attach composes at the session-building entry points, the
	// way the MCP attach does; see resolveMCPLauncher's note.
	return nil
}

// resolveMCPLauncher holds the launcher requirement a selection
// carries: starting the servers a live session starts is the
// launcher's job, and the requirement is the build's, not the
// session's — the session-building entry points link the launcher, so
// a profile that selects a server builds everywhere the binary runs,
// and an inspection command that never builds a session still passes
// because it builds the same runtime. It runs after the tools
// resolve, so a binary that fails on both counts names the executor
// it lacks before the launcher: the executor is what the session's
// own commands need, and the feed a selected server declares reaches
// it first.
func (r *Runtime) resolveMCPLauncher(opts BuildOptions) error {
	if len(r.MCPServers) == 0 {
		return nil
	}
	if opts.MCPLauncher == nil {
		return &Error{
			Code:  CodeUnsupported,
			Field: "mcp.paths",
			Message: fmt.Sprintf("the profile %q selects the mcp servers [%s], and this binary links no launcher to start them",
				r.profileName(opts), strings.Join(r.MCPServers, ", ")),
		}
	}
	// The attach is not set on the runtime's own options: the caller's
	// options apply after the base, so a caller's WithSessionAttach
	// would silently replace the attach there and the profile's
	// selected servers would never start. The session-building entry
	// points append MCPAttachOption after the caller's options — the
	// way the policy is appended — so the build's attach composes with
	// the caller's instead of losing to it.
	return nil
}

// mcpAttach starts the servers the chosen profile selected for one
// live session, binds the tools over them to what this session started,
// and returns what that session runs when it ends.
//
// The attach runs inside the session's construction, under the
// session's own lifetime context, after the id and the working
// directory are final. A selected name the settings could not load is
// a warning the build already said, so the session runs without it.
// The loadable selection goes to the launcher as one launch — the
// launcher's transaction, whose rollback is the client's own: a server
// that fails to launch fails the session, and nothing the launch
// started survives it. The failure names the server that did not
// start.
func (r *Runtime) mcpAttach(ctx context.Context, a *poo.Attach) (func() error, error) {
	var servers []manifest.Server
	for _, name := range r.MCPServers {
		server, ok := r.mcpSet.Lookup(name)
		if !ok {
			continue
		}
		servers = append(servers, server)
	}
	if len(servers) == 0 {
		return nil, nil
	}
	running, err := r.mcpLauncher(ctx, MCPLaunchSelection{
		SessionID:  a.SessionID,
		WorkingDir: a.WorkingDir,
		Scrub:      r.envScrub,
		Servers:    servers,
	})
	if err != nil {
		// The launcher's failure names the server that did not start;
		// the field is the build's.
		return nil, &Error{
			Code:    CodeInvalid,
			Field:   "mcp.paths",
			Message: err.Error(),
			Err:     err,
		}
	}
	// A declared feed is a feed the session runs: its spec joins the
	// session's own, with the started server's subscription behind it
	// and the manifest's filter screening what it emits. A server that
	// declared a feed but advertised no resource subscriptions cannot
	// run it, and the session is not built: whatever started stops
	// first, the way a launch that failed does.
	feeds, err := r.mcpFeedSpecs(servers, running)
	if err != nil {
		_ = running.Close()
		return nil, err
	}
	if len(feeds) > 0 {
		// The options are the session's own copy, but the slice they hold
		// is the build's: the appended feeds go into a clone, so one
		// session's feeds never reach the next.
		a.Options.Feeds = append(slices.Clone(a.Options.Feeds), feeds...)
	}
	// The tools over the servers read what this session started, so they are
	// built again now: the build's instances describe the offering, and these
	// describe what this session can reach. The offering is the session's
	// own, read as it is now, so a search hit after a relaunch names a tool
	// of the generation the session runs; the call's own catalog lists the
	// entries its construction read, for the prompt is rendered once and
	// not again. The search is bound with the call, so a session without
	// the call returns no MCP entry at all — a search that named a tool the
	// model cannot call would be worse than no hit.
	if _, offered := a.Options.Tools[ToolCallMCP]; offered {
		sessionOptions := r.toolOptions
		sessionOptions.MCP = []MCPRunning{running}
		sessionOptions.Offered = offeredView(r.offeredCatalog(), r.elevatedTools, []MCPRunning{running}, r.offersSearch())
		for _, name := range []string{ToolCallMCP, cli.FindToolName} {
			factory := r.toolFactories[name]
			if factory == nil {
				continue
			}
			if _, ok := a.Options.Tools[name]; !ok {
				continue
			}
			a.Options.Tools[name] = factory(sessionOptions)
		}
	}
	return running.Close, nil
}

// lspAttach gives codegraph its session-local locator and frozen index.
// The close it returns stops any language servers the session started.
func (r *Runtime) lspAttach(ctx context.Context, a *poo.Attach) (func() error, error) {
	if len(r.LSPServers) == 0 {
		if r.toolOptions.CodegraphFrozen {
			r.attachCodegraph(a, nil)
		}
		return nil, nil
	}
	if r.lspLauncher == nil {
		// A selection with no linked launcher is a build failure the
		// way the MCP one is, and it fired at build time already; an
		// attach that reaches this names the loss rather than hide it.
		return nil, &Error{
			Code:    CodeUnsupported,
			Field:   "lsp.paths",
			Message: fmt.Sprintf("the profile selects the lsp servers [%s], and this binary links no lsp client to start them", strings.Join(r.LSPServers, " ")),
		}
	}
	locator, err := r.lspLauncher(ctx, LSPLaunchSelection{
		SessionID:  a.SessionID,
		WorkingDir: a.WorkingDir,
		Scrub:      r.envScrub,
		Set:        r.lspSet,
	})
	if err != nil {
		return nil, &Error{
			Code:    CodeInvalid,
			Field:   "lsp.paths",
			Message: err.Error(),
		}
	}
	r.attachCodegraph(a, locator)
	return func() error {
		locator.Stop()
		return nil
	}, nil
}

func (r *Runtime) attachCodegraph(a *poo.Attach, locator LSPLocator) {
	if _, offered := a.Options.Tools[ToolCodegraph]; offered {
		sessionOptions := r.toolOptions
		sessionOptions.LSP = locator
		factory := r.toolFactories[ToolCodegraph]
		if factory != nil {
			a.Options.Tools[ToolCodegraph] = factory(sessionOptions)
		}
	}
}

// LSPAttachOption returns the option that builds the language-server
// locator the chosen profile selected for a live session, and stops
// its servers when the session ends. It also gives frozen codegraph calls
// a session-local index, including when the profile selects no server.
//
// The option composes with any attach already in the options, the way
// the MCP attach does: this one runs first, the attach it wrapped runs
// after it, and the closes run in the reverse order with their errors
// joined.
func (r *Runtime) LSPAttachOption() poo.Option {
	lspa := r.lspAttach
	return func(o *poo.Options) {
		caller := o.SessionAttach
		if caller == nil {
			o.SessionAttach = lspa
			return
		}
		o.SessionAttach = func(ctx context.Context, a *poo.Attach) (func() error, error) {
			lspClose, err := lspa(ctx, a)
			if err != nil {
				return nil, err
			}
			callerClose, err := caller(ctx, a)
			if err != nil {
				if lspClose != nil {
					_ = lspClose()
				}
				return nil, err
			}
			switch {
			case lspClose == nil:
				return callerClose, nil
			case callerClose == nil:
				return lspClose, nil
			}
			return func() error {
				return errors.Join(callerClose(), lspClose())
			}, nil
		}
	}
}

// MCPAttachOption returns the option that starts the servers the
// chosen profile selected for a live session.
//
// The option is appended after the caller's options, so it composes
// with any attach the caller named: the build's attach runs first, the
// caller's second, and the returned close stops them in the reverse
// order with their errors joined. When the caller's attach fails after
// the build's started, the failure is the caller's own and the close
// the build's attach handed back runs, so nothing it started survives
// the failed construction.
func (r *Runtime) MCPAttachOption() poo.Option {
	mcp := r.mcpAttach
	return func(o *poo.Options) {
		caller := o.SessionAttach
		if caller == nil {
			o.SessionAttach = mcp
			return
		}
		o.SessionAttach = func(ctx context.Context, a *poo.Attach) (func() error, error) {
			mcpClose, err := mcp(ctx, a)
			if err != nil {
				return nil, err
			}
			callerClose, err := caller(ctx, a)
			if err != nil {
				if mcpClose != nil {
					_ = mcpClose()
				}
				return nil, err
			}
			switch {
			case mcpClose == nil:
				return callerClose, nil
			case callerClose == nil:
				return mcpClose, nil
			}
			return func() error {
				return errors.Join(callerClose(), mcpClose())
			}, nil
		}
	}
}

// HooksAttachOption returns the option that gives a live session the
// hooks its profile runs.
//
// The runners are the session's own: the compiled policy is shared
// read-only, and every session gets fresh runners, so the firing cap a
// spec sets counts the firings of that session's runs and no other
// session's. The option composes with any attach already in the options,
// the way the MCP attach does: this one installs the runners and the
// attach it wrapped runs after it.
func (r *Runtime) HooksAttachOption() poo.Option {
	attach := r.attachHooks
	return func(o *poo.Options) {
		if len(r.hooks) == 0 {
			return
		}
		caller := o.SessionAttach
		o.SessionAttach = func(ctx context.Context, a *poo.Attach) (func() error, error) {
			attach(a)
			if caller == nil {
				return nil, nil
			}
			return caller(ctx, a)
		}
	}
}

// ProbeEnv is where a command the binary runs on the session's behalf runs:
// the session's executor, with what a tool's child gets, never the launcher's
// own environment. The credential names the session scrubs are scrubbed from
// it too. A hook's probes run there, and so does a view host's repository read.
func (r *Runtime) ProbeEnv() hook.ProbeEnv {
	return hook.ProbeEnv{Executor: r.executor, Env: exec.ScrubEnv(r.Env, r.toolOptions.Scrub)}
}

// attachHooks appends one session's runners to the hook points its
// profile's hooks name.
//
// The slices are the build's own, so each one is cloned before the
// runner joins it: one session's runners never reach the next. A hook
// joins the slice of its point after the hooks already there, so the
// profile's policy runs after what the consumer put in the options and
// never in place of it.
func (r *Runtime) attachHooks(a *poo.Attach) {
	if len(r.hooks) == 0 {
		return
	}
	timeout := a.Options.HookTimeout
	if timeout <= 0 {
		timeout = poo.DefaultHookTimeout
	}
	probes := r.ProbeEnv()
	beforeRun := slices.Clone(a.Options.BeforeRun)
	beforeTool := slices.Clone(a.Options.BeforeTool)
	afterTool := slices.Clone(a.Options.AfterTool)
	afterTurn := slices.Clone(a.Options.AfterTurn)
	beforeSettle := slices.Clone(a.Options.BeforeSettle)
	for _, compiled := range r.hooks {
		runner := hook.NewRunner(compiled, probes, timeout)
		switch compiled.Point {
		case hook.PointBeforeRun:
			beforeRun = append(beforeRun, runner)
		case hook.PointBeforeTool:
			beforeTool = append(beforeTool, runner)
		case hook.PointAfterTool:
			afterTool = append(afterTool, runner)
		case hook.PointAfterTurn:
			afterTurn = append(afterTurn, runner)
		case hook.PointBeforeSettle:
			beforeSettle = append(beforeSettle, runner)
		}
	}
	a.Options.BeforeRun = beforeRun
	a.Options.BeforeTool = beforeTool
	a.Options.AfterTool = afterTool
	a.Options.AfterTurn = afterTurn
	a.Options.BeforeSettle = beforeSettle
}

// mcpFeedSpecs wraps each selected server's runner in the same filter
// stage command feeds use, with no feed-specific environment.
func (r *Runtime) mcpFeedSpecs(servers []manifest.Server, running MCPRunning) ([]poo.FeedSpec, error) {
	var specs []poo.FeedSpec
	if r.mcpSet == nil {
		return nil, nil
	}
	for _, server := range servers {
		name := server.Name
		for _, decl := range r.mcpSet.Feeds(name) {
			var run poo.FeedRunner
			if decl.Channel {
				channels, ok := running.(interface{ ChannelFeed(string) poo.FeedRunner })
				if !ok {
					return nil, &Error{Code: CodeInvalid, Field: "mcp.paths", Message: fmt.Sprintf("the mcp launcher does not support the channel feed %q of server %q", decl.Name, name)}
				}
				run = channels.ChannelFeed(name)
			} else if !running.Subscribes(name) {
				return nil, &Error{
					Code:    CodeInvalid,
					Field:   "mcp.paths",
					Message: fmt.Sprintf("the mcp server %q advertises no resource subscriptions, and the resource feed %q needs one", name, decl.Name),
				}
			} else {
				run = running.ResourceFeed(name, decl.Resource)
			}
			onIdle, err := feedOnIdle(decl.OnIdle, "mcp.paths", fmt.Sprintf("the feed %q of the mcp server %q does not say when it may wake a run", decl.Name, name))
			if err != nil {
				return nil, err
			}
			specs = append(specs, poo.FeedSpec{
				Name:        decl.Name,
				Description: decl.Description,
				// A restarted feed attaches to the server's current generation.
				Restart: true,
				OnIdle:  onIdle,
				// A script filter runs a local command in the session's
				// working directory; a pure resource feed stays a
				// non-workspace service.
				WorkspaceDependent: decl.Filter.Script(),
				// A feed's filter is one of the two kinds, and the core
				// refuses a filter prompt on a feed whose manifest runs the
				// script kind. The question is carried beside it, so a
				// subscription that replaces the operator's question is
				// reported as one.
				ScriptFilter:   decl.Filter.Script(),
				FilterQuestion: feedFilterQuestion(decl.Filter),
				Run: func(ctx context.Context, io poo.FeedIO) error {
					// The spec the stage reads is synthesized: the feed's
					// name and the declared filter alone, with no env of its
					// own, so the filter runs with the environment a command
					// feed with none declared gets.
					_, emit := r.feedFilterStage(ctx, io, feed.Spec{Name: decl.Name, Filter: decl.Filter})
					filtered := io
					filtered.Emit = emit
					return run(ctx, filtered)
				},
			})
		}
	}
	return specs, nil
}

func feedOnIdle(value, field, message string) (poo.OnIdle, error) {
	onIdle, err := onIdleOf(value)
	if err != nil {
		return "", &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: message,
			Err:     err,
		}
	}
	return onIdle, nil
}

func feedFilterQuestion(filter *feed.Filter) string {
	if filter == nil {
		return ""
	}
	return filter.Question
}

func (r *Runtime) feedFilterStage(ctx context.Context, io poo.FeedIO, spec feed.Spec) (func(scope, name string) (string, error), func(string, string, *poo.FeedImage, json.RawMessage) error) {
	return newFeedWiring(r).stage(ctx, io, spec)
}

// missingMCPServerWarning is what the build says when a profile selects a
// server the manifests do not load.
//
// The profile selects; the operator's mcp.paths still control which servers
// load, so the loss is a warning, never a failure, the way a declared feed the
// settings do not load is one.
func missingMCPServerWarning(profile, server string) string {
	return fmt.Sprintf("the profile %q selects the mcp server %q, and the settings load no server by that name", profile, server)
}

// checkMCPFeedNames refuses a feed name two sources would claim.
//
// A feed's name picks one feed, in the session's jobs, its origins and its
// prompt alike. Two feeds of one name would leave a subscription and a
// manifest spelling the same name for different sources. The build refuses
// what it cannot tell apart. The core's timer and ad-hoc names are reserved
// the same way, for a manifest feed or a resource feed.
func (r *Runtime) checkMCPFeedNames() error {
	for _, name := range []string{poo.TimerFeedName, poo.AdHocFeedName} {
		if r.Feeds.Has(name) {
			return &Error{
				Code:    CodeInvalid,
				Field:   "feeds.paths",
				Message: fmt.Sprintf("the feed %q uses a reserved feed name", name),
			}
		}
	}
	if r.mcpSet == nil {
		return nil
	}
	for _, server := range r.MCPServers {
		for _, decl := range r.mcpSet.Feeds(server) {
			if decl.Name == poo.TimerFeedName || decl.Name == poo.AdHocFeedName {
				return &Error{
					Code:    CodeInvalid,
					Field:   "mcp.paths",
					Message: fmt.Sprintf("the resource feed %q of the mcp server %q uses a reserved feed name", decl.Name, server),
				}
			}
			if !r.Feeds.Has(decl.Name) {
				continue
			}
			return &Error{
				Code:    CodeInvalid,
				Field:   "mcp.paths",
				Message: fmt.Sprintf("the resource feed %q of the mcp server %q is also a feed the settings load", decl.Name, server),
			}
		}
	}
	return nil
}

// resolveDecider resolves the session's decider once.
//
// The tools over the registry, the catalog's section and the session's
// own options all have to agree about whether there is a decider, so
// they read one answer rather than resolving the role again.
func (r *Runtime) resolveDecider() {
	r.deciderModel, r.decider, r.deciderErr = r.Decider()
}

// findTool reports whether the session searches the catalog instead of
// listing it.
//
// A search pays for itself only when the catalog is too long to show: below
// the threshold the whole catalog is in the prompt, and a search would cost a
// round trip to say what the model could already read. Search works with a
// decision model when configured, or via lexical matching otherwise.
func (r *Runtime) findTool() bool {
	return r.Registry != nil && r.findToolFor(r.Registry.Len())
}

// findToolFor reports whether a catalog of count entries is searched instead
// of listed. The session and the profiles the binary lists share the rule, so
// a listing and a session agree about the tool they offer.
func (r *Runtime) findToolFor(count int) bool {
	return count > cli.FindThreshold
}

// modelInputs returns the modalities the session's chat model declares.
//
// The model's own inputs decide them: a tool that hands over an attachment is
// only useful to a model that reads one, and a session without a resolvable
// chat model is not one to guess for.
func (r *Runtime) modelInputs() []poo.Modality {
	model, err := r.ChatModel()
	if err != nil {
		return nil
	}
	return model.Inputs
}

// offersSearch reports whether the session searches the catalog.
//
// The catalog's own count decides it, and the operator's disabled list decides
// whether the session has the search at all: a session that turned find_tool
// off lists the catalog its prompt shows, and points the model at nothing it
// cannot call. A search another offering brought — the one over the MCP tools
// — says nothing about this catalog: its entries are few enough to list, and a
// catalog that vanished behind a search would cost a search round trip for a
// list the model could read.
func (r *Runtime) offersSearch() bool {
	return r.findTool() && slices.Contains(r.toolNames, cli.FindToolName)
}

// offersRegistry reports whether the session offers the registry's tools.
//
// The catalog is a section of the prompt only when the model can call or
// search what it lists: a tool left out of the build takes its guidance
// with it.
func (r *Runtime) offersRegistry() bool {
	return r.registryOffered
}

// offersCatalogSection reports whether the prompt carries the catalog's own
// section.
//
// The catalog is a section only when the session offers tools over it and the
// model does not already read them: an elevated catalog is offered entry by
// entry, so its entries' names, descriptions and schemas are in the tool list
// and a section listing them again would repeat the tool list. A session whose
// profile earns no catalog carries no section either, because a tool left out
// of the build takes its guidance with it.
func (r *Runtime) offersCatalogSection() bool {
	return r.offersRegistry() && len(r.elevatedTools) == 0
}

// addRegistryTools offers the registry's tools to the session.
//
// The catalog needs the tools that read it, and a binary that links none
// of them cannot honour the settings: the operator is told which tool is
// missing, whatever profile the session runs under, and whether or not the
// profile earns the catalog. The tools themselves join the profile for the
// entries the manifests' availability rules leave available: a registry that
// declares no condition joins a profile that already offers a side-effecting
// tool, and one that declares them is narrowed entry by entry. A tool the
// profile already names is not offered twice. The disabled tools are already
// off the profile, so a tool the settings disable does not come back here.
//
// A catalog short enough to show is offered entry by entry instead of behind
// the call tool: the entries join the profile as tools of their own, and the
// call tool is not offered beside them. The catalog is still required to be
// one the binary's call tool can generate, because that tool is what builds
// them.
func (r *Runtime) addRegistryTools(opts BuildOptions) error {
	if r.Registry == nil {
		return nil
	}
	// The catalog cannot be called without at least this tool, so the binary
	// must link it whatever the profile earns.
	if err := r.requireRegistryTools(opts, registryToolNames(false)); err != nil {
		return err
	}
	offered, err := offeredRegistry(r.loaded, r.Profile.Tools)
	if err != nil {
		return err
	}
	if offered == nil {
		return nil
	}
	// The session's catalog is what its rules leave available, so the prompt
	// lists, and the call tool reaches, only the entries this profile may use.
	// A search over a narrowed catalog is decided on the narrowed count, so the
	// search tool is required only once the rules have left enough to search.
	r.Registry = offered
	find := r.findTool()
	disabled := r.disabledTools(r.Profile.Name)
	if elevated := elevatedRegistryTools(opts, offered, r.Profile.Tools, disabled); len(elevated) > 0 {
		r.elevatedTools = elevated
		r.registryOffered = true
		r.Profile.Tools = append(r.Profile.Tools, elevated...)
		return nil
	}
	names := registryToolNames(find)
	if find {
		if err := r.requireRegistryTools(opts, names); err != nil {
			return err
		}
	}
	for _, name := range names {
		if slices.Contains(disabled, name) {
			continue
		}
		r.registryOffered = true
		if slices.Contains(r.toolNames, name) {
			continue
		}
		r.Profile.Tools = append(r.Profile.Tools, toolInfo(opts.Tools[name]))
		r.toolNames = append(r.toolNames, name)
	}
	return nil
}

// requireRegistryTools reports a linked tool the settings' registry needs and
// the binary does not link.
func (r *Runtime) requireRegistryTools(opts BuildOptions, names []string) error {
	for _, name := range names {
		if linksTool(opts, name) {
			continue
		}
		switch {
		case r.registryFromDefaults:
			return &Error{
				Code:  CodeUnsupported,
				Field: "cli_registry.paths",
				Message: fmt.Sprintf("the default cli-registry directory names a cli registry, and this binary does not link the %q tool; "+
					"set cli_registry.defaults to false, or name the registries you want under cli_registry.paths", name),
			}
		}
		source := "the settings"
		if len(opts.Overrides.CLIRegistryPaths) > 0 {
			source = "the settings or POO_CLI_REGISTRY_PATH / --cli-registry-path"
		}
		return &Error{
			Code:    CodeUnsupported,
			Field:   "cli_registry.paths",
			Message: fmt.Sprintf("%s name a cli registry, and this binary does not link the %q tool", source, name),
		}
	}
	return nil
}

// registryToolNames names the tools over a registry.
//
// The catalog is searched when it has enough entries to need one; otherwise
// the whole catalog is listed, and call_cli is all the model needs.
func registryToolNames(find bool) []string {
	if find {
		return []string{cli.CallToolName, cli.FindToolName}
	}
	return []string{cli.CallToolName}
}

// addMCPTools offers the tools over the MCP servers a profile selects.
//
// A selection is a set of processes the session starts, and the model reaches
// their tools through one call: a binary that links none cannot honour the
// selection and says which tool is missing — the requirement is the declared
// selection's, the way the launcher requirement is, whatever the manifests
// load. The tools the session offers are the ones over the servers it will
// start: a selection the manifests do not load starts nothing, so it earns
// neither the call nor the search, and the listing judges the same way. The
// search comes with the call, because a server may list more tools than the
// prompt holds. Both are the profile's offering, so a tool the settings
// disable does not come back here.
//
// Adding MCP tools never changes what the catalog's entries are offered as: a
// session whose catalog is short enough to show still offers each entry as a
// tool of its own.
func (r *Runtime) addMCPTools(opts BuildOptions) error {
	if len(r.MCPServers) == 0 {
		return nil
	}
	disabled := r.disabledTools(r.Profile.Name)
	names := r.mcpToolNames(disabled)
	// A selected server is a process the session starts, and the model
	// reaches its tools through this call alone: a binary that links no call
	// would start servers nothing could use.
	for _, name := range names {
		if slices.Contains(disabled, name) || linksTool(opts, name) {
			continue
		}
		return &Error{
			Code:  CodeUnsupported,
			Field: "mcp.paths",
			Message: fmt.Sprintf("the profile %q selects the mcp servers [%s], and this binary does not link the %q tool",
				r.profileName(opts), strings.Join(r.MCPServers, ", "), name),
		}
	}
	// The offering is what the session reaches: the attach starts the
	// servers the manifests load, judged the way the listing judges, so a
	// selection that loads none offers no tools over one.
	if !mcpSelectionOffers(r.mcpSet, r.MCPServers) {
		return nil
	}
	for _, name := range names {
		if slices.Contains(disabled, name) || slices.Contains(r.toolNames, name) {
			continue
		}
		r.Profile.Tools = append(r.Profile.Tools, toolInfo(opts.Tools[name]))
		r.toolNames = append(r.toolNames, name)
	}
	return nil
}

// mcpToolNames names the tools over a session's MCP servers.
//
// The call is the one a selection needs. The search comes with it so servers
// that list more tools than the prompt holds stay searchable even without a
// decision model. The search is bound with the call, so the operator's
// disabled call leaves it out too: a session with no way to call an MCP tool
// needs no way to search for one, and a search that named a tool the model
// cannot call would be worse than no hit.
func (r *Runtime) mcpToolNames(disabled []string) []string {
	names := []string{ToolCallMCP}
	if slices.Contains(disabled, ToolCallMCP) {
		return names
	}
	return append(names, cli.FindToolName)
}

// mcpSelectionOffers reports whether a selection starts a server the set
// loaded under the profile's own defaults word holds.
//
// A selected name the set does not hold is a server the build warns about
// and the session runs without, so a selection that holds none of the set
// starts nothing. The listing judges the word and the set the way the
// session does, so a profile the defaults would have loaded a server for —
// one that turns them off and names that server — is offered no call over
// servers it never starts.
func mcpSelectionOffers(set *manifest.Set, selection []string) bool {
	return slices.ContainsFunc(selection, func(name string) bool {
		_, ok := set.Lookup(name)
		return ok
	})
}

// offersSideEffects reports whether a tool set can change anything.
func offersSideEffects(tools []poo.ToolInfo) bool {
	for _, tool := range tools {
		if tool.Class == poo.ClassSideEffecting {
			return true
		}
	}
	return false
}

// needsExecutor reports whether an offered tool, a configured feed or a
// hook's probe runs a command.
//
// bash and call_tool run a command through the executor, and so does every
// catalog entry the session offers as a tool of its own; a command feed is a
// command of its own, so a session that runs one builds the executor too. The
// core's timer feed is native and needs none. A hook's command probe runs on
// the same executor, so a profile that runs one builds it as well. A read-only
// profile with no feeds and no such probe builds none, and a settings file
// naming an executor this binary lacks is only an error when something would
// run in it.
func (r *Runtime) needsExecutor() bool {
	if r.hasCommandFeeds() || len(r.elevatedTools) > 0 {
		return true
	}
	for _, name := range r.toolNames {
		if name == ToolBash || name == cli.CallToolName {
			return true
		}
	}
	for _, compiled := range r.hooks {
		if _, runs := compiled.CommandProbe(); runs {
			return true
		}
	}
	return false
}

// configuredExecutorName returns the executor the session's commands run
// through: the settings' own, or the binary's default.
func configuredExecutorName(settings *Settings) string {
	if settings.Tools.Bash.Executor != nil {
		return *settings.Tools.Bash.Executor
	}
	return DefaultExecutor
}

// toolInfo describes a tool the way the profile and the wire name it.
func toolInfo(factory ToolFactory) poo.ToolInfo {
	spec := factory(ToolOptions{}).Spec()
	return poo.ToolInfo{
		Name:       spec.Name,
		Class:      spec.Class,
		Background: spec.Background,
		Idempotent: spec.Idempotent,
	}
}

// coreToolNames are the tools the core adds by itself.
//
// They are not the profile's to give up, so the settings cannot disable
// one.
var coreToolNames = []string{profile.JobsToolName, poo.FeedsToolName, poo.FinishToolName, poo.ScriptsToolName, poo.WorkspacesToolName}

func withoutBackground(tools []poo.ToolInfo) []poo.ToolInfo {
	out := make([]poo.ToolInfo, len(tools))
	for i, tool := range tools {
		tool.Background = poo.BackgroundNever
		out[i] = tool
	}
	return out
}

// withJobTools adds the core's job tools to a profile's tools.
//
// The core adds the job tools whenever a linked tool may run in the
// background (and jobs are enabled) or the session runs feeds, so the profile
// offers them with it.
func withJobTools(tools []poo.ToolInfo, feeds, jobsEnabled bool) []poo.ToolInfo {
	offered := feeds
	if jobsEnabled {
		for _, tool := range tools {
			if tool.Background != poo.BackgroundNever {
				offered = true
			}
		}
	}
	if !offered {
		return tools
	}
	return append(tools, poo.ToolInfo{Name: profile.JobsToolName, Class: poo.ClassReadOnly})
}

// withFeedsTool mirrors the session's model-feed gate.
func withFeedsTool(tools []poo.ToolInfo, feeds bool) []poo.ToolInfo {
	if !feeds {
		return tools
	}
	return append(tools, poo.ToolInfo{Name: poo.FeedsToolName, Class: poo.ClassReadOnly, Background: poo.BackgroundNever})
}

func (r *Runtime) workspaceOptions(name string) *poo.WorkspaceOptions {
	if configured := r.resolvedProfiles[name].workspaces; configured != nil {
		return configured
	}
	if r.Settings.Workspaces != nil {
		return r.Settings.Workspaces
	}
	if name == profile.CodeName && configuredExecutorName(r.Settings) == "local" {
		return &poo.WorkspaceOptions{Enabled: true}
	}
	return nil
}

// workspaceCredentialEnvNames returns the deduplicated, sorted environment
// variable names the top-level and every profile workspace bindings name as
// credentials. Every binding is included, including an inactive profile's,
// so a model-issued child cannot read or rebind any of them.
func workspaceCredentialEnvNames(s *Settings) []string {
	if s == nil {
		return nil
	}
	seen := map[string]bool{}
	add := func(options *poo.WorkspaceOptions) {
		if options == nil {
			return
		}
		for _, binding := range options.Remotes {
			if binding.CredentialEnv != "" {
				seen[binding.CredentialEnv] = true
			}
		}
	}
	add(s.Workspaces)
	for _, profile := range s.Profiles {
		add(profile.Workspaces)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// checkWorkspaceClient refuses a build whose active workspace options bind
// a remote workspace when the binary links no remote workspace client.
func (r *Runtime) checkWorkspaceClient(opts BuildOptions) error {
	if opts.WorkspaceDialer != nil {
		return nil
	}
	options := r.workspaceOptions(r.Profile.Name)
	if options == nil || len(options.Remotes) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(options.Remotes))
	return &Error{
		Code:    CodeUnsupported,
		Field:   "workspaces.remotes." + names[0],
		Message: fmt.Sprintf("the profile %q selects the remote workspace %q, and this binary links no remote workspace client", r.Profile.Name, strings.Join(names, ", ")),
	}
}

// checkWorkspaceCredentialBindings refuses explicit manifest env bindings
// and launcher template references that would rebind a workspace
// credential environment name into a local child process.
func (r *Runtime) checkWorkspaceCredentialBindings() error {
	names := workspaceCredentialEnvNames(r.Settings)
	if len(names) == 0 {
		return nil
	}
	reserved := make(map[string]bool, len(names))
	for _, name := range names {
		reserved[name] = true
	}
	if r.loaded != nil {
		for _, entry := range r.loaded.Entries() {
			bindings, _ := r.loaded.EnvBindings(entry.Name)
			for _, binding := range bindings {
				if reserved[binding.Name] {
					return &Error{
						Code:    CodeInvalid,
						Field:   "cli_registry.paths",
						Message: fmt.Sprintf("the CLI entry %q binds the workspace credential environment variable %q", entry.Name, binding.Name),
					}
				}
			}
		}
	}
	if r.Feeds != nil {
		for _, spec := range r.Feeds.Specs() {
			for _, binding := range spec.Env {
				if reserved[binding.Name] {
					return &Error{
						Code:    CodeInvalid,
						Field:   "feeds.paths",
						Message: fmt.Sprintf("the feed %q binds the workspace credential environment variable %q", spec.Name, binding.Name),
					}
				}
			}
		}
	}
	if r.mcpSet != nil {
		for _, server := range r.mcpSet.Names() {
			entry, ok := r.mcpSet.Lookup(server)
			if !ok {
				continue
			}
			for name := range entry.Env {
				if reserved[name] {
					return &Error{
						Code:    CodeInvalid,
						Field:   "mcp.paths",
						Message: fmt.Sprintf("the MCP server %q binds the workspace credential environment variable %q", server, name),
					}
				}
			}
			if err := checkWorkspaceTemplateError("mcp.paths", "MCP", server, "command", entry.Command, reserved); err != nil {
				return err
			}
			for i, arg := range entry.Args {
				if err := checkWorkspaceTemplateError("mcp.paths", "MCP", server, fmt.Sprintf("argument %d", i+1), arg, reserved); err != nil {
					return err
				}
			}
			for _, key := range slices.Sorted(maps.Keys(entry.Env)) {
				if err := checkWorkspaceTemplateError("mcp.paths", "MCP", server, fmt.Sprintf("environment value %q", key), entry.Env[key], reserved); err != nil {
					return err
				}
			}
		}
	}
	if r.lspSet != nil {
		for _, server := range r.lspSet.Names() {
			entry, ok := r.lspSet.Lookup(server)
			if !ok {
				continue
			}
			if err := checkWorkspaceTemplateError("lsp.paths", "LSP", server, "command", entry.Command, reserved); err != nil {
				return err
			}
			for i, arg := range entry.Args {
				if err := checkWorkspaceTemplateError("lsp.paths", "LSP", server, fmt.Sprintf("argument %d", i+1), arg, reserved); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkWorkspaceTemplateError refuses a manifest template that resolves a
// mandatory workspace credential name into a command, argument or
// environment value. The launcher's direct host lookup is separate from
// the inherited-environment scrub, so the reference itself is refused.
func checkWorkspaceTemplateError(field, kind, server, where string, template manifest.Template, reserved map[string]bool) error {
	for _, name := range template.HostReferences() {
		if !reserved[name] {
			continue
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: fmt.Sprintf("the %s server %q references the workspace credential environment variable %q in its %s", kind, server, name, where),
		}
	}
	return nil
}

func (r *Runtime) withWorkspaceTool(p poo.Profile) []poo.ToolInfo {
	if w := r.workspaceOptions(p.Name); w.Active() {
		return append(p.Tools, poo.ToolInfo{Name: poo.WorkspacesToolName, Class: poo.ClassSideEffecting, Background: poo.BackgroundNever})
	}
	return p.Tools
}

// withScriptsTool adds the core's scripts tool when the session offers
// a script engine.
func withScriptsTool(tools []poo.ToolInfo, engine bool) []poo.ToolInfo {
	if !engine {
		return tools
	}
	return append(tools, poo.ToolInfo{Name: poo.ScriptsToolName, Class: poo.ClassSideEffecting, Background: poo.BackgroundNever})
}

// hasScriptEngine reports whether the profile offers bash or codemode.
func (r *Runtime) hasScriptEngine() bool {
	for _, name := range r.toolNames {
		if isScriptEngine(name) {
			return true
		}
	}
	return false
}

// offersScriptEngine reports whether a resolved tool set offers a script
// engine.
func offersScriptEngine(tools []poo.ToolInfo) bool {
	return slices.ContainsFunc(tools, func(tool poo.ToolInfo) bool {
		return isScriptEngine(tool.Name)
	})
}

// isScriptEngine reports whether a tool name is a script engine.
func isScriptEngine(name string) bool {
	return name == poo.ScriptEngineBash || name == poo.ScriptEngineCodemode
}

// disableTools removes the tools the settings disable.
//
// A disabled name the profile does not offer removes nothing: the setting
// is a preference over whatever profile the session runs under, so a list
// that disables a tool one profile lacks still builds under it. The names
// the setting cannot have are the binary's own: a tool the binary does not
// link cannot be offered or removed, and the tools the core adds by itself
// are not the profile's to give up.
//
// It runs before the registry joins, so the tools that are left are the
// ones the registry and the core judge.
func (r *Runtime) disableTools(opts BuildOptions) error {
	if err := validateDisabledTools(opts, "tools.disabled", r.Settings.Tools.Disabled); err != nil {
		return err
	}
	disabled := r.disabledTools(r.Profile.Name)
	r.toolNames = withoutToolNames(r.toolNames, disabled)
	r.Profile.Tools = withoutDisabled(r.Profile.Tools, disabled)
	return nil
}

func validateDisabledTools(opts BuildOptions, field string, disabled []string) error {
	for _, raw := range disabled {
		name := canonicalToolName(raw)
		if slices.Contains(coreToolNames, name) {
			return &Error{
				Code:    CodeUnsupported,
				Field:   field,
				Message: fmt.Sprintf("the settings disable the %q tool, and the core adds that tool by itself", raw),
			}
		}
		if !linksTool(opts, name) {
			return &Error{
				Code:    CodeUnsupported,
				Field:   field,
				Message: fmt.Sprintf("the settings disable the %q tool, and this binary does not link it", raw),
			}
		}
	}
	return nil
}

func (r *Runtime) addDeferredTools(opts BuildOptions) error {
	if err := validateDeferredSyntax("tools.defer", r.Settings.Tools.Defer); err != nil {
		return err
	}
	disabled := r.disabledTools(r.Profile.Name)
	local := r.resolvedProfiles[r.Profile.Name]
	field := local.deferredToolsField
	if field == "" {
		field = "tools.defer"
	}
	effectiveRaw := local.DeferredTools
	if effectiveRaw == nil {
		effectiveRaw = r.Settings.Tools.Defer
	}
	if err := validateDeferredTargets(opts, field, effectiveRaw, deferredTargetContext{
		profile:    r.Profile.Name,
		tools:      r.Profile.Tools,
		disabled:   disabled,
		catalogs:   []*cli.Catalog{r.loaded},
		mcpSet:     r.mcpSet,
		mcpServers: r.MCPServers,
	}); err != nil {
		return err
	}
	deferred := r.deferredTools(r.Profile.Name)
	if len(deferred) == 0 {
		return nil
	}
	if !deferredMatchesAny(deferred, r.Profile.Tools, r.mcpSet, r.MCPServers) {
		return nil
	}
	if slices.Contains(disabled, cli.FindToolName) {
		return &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: fmt.Sprintf("%s requires %q, which is disabled", field, cli.FindToolName),
		}
	}
	if !linksTool(opts, cli.FindToolName) {
		return &Error{
			Code:    CodeUnsupported,
			Field:   field,
			Message: fmt.Sprintf("%s requires %q, and this binary does not link it", field, cli.FindToolName),
		}
	}
	if !slices.Contains(r.toolNames, cli.FindToolName) {
		r.Profile.Tools = append(r.Profile.Tools, toolInfo(opts.Tools[cli.FindToolName]))
		r.toolNames = append(r.toolNames, cli.FindToolName)
	}
	return nil
}

func validateDeferredSyntax(field string, deferred []string) error {
	for _, raw := range deferred {
		p := poo.ParseDeferredPattern(raw)
		switch p.Kind {
		case poo.DeferredPatternEmpty:
			return &Error{
				Code:    CodeInvalid,
				Field:   field,
				Message: fmt.Sprintf("%s contains an empty tool name", field),
			}
		case poo.DeferredPatternAll:
			continue
		case poo.DeferredPatternMCP:
			if p.Server == "" || p.Tool == "" {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%s has invalid MCP pattern %q (expected \"server/tool\" or \"server/*\")", field, raw),
				}
			}
			if err := p.ValidateGlob(); err != nil {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%s has invalid glob pattern %q", field, raw),
					Err:     err,
				}
			}
		case poo.DeferredPatternFlat:
			if poo.IsGlobPattern(p.Text) {
				if err := p.ValidateGlob(); err != nil {
					return &Error{
						Code:    CodeInvalid,
						Field:   field,
						Message: fmt.Sprintf("%s has invalid glob pattern %q", field, raw),
						Err:     err,
					}
				}
				continue
			}
			name := canonicalToolName(p.Text)
			if name == cli.FindToolName {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%q cannot be deferred", cli.FindToolName),
				}
			}
		}
	}
	return nil
}

type deferredTargetContext struct {
	// profile names the profile whose offering is checked; empty means a
	// replaced top-level tools.defer check where MCP patterns require only
	// that call_mcp is linked.
	profile    string
	tools      []poo.ToolInfo
	disabled   []string
	catalogs   []*cli.Catalog
	mcpSet     *manifest.Set
	mcpServers []string
}

func validateDeferredTargets(opts BuildOptions, field string, deferred []string, ctx deferredTargetContext) error {
	for _, raw := range deferred {
		p := poo.ParseDeferredPattern(raw)
		switch p.Kind {
		case poo.DeferredPatternEmpty, poo.DeferredPatternAll:
			continue
		case poo.DeferredPatternMCP:
			if ctx.profile != "" && slices.Contains(ctx.disabled, ToolCallMCP) {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%s defers MCP pattern %q, but %q is disabled", field, raw, ToolCallMCP),
				}
			}
			if !linksTool(opts, ToolCallMCP) {
				return &Error{
					Code:    CodeUnsupported,
					Field:   field,
					Message: fmt.Sprintf("%s defers MCP pattern %q, and this binary does not link %q", field, raw, ToolCallMCP),
				}
			}
			if ctx.profile == "" || poo.IsGlobPattern(p.Server) {
				continue
			}
			if !slices.Contains(ctx.mcpServers, p.Server) {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%s defers MCP pattern %q, and profile %q does not select MCP server %q", field, raw, ctx.profile, p.Server),
				}
			}
			if _, ok := ctx.mcpSet.Lookup(p.Server); !ok {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%s defers MCP pattern %q, and MCP server %q is not loaded", field, raw, p.Server),
				}
			}
			if !slices.ContainsFunc(ctx.tools, func(t poo.ToolInfo) bool { return t.Name == ToolCallMCP }) {
				return &Error{
					Code:    CodeInvalid,
					Field:   field,
					Message: fmt.Sprintf("%s defers MCP pattern %q, but %q is not offered", field, raw, ToolCallMCP),
				}
			}
		case poo.DeferredPatternFlat:
			if poo.IsGlobPattern(p.Text) {
				continue
			}
			name := canonicalToolName(p.Text)
			if name == cli.FindToolName || linkedTool(opts, name) {
				continue
			}
			found := false
			for _, cat := range ctx.catalogs {
				if cat != nil {
					if _, ok := cat.Lookup(name); ok {
						found = true
						break
					}
				}
			}
			if found {
				continue
			}
			return &Error{
				Code:    CodeUnsupported,
				Field:   field,
				Message: fmt.Sprintf("the settings defer the %q tool, and this binary does not link it", raw),
			}
		}
	}
	return nil
}

// deferredMatchesAny reports whether at least one deferred pattern matches an
// offered native/elevated/core tool or a loaded selected MCP server.
func deferredMatchesAny(patterns []string, tools []poo.ToolInfo, mcpSet *manifest.Set, mcpServers []string) bool {
	matcher := poo.NewDeferredMatcher(patterns)
	for _, tool := range tools {
		if matcher.MatchTool(tool.Name) {
			return true
		}
	}
	if matcher.HasMCP() && slices.ContainsFunc(tools, func(t poo.ToolInfo) bool { return t.Name == ToolCallMCP }) {
		for _, server := range mcpServers {
			if _, ok := mcpSet.Lookup(server); !ok {
				continue
			}
			if matcher.MatchMCPServer(server) {
				return true
			}
		}
	}
	return false
}

// canonicalToolName resolves retired tool names to the current name so
// existing settings files keep working without advertising the old name.
func canonicalToolName(name string) string {
	if name == "call_tool" {
		return cli.CallToolName
	}
	return name
}

// withoutToolNames returns the names a session still builds a tool for.
func withoutToolNames(names, disabled []string) []string {
	return slices.DeleteFunc(names, func(name string) bool {
		return slices.Contains(disabled, name)
	})
}

// withoutDisabled returns the tools a session still offers.
func withoutDisabled(tools []poo.ToolInfo, disabled []string) []poo.ToolInfo {
	return slices.DeleteFunc(tools, func(tool poo.ToolInfo) bool {
		return slices.Contains(disabled, tool.Name)
	})
}

// resolveProfiles resolves every profile the binary links.
//
// A profile that names a tool the binary does not link offers the
// tools it has: the profile cannot be run with the others, and a
// profile that cannot be run is not one the binary offers.
//
// The disabled list and the registry follow the same order here as they
// do for the session running, so the listing and the session agree: the
// disabled tools come off a profile before it is judged runnable, a
// profile the settings empty is not offered, and a profile earns the
// registry tools its own entries leave for it.
func (r *Runtime) resolveProfiles(opts BuildOptions, definitions []profile.Profile, workingDir string) ([]poo.Profile, error) {
	// type manifestKey is the pair cache's key: the manifest words a
	// variant runs under, and the command lists it resolves. Two profiles
	// can share the words and differ in the commands — one inherits the
	// top-level's, one clears or replaces them — so the commands key the
	// cache beside the words.
	type manifestKey struct {
		feeds, registry, mcp bool
		feedsPaths           string
		registryPaths        string
		feedsCommands        string
		registryCommands     string
	}
	type manifestPair struct {
		feeds    *feed.Set
		mcp      *manifest.Set
		registry *cli.Catalog
	}
	// The listing judges a profile's tools by the feeds it resolves — the
	// feed manifests', and the resource feeds the selected servers
	// declare — and by the registry it resolves: a feed the session will
	// run is one the listing offers the job tools for, whatever manifest
	// holds it. The selection itself still names what a session starts,
	// and no listed tool stands for a server. The tool that calls them
	// joins the listing too: a person reading what a profile offers reads
	// what a session of it offers.
	words := r.chosenWords(opts)
	chosen := r.chosenProfile(opts)
	chosenKey := manifestKey{
		feeds:            words.feeds,
		registry:         words.registry,
		mcp:              words.mcp,
		feedsPaths:       pathSetKey(chosen.feedsPaths),
		registryPaths:    pathSetKey(chosen.registryPaths),
		feedsCommands:    commandSetKey(chosen.feedsCommands),
		registryCommands: commandSetKey(chosen.registryCommands),
	}
	sets := map[manifestKey]manifestPair{chosenKey: {feeds: r.Feeds, registry: r.loaded, mcp: r.mcpSet}}
	pairFor := func(key manifestKey, feedsPaths []string, feedsCommands [][]string, registryPaths []string, registryCommands [][]string) (manifestPair, error) {
		if pair, ok := sets[key]; ok {
			return pair, nil
		}
		// A load that fails leaves what loaded earlier in the pair: the
		// listing offers a variant whose one manifest fails without
		// losing the feeds and tools its other manifests earned.
		var pair manifestPair
		feeds, _, _, err := r.loadFeeds(opts, workingDir, key.feeds, feedsPaths, feedsCommands)
		if err != nil {
			return pair, err
		}
		pair.feeds = feeds
		mcpSet, _, err := r.loadMCP(opts, workingDir, key.mcp)
		if err != nil {
			return pair, err
		}
		pair.mcp = mcpSet
		registry, _, err := r.loadRegistry(opts, workingDir, key.registry, registryPaths, registryCommands)
		if err != nil {
			return pair, err
		}
		pair.registry = registry
		sets[key] = pair
		return pair, nil
	}
	var out []poo.Profile
	for _, definition := range definitions {
		// A settings variant carries the toggle words; a linked profile's
		// name is not in the map, so it follows the settings' word.
		variant := r.resolvedProfiles[definition.Name]
		key := manifestKey{
			feeds:            defaultsOn(r.Settings.Feeds.Defaults, variant.FeedsDefaults),
			mcp:              defaultsOn(r.Settings.MCP.Defaults, variant.mcpDefaults),
			registry:         defaultsOn(r.Settings.CLIRegistry.Defaults, variant.RegistryDefaults),
			feedsPaths:       pathSetKey(variant.feedsPaths),
			registryPaths:    pathSetKey(variant.registryPaths),
			feedsCommands:    commandSetKey(variant.feedsCommands),
			registryCommands: commandSetKey(variant.registryCommands),
		}
		pair, pairErr := pairFor(key, variant.feedsPaths, variant.feedsCommands, variant.registryPaths, variant.registryCommands)
		if pairErr != nil {
			// A variant whose manifests fail the load is offered with
			// whatever loaded: the build does not fail for manifests
			// sessions under other profiles never run. The session's
			// own pair is in the cache already, so the failure is
			// always a variant's.
			r.warn(fmt.Sprintf("profiles.%s: the manifests its defaults word selects do not load: %v", definition.Name, pairErr))
		}
		feeds := len(r.coreFeedsFor(definition.Name)) > 0 || slices.ContainsFunc(pair.feeds.Specs(), func(spec feed.Spec) bool { return spec.TargetsModel() })

		// A selected server's resource feed is a feed the session runs, so
		// it earns the jobs and feeds tools. A feed whose name
		// a manifest's feed or the core's timer already holds is one the
		// session refuses (checkMCPFeedNames), so that server's feeds earn
		// no tools here: the profile is offered without them, and the
		// warning is the manifest-load failure's. The servers a selection
		// the manifests do not load starts nothing, so it earns neither the
		// feeds' tools nor the call over them.
		for _, server := range variant.mcpServers {
			decls := pair.mcp.Feeds(server)
			if len(decls) == 0 {
				continue
			}
			collides := false
			for _, decl := range decls {
				if decl.Name == poo.TimerFeedName || decl.Name == poo.AdHocFeedName || pair.feeds.Has(decl.Name) {
					collides = true
					r.warn(fmt.Sprintf("profiles.%s: the resource feed %q of the mcp server %q collides with a feed the session offers, and the profile is offered without it", definition.Name, decl.Name, server))
				}
			}
			if !collides {
				feeds = true
			}
		}
		disabled := r.disabledTools(definition.Name)
		resolved := poo.Profile{Name: definition.Name, Unmatched: r.profileUnmatched(definition), Feeds: slices.Clone(definition.Feeds)}
		for _, tool := range definition.Tools {
			if !linksTool(opts, tool) {
				continue
			}
			resolved.Tools = append(resolved.Tools, toolInfo(opts.Tools[tool]))
		}
		resolved.Tools = withoutDisabled(resolved.Tools, disabled)
		if len(definition.Tools) > 0 && len(resolved.Tools) == 0 {
			continue
		}
		offered, err := offeredRegistry(pair.registry, resolved.Tools)
		if err != nil {
			return nil, err
		}
		if offered != nil {
			if elevated := elevatedRegistryTools(opts, offered, resolved.Tools, disabled); len(elevated) > 0 {
				resolved.Tools = append(resolved.Tools, elevated...)
			} else {
				for _, name := range registryToolNames(r.findToolFor(offered.Len())) {
					if !linksTool(opts, name) || slices.Contains(disabled, name) {
						continue
					}
					if slices.ContainsFunc(resolved.Tools, func(tool poo.ToolInfo) bool { return tool.Name == name }) {
						continue
					}
					resolved.Tools = append(resolved.Tools, toolInfo(opts.Tools[name]))
				}
			}
		}
		if mcpSelectionOffers(pair.mcp, variant.mcpServers) && linksTool(opts, ToolCallMCP) {
			// A session of this profile reaches its servers through these
			// tools, so the listing names them the way that session does.
			for _, name := range r.mcpToolNames(disabled) {
				if !linksTool(opts, name) || slices.Contains(disabled, name) {
					continue
				}
				if slices.ContainsFunc(resolved.Tools, func(tool poo.ToolInfo) bool { return tool.Name == name }) {
					continue
				}
				resolved.Tools = append(resolved.Tools, toolInfo(opts.Tools[name]))
			}
		}
		resolved.Tools = r.applyCoreTools(resolved, feeds, offersScriptEngine(resolved.Tools))
		if pairErr == nil && definition.Name != r.Profile.Name && variant.DeferredTools != nil {
			field := variant.deferredToolsField
			if field == "" {
				field = "profiles." + definition.Name + ".tools.defer"
			}
			if err := validateDeferredTargets(opts, field, variant.DeferredTools, deferredTargetContext{
				profile:    definition.Name,
				tools:      resolved.Tools,
				disabled:   disabled,
				catalogs:   []*cli.Catalog{pair.registry},
				mcpSet:     pair.mcp,
				mcpServers: variant.mcpServers,
			}); err != nil {
				return nil, err
			}
		}
		if deferredMatchesAny(r.deferredTools(definition.Name), resolved.Tools, pair.mcp, variant.mcpServers) &&
			linksTool(opts, cli.FindToolName) && !slices.Contains(disabled, cli.FindToolName) {
			if !slices.ContainsFunc(resolved.Tools, func(tool poo.ToolInfo) bool { return tool.Name == cli.FindToolName }) {
				resolved.Tools = append(resolved.Tools, toolInfo(opts.Tools[cli.FindToolName]))
			}
		}
		out = append(out, resolved)
	}
	if len(r.Settings.Tools.Defer) > 0 && r.resolvedProfiles[r.Profile.Name].DeferredTools != nil {
		catalogs := make([]*cli.Catalog, 0, len(sets))
		for _, pair := range sets {
			catalogs = append(catalogs, pair.registry)
		}
		if err := validateDeferredTargets(opts, "tools.defer", r.Settings.Tools.Defer, deferredTargetContext{
			catalogs: catalogs,
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CatalogOptions are the catalog options the settings describe: the settings' own layer, the
// models file's layer below it, and what the endpoints last reported below that — read from the
// cache. A runtime build refreshes missing or stale results for command-backed endpoints
// with probing enabled. It never probes HTTP endpoints.
//
// The cached layer is for the build-only paths — a session's runtime, and a report on what
// resolves. A path that probes after building (catalog.Build, `poo models`) strips Cached:
// the refresh applies the layer itself, and reading it twice warns twice when the cache is
// unreadable.
//
// One caller builds a catalog from the settings, so the layers a catalog merges
// are the settings' own answer rather than something each caller reassembles.
func (s *Settings) CatalogOptions() catalog.Options {
	return catalog.Options{
		Settings: s.CatalogSettings(),
		File:     s.modelsFileLayer,
		Cached:   true,
		ProbeCLI: probeCLIEndpoint,
		// The probes ask with the key the endpoint's credential resolves to, so
		// a hosted provider's list reaches the catalog with the key the operator
		// just signed in with.
		EndpointKey: s.EndpointKey,
	}
}

// CatalogSettings returns the catalog's view of the settings.
//
// The catalog reads the endpoints, the models and the roles from the settings,
// and each model's sampling override with it. The settings say nothing else
// about the models.
func (s *Settings) CatalogSettings() catalog.Settings {
	settings := catalog.Settings{
		Endpoints: map[string]catalog.EndpointSettings{},
		Models:    map[string]catalog.ModelSettings{},
		Roles:     map[string]string{},
	}
	for name, endpoint := range s.Endpoints {
		settings.Endpoints[name] = endpoint.catalogEndpoint()
	}

	for name, model := range s.Models {
		settings.Models[name] = catalog.ModelSettings{
			Endpoint:          model.Endpoint,
			ModelID:           model.ModelID,
			API:               poo.API(model.API),
			ToolsMode:         model.ToolsMode,
			Ops:               ops(model.Ops),
			Inputs:            modalities(model.Inputs),
			ContextLimit:      model.ContextLimit,
			InputLimit:        model.InputLimit,
			CompactAt:         model.CompactAt,
			MaxOutput:         model.MaxOutput,
			EmbeddingPrefixes: model.EmbeddingPrefixes,
			Reasoning:         model.Reasoning,
			ReasoningLevels:   model.ReasoningLevels,
			PromptVariant:     model.PromptVariant,
			Quirks:            model.Quirks,
			Retry:             model.Retry,
			Sampling:          sampling(s.Sampling[name]),
		}
	}
	for role, model := range s.Roles {
		settings.Roles[role] = model
	}
	if s.Reasoning.Chat != nil {
		settings.Reasoning = *s.Reasoning.Chat
	}
	return settings
}

// ReloadModels holds the models the catalog serves now.
//
// It is the one place the runtime's model map is filled, so a caller that rebuilds the
// catalog after a reprobe — the server's refresh — holds the same answer the build does.
// A mapping the build puts between the catalog and the map belongs here, where both
// readers of it meet.
func (r *Runtime) ReloadModels() {
	list := r.Catalog.List()
	models := make(map[string]poo.ModelInfo, len(list))
	for _, model := range list {
		models[model.Name] = model
	}
	r.Models = models
}

func (r *Runtime) launchModelEndpoints() []string {
	var names []string
	seen := map[string]bool{}
	for _, model := range r.LaunchRoles.Roles {
		endpoint, ok := r.modelEndpoint(model)
		if !ok || seen[endpoint] {
			continue
		}
		seen[endpoint] = true
		names = append(names, endpoint)
	}
	sort.Strings(names)
	return names
}

// modelEndpoint returns the endpoint a role's model is declared at, by name or
// by the endpoint-qualified spelling a discovered model takes.
func (r *Runtime) modelEndpoint(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	if model, ok := r.Settings.Models[name]; ok {
		return model.Endpoint, model.Endpoint != ""
	}
	if model, ok := r.Settings.modelsFileLayer.Models[name]; ok {
		return model.Endpoint, model.Endpoint != ""
	}
	endpoint, _, found := strings.Cut(name, "/")
	return endpoint, found
}

// sameCatalogInputs reports whether two catalog.Options values and their
// EndpointKey credential paths represent identical catalog construction inputs.
// All non-function fields of catalog.Options are compared via reflect.DeepEqual
// so new fields added to catalog.Options participate automatically.
func sameCatalogInputs(a catalog.Options, aCred string, b catalog.Options, bCred string) bool {
	if aCred != bCred || a.HTTPClient != b.HTTPClient || a.Logger != b.Logger {
		return false
	}
	if (a.ProbeCLI == nil) != (b.ProbeCLI == nil) {
		return false
	}
	if (a.EndpointKey == nil) != (b.EndpointKey == nil) {
		return false
	}
	a.ProbeCLI, b.ProbeCLI = nil, nil
	a.EndpointKey, b.EndpointKey = nil, nil
	a.HTTPClient, b.HTTPClient = nil, nil
	a.Logger, b.Logger = nil, nil
	return reflect.DeepEqual(a, b)
}

// resolveModels builds the catalog and resolves the roles.
//
// The catalog is built from the settings and the models file, as the settings
// describe them. The chat model is the one a session cannot run without, so a
// chat role the catalog cannot resolve is a failure.
func (r *Runtime) resolveModels(opts BuildOptions) error {
	catalogOptions := r.Settings.CatalogOptions()
	catalogOptions.Logger = opts.Logger
	catalogOptions.HTTPClient = opts.HTTPClient
	catalogOptions.UserAgent = r.Build.UserAgent()
	// The cached layer is what a build that does not probe reads, and a probe
	// reads the cache itself through the refresh. Both together would apply the
	// layer twice and warn twice when the cache is unreadable. A deferred build
	// probes, so its layer comes from the probe's own read of the cache.
	catalogOptions.Cached = opts.NoChatModel
	credFile := r.Settings.CredentialFile()
	r.catalogOptions = catalogOptions
	r.catalogCredFile = credFile
	var cat *catalog.Catalog
	if base := opts.BaseRuntime; base != nil && base.Catalog != nil &&
		sameCatalogInputs(base.catalogOptions, base.catalogCredFile, catalogOptions, credFile) {
		cat = base.Catalog
	} else {
		cat = catalog.New(catalogOptions)
	}
	r.deferredCommandDiscovery = opts.DeferCommandDiscovery
	// A command-backed endpoint's models live behind its CLI, and the probe
	// that asks costs a CLI launch. A deferred build asks only the endpoints a
	// launch role's model is served by: the cache can name a model the CLI has
	// retired, and the role has to be checked against what the CLI says now.
	// Reusing the base catalog still refreshes the child's own launch endpoints
	// so overrides outside the base launch set do not race startup refresh.
	// Every other build asks every command-backed endpoint, which is what a
	// command line does — an HTTP endpoint is never reached either way.
	if !opts.NoChatModel {
		if opts.DeferCommandDiscovery {
			if err := cat.RefreshCommandBackedEndpoints(context.Background(), r.launchModelEndpoints()); err != nil {
				return fmt.Errorf("config: %w", err)
			}
		} else if opts.BaseRuntime == nil || cat != opts.BaseRuntime.Catalog || opts.BaseRuntime.deferredCommandDiscovery {
			if err := cat.RefreshCommandBacked(context.Background()); err != nil {
				return fmt.Errorf("config: %w", err)
			}
		}
	}
	if err := cat.CheckRoles(); err != nil {
		// A command that shows the prompt may run without a chat model,
		// but an explicit model is a promise: a name the catalog cannot
		// resolve is a failure whatever the command needs the model for.
		if !opts.NoChatModel || opts.Overrides.Model != "" || !isChatRole(err) {
			return fmt.Errorf("config: %w", err)
		}
	}
	r.Catalog = cat
	if err := CheckRoleReasoning(cat, r.LaunchRoles); err != nil {
		return err
	}
	r.ReloadModels()
	return nil
}

// launchChatReasoning returns the model with the launch's reasoning control.
//
// A named effort level on the command line forces the effort control on,
// so a model that declares none still runs at the level. The other scopes
// name a level for the model's own control, so they leave it as it is.
func launchChatReasoning(resolution *RoleResolution, model poo.ModelInfo) poo.ModelInfo {
	if resolution == nil {
		return model
	}
	if resolution.ReasoningSource == "--reasoning-effort" && poo.ForcesEffortControl(resolution.Reasoning) {
		// The level forces the effort control on, and the wire spelling
		// is the model's own — see ForcedEffortControl, the one place
		// the spelling rule lives.
		model.Reasoning = model.ForcedEffortControl()
	}
	return model
}

// CheckRoleReasoning validates a resolved reasoning level against the
// chat model the catalog holds.
//
// The failure names the scope that set the level, so an operator can tell
// a roles file entry from the settings' own key. A resolution with no
// level, or a catalog with no chat model, has nothing to check.
func CheckRoleReasoning(cat *catalog.Catalog, resolution *RoleResolution) error {
	if resolution == nil || resolution.Reasoning == "" {
		return nil
	}
	model, err := cat.Role(catalog.RoleChat)
	if err != nil {
		return nil
	}
	model = launchChatReasoning(resolution, model)
	if err := model.CheckReasoning(resolution.Reasoning); err != nil {
		field := resolution.ReasoningSource
		if field == "" {
			field = "reasoning.chat"
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the effective reasoning level cannot be honoured",
			Err:     err,
		}
	}
	return nil
}

// linksTool reports whether the binary links a tool.
//
// A map entry with no constructor links nothing: the binary has no way
// to build the tool, so it does not offer it.
func linksTool(opts BuildOptions, name string) bool {
	factory, ok := opts.Tools[name]
	return ok && factory != nil
}

// linkedTool reports whether a settings rule may name a tool.
//
// The core's own job and feed tools are linked by the core, so a rule may
// name them.
func linkedTool(opts BuildOptions, name string) bool {
	if name == profile.JobsToolName || name == poo.FeedsToolName || name == poo.ScriptsToolName || name == poo.WorkspacesToolName {
		return true
	}
	return linksTool(opts, name)
}

// primaryArgOf returns the named tool's primary argument, the one a
// rule's prefix matches.
//
// A tool the profile offered is already built, and its spec answers. A
// linked one the profile did not offer is built for its spec alone:
// the factories are constructors, and the tool is dropped at once. The
// job tools the core adds have no factory and no primary argument.
func primaryArgOf(opts BuildOptions, tools map[string]poo.Tool, name string) string {
	if tool, ok := tools[name]; ok {
		return tool.Spec().PrimaryArg
	}
	factory, ok := opts.Tools[name]
	if !ok {
		return ""
	}
	return factory(ToolOptions{}).Spec().PrimaryArg
}

// isChatRole reports whether a failure is about the chat role.
//
// The chat model is the one a session cannot run without, so its
// failure stops a build. A build that only shows a prompt goes on
// without one.
func isChatRole(err error) bool {
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) {
		return false
	}
	return unresolved.Role == catalog.RoleChat
}

// ops returns the operations the settings name.
func ops(names []string) []poo.Op {
	if len(names) == 0 {
		return nil
	}
	out := make([]poo.Op, 0, len(names))
	for _, name := range names {
		out = append(out, poo.Op(name))
	}
	return out
}

// sampling returns the settings' sampling override as the catalog reads one.
func sampling(override Sampling) poo.Sampling {
	return poo.Sampling{
		Temperature: override.Temperature,
		TopP:        override.TopP,
		TopK:        override.TopK,
		MinP:        override.MinP,
	}
}

// modalities returns the modalities the settings name.
func modalities(names []string) []poo.Modality {
	if len(names) == 0 {
		return nil
	}
	out := make([]poo.Modality, 0, len(names))
	for _, name := range names {
		out = append(out, poo.Modality(name))
	}
	return out
}

// newExecutor builds an executor over the protected paths and the sandbox the
// settings name. The caller checks the registry holds the name: a missing
// executor is a refusal with a message of its own, and a missing name here is
// the registry's error.
func newExecutor(executors *exec.Registry, name string, protected *protect.Set, sandbox Bwrap) (exec.Executor, error) {
	return executors.New(name, exec.Options{
		Masker: protected,
		Sandbox: exec.SandboxOptions{
			Network: sandbox.Network,
			ROBinds: sandbox.ROBinds,
			RWBinds: sandbox.RWBinds,
		},
	})
}

// resolveTools builds the tools the session offers.
//
// The tools are the ones the profile names. The tools that run a command
// — bash and the registered tools — run it through the executor the
// settings name, with the sandbox's options and the protected paths the
// settings name. The child environment is the session's own, less the
// names the settings scrub, the names the endpoints' credentials are read
// from, and the names a launcher declared for its own subsystems
// (Overrides.CredentialEnvNames), which stay in the session environment
// because the feed and a cli entry's bindings resolve against it.
func (r *Runtime) resolveTools(opts BuildOptions, workingDir string) error {
	settings := r.Settings
	protected, err := protect.Compile(settings.Tools.ProtectedPaths)
	if err != nil {
		return &Error{
			Code:    CodeInvalid,
			Field:   "tools.protected_paths",
			Message: "the protected paths do not compile",
			Err:     err,
		}
	}
	r.ProtectedPaths = append([]string(nil), settings.Tools.ProtectedPaths...)

	scrub := exec.Scrub{
		Names:       append([]string(nil), settings.Tools.Env.Scrub...),
		Passthrough: append([]string(nil), settings.Tools.Env.Passthrough...),
		Set:         maps.Clone(settings.Tools.Env.Set),
	}
	workspaceCredentials := workspaceCredentialEnvNames(settings)
	scrub.Deny = append([]string(nil), workspaceCredentials...)
	for _, name := range workspaceCredentials {
		if !slices.Contains(scrub.Names, name) {
			scrub.Names = append(scrub.Names, name)
		}
		// The deny set applies after every overlay: a build that reaches
		// here without the settings check still cannot rebind one.
		delete(scrub.Set, name)
	}
	scrub.Names = append(scrub.Names, EnvOverrideNames...)
	scrub.Names = append(scrub.Names, EnvClaudePath)
	if r.Catalog != nil {
		scrub.Names = append(scrub.Names, r.Catalog.CredentialEnvNames()...)
	}
	// A key provider's variable is scrubbed whether its endpoint is offered
	// or not. The variable names a credential, and a model-invoked child
	// must not read one because the catalog happens to hold no endpoint
	// that reads it.
	for _, provider := range auth.KeyProviders() {
		if !slices.Contains(scrub.Names, provider.Env) {
			scrub.Names = append(scrub.Names, provider.Env)
		}
	}
	r.Env = exec.ScrubEnv(os.Environ(), scrub)
	// A launcher's credentials are different: poo's own subsystems need them,
	// and a model-invoked subprocess must not see them. They stay in Env and
	// join the list the tools' children are scrubbed with.
	credentialScrub := exec.Scrub{
		Names:       append([]string(nil), scrub.Names...),
		Passthrough: append([]string(nil), scrub.Passthrough...),
		Set:         maps.Clone(scrub.Set),
		Deny:        append([]string(nil), scrub.Deny...),
	}
	// The settings scrub and the endpoint credentials are gone from Env as
	// well; these are not, so the names are recorded under a name that says so
	// and scrubbed from the tools' children and the session's MCP servers.
	r.DeclaredCredentialEnvNames = append([]string(nil), opts.Overrides.CredentialEnvNames...)
	credentialScrub.Names = append(credentialScrub.Names, r.DeclaredCredentialEnvNames...)
	// The rule itself is kept, not just the environment it produced: an MCP
	// server a session starts is launched with the host environment scrubbed
	// by the tools' rule, and the launch happens per session, long after the
	// build. This is that rule, assembled once — the tools' children get the
	// same value below, so the session's servers and the session's tools
	// never scrub by different rules. A declared credential is scrubbed here
	// too — a server inherits nothing, and reaches the name only through an
	// explicit reference, which resolves through the host lookup rather than
	// this rule.
	r.envScrub = credentialScrub

	executorName := configuredExecutorName(settings)
	// A settings file cannot set up a tool the binary lacks: every bash
	// leaf belongs to the bash tool, so a binary without the tool
	// refuses the leaf by name.
	if !linksTool(opts, ToolBash) {
		if settings.Tools.Bash.Executor != nil {
			return &Error{
				Code:    CodeUnsupported,
				Field:   "tools.bash.executor",
				Message: fmt.Sprintf("the settings name an executor for the %q tool, and this binary does not link it", ToolBash),
			}
		}
		if settings.Tools.Bash.TimeoutS != nil {
			return &Error{
				Code:    CodeUnsupported,
				Field:   "tools.bash.timeout_s",
				Message: fmt.Sprintf("the settings name a timeout for the %q tool, and this binary does not link it", ToolBash),
			}
		}
	}

	// A binary that links bash, or offers a tool that runs a command,
	// must be able to resolve the executor's name whatever profile runs:
	// a typo is a settings failure, not a failure to discover later.
	if linksTool(opts, ToolBash) || r.needsExecutor() {
		feedSource := ""
		if r.hasCommandFeeds() {
			modelFeeds := 0
			for _, spec := range r.Feeds.Specs() {
				if spec.TargetsModel() {
					modelFeeds++
				}
			}
			switch {
			case modelFeeds == 0:
				// No manifest names a feed the model runs, so the feed that
				// needs the executor is a resource feed a selected mcp server
				// declares. A view feed also names a command, and it needs no
				// executor at build time: the source is the selection, not the
				// view feeds the settings named.
				feedSource = "a selected mcp server declares a feed, and "
			case r.feedsFromDefaults:
				feedSource = "the default feeds directory names a feed, and "
			default:
				feedSource = "the settings name a feed, and "
				if len(opts.Overrides.FeedsPaths) > 0 {
					feedSource = "the settings or POO_FEEDS_PATH / --feeds-path name a feed, and "
				}
			}
		}
		// A hook's command probe is one more reason the executor is
		// needed, and the refusal names it the way it names a feed.
		hookSource := ""
		for _, compiled := range r.hooks {
			if probe, runs := compiled.CommandProbe(); runs {
				hookSource = fmt.Sprintf("the hook %q runs the probe %q as a command, and ", compiled.Name, probe)
				break
			}
		}
		if opts.Executors == nil {
			return &Error{
				Code:    CodeUnsupported,
				Field:   "tools.bash.executor",
				Message: feedSource + hookSource + "this binary links no executor",
			}
		}
		if !opts.Executors.Has(executorName) {
			return &Error{
				Code:    CodeUnsupported,
				Field:   "tools.bash.executor",
				Message: fmt.Sprintf("%s%sthis binary links no executor named %q", feedSource, hookSource, executorName),
			}
		}
	}

	// The names the session offers are the build's, not the binary's:
	// a profile, or a disabled setting, removes a tool the binary
	// links, and a refusal that says "call it directly" has to be true
	// for this session.
	offered := make([]string, 0, len(r.toolNames))
	for _, name := range r.toolNames {
		if linksTool(opts, name) {
			offered = append(offered, name)
		}
	}

	toolOptions := ToolOptions{
		Scrub:          credentialScrub,
		ProtectedPaths: protected,
		Registry:       r.offeredCatalog(),
		Offered:        offeredView(r.offeredCatalog(), r.elevatedTools, nil, r.offersSearch()),
		Search:         r.offersSearch(),
		Inputs:         r.modelInputs(),
		// A file that names an engine keeps it; an unset one gets the
		// default, the same engine the settings check judges limits by.
		CodemodeEngine: DefaultCodemodeEngine,
		Embedder:       r.Embedder(),
		ToolNames:      offered,
		DeferredTools:  r.deferredTools(r.Profile.Name),
	}
	if settings.Tools.Codemode.Engine != nil {
		toolOptions.CodemodeEngine = *settings.Tools.Codemode.Engine
	}
	if r.needsExecutor() {
		executor, err := newExecutor(opts.Executors, executorName, protected, settings.Tools.Bwrap)
		if err != nil {
			return &Error{
				Code:    CodeUnsupported,
				Field:   "tools.bash.executor",
				Message: err.Error(),
				Err:     err,
			}
		}
		toolOptions.Executor = executor
		r.executor = executor
	} else if r.hasViewCommandFeeds() {
		// View-only feeds activate per negotiated opening: construct the
		// executor when the binary links one, and record the missing-executor
		// reason when it does not so negotiated openings report faulted rows
		// without failing build or non-negotiated openings.
		switch {
		case opts.Executors == nil:
			r.viewExecutorErr = "this binary links no executor"
		case !opts.Executors.Has(executorName):
			r.viewExecutorErr = fmt.Sprintf("this binary links no executor named %q", executorName)
		default:
			executor, err := newExecutor(opts.Executors, executorName, protected, settings.Tools.Bwrap)
			if err != nil {
				r.viewExecutorErr = err.Error()
			} else {
				r.executor = executor
			}
		}
	}
	tools := map[string]poo.Tool{}
	var order []string
	for _, tool := range r.toolNames {
		if !linksTool(opts, tool) {
			continue
		}
		factory := opts.Tools[tool]
		tools[tool] = factory(toolOptions)
		order = append(order, tool)
	}
	tools, order = r.addElevatedTools(opts, toolOptions, tools, order)

	// The attach builds the tools over the servers a session starts from these
	// two values, so the offering a session reaches is one wiring and not a
	// second one written beside it.
	r.toolFactories = opts.Tools
	r.toolOptions = toolOptions
	// Runtime.Options is a shared template; only session attach enables caching.
	if settings.Tools.Codegraph.Frozen != nil {
		r.toolOptions.CodegraphFrozen = *settings.Tools.Codegraph.Frozen
	}
	r.Options.Tools = tools
	r.Options.ToolOrder = order
	r.Options.DeferredTools = r.deferredTools(r.Profile.Name)
	r.classifyJobs(opts, protected)
	return nil
}

// Only the resolved executor knows whether a service can leave containment.
func (r *Runtime) classifyJobs(opts BuildOptions, protected *protect.Set) {
	tools := r.Options.Tools
	// Unselected profiles may offer tools the chosen profile did not build.
	profileOptions := r.toolOptions
	capabilities := make(map[string]bool)
	classify := func(profile poo.Profile) {
		jobsIndex := -1
		canDetach := false
		for i, info := range profile.Tools {
			if info.Name == poo.JobsToolName {
				jobsIndex = i
				continue
			}
			if info.Background == poo.BackgroundNever {
				continue
			}
			if _, known := capabilities[info.Name]; !known {
				tool := tools[info.Name]
				if tool == nil && linksTool(opts, info.Name) {
					if info.Name == ToolBash && profileOptions.Executor == nil && opts.Executors != nil {
						// Preview only: unavailable executors fail when the profile is selected.
						executor, err := newExecutor(opts.Executors, configuredExecutorName(r.Settings), protected, r.Settings.Tools.Bwrap)
						if err != nil {
							continue
						}
						profileOptions.Executor = executor
					}
					tool = opts.Tools[info.Name](profileOptions)
				}
				d, ok := tool.(poo.DetachableTool)
				capabilities[info.Name] = ok && d.CanDetachService()
			}
			canDetach = canDetach || capabilities[info.Name]
		}
		if jobsIndex >= 0 {
			profile.Tools[jobsIndex].Class = poo.JobsToolClass(canDetach)
		}
	}
	classify(r.Profile)
	for _, p := range r.Profiles {
		classify(p)
	}
}

// addElevatedTools builds the catalog's entries as tools of their own.
//
// The tools come from the tool the session's call tool factory builds over the
// same catalog: one factory, one executor and one set of entry definitions, so
// an entry offered directly runs exactly as the entry behind a call runs, and
// the two shapes cannot drift. The names are the ones the build decided on, in
// name order, so the tool list and the profile agree even if a factory offered
// something else.
func (r *Runtime) addElevatedTools(opts BuildOptions, toolOptions ToolOptions, tools map[string]poo.Tool, order []string) (map[string]poo.Tool, []string) {
	if len(r.elevatedTools) == 0 {
		return tools, order
	}
	factory := opts.Tools[cli.CallToolName]
	if factory == nil {
		return tools, order
	}
	set, ok := factory(toolOptions).(generatedToolset)
	if !ok {
		return tools, order
	}
	byName := map[string]poo.Tool{}
	for _, tool := range set.Tools() {
		byName[tool.Spec().Name] = tool
	}
	for _, info := range r.elevatedTools {
		tool, ok := byName[info.Name]
		if !ok {
			continue
		}
		tools[info.Name] = tool
		order = append(order, info.Name)
	}
	return tools, order
}

// feedWiring is the session's half of a manifest feed's runner.
//
// A manifest's feed runs the way the session's other commands do: through
// the executor the settings name, with the session's scrubbed environment
// behind the manifest's own entries, and beside the session whose values
// its `session:` and `scope:` references resolve to. The model target and
// the view target run the same manifest process, so both take this half
// from one place: a change to how the session supplies it reaches a view
// feed and a model feed alike, and the two cannot resolve a reference
// differently.
type feedWiring struct {
	filterMaxBytes int
	// executor is the executor the feed's command runs through.
	executor exec.Executor
	// lookup resolves a manifest's `env:NAME` reference against the
	// session's scrubbed environment.
	lookup func(string) (string, bool)
	// observeSocket resolves a manifest's `session:observe_socket`.
	observeSocket func() (string, error)
}

// newFeedWiring returns the wiring the session's executor and environment
// make.
//
// The wiring holds the executor as given, possibly nil, and each caller
// accounts for that itself: the model-feed build fails earlier when the
// session has no executor, the pre-faulted view feeds name the missing
// executor and run no process, and a resource feed defers the missing
// executor to its attempt.
func newFeedWiring(r *Runtime) feedWiring {
	maxBytes := defaultFeedFilterBytes
	if r.Settings.Feeds.Filter.MaxBytes != nil {
		maxBytes = *r.Settings.Feeds.Filter.MaxBytes
	}
	return feedWiring{executor: r.executor, lookup: exec.Lookup(r.Env), filterMaxBytes: maxBytes, observeSocket: r.feedObserveSocket}
}

// feedObserveSocket answers a feed's `session:observe_socket`: the socket's
// path when the session is observable, and empty when the settings turned
// observation off, so the feed runs without it instead of failing.
func (r *Runtime) feedObserveSocket() (string, error) {
	if r.observeSocket == nil || !r.Observable(r.Profile.Name) {
		return "", nil
	}
	return r.observeSocket()
}

// feedSpec maps the manifest entry's fields onto the core's spec.
//
// The name, the description and the restart policy are the manifest's own,
// whatever the feed targets. A target adds the rest, because what a feed
// produces and who reads it are the target's to fix.
func (w feedWiring) feedSpec(spec feed.Spec) poo.FeedSpec {
	return poo.FeedSpec{
		Name:        spec.Name,
		Description: spec.Description,
		Restart:     spec.Restart,
	}
}

// run returns the runner for one attempt of a message feed's command.
//
// The runner hands over the record's object as well as its text, so a
// command filter reads the data the feed's producer wrote.
func (w feedWiring) run(spec feed.Spec) feed.RunWithData {
	return feed.RunnerWithData(spec, w.executor, w.lookup)
}

// stateRun returns the runner for one attempt of a state feed's command.
func (w feedWiring) stateRun(spec feed.Spec) feed.StateRun {
	return feed.StateRunner(spec, w.executor, w.lookup)
}

// resolver returns the resolver for one attempt's scoped references.
//
// It carries the session's own values and the ones the subscription named,
// so a manifest's `session:id` and `scope:NAME` references both resolve
// beside the session the instance runs beside.
func (w feedWiring) resolver(io poo.FeedIO) func(scope, name string) (string, error) {
	resolve := exec.ScopedResolver(io.SessionID, io.Scope)
	return func(scope, name string) (string, error) {
		if scope == "session" && name == exec.ObserveSocketReference {
			return w.observeSocket()
		}
		return resolve(scope, name)
	}
}

// stage returns one attempt's resolver and the delivery wrapper its
// manifest asks for.
//
// The wrapper is built over the resolver, so a filter resolves the feed's
// own entries through the same resolver the feed's command does, and the
// filter reaches what the feed reaches.
func (w feedWiring) stage(ctx context.Context, io poo.FeedIO, spec feed.Spec) (func(scope, name string) (string, error), func(string, string, *poo.FeedImage, json.RawMessage) error) {
	session := w.resolver(io)
	return session, filterEmitter(ctx, io, spec, w.executor, w.lookup, session, w.filterMaxBytes)
}

// resolveFeedRuns builds the feeds the session runs.
//
// A feed is a command of the session's own, so it runs the way the
// session's other commands do: through the executor the settings name,
// in the directory the session works in, with the session's scrubbed
// environment behind the manifest's own entries. A name the settings
// scrub is not there for a manifest's `env:` reference to reach.
//
// The feeds are the session's options, so a new session and a restored
// one run them alike.
func (r *Runtime) resolveFeedRuns(opts BuildOptions) error {
	// A feed is a command of the session's own, so the executor the
	// session resolves above is the one the feed's command runs through:
	// the binary that reaches here with no executor has already failed
	// there.
	wiring := newFeedWiring(r)
	core := r.coreFeedSpecs()
	specs := make([]poo.FeedSpec, 0, r.Feeds.Len()+len(core))
	for _, spec := range r.Feeds.Specs() {
		if !spec.TargetsModel() {
			continue
		}
		onIdle, err := onIdleOf(spec.OnIdle)
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "feeds.paths",
				Message: fmt.Sprintf("the feed %q does not say when it may wake a run", spec.Name),
				Err:     err,
			}
		}
		run := wiring.run(spec)
		filterQuestion := ""
		if spec.Filter != nil {
			filterQuestion = spec.Filter.Question
		}
		out := wiring.feedSpec(spec)
		out.Kind = spec.Kind
		out.Target = slices.Clone(spec.Target)
		out.OnIdle = onIdle
		out.MaxPending = spec.MaxPending
		out.Optional = spec.Optional
		out.WorkspaceDependent = true
		out.Scope = scopeFields(spec.Scope)
		// A feed's filter is one of the two kinds, and the core
		// refuses a filter prompt on a feed whose manifest runs the
		// script kind. The question is carried beside it, so a
		// subscription that replaces the operator's question is
		// reported as one.
		out.ScriptFilter = spec.Filter.Script()
		out.FilterQuestion = filterQuestion
		// The session hands its own working directory to the run
		// it calls, so a session created in another directory
		// than the build's runs its feed there.
		out.Run = func(ctx context.Context, io poo.FeedIO) error {
			session, emit := wiring.stage(ctx, io, spec)
			// The feed package's image is the envelope's own shape;
			// the session's is the seam's. The two differ in the
			// JSON tags alone: a field added to one is added to the
			// other, and copied here. A nil image is a text-only
			// message — the conversion would name an image with no
			// path — so it passes through as nil.
			return run(ctx, io.Dir, session, func(from, text string, image *feed.Image, data json.RawMessage) error {
				if image == nil {
					return emit(from, text, nil, data)
				}
				return emit(from, text, &poo.FeedImage{Path: image.Path, MediaType: image.MediaType}, data)
			}, io.Log)
		}
		specs = append(specs, out)
	}
	// The core's own feeds carry their own runners, so they need neither
	// the executor nor a manifest path.
	for _, feed := range core {
		specs = append(specs, feed.spec)
	}
	r.Options.Feeds = specs
	return nil
}

// ViewFeedsOption returns a session option that activates view-targeted feeds
// for a negotiated opening without mutating the cached Runtime. When liveState
// is false or no view feeds are loaded, it returns a no-op option. When the
// binary has no executor for them, each view feed is added in a pre-faulted
// state naming the missing executor so the opening still succeeds.
func (r *Runtime) ViewFeedsOption(liveState bool) poo.Option {
	if !liveState || r.Feeds == nil {
		return func(*poo.Options) {}
	}
	wiring := newFeedWiring(r)
	var specs []poo.FeedSpec
	for _, spec := range r.Feeds.Specs() {
		if !spec.IsStateView() {
			continue
		}
		out := wiring.feedSpec(spec)
		out.Kind = poo.FeedKindState
		out.Target = []string{poo.FeedTargetView}
		out.WorkspaceDependent = true
		if r.executor == nil {
			errMsg := r.viewExecutorErr
			if errMsg == "" {
				errMsg = "this binary links no executor"
			}
			out.FaultError = errMsg
			specs = append(specs, out)
			continue
		}
		run := wiring.stateRun(spec)
		out.Run = func(ctx context.Context, io poo.FeedIO) error {
			return run(ctx, io.Dir, wiring.resolver(io), func(data json.RawMessage) error {
				return io.Emit("", "", nil, data)
			}, io.Log)
		}
		specs = append(specs, out)
	}
	if len(specs) == 0 {
		return func(*poo.Options) {}
	}
	return poo.WithFeeds(specs...)
}

// scopeFields maps a manifest's scope schema onto the core's.
//
// The values are the loader's and the core's are its own, so the mapping
// is here: a field either side gains without the other fails the build
// rather than being passed along or dropped.
func scopeFields(fields []feed.ScopeField) []poo.FeedScopeField {
	if len(fields) == 0 {
		return nil
	}
	out := make([]poo.FeedScopeField, 0, len(fields))
	for _, field := range fields {
		out = append(out, poo.FeedScopeField{Name: field.Name, Type: field.Type, Pattern: field.Pattern})
	}
	return out
}

// onIdleOf maps a manifest's on_idle onto the core's idle policy.
//
// The values are the loader's and the core's are its own, so the mapping
// is one switch here: a value either side gains without the other fails
// the build rather than being passed along or ignored.
func onIdleOf(value string) (poo.OnIdle, error) {
	switch value {
	case "":
		return "", nil
	case feed.OnIdleWake:
		return poo.OnIdleWake, nil
	case feed.OnIdleHold:
		return poo.OnIdleHold, nil
	}
	return "", fmt.Errorf("the on_idle %q is neither %q nor %q", value, feed.OnIdleWake, feed.OnIdleHold)
}

// adHocFeedOptions maps the operator's ad-hoc feed policy and the
// session's Bash runner into the core's options.
func (r *Runtime) adHocFeedOptions() poo.AdHocFeedOptions {
	opts := poo.AdHocFeedOptions{}
	settings := r.Settings.Feeds.AdHoc
	if settings.Enabled != nil {
		opts.Enabled = *settings.Enabled
	}
	if settings.MaxDeliveries != nil {
		opts.MaxDeliveries = *settings.MaxDeliveries
	}
	if settings.MaxWakes != nil {
		opts.MaxWakes = *settings.MaxWakes
	}
	if settings.LifetimeS != nil {
		opts.Lifetime = time.Duration(*settings.LifetimeS) * time.Second
	}
	if !opts.Enabled || r.executor == nil || !slices.Contains(r.toolNames, ToolBash) {
		return opts
	}
	// The command runs through the same executor, sandbox and scrubbed
	// environment as a Bash tool call.
	scrub := r.toolOptions.Scrub
	baseEnv := r.Env
	executor := r.executor
	opts.Runner = func(command string, args []string, input *string) poo.FeedRunner {
		// The command runs with the same $0 and argument binding as a
		// Bash tool call.
		argv := exec.BashCall(command, args)
		env := exec.ChildEnvironment(baseEnv, scrub)
		run := feed.RunnerWithEnv(argv, env, input, executor)
		return func(ctx context.Context, io poo.FeedIO) error {
			err := run(ctx, io.Dir, nil, func(from, text string, image *feed.Image, data json.RawMessage) error {
				if image == nil {
					return io.Emit(from, text, nil, data)
				}
				return io.Emit(from, text, &poo.FeedImage{Path: image.Path, MediaType: image.MediaType}, data)
			}, io.Log)
			return adHocFeedError(err)
		}
	}
	return opts
}

// adHocFeedError maps the feed runner's failure sentinels to the core's
// ad-hoc reason sentinels, so the session classifies an ad-hoc command's
// end by error identity rather than by message text.
func adHocFeedError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, feed.ErrCommandFailed):
		return fmt.Errorf("%w: %w", poo.ErrAdHocCommandFailed, err)
	case errors.Is(err, feed.ErrMalformedOutput):
		return fmt.Errorf("%w: %w", poo.ErrAdHocMalformedOutput, err)
	case errors.Is(err, feed.ErrStartFailed):
		return fmt.Errorf("%w: %w", poo.ErrAdHocStartFailed, err)
	}
	return err
}

// resolvePolicy builds the permission policy and its asker chain.
//
// Rules come from the profile chain or the top-level settings. The
// profile already carries the resolved unmatched action. The asker chain is
// the one the settings name, or the one the binary asks by default. The
// decide asker needs a decider model, so a chain that names it without
// one is a failure.
func (r *Runtime) resolvePolicy(opts BuildOptions, workingDir string) error {
	settings := r.Settings
	profile := r.chosenProfile(opts)
	// The top-level rules are the default. A profile that states rules
	// replaces them whole, even with an empty list; rules never
	// concatenate across a profile boundary.
	sourceRules := settings.Permission.Rules
	rulesField := "permission.rules"
	if profile.permissionRules != nil {
		sourceRules = profile.permissionRules
		rulesField = profile.permissionRulesField
	}
	var rules []perm.Rule
	for i, rule := range sourceRules {
		where := fmt.Sprintf("%s[%d]", rulesField, i)
		// A settings file cannot enable a tool the binary lacks: a
		// rule for a tool that is not there matches nothing, and the
		// operator thinks it does something.
		if rule.Tool != "" && !linkedTool(opts, rule.Tool) {
			return &Error{
				Code:    CodeUnsupported,
				Field:   where,
				Message: fmt.Sprintf("the rule matches the tool %q, and this binary does not link it", rule.Tool),
			}
		}
		rules = append(rules, perm.Rule{
			Tool:            rule.Tool,
			ToolAction:      rule.ToolAction,
			Class:           poo.ToolKind(rule.Class),
			CommandPrefix:   rule.CommandPrefix,
			CommandContains: rule.CommandContains,
			Action:          perm.Action(rule.Action),
		})
	}
	fallback := perm.DefaultFallback
	if settings.Permission.Fallback != nil {
		fallback = perm.Action(*settings.Permission.Fallback)
	}
	if opts.Overrides.PermissionFallback != "" {
		fallback = perm.Action(opts.Overrides.PermissionFallback)
	}
	doomLoop := r.profileDoomLoop(r.Profile.Name)
	chainTimeout := perm.DefaultChainTimeout
	if settings.Permission.ChainTimeoutS != nil {
		chainTimeout = time.Duration(*settings.Permission.ChainTimeoutS) * time.Second
	}

	// Resolve primary arguments for command rules and report failures at
	// the key that declared the rule.
	primaryArgs := map[string]string{}
	for i, rule := range sourceRules {
		if (rule.CommandPrefix == "" && len(rule.CommandContains) == 0) || rule.Tool == "" {
			continue
		}
		primaryArgs[rule.Tool] = primaryArgOf(opts, r.Options.Tools, rule.Tool)
		if primaryArgs[rule.Tool] != "" {
			continue
		}
		where := fmt.Sprintf("%s[%d]", rulesField, i)
		if rule.CommandPrefix != "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   where + ".command_prefix",
				Message: fmt.Sprintf("rule %d matches %q by prefix, and the tool has no primary argument a prefix could match", i, rule.Tool),
			}
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   where + ".command_contains",
			Message: fmt.Sprintf("rule %d matches %q by substrings, and the tool has no primary argument a substring could match", i, rule.Tool),
		}
	}

	// The tools that ask about calls outside the working directory name
	// the argument that carries the path. The file tools take
	// theirs in "path"; a tool's primary argument is not it — grep's
	// is "pattern", which the doom loop matches, not the policy's
	// path boundary. A test pins "path" to each tool's schema.
	askOutside := map[string]string{}
	for _, tool := range []struct {
		name   string
		target *FileTool
	}{
		{"read", &settings.Tools.Read},
		{"grep", &settings.Tools.Grep},
		{"edit", &settings.Tools.Edit},
		{"write", &settings.Tools.Write},
		{"patch", &settings.Tools.Patch},
	} {
		if tool.target.AskOutsideWorkingDir != nil && *tool.target.AskOutsideWorkingDir {
			askOutside[tool.name] = "path"
		}
	}

	askers, err := r.resolveAskers(opts, settings.Permission)
	if err != nil {
		return err
	}

	policy, err := perm.New(perm.Options{
		Rules:        rules,
		PrimaryArgs:  primaryArgs,
		AskOutside:   askOutside,
		Unmatched:    perm.Action(r.Profile.Unmatched),
		Fallback:     fallback,
		DoomLoop:     doomLoop,
		Askers:       askers,
		ChainTimeout: chainTimeout,
		WorkingDir:   workingDir,
	})
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	r.Policy = policy
	r.Askers = askers
	r.warn(perm.Warning(policy, askers))
	return nil
}

// resolveAskers builds the asker chain.
//
// The chain is the one the settings name, or the one the binary asks by
// default. An explicit empty chain is a chain with no askers: an ask
// goes straight to the fallback. A chain the settings do not name is
// absent, and the binary's own askers apply. The decide asker is only
// in the chain when a decider model is configured: a chain that asks a
// model that is not there would wait for an answer that cannot come.
// The wire asker is only in the chain when the runtime has a wire
// client. One that has none leaves the asker out and warns instead of
// refusing the settings: the file is the operator's, and the front
// doors with a wire accept it.
func (r *Runtime) resolveAskers(opts BuildOptions, permission Permission) ([]perm.Asker, error) {
	names := permission.Askers
	if !permission.AskersNamed() {
		names = opts.Askers
	}
	decider, deciderErr := r.DeciderModel()
	if deciderErr != nil && slices.Contains(names, "decide") &&
		(r.Settings.RolesFile != "" || opts.Overrides.RolesFile != "") {
		if choices := permission.Decide; choices.Allow != nil || choices.Deny != nil || choices.TimeoutMS != nil {
			r.warn("permission.decide settings do not apply: no decider model resolves for this profile")
		}
	}
	var askers []perm.Asker
	var droppedWire bool
	for _, name := range names {
		switch name {
		case "decide":
			if deciderErr != nil {
				if permission.AskersNamed() {
					// The settings name the decide asker and no
					// decider model resolves: the ask would wait for
					// an answer that cannot come. The schema's rule
					// reports a settings file with no decider role;
					// here the role may name a model the catalog does
					// not hold, so the failure carries what the
					// catalog said.
					return nil, &Error{
						Code:    CodeUnavailable,
						Field:   "permission.askers",
						Message: "the decide asker has no decider model to ask",
						Err:     deciderErr,
					}
				}
				// The binary's own chain asks the decider, and there
				// is no decider: the chain is the one the binary has.
				continue
			}
			asker, err := r.newDeciderAsker(decider)
			if err != nil {
				return nil, err
			}
			askers = append(askers, asker)
		case "wire":
			if opts.Wire == nil {
				droppedWire = true
				continue
			}
			askers = append(askers, perm.NewWireAsker(opts.Wire, 0))
		default:
			return nil, &Error{
				Code:    CodeInvalid,
				Field:   "permission.askers",
				Message: fmt.Sprintf("the asker %q is not one the settings know", name),
			}
		}
	}
	if droppedWire {
		r.warn(r.droppedWireWarning())
	}
	return askers, nil
}

// droppedWireWarning is what the build says when it leaves the wire asker
// out of the chain.
//
// The settings schema owns the wording: its fairWhen rule names the
// capability the asker needs, and the check reports that rule for the asker
// this build dropped. The chain judged here is that one name, so the reason
// is the wire rule's alone: a chain the binary names itself may hold other
// askers the same build leaves out for other reasons.
func (r *Runtime) droppedWireWarning() string {
	fields := fieldsOf(r.Settings)
	fields.PermissionAskers = []string{"wire"}
	status := Check(fields, conditionsOf(r.Settings), SettingsFields{}).PermissionAskers
	if len(status.Reasons) == 0 {
		return ""
	}
	return status.Reasons[0]
}

// newDeciderAsker builds the asker that asks a decision model.
func (r *Runtime) newDeciderAsker(model poo.ModelInfo) (perm.Asker, error) {
	decider, err := r.newDecider(model)
	if err != nil {
		return nil, err
	}
	askerOptions := permissive.Options{}
	if value := r.Settings.Permission.Decide.Allow; value != nil {
		askerOptions.Allow = *value
	}
	if value := r.Settings.Permission.Decide.Deny; value != nil {
		askerOptions.Deny = *value
	}
	if value := r.Settings.Permission.Decide.TimeoutMS; value != nil {
		askerOptions.Timeout = time.Duration(*value) * time.Millisecond
	}
	return permissive.New(decider, askerOptions), nil
}

// resolveSession builds the session's store and the session's options.
//
// The store is the session's home in the logged mode, and there is
// none in the ephemeral mode: an ephemeral session writes nothing.

// CompactorOf builds the strategy the settings name, with the settings
// each strategy wires. It is the one dispatch table for strategy
// construction: a strategy added here, or a setting one gains, is
// built the same way everywhere a strategy is built.
func CompactorOf(settings *Settings) poo.Compactor {
	strategy := DefaultContextStrategy
	if settings.Context.Strategy != nil {
		strategy = *settings.Context.Strategy
	}
	switch strategy {
	case "handoff":
		handoffOptions := handoff.Options{}
		if settings.Context.Handoff.Ratio != nil {
			handoffOptions.Ratio = *settings.Context.Handoff.Ratio
		}
		if settings.Context.Handoff.MaxTokens != nil {
			handoffOptions.MaxTokens = *settings.Context.Handoff.MaxTokens
		}
		return handoff.New(handoffOptions)
	case "native":
		return native.New(native.Options{})
	case "summary":
		summaryOptions := summary.Options{}
		if settings.Context.Summary.Ratio != nil {
			summaryOptions.Ratio = *settings.Context.Summary.Ratio
		}
		if settings.Context.Summary.KeepRecentTokens != nil {
			summaryOptions.KeepRecentTokens = *settings.Context.Summary.KeepRecentTokens
		}
		if settings.Context.Summary.MaxTokens != nil {
			summaryOptions.MaxTokens = *settings.Context.Summary.MaxTokens
		}
		return summary.New(summaryOptions)
	case "pointer":
		pointerOptions := pointerstrategy.Options{}
		if settings.Context.Pointer.Ratio != nil {
			pointerOptions.Ratio = *settings.Context.Pointer.Ratio
		}
		if settings.Context.Pointer.KeepRecentTokens != nil {
			pointerOptions.KeepRecentTokens = *settings.Context.Pointer.KeepRecentTokens
		}
		if settings.Context.Pointer.MaxTokens != nil {
			pointerOptions.MaxTokens = *settings.Context.Pointer.MaxTokens
		}
		if settings.Context.Pointer.PointerMaxTokens != nil {
			pointerOptions.PointerMaxTokens = *settings.Context.Pointer.PointerMaxTokens
		}
		if settings.Context.Pointer.SnippetBudget != nil {
			pointerOptions.SnippetBudget = *settings.Context.Pointer.SnippetBudget
		}
		if settings.Context.Pointer.EscalateAfter != nil {
			pointerOptions.EscalateAfter = *settings.Context.Pointer.EscalateAfter
		}
		return pointerstrategy.New(pointerOptions)
	case "mine":
		mineOptions := mine.Options{}
		if settings.Context.Mine.Ratio != nil {
			mineOptions.Ratio = *settings.Context.Mine.Ratio
		}
		if settings.Context.Mine.KeepRecentTokens != nil {
			mineOptions.KeepRecentTokens = *settings.Context.Mine.KeepRecentTokens
		}
		if settings.Context.Mine.MaxTokens != nil {
			mineOptions.MaxTokens = *settings.Context.Mine.MaxTokens
		}
		if settings.Context.Mine.PointerMaxTokens != nil {
			mineOptions.PointerMaxTokens = *settings.Context.Mine.PointerMaxTokens
		}
		return mine.New(mineOptions)
	default:
		// The strategy named none, or nothing: the view is never
		// compacted.
		return nil
	}
}

func (r *Runtime) resolveSession(opts BuildOptions, workingDir string) error {
	settings := r.Settings
	mode := SessionMode(settings, opts.Overrides)
	expanded, err := SessionDirectory(settings, opts.Overrides)
	if err != nil {
		return &Error{Code: CodeInvalid, Field: "session.dir", Message: "the session directory cannot be resolved", Err: err}
	}
	r.SessionDir = expanded
	r.SessionMode = mode

	if mode == "logged" {
		store, err := session.NewStore(expanded, session.WithBuild(opts.Build))
		if err != nil {
			return fmt.Errorf("config: %w", err)
		}
		r.Store = store
	}

	model, err := r.ChatModel()
	if err != nil {
		if !opts.NoChatModel {
			return err
		}
	} else {
		r.chatModelResolved = true
		r.Options.Model = model
		// The prompt renders in the chat model's own variant: the model
		// family's section among them. A switch to another model
		// re-renders with that model's variant.
		r.Options.PromptVariant = model.PromptVariant
		// The session talks to the chat model, so the transport is
		// part of the runtime's options. A consumer that changes the
		// model builds its own transport for it.
		transport, err := r.Transport(model)
		if err != nil {
			return err
		}
		r.Options.Transport = transport
	}
	// The launch's reasoning level is the session's, unless the caller
	// supplied its own. A level the build resolved is recorded with the
	// session, so a resume sends the level it started with.
	if settings.Reasoning.Chat != nil && *settings.Reasoning.Chat != "" {
		r.Options.ReasoningEffort = *settings.Reasoning.Chat
	}
	// The compaction role gives the strategies' own requests a model of
	// their own. A fork stays on the chat model, because it re-sends
	// the last main request and only the chat model's transport can
	// stand in for that; the ask is what moves.
	if _, ok := settings.Roles["compaction"]; ok {
		model, err := r.Catalog.Role(catalog.RoleCompaction)
		if err != nil {
			return err
		}
		transport, err := r.Transport(model)
		if err != nil {
			return err
		}
		r.Options.SideTransport = transport
		r.Options.SideModel = model
	}
	// The decider is the session's as well as the policy's: the tools over
	// a cli registry ask it which entries fit, and a session without one
	// lists the whole catalog instead.
	r.Options.DeciderModel = r.deciderModel
	r.Options.Decider = r.decider
	r.Options.Profile = r.Profile.Name
	r.Options.Profiles = r.Profiles
	r.Options.Models = r.Models
	r.Options.Workspaces = r.workspaceOptions(r.Profile.Name)
	r.Options.WorkspaceDialer = opts.WorkspaceDialer
	r.Options.WorkingDir = workingDir
	r.Options.Env = r.Env
	r.Options.ProtectedPaths = r.ProtectedPaths
	r.Options.RestrictRead = settings.Tools.Read.RestrictToWorkingDir != nil && *settings.Tools.Read.RestrictToWorkingDir
	r.Options.RestrictGrep = settings.Tools.Grep.RestrictToWorkingDir != nil && *settings.Tools.Grep.RestrictToWorkingDir
	r.Options.RestrictEdit = settings.Tools.Edit.RestrictToWorkingDir != nil && *settings.Tools.Edit.RestrictToWorkingDir
	r.Options.RestrictWrite = settings.Tools.Write.RestrictToWorkingDir != nil && *settings.Tools.Write.RestrictToWorkingDir
	r.Options.RestrictPatch = settings.Tools.Patch.RestrictToWorkingDir != nil && *settings.Tools.Patch.RestrictToWorkingDir
	r.Options.MaxTurns = settings.Limits.MaxTurns
	r.Options.LimitResume = settings.Session.ResumeOnLimitReset == nil || *settings.Session.ResumeOnLimitReset
	r.Options.MaxRunTokens = settings.Limits.MaxTokensPerRun
	if settings.Limits.MaxDurationS > 0 {
		r.Options.MaxDuration = time.Duration(settings.Limits.MaxDurationS) * time.Second
	}
	if settings.Limits.MaxContinuations > 0 {
		r.Options.MaxContinuations = settings.Limits.MaxContinuations
	}
	// The retry is on by default: a model that overruns its output limit
	// usually finishes when asked to say less. A settings file that names
	// 0 turns it off.
	r.Options.TruncationRetries = DefaultTruncationRetries
	if settings.Limits.TruncationRetries != nil {
		r.Options.TruncationRetries = *settings.Limits.TruncationRetries
	}
	if settings.Context.NoticeRatio != nil {
		r.warn("context.notice_ratio is removed and no longer has any effect")
	}
	if settings.Context.HardRatio != nil {
		r.warn("context.hard_ratio is removed and no longer has any effect")
	}
	r.Options.Jobs = r.jobOptions(r.Profile.Name)
	r.Options.DisableScripts = !r.scriptsEnabled(r.Profile.Name)
	r.Options.MaxFeedInstances = settings.Feeds.MaxInstances
	r.Options.AdHoc = r.adHocFeedOptions()
	if settings.Tools.Bash.TimeoutS != nil {
		r.Options.Settings.BashTimeoutS = *settings.Tools.Bash.TimeoutS
	}
	if settings.Tools.Codemode.TimeoutS != nil {
		r.Options.Settings.CodemodeTimeoutS = *settings.Tools.Codemode.TimeoutS
	}
	if settings.Tools.Codemode.ScriptMaxBytes != nil {
		r.Options.Settings.CodemodeScriptMaxBytes = *settings.Tools.Codemode.ScriptMaxBytes
	}
	if settings.Tools.Codemode.MaxScriptDepth != nil {
		r.Options.Settings.CodemodeMaxScriptDepth = *settings.Tools.Codemode.MaxScriptDepth
	}
	if settings.Tools.Codemode.MaxScriptCalls != nil {
		r.Options.Settings.CodemodeMaxScriptCalls = *settings.Tools.Codemode.MaxScriptCalls
	}
	if settings.Tools.Codemode.OutputCapChars != nil {
		r.Options.Settings.CodemodeOutputCapChars = *settings.Tools.Codemode.OutputCapChars
	}
	if settings.Tools.Codemode.ExecSteps != nil {
		r.Options.Settings.CodemodeExecSteps = *settings.Tools.Codemode.ExecSteps
	}
	if settings.Tools.Fetch.TimeoutS != nil {
		r.Options.Settings.FetchTimeoutS = *settings.Tools.Fetch.TimeoutS
	}
	if settings.Tools.Fetch.MaxBytes != nil {
		r.Options.Settings.FetchMaxBytes = *settings.Tools.Fetch.MaxBytes
	}
	if settings.Tools.Fetch.UserAgent != nil {
		r.Options.Settings.FetchUserAgent = *settings.Tools.Fetch.UserAgent
	}
	if settings.Tools.Fetch.AllowPrivateHosts != nil {
		r.Options.Settings.FetchAllowPrivateHosts = *settings.Tools.Fetch.AllowPrivateHosts
	}
	r.Options.Settings.ObservationCapChars = caps.Observation(model.PromptLimit(), poo.CharsPerToken)
	r.Options.Settings.ReadOutputCapChars = caps.ReadOutput(model.PromptLimit(), poo.CharsPerToken)

	strategy := DefaultContextStrategy
	if settings.Context.Strategy != nil {
		strategy = *settings.Context.Strategy
	}
	r.Options.Compactor = CompactorOf(settings)
	if r.Options.Compactor != nil {
		r.Options.CompactorFor = r.compactorFor
	}
	if strategy == native.Strategy {
		return r.checkNativeCompaction()
	}
	return nil
}

func (r *Runtime) compactorFor(strategy string) (poo.Compactor, error) {
	if strategy == "none" {
		return nil, fmt.Errorf("%w: strategy %q disables compaction", poo.ErrCompactionUnavailable, strategy)
	}
	copied := *r.Settings
	name := strategy
	copied.Context.Strategy = &name
	compactor := CompactorOf(&copied)
	if compactor == nil {
		return nil, &poo.ErrInvalidInput{Message: fmt.Sprintf("poo: unknown compaction strategy %q", strategy)}
	}
	return compactor, nil
}

// checkNativeCompaction reports that the resolved model and transport cannot
// serve the native strategy.
//
// Both are known at build time, so a request for native compaction without
// the capability fails here, not at the first window. A model switch is the
// session's business. The core refuses a native compaction for a model that
// does not declare the operation, so a run that switched fails safely there.
func (r *Runtime) checkNativeCompaction() error {
	// A build that resolved no transport has no model to check. A command
	// that only renders the prompt needs none, and the later session is what
	// compacts.
	if r.Options.Transport == nil {
		return nil
	}
	model := r.Options.Model
	name := model.Name
	if name == "" {
		name = model.ModelID
	}
	if !model.HasOp(poo.OpCompact) {
		return &Error{
			Code:  CodeUnsupported,
			Field: "context.strategy",
			Message: fmt.Sprintf("context.strategy is native, and the model %q does not declare the %q operation: "+
				"add compact to models.%s.ops", name, poo.OpCompact, name),
		}
	}
	if _, ok := r.Options.Transport.(poo.NativeCompactor); !ok {
		return &Error{
			Code:  CodeUnsupported,
			Field: "context.strategy",
			Message: fmt.Sprintf("context.strategy is native, and the transport for %q cannot compact the provider's "+
				"own state: use the openai-codex provider, or context.strategy: summary", name),
		}
	}
	return nil
}

// resolvePrompt builds the prompt the settings ask for.
//
// The base file and the replacement are mutually exclusive, and the
// check has already refused the settings that hold both.
func (r *Runtime) resolvePrompt(opts BuildOptions, workingDir string) error {
	settings := r.Settings
	baseFile := settings.SystemPrompt.BaseFile
	if opts.Overrides.SystemPrompt != "" {
		baseFile = opts.Overrides.SystemPrompt
	}
	appendText := settings.SystemPrompt.Append
	if opts.Overrides.AppendSystemPrompt != "" {
		appendText = opts.Overrides.AppendSystemPrompt
	}
	if settings.SystemPrompt.Replace != "" {
		r.Options.SystemPrompt = settings.SystemPrompt.Replace
	}
	// The catalog is the default for its section: the binary's own
	// prompt directory and the settings' own sections come after it, so
	// an operator who writes one keeps it.
	var catalogTemplate *prompt.Template
	if r.Registry != nil && r.offersCatalogSection() {
		catalogTemplate = r.Registry.Template(r.offersSearch())
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.SetTemplate(cli.SectionName, catalogTemplate)
		})
	}
	// The binary's own prompt directory replaces the defaults that are
	// already in the builder. The settings come after it.
	if opts.PromptFS != nil {
		dir, err := prompt.Load(opts.PromptFS, promptSources(opts, r))
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "system_prompt",
				Message: err.Error(),
				Err:     err,
			}
		}
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			dir.Apply(b)
			// A catalog the session cannot reach is not guidance
			// the model can use. The file still loads, so one
			// directory serves a code profile and a read-only one.
			if !r.offersCatalogSection() {
				b.Remove(cli.SectionName)
			}
		})
	}
	// The replacement is a setting, so it applies after the directory's
	// own prose. Clearing the sections first keeps the replacement whole
	// even when the directory filled them, while a later setting still
	// edits the base it leaves behind. The catalog is not the directory's:
	// it goes back, as it was before the directory.
	if opts.PromptFS != nil && settings.SystemPrompt.Replace != "" {
		replace := settings.SystemPrompt.Replace
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.Replace("")
			b.Set(BaseSection, replace)
			if catalogTemplate != nil {
				b.SetTemplate(cli.SectionName, catalogTemplate)
			}
		})
	}
	// The family section follows the model's prompt variant, and poo's
	// own default leaves it out: the profile's word turns it on. Unlike
	// the manifest defaults, absent means off — the family guidance is
	// an opt-in.
	profile := r.chosenProfile(opts)
	if family := profile.ModelFamily; family != nil && *family {
		r.Options.ModelFamily = true
	}
	if settings.SystemPrompt.Replace == "" {
		for _, name := range slices.Sorted(maps.Keys(profile.promptSections)) {
			text := profile.promptSections[name]
			r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
				b.Set(name, text)
			})
		}
	}
	if baseFile != "" {
		text, err := os.ReadFile(baseFile)
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "system_prompt.base_file",
				Message: "the file is not there",
				Err:     err,
			}
		}
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.Set(BaseSection, string(text))
		})
	}
	if appendText != "" {
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.Append(BaseSection, appendText)
		})
	}
	for name, text := range settings.SystemPrompt.Sections {
		name, text := name, text
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.Set(name, text)
		})
	}
	for _, name := range settings.SystemPrompt.Remove {
		name := name
		r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
			b.Remove(name)
		})
	}
	if settings.Finish.SchemaFile != "" {
		data, err := os.ReadFile(settings.Finish.SchemaFile)
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "finish.schema_file",
				Message: "the file is not there",
				Err:     err,
			}
		}
		r.FinishSchema = json.RawMessage(data)
	}
	if err := r.resolveUserPrompt(opts); err != nil {
		return err
	}
	// The project's instructions are the working directory's AGENTS.md,
	// or CLAUDE.md when there is none, and they fill the project
	// section. Either the setting or the flag asks for them, and
	// ProjectInstructions reads them for the directory a session works
	// in: a session over the wire names its own, which need not be this
	// process's.
	if opts.Overrides.ProjectPrompt {
		r.projectPromptField = "--project-prompt"
	} else if settings.Session.ProjectPrompt != nil && *settings.Session.ProjectPrompt {
		r.projectPromptField = "session.project_prompt"
	}
	// The prompt the settings ask for is the session's prompt: the
	// changes are the session's own, and a command's own changes come
	// after them.
	r.Options.Prompt = append(r.Options.Prompt, r.Prompt...)

	// The profile that opted in hears why when the guidance cannot
	// render: the family's own warning, prefixed with the profile the
	// word belongs to. The chat model's own variant picks the text, and
	// a prompt directory that ships a family section renders its own; a
	// session that renders in another variant decides at its own start.
	if r.Options.ModelFamily {
		if !r.chatModelResolved {
			r.warn(fmt.Sprintf("profiles.%s: the build has no chat model, so the model family's guidance does not render", r.profileName(opts)))
		} else if warning, ok := prompt.FamilyWarning(poo.PromptBuilder(r.Options), r.Options.PromptVariant); ok {
			// A served session carries the note on its own start, so
			// the process does not announce the same guidance gap
			// twice. The other commands have no session surface to
			// print it with, and the build says it here.
			if opts.Wire == nil {
				r.warn(fmt.Sprintf("profiles.%s: %s", r.profileName(opts), warning))
			}
		}
	}
	return nil
}

// promptSources returns the sections the binary's prompt directory may
// replace, with the data their templates render with.
//
// The sections are the ones the build can put in a prompt: the core's
// own, every tool the binary links, the core's job tools and the cli
// registry's. The catalog renders with the registry's own data, so a
// replacement file renders the entries the way the default does.
//
// The set is the binary's, not the session's: a tool section whose tool
// the session's profile does not offer still loads, and it does not
// render, because another profile in the same binary may offer that
// tool.
func promptSources(opts BuildOptions, r *Runtime) prompt.Sources {
	sources := prompt.Sources{
		"persona":      nil,
		"base":         nil,
		"profile":      nil,
		"family":       nil,
		"environment":  nil,
		"skills":       nil,
		UserSection:    nil,
		ProjectSection: nil,
	}
	for name, factory := range opts.Tools {
		if factory == nil {
			continue
		}
		sources[prompt.ToolSection(name)] = nil
	}
	sources[prompt.ToolSection(profile.JobsToolName)] = nil
	sources[prompt.ToolSection(poo.FeedsToolName)] = nil
	sources[prompt.ToolSection(poo.ScriptsToolName)] = nil
	sources[prompt.ToolSection(poo.WorkspacesToolName)] = nil
	linksCall := linksTool(opts, cli.CallToolName)
	if r.Registry != nil || linksCall {
		sources[prompt.ToolSection(cli.CallToolName)] = nil
		sources[prompt.ToolSection(cli.FindToolName)] = nil
		// A binary that links the tools still knows the section, so a prompt
		// directory that carries it loads. A session offering no catalog
		// renders it empty, and it is removed once the directory has applied.
		sources[cli.SectionName] = r.offeredCatalog().Template(r.offersSearch()).Data()
	}
	if r.Skills != nil {
		sources[skill.SectionName] = r.Skills.Template().Data()
	}
	return sources
}

// OpenStore opens the store a session's records go to.
//
// The store holds one session open at a time, so a caller that serves
// several sessions at once opens one store for each of them. The mode
// is the session's persistence mode: the logged mode writes a file,
// the durable mode writes a file and continues a run a crash left
// unsettled, and the ephemeral mode keeps the records in memory.
//
// A process in the ephemeral mode serves no logged or durable session:
// the mode it announced is the only one it has. A mode the build does
// not support is refused.
func (r *Runtime) OpenStore(mode, dir string) (session.Store, error) {
	switch mode {
	case string(session.ModeLogged):
		if r.SessionMode != string(session.ModeLogged) {
			return nil, &Error{
				Code:    CodeUnsupported,
				Field:   "session.mode",
				Message: "this process is in the ephemeral mode: it serves no logged session",
			}
		}
		if dir == "" {
			dir = r.SessionDir
		}
		return session.NewStore(dir, session.WithBuild(r.Build))
	case string(session.ModeDurable):
		if r.SessionMode != string(session.ModeDurable) {
			return nil, &Error{
				Code:    CodeUnsupported,
				Field:   "session.mode",
				Message: fmt.Sprintf("this process is in the %q mode: it serves no durable session", r.SessionMode),
			}
		}
		if dir == "" {
			dir = r.SessionDir
		}
		settings := r.Settings.DurableSettings()
		opener, ok := storeBackend(settings.Store)
		if !ok {
			return nil, &Error{
				Code:    CodeUnsupported,
				Field:   "session.durable.store",
				Message: "no store backend is registered for " + settings.Store,
			}
		}
		return opener(dir, settings, r.Build)
	case string(session.ModeEphemeral):
		return session.NewMemory(), nil
	}
	return nil, session.CheckMode(session.Mode(mode))
}

// DurableSettings are the durable mode's settings, with the defaults
// filled in.
type DurableSettings struct {
	// MaxResumptions is how many times a run may be resumed before
	// the planner gives up on it.
	MaxResumptions int
	// LeaseTTL is how long a session's lease lasts before it
	// expires.
	LeaseTTL time.Duration
	// AutoResume says a loaded session resumes its run itself.
	AutoResume bool
	// Store is the store's name: "file" or "sqlite".
	Store string
}

// DurableSettings returns the durable mode's settings with the
// defaults filled in.
func (s *Settings) DurableSettings() DurableSettings {
	out := DurableSettings{
		MaxResumptions: session.DefaultMaxResumptions,
		LeaseTTL:       session.DefaultLeaseTTL,
		Store:          "file",
	}
	durable := s.Session.Durable
	if durable.MaxResumptions != nil {
		out.MaxResumptions = *durable.MaxResumptions
	}
	if durable.LeaseTTLS != nil {
		out.LeaseTTL = time.Duration(*durable.LeaseTTLS) * time.Second
	}
	if durable.AutoResume != nil {
		out.AutoResume = *durable.AutoResume
	}
	if durable.Store != nil && *durable.Store != "" {
		out.Store = *durable.Store
	}
	return out
}

// StoreOpener opens the store a session's records go to.
//
// The opener receives the directory the session files live in, the
// resolved durable settings (the resumption budget, the lease TTL, the
// auto-resume and the store's name), and the build the process runs as.
// The build is the store's: a session written by another build is loaded
// with a warning, so every backend records the identity it opens under.
// It returns the store the session writes to, or the failure that stopped
// the open.
//
// The opener is the backend's: a binary that links a store of its own
// registers it by the settings' store name, and the open dispatches on
// the name. The "file" backend is built in: it opens the file store
// with the lease options and the planner's budget the settings resolve
// to.
type StoreOpener func(dir string, settings DurableSettings, build poo.BuildInfo) (session.Store, error)

var (
	// storeBackends are the store openers, by the settings' store
	// name. "file" is built in; a binary registers the rest.
	storeBackendsMu sync.Mutex
	storeBackends   = map[string]StoreOpener{
		"file": openFileStore,
	}
)

// RegisterStoreBackend registers the opener of a store backend by the
// settings' store name.
//
// The name is the settings' session.durable.store value: a binary that
// links the sqlite backend registers it here, and the open dispatches
// on the name. A name that is registered twice takes the later
// registration. A nil opener is refused: the open would panic on the
// call.
func RegisterStoreBackend(name string, fn StoreOpener) error {
	if fn == nil {
		return &Error{Code: CodeInvalid, Message: "the store backend's opener is nil"}
	}
	storeBackendsMu.Lock()
	defer storeBackendsMu.Unlock()
	storeBackends[name] = fn
	return nil
}

// StoreBackendRegistered says the settings' store name has a
// registered backend, for the capabilities that announce the durable
// mode: a binary that links no backend for the name does not offer
// the sessions it cannot open.
func StoreBackendRegistered(name string) bool {
	_, ok := storeBackend(name)
	return ok
}

// storeBackend returns the opener the settings' store name names.
func storeBackend(name string) (StoreOpener, bool) {
	storeBackendsMu.Lock()
	defer storeBackendsMu.Unlock()
	fn, ok := storeBackends[name]
	return fn, ok
}

// openFileStore opens the file store a durable session's records go
// to.
//
// The lease options are the settings': the TTL the settings name, and
// the planner's budget the settings' resumption limit. A session's
// owner is a lease instead of the flock: the owner is renewed by a
// heartbeat, and a dead owner is taken over after the lease expires.
func openFileStore(dir string, settings DurableSettings, build poo.BuildInfo) (session.Store, error) {
	lease := session.LeaseOptions{TTL: settings.LeaseTTL}
	durable := session.DurableOptions{MaxResumptions: settings.MaxResumptions}
	return session.NewStore(dir, session.WithBuild(build), session.WithLeaseOptions(lease), session.WithDurableOptions(durable))
}

// ProjectInstructions returns the mutation that fills the prompt's
// project section with the instructions a directory holds, or nil when
// nothing asked for them or the directory holds none.
//
// The instructions are the session's, not the process's: a session over
// the wire works in the directory its header names, which need not be
// the one this process was built in. A file that cannot be read is an
// error — the instructions were asked for, and an empty section would
// say the project has none.
func (r *Runtime) ProjectInstructions(dir string) (func(*prompt.Builder), error) {
	if r.projectPromptField == "" {
		return nil, nil
	}
	text, err := agentsmd.Load(dir)
	if err != nil {
		return nil, &Error{
			Code:    CodeInvalid,
			Field:   r.projectPromptField,
			Message: "the project's instructions cannot be read",
			Err:     err,
		}
	}
	if text == "" {
		return nil, nil
	}
	return func(b *prompt.Builder) {
		b.Set(ProjectSection, text)
	}, nil
}

// resolveUserPrompt fills the prompt's user section with the operator's
// own instructions.
//
// A file that is named asks for them: the flag's path, then the
// settings', then the binary's default, the way every other override
// works. Naming a path is a promise, and a file that is not there fails
// the build; the binary's own default is a convention, and a file that
// is not there holds no instructions.
//
// The file is read with the build, not per session: a user's
// instructions are the same wherever the session works, so a session
// created over the wire has no reason to read them again.
func (r *Runtime) resolveUserPrompt(opts BuildOptions) error {
	settings := r.Settings
	path, field := "", ""
	named := true
	// The profile's word turns the settings' own sources off: the
	// session.user_prompt_file and session.user_prompt keys are the
	// settings' words, and the invocation's --user-prompt-file still
	// wins over the profile's, the way it wins over the settings'.
	if opts.Overrides.UserPromptFile == "" {
		if chosen := r.chosenProfile(opts); chosen.userPrompt != nil && !*chosen.userPrompt {
			return nil
		}
	}
	if opts.Overrides.UserPromptFile != "" {
		path, field = opts.Overrides.UserPromptFile, "--user-prompt-file"
	} else if value := settings.Session.UserPromptFile; value != nil && *value != "" {
		path, field = *value, "session.user_prompt_file"
	} else if settings.Session.UserPrompt != nil && *settings.Session.UserPrompt {
		// The setting asks for the instructions and leaves the file to
		// the binary, whose default is a convention rather than a
		// promise: a file that is not there holds no instructions.
		named = false
		path, field = opts.UserPromptFile, "session.user_prompt"
		if path == "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   field,
				Message: "no file holds the user's instructions",
			}
		}
	} else {
		return nil
	}
	expanded, err := expandHome(path)
	if err != nil {
		return &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the user's instructions cannot be read",
			Err:     err,
		}
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		if !named && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the user's instructions cannot be read",
			Err:     err,
		}
	}
	if len(data) == 0 {
		return nil
	}
	text := string(data)
	r.Prompt = append(r.Prompt, func(b *prompt.Builder) {
		b.Set(UserSection, text)
	})
	return nil
}

// CreatedRecord returns the header a session started under the runtime
// carries.
//
// The header is the runtime's own facts: the mode the session runs in,
// the directory it works in, and the build, settings, tools and models
// the runtime was built with. The record is stamped with the wall clock,
// so a store given its own clock still gets a header on the wall clock.
//
// A role names a model only when the runtime has it: a decider the build
// could not construct is no model the session talks to, and a session
// whose header recorded one would be refused by the load that cannot
// build it. A caller may change the returned record: the server replaces
// the decider role with the model the request names, which the runtime
// does not hold, and a run sets the reasoning effort, which belongs to
// one invocation.
func (r *Runtime) CreatedRecord(mode, workDir, sessionID string) *poo.SessionCreatedRecord {
	model := r.Options.Model
	chat := session.LoggedModel(model)
	roles := poo.ModelRoles{Chat: &chat}
	if r.Options.Decider != nil {
		logged := session.LoggedModel(r.Options.DeciderModel)
		roles.Decider = &logged
	}
	if r.Options.SideModel.ModelID != "" {
		logged := session.LoggedModel(r.Options.SideModel)
		roles.Compaction = &logged
	}
	return &poo.SessionCreatedRecord{
		RecordMeta: poo.NewRecordMeta("session.created"),
		SessionMetadata: poo.SessionMetadata{
			Format:          poo.FormatVersion,
			SessionID:       sessionID,
			Mode:            mode,
			CreatedAt:       time.Now().UTC().Format(time.RFC3339Nano),
			WorkingDir:      workDir,
			Tools:           r.SessionTools(),
			Profile:         r.Profile.Name,
			Roles:           roles,
			Build:           r.Build,
			Model:           poo.SessionModel{ModelID: model.ModelID, Endpoint: session.LoggedEndpoint(model.Endpoint), MaxOutput: model.MaxOutput},
			ContextLimit:    model.ContextLimit,
			ToolsMode:       poo.ToolsMode(model.Tools.Mode),
			ReasoningEffort: r.Options.ReasoningEffort,
		},
	}
}

// CreateSession creates a session in the store and returns it.
//
// The session's records go to the store, and the store holds the
// session's authority until it is closed. A caller that serves several
// sessions at once opens a store for each of them.
//
// The options are the session's own: a consumer that changes them —
// the observer that sends the events to a client, say — passes them
// along.
func (r *Runtime) CreateSession(ctx context.Context, store session.Store, created *poo.SessionCreatedRecord, fns ...poo.Option) (*poo.Session, error) {
	if store == nil {
		return nil, &Error{
			Code:    CodeUnsupported,
			Message: "the session has no store: the settings are in the ephemeral mode",
		}
	}
	opts := r.Options
	// The feed fault logs live beside the session's files, so the
	// session's directory is the store's own.
	if dir := session.StoreDir(store); dir != "" {
		opts.SessionDir = dir
	}
	// The session works in the directory its header names: the tools
	// work there, and the prompt names it.
	if created.WorkingDir != "" {
		opts.WorkingDir = created.WorkingDir
	}
	// The project's instructions are read from the directory the
	// session works in: the build read none, because it does not know
	// which one this session names.
	edits, err := r.SessionPrompt(opts.WorkingDir)
	if err != nil {
		return nil, err
	}
	if _, err := store.Create(ctx, created); err != nil {
		return nil, err
	}
	if len(edits) != 0 {
		opts.Prompt = append(slices.Clone(opts.Prompt), edits...)
	}
	opts.Sink = store
	opts.SessionID = created.SessionID
	opts.Policy = r.Policy
	// The mode the session publishes is the one its header names, so the
	// option goes after the caller's: how a session's records are kept is a
	// fact about the session, not a decision every call site repeats. A process
	// serves more than one mode, so the runtime's own mode is not the answer
	// either.
	sess, err := poo.New(opts, append(fns, poo.WithOpening(created.Mode), r.HooksAttachOption(), r.LSPAttachOption(), r.MCPAttachOption())...)
	if err != nil {
		if errors.Is(err, poo.ErrPromptRender) {
			return nil, PromptRenderError(err)
		}
		return nil, err
	}
	return sess, nil
}

// ResumeSession loads a session from the store and restores it.
//
// The restored session writes to the store it was loaded from, and the
// store holds the session's authority until it is closed. The load
// recovers the session: a torn tail is truncated, an unsettled run is
// marked interrupted, and the job results that were never delivered are
// queued again. A durable session's unsettled run is planned for a
// continuation instead, and the continuation is threaded into the
// restore, which holds it on the session: the session resumes it when
// it is asked, or the restore resumes it when the settings say so.
//
// The options are the ones the session is built with: the hooks and the
// observers a new session would carry.
func (r *Runtime) ResumeSession(ctx context.Context, store session.Store, id string, fns ...poo.Option) (*session.Resumed, error) {
	if store == nil {
		return nil, &Error{
			Code:    CodeUnsupported,
			Message: "the session has no store: the settings are in the ephemeral mode",
		}
	}
	opts := r.Options
	// The feed fault logs live beside the session's files, so the
	// session's directory is the store's own.
	if dir := session.StoreDir(store); dir != "" {
		opts.SessionDir = dir
	}
	// A restored session continues in the directory it was recorded
	// in: the core takes the recorded directory when the options name
	// none.
	opts.WorkingDir = ""
	opts.Policy = r.Policy
	opts.RestoreTransport = r.Transport
	fns = append(append([]poo.Option(nil), fns...), poo.WithAutoResume(r.Settings.DurableSettings().AutoResume))
	return session.Resume(ctx, store, id, opts, append(fns, r.HooksAttachOption(), r.LSPAttachOption(), r.MCPAttachOption(), poo.WithPromptLoader(r.SessionPrompt))...)
}

// PromptOverrides are the prompt changes a client asks for.
//
// The shape is the settings' system_prompt block: the same keys and the
// same meaning. A client that changes the prompt of a session names the
// changes it wants, and the binary applies them.
type PromptOverrides struct {
	// BaseFile is the path of a file holding the base prompt. The
	// binary reads it, so a client names a file the binary may read.
	BaseFile string
	// Replace is the text that takes over the whole prompt.
	Replace string
	// Append is the text appended to the prompt's base section.
	Append string
	// Sections are the sections the client sets, by name.
	Sections map[string]string
	// Remove are the sections the client drops, by name.
	Remove []string
}

// ApplyPromptOverrides returns the prompt changes the overrides ask for.
//
// The changes are the settings' own prompt changes: the replacement
// takes over the whole prompt, the file's text is the base section,
// the appended text is added to the base section, the sections are set
// and the removed ones are dropped.
//
// The file is read here, so the binary reads it and the caller never
// does.
func (r *Runtime) ApplyPromptOverrides(o PromptOverrides) ([]func(*prompt.Builder), error) {
	var edits []func(*prompt.Builder)
	if o.Replace != "" {
		text := o.Replace
		edits = append(edits, func(b *prompt.Builder) { b.Replace(text) })
	}
	if o.BaseFile != "" {
		data, err := os.ReadFile(o.BaseFile)
		if err != nil {
			return nil, &Error{
				Code:    CodeInvalid,
				Field:   "prompt_overrides.base_file",
				Message: "the file is not there",
				Err:     err,
			}
		}
		text := string(data)
		edits = append(edits, func(b *prompt.Builder) { b.Set(BaseSection, text) })
	}
	if o.Append != "" {
		text := o.Append
		edits = append(edits, func(b *prompt.Builder) { b.Append(BaseSection, text) })
	}
	names := make([]string, 0, len(o.Sections))
	for name := range o.Sections {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		name, text := name, o.Sections[name]
		edits = append(edits, func(b *prompt.Builder) { b.Set(name, text) })
	}
	for _, name := range o.Remove {
		name := name
		edits = append(edits, func(b *prompt.Builder) { b.Remove(name) })
	}
	return edits, nil
}

// ChatModel returns the model the session talks to.
//
// A chat role the catalog cannot resolve is a failure: a session
// without a chat model cannot run.
func (r *Runtime) ChatModel() (poo.ModelInfo, error) {
	if r.Catalog == nil {
		return poo.ModelInfo{}, &Error{Code: CodeInvalid, Message: "the build has no catalog"}
	}
	model, err := r.Catalog.Role(catalog.RoleChat)
	if err != nil {
		return poo.ModelInfo{}, fmt.Errorf("config: %w", err)
	}
	return launchChatReasoning(r.LaunchRoles, model), nil
}

// DeciderModel returns the model the session asks about permissions.
//
// A session without a decider model has no decider: the failure is
// only a failure when the caller asked for one.
func (r *Runtime) DeciderModel() (poo.ModelInfo, error) {
	if r.Catalog == nil {
		return poo.ModelInfo{}, &Error{Code: CodeInvalid, Message: "the build has no catalog"}
	}
	model, err := r.Catalog.Role(catalog.RoleDecider)
	if err != nil {
		return poo.ModelInfo{}, fmt.Errorf("config: %w", err)
	}
	return model, nil
}

// EmbedModel returns the model that turns text into vectors for the
// tools that score candidates.
//
// A session without an embed role has no embedder: the failure is only
// a failure when the caller asked for one.
func (r *Runtime) EmbedModel() (poo.ModelInfo, error) {
	if r.Catalog == nil {
		return poo.ModelInfo{}, &Error{Code: CodeInvalid, Message: "the build has no catalog"}
	}
	model, err := r.Catalog.Role(catalog.RoleEmbed)
	if err != nil {
		return poo.ModelInfo{}, fmt.Errorf("config: %w", err)
	}
	return model, nil
}

// Embedder returns the client the tools that embed share.
//
// The client is nil when the settings name no embed role or the role is
// unresolved, so a tool reads one answer and degrades to its no-embed
// behavior; a failed lookup is remembered, so a repeat call does not
// re-resolve.
func (r *Runtime) Embedder() embed.Client {
	r.embedOnce.Do(func() {
		r.embedModel, r.embedErr = r.EmbedModel()
		if r.embedErr != nil {
			return
		}
		r.embedClient = embed.New(r.embedModel, r.EndpointKey(r.embedModel))
	})
	return r.embedClient
}

// CompactionModel returns the model the session's compaction strategies
// reconstruct with.
//
// A session without a compaction role has none: the failure is only a
// failure when the caller asked for one.
func (r *Runtime) CompactionModel() (poo.ModelInfo, error) {
	if r.Catalog == nil {
		return poo.ModelInfo{}, &Error{Code: CodeInvalid, Message: "the build has no catalog"}
	}
	model, err := r.Catalog.Role(catalog.RoleCompaction)
	if err != nil {
		return poo.ModelInfo{}, fmt.Errorf("config: %w", err)
	}
	return model, nil
}

// Transport returns the transport for a model.
//
// The transport talks to the endpoint the model is served by, with the
// key EndpointKey resolves for it.
func (r *Runtime) Transport(model poo.ModelInfo) (poo.ChatTransport, error) {
	transport, err := r.wireTransport(model)
	if err != nil || model.Provider != auth.OllamaCloud.ID {
		return transport, err
	}
	return ollamacloud.Transport(transport, model.Endpoint, r.EndpointKey(model), r.httpClient), nil
}

// wireTransport is the transport that speaks a model's wire API.
func (r *Runtime) wireTransport(model poo.ModelInfo) (poo.ChatTransport, error) {
	// The Codex provider has a transport of its own, because its credential
	// and its endpoint belong together. Every other provider is carried by
	// the transport its model's wire API names. A provider added later is a
	// case here, not a name every call site recognises.
	switch model.Provider {
	case auth.ProviderCodex:
		return r.codexTransport(model)
	case claudeagent.Provider:
		return r.claudeAgentTransport(model)
	}
	// The header a session travels by is the endpoint's own declaration:
	// a gateway that requires one names it where the endpoint is declared,
	// whatever the endpoint is called. Every transport reads the one
	// lookup, so a change to how the header is resolved is made once.
	session := ""
	if endpoint, ok := r.Catalog.Endpoints()[model.Provider]; ok {
		session = endpoint.SessionHeader
	}
	switch model.API {
	case "", poo.APIChatCompletions:
		return openai.New(openai.Options{
			Endpoint:      model.Endpoint,
			Model:         model.ModelID,
			APIKey:        r.EndpointKey(model),
			SessionHeader: session,
			ToolsMode:     string(model.Tools.Mode),
			ModelInfo:     model,
			Sampling:      model.Sampling,
			HTTPClient:    r.httpClient,
			UserAgent:     r.Build.UserAgent(),
		}), nil
	case poo.APIAnthropicMessages:
		return anthropic.New(anthropic.Options{
			Endpoint:      model.Endpoint,
			Model:         model.ModelID,
			APIKey:        r.EndpointKey(model),
			SessionHeader: session,
			ModelInfo:     model,
			Sampling:      model.Sampling,
			HTTPClient:    r.httpClient,
			UserAgent:     r.Build.UserAgent(),
		}), nil
	case poo.APIResponses:
		return responses.New(responses.Options{
			Endpoint:      model.Endpoint,
			Model:         model.ModelID,
			APIKey:        r.EndpointKey(model),
			SessionHeader: session,
			ModelInfo:     model,
			Sampling:      model.Sampling,
			HTTPClient:    r.httpClient,
			UserAgent:     r.Build.UserAgent(),
		}), nil
	case poo.APICLIAgent:
		return nil, &Error{
			Code:  CodeUnsupported,
			Field: "models." + model.Name + ".endpoint",
			Message: fmt.Sprintf("the %s API is served by the %s provider: name the model's endpoint %s",
				poo.APICLIAgent, claudeagent.Provider, claudeagent.Provider),
		}
	default:
		return nil, &Error{
			Code:  CodeUnsupported,
			Field: "models." + model.Name + ".api",
			Message: fmt.Sprintf("no transport speaks the %s API for %s",
				model.API, servedBy(model)),
		}
	}
}

// servedBy names what serves a model, for a message a reader can act on: the
// provider when the catalog named one, else the endpoint itself.
func servedBy(model poo.ModelInfo) string {
	if model.Provider != "" {
		return model.Provider
	}
	return model.Endpoint
}

// httpClient is the client the transports use. It is nil unless the
// build named one.
var _ = http.DefaultClient

// Decider returns the decision model and the decider that asks it.
//
// A session without a decider model has no decider: the caller asks
// for one only when the settings name a decider role.
func (r *Runtime) Decider() (poo.ModelInfo, decide.Decider, error) {
	model, err := r.DeciderModel()
	if err != nil {
		return poo.ModelInfo{}, nil, err
	}
	decider, err := r.newDecider(model)
	if err != nil {
		return poo.ModelInfo{}, nil, err
	}
	return model, decider, nil
}

// DeciderFor returns the decision model and the decider that asks it.
//
// The model is the one the name picks, and the decider is the one that
// asks it. A session without a decider model has no decider: the
// caller asks for one only when the settings name a decider role.
func (r *Runtime) DeciderFor(name string) (poo.ModelInfo, decide.Decider, error) {
	if r.Catalog == nil {
		return poo.ModelInfo{}, nil, &Error{Code: CodeInvalid, Message: "the build has no catalog"}
	}
	model, err := r.Catalog.Resolve(name)
	if err != nil {
		return poo.ModelInfo{}, nil, fmt.Errorf("config: %w", err)
	}
	decider, err := r.newDecider(model)
	if err != nil {
		return poo.ModelInfo{}, nil, err
	}
	return model, decider, nil
}

// newDecider builds the decider for a model.
//
// The decider asks the model over the transport the model's operations
// name: the systemone endpoint for a model that serves that operation,
// and OpenAI's decisions endpoint for a model that serves that one. A
// model that serves both is asked over systemone, which is the
// transport every decider endpoint has answered. A model that serves
// neither cannot answer a question, and is refused by name.
func (r *Runtime) newDecider(model poo.ModelInfo) (decide.Decider, error) {
	// The Codex provider serves chat turns only, so a decider built for it would
	// ask an endpoint a question it does not answer. The settings failure names
	// the provider, which is what the operator can act on.
	if model.Provider == auth.ProviderCodex {
		return nil, &Error{
			Code:  CodeUnsupported,
			Field: "roles.decider",
			Message: fmt.Sprintf("the model %q is served by the %s provider, which does not answer decision questions",
				model.Name, auth.ProviderCodex),
		}
	}
	timeout := time.Duration(0)
	if r.Settings.Decider.TimeoutMS != nil {
		timeout = time.Duration(*r.Settings.Decider.TimeoutMS) * time.Millisecond
	}
	if !model.HasOp(poo.OpSystemOne) {
		if model.HasOp(poo.OpDecisions) {
			decider, err := openai.NewDecisionsDeciderFor(model, openai.DecisionsConfig{
				APIKey:     r.EndpointKey(model),
				Timeout:    timeout,
				HTTPClient: r.httpClient,
				UserAgent:  r.Build.UserAgent(),
			})
			if err != nil {
				return nil, fmt.Errorf("config: %w", err)
			}
			return decider, nil
		}
		return nil, &Error{
			Code:  CodeUnsupported,
			Field: "roles.decider",
			Message: fmt.Sprintf("the model %q serves neither the %q nor the %q operation",
				model.Name, poo.OpSystemOne, poo.OpDecisions),
		}
	}
	// The endpoint declares how a decision call's instructions ride: a
	// request-level field, or folded into the questions.
	perQuestion := false
	if endpoint, ok := r.Catalog.Endpoints()[model.Provider]; ok {
		perQuestion = endpoint.InstructionsPerQuestion
	}
	decider, err := openai.NewSystemOneDeciderFor(model, openai.SystemOneConfig{
		APIKey:                  r.EndpointKey(model),
		Timeout:                 timeout,
		HTTPClient:              r.httpClient,
		UserAgent:               r.Build.UserAgent(),
		InstructionsPerQuestion: perQuestion,
	})
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return decider, nil
}

// EndpointKey returns the key the endpoint that serves a model names.
//
// The endpoint is the model's provider, as the catalog resolved it: a model the
// settings never named is served by the endpoint the models file declared for
// it, and its key is that endpoint's. The resolution is the settings'
// endpointKey, so one rule answers for a model whichever layer declared it.
func (r *Runtime) EndpointKey(model poo.ModelInfo) string {
	endpoint, ok := r.Catalog.Endpoints()[model.Provider]
	if !ok {
		return ""
	}
	return r.Settings.EndpointKey(model.Provider, endpoint.Credential)
}

// expandHome expands the leading ~ of a path.
func expandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

// SessionDirectory returns the directory the session files live in.
//
// The settings' directory, with the command line's override, and the
// leading ~ expanded.
func SessionDirectory(settings *Settings, overrides Overrides) (string, error) {
	dir := DefaultSessionDir
	if settings.Session.Dir != nil {
		dir = *settings.Session.Dir
	}
	if overrides.SessionDir != "" {
		dir = overrides.SessionDir
	}
	return expandHome(dir)
}

// SessionMode returns the mode a session runs in: whether it writes a
// session file or nothing at all.
//
// The settings' mode, with the command line's override.
func SessionMode(settings *Settings, overrides Overrides) string {
	mode := DefaultSessionMode
	if settings.Session.Mode != nil {
		mode = *settings.Session.Mode
	}
	if overrides.SessionMode != "" {
		mode = overrides.SessionMode
	}
	return mode
}

// RetentionPolicy returns the prune policy the settings name.
//
// Retention is opt-in: a policy with neither an age nor a count deletes
// nothing, and the prune fails with the store's no-policy failure.
func (s *Settings) RetentionPolicy() session.Policy {
	policy := session.Policy{}
	if s.Session.Retention.MaxAgeDays != nil {
		policy.MaxAge = time.Duration(*s.Session.Retention.MaxAgeDays) * 24 * time.Hour
	}
	if s.Session.Retention.MaxSessions != nil {
		policy.Keep = *s.Session.Retention.MaxSessions
	}
	return policy
}
