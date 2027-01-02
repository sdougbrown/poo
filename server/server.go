// Package server builds the factory a serve command serves the wire
// protocol with.
//
// A binary composes its tool set and its profiles, hands them to New
// with the settings, and serves the result: the factory maps the wire's
// requests onto config's build, opens the stores and turns the
// parameters into sessions. The package is the settings-to-session path
// in one place, so a custom binary does not copy it.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/ext/skill"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Options are what a server is built from.
//
// The binary says what it has: the tools it links, the executors it
// links and the profiles it offers. The settings say what the operator
// wants, and New puts the two together.
type Options struct {
	// DiscoverPerWorkingDir enables opt-in per-opening project resolution for
	// multi-repo shared server hosts and embedders (single-project `poo serve`
	// leaves it false).
	//
	// Enabling it trusts each opened working directory: the server loads that
	// directory's .poo/settings.* and .agents/skills, builds its CLI registry,
	// and probes any command-backed endpoint CLIs it declares at session open.
	// Handshake Profiles, DefaultProfile, and Capabilities continue to reflect
	// the base runtime; project-defined profiles are accepted by name on
	// Create, Load, and Fork.
	DiscoverPerWorkingDir bool
	// ExplicitSettingsPath replaces per-project settings discovery and its
	// merge with the single file it names.
	ExplicitSettingsPath string
	// RootIndexPath persists non-default session roots across restarts.
	// An empty path keeps them in memory for this server only.
	RootIndexPath string
	// Settings are the loaded settings.
	Settings *config.Settings
	// Overrides are the settings the command line changed.
	Overrides config.Overrides
	// WorkingDir is the directory the tools work in.
	WorkingDir string
	// DefaultProfile is the profile a session runs under when neither
	// the command line nor the settings name one.
	DefaultProfile string
	// UserPromptFile is the file the binary reads the user's
	// instructions from when the settings name none.
	UserPromptFile string
	// Tools are the tool constructors the binary links, by name.
	Tools map[string]config.ToolFactory
	// MCPLauncher starts the MCP servers a session's profile selected.
	// It is the binary's link to the client, and every runtime the
	// server builds carries it.
	MCPLauncher config.MCPLauncher
	// LSPLauncher builds the language-server locator a session's
	// profile selected. It is the binary's link to the lsp package,
	// and every runtime the server builds carries it.
	LSPLauncher config.LSPLauncher
	// Executors are the executors the binary links.
	Executors *exec.Registry
	// Profiles are the profiles the binary links.
	Profiles []profile.Profile
	// Build names the binary that serves.
	Build core.BuildInfo
	// ObserveSocket is config.BuildOptions.ObserveSocket.
	ObserveSocket func() (string, error)
	// SessionTools changes every runtime the server builds, before a
	// session is created from it.
	//
	// A binary whose settings opt into a tool the profile does not name
	// (a typed result, say) adds it here, so the tool joins the profile
	// and the client is told about it like every other tool.
	SessionTools func(*config.Runtime) error
	// PromptFS is the prompt directory the binary embeds.
	//
	// The files replace the sections they name after the binary's
	// embedded defaults and before the settings. A nil FS keeps the
	// embedded defaults alone.
	PromptFS fs.FS
}

// BuildOptions returns the options shared by runtime builds, with or without
// a wire connection.
func (opts Options) BuildOptions() config.BuildOptions {
	return config.BuildOptions{
		Settings:       opts.Settings,
		Overrides:      opts.Overrides,
		WorkingDir:     opts.WorkingDir,
		DefaultProfile: opts.DefaultProfile,
		UserPromptFile: opts.UserPromptFile,
		Tools:          opts.Tools,
		LSPLauncher:    opts.LSPLauncher,
		MCPLauncher:    opts.MCPLauncher,
		Profiles:       opts.Profiles,
		Executors:      opts.Executors,
		Build:          opts.Build,
		PromptFS:       opts.PromptFS,
		ObserveSocket:  opts.ObserveSocket,
	}
}

// New builds the server: the runtime the handshake reports, and the
// options every session's runtime is built from.
func New(opts Options) (*Server, error) {
	build := opts.BuildOptions()
	if opts.DiscoverPerWorkingDir {
		build.HTTPClient = &http.Client{}
	}
	build.Overrides = config.EnvOverrides(build.Overrides)
	// The server has a wire, so the chain asks the client. The
	// decide asker is there only when the settings name a decider
	// model.
	build.Askers = []string{"wire"}
	build.Wire = unattachedClient{}
	build.DeferCommandDiscovery = true
	runtime, err := config.Build(build)
	if err != nil {
		return nil, err
	}
	effective := config.WithOverrides(opts.Settings, build.Overrides)
	s := &Server{
		runtime:   runtime,
		build:     build,
		settings:  opts.Settings,
		effective: effective,
		workDir:   opts.WorkingDir,
		runtimes:  map[runtimeKey]*config.Runtime{},
		decorate:  opts.SessionTools,
	}
	qualified, err := qualifiedModelNames(effective, runtime.Models)
	if err != nil {
		return nil, err
	}
	s.qualified = qualified
	if opts.DiscoverPerWorkingDir {
		s.roots, err = openRootIndex(opts.RootIndexPath, slog.Default())
		if err != nil {
			return nil, err
		}
		s.explicitSettings = opts.ExplicitSettingsPath
		s.openings = make(map[string]openingState)
	}
	if err := s.decorateRuntime(runtime); err != nil {
		return nil, err
	}
	return s, nil
}

// qualifiedModelNames indexes the endpoint-qualified names the settings'
// models answer to.
//
// A settings model keeps its bare key, and the models file's naming is
// `endpoint/model`: one spelling should reach a model however the
// settings declared it. The index maps each model's
// `endpoint/model_id` to its key. A form two models answer to, or one a
// catalog name already holds, is refused here — the ambiguity is the
// operator's to fix, never the router's to guess at.
//
// The index reads the effective settings — the post-override view the
// settings/get reports. The overrides never touch models today; if one
// ever renames a model, this index and the catalog must move together.
func qualifiedModelNames(settings *config.Settings, catalogModels map[string]core.ModelInfo) (map[string]string, error) {
	qualified := map[string]string{}
	keys := make([]string, 0, len(settings.Models))
	for key := range settings.Models {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		model := settings.Models[key]
		if model.Endpoint == "" || model.ModelID == "" {
			continue
		}
		candidate := model.Endpoint + "/" + model.ModelID
		if candidate == key {
			continue
		}
		if _, held := catalogModels[candidate]; held {
			return nil, fmt.Errorf("config: the model name %q is ambiguous: the settings key %q and the catalog both answer to it", candidate, key)
		}
		if owner, seen := qualified[candidate]; seen {
			return nil, fmt.Errorf("config: the model name %q is ambiguous: %q and %q both answer to it", candidate, owner, key)
		}
		qualified[candidate] = key
	}
	return qualified, nil
}

// Warning is the warning the build printed. It is empty when there is
// nothing to warn about.
func (s *Server) Warning() string { return s.runtime.Warning }

// decorateRuntime applies the binary's session tools to a runtime.
func (s *Server) decorateRuntime(runtime *config.Runtime) error {
	if s.decorate == nil {
		return nil
	}
	s.decorateMu.Lock()
	defer s.decorateMu.Unlock()
	return s.decorate(runtime)
}

// Server is the wire factory: it builds the sessions a serve command
// serves.
//
// The settings arrive with the config package, and the runtime is what
// they build: the profiles, the models, the policy and the options. The
// server turns a session's parameters into a session, and it is the only
// place the wire's parameters meet the settings.
type Server struct {
	roots            *rootIndex
	explicitSettings string
	openings         map[string]openingState // guarded by mu
	// runtime is what the settings built. It is the runtime the
	// handshake reports and the runtime a session runs under when it
	// names no profile and no model.
	runtime *config.Runtime
	// build is what the settings are built with. A runtime for another
	// profile or another model is built from it.
	build config.BuildOptions
	// settings are the settings the build was made from.
	settings *config.Settings
	// effective are the settings a command line leaves after its
	// overrides: the document settings/get reports.
	effective *config.Settings
	// workDir is the directory the tools work in.
	workDir string
	// mu guards the runtimes below.
	mu sync.Mutex
	// modelsMu guards the default runtime's model map and the qualified
	// names built from it. A reprobe replaces what the catalog holds, and
	// the names a session may switch to are rebuilt from it while another
	// request may be reading them.
	modelsMu sync.RWMutex
	// runtimes are the runtimes the sessions run under, by profile and
	// model.
	runtimes map[runtimeKey]*config.Runtime
	// decorateMu serializes SessionTools callbacks across runtimeFor and
	// projectRuntime.
	decorateMu sync.Mutex
	// decorate changes a runtime the server built, before a session is
	// created from it.
	decorate func(*config.Runtime) error
	// qualified maps the endpoint-qualified names the settings'
	// models answer to — `endpoint/model_id` — to the settings keys
	// the catalog holds. The models file's spelling reaches a settings
	// model through it.
	qualified map[string]string
	// Serialize discovery and explicit refreshes without blocking catalog readers.
	refreshMu      sync.Mutex
	startupDone    atomic.Bool
	startupChanged bool
}

// servesModel reports whether a model name is one a session can name.
//
// The catalog answers, not the settings: a model the models file declares is a model a
// session runs, and the settings' own map does not hold it. The default runtime is where
// the server keeps the catalog, and the catalog is the same whichever profile a session
// is built from.
func (f *Server) servesModel(name string) bool {
	_, ok := f.modelFor(name)
	return ok
}

// modelFor returns the model a requested name refers to: the model the
// settings name by key, or the settings model an endpoint-qualified
// name points at.
//
// The models file names its models `endpoint/model`, so that spelling
// has always reached the models a file declares. A settings model keeps
// its bare key, and the qualified form resolves to it as an alias: the
// one the endpoint and the model id name. A form two models answer to
// never reaches here — New refuses the ambiguity.
func lookupModel(models map[string]core.ModelInfo, qualified map[string]string, name string) (core.ModelInfo, bool) {
	if model, ok := models[name]; ok {
		return model, true
	}
	if key, ok := qualified[name]; ok {
		// The catalog holds the key only when the model is reachable:
		// a settings model whose endpoint is not configured is skipped
		// with a warning, and an alias for it is unknown the way the
		// bare key is.
		model, ok := models[key]
		return model, ok
	}
	return core.ModelInfo{}, false
}

func (f *Server) modelFor(name string) (core.ModelInfo, bool) {
	f.modelsMu.RLock()
	model, ok := lookupModel(f.runtime.Models, f.qualified, name)
	f.modelsMu.RUnlock()
	if ok {
		return model, true
	}
	// The catalog is the wider answer: a probe reports models the settings never
	// named, and one of those is a model a session may switch to before the next
	// build. The map above is what the build put there; this is what the endpoints
	// last said.
	if model, err := f.runtime.Catalog.Resolve(name); err == nil {
		return model, true
	}
	return core.ModelInfo{}, false
}

// adoptCatalog rebuilds the names the session may switch to from what the catalog
// holds now, after a reprobe.
//
// The model map and the qualified names are built once, from the settings and the
// layers the build read. A reprobe reports models no layer declared, and a switch
// resolves through these names, so a refreshed list that could not be switched to
// would be a list of models the operator can see and not run.
func (f *Server) adoptCatalog(runtime *config.Runtime) error {
	f.modelsMu.Lock()
	defer f.modelsMu.Unlock()
	runtime.ReloadModels()
	qualified, err := qualifiedModelNames(f.effective, runtime.Models)
	if err != nil {
		return err
	}
	f.qualified = qualified
	return nil
}

type runtimeKey struct{ profile, model string }

type openingState struct {
	runtime   *config.Runtime
	qualified map[string]string
}

func (f *Server) openingFor(id string) openingState {
	if f.roots != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if o, ok := f.openings[id]; ok && o.runtime != nil {
			return o
		}
	}
	return openingState{runtime: f.runtime}
}

func (f *Server) openingRuntime(id string) *config.Runtime {
	return f.openingFor(id).runtime
}

// DiscoversPerWorkingDir reports whether a session can supply its own registry.
func (f *Server) DiscoversPerWorkingDir() bool { return f.roots != nil }

// RegistryFor returns the opening's CLI registry, or the base registry.
func (f *Server) RegistryFor(id string) *cli.Catalog { return f.openingRuntime(id).Registry }

// ProbeEnvFor returns the opening's executor and child environment.
func (f *Server) ProbeEnvFor(id string) hook.ProbeEnv { return f.openingRuntime(id).ProbeEnv() }

func (f *Server) bind(sess *core.Session, info *wire.Info, o openingState, recordRoot bool) (*core.Session, *wire.Info, error) {
	if f.roots == nil {
		return sess, info, nil
	}
	if recordRoot && info.SessionDir != "" && info.SessionDir != f.runtime.SessionDir {
		if err := f.roots.record(info.SessionDir); err != nil {
			_ = sess.Close()
			_ = info.Release()
			return nil, nil, err
		}
	}
	id := sess.ID()
	f.mu.Lock()
	if _, exists := f.openings[id]; exists {
		f.mu.Unlock()
		_ = sess.Close()
		_ = info.Release()
		return nil, nil, session.ErrSessionLocked
	}
	f.openings[id] = o
	f.mu.Unlock()
	release := info.Release
	info.Release = func() error {
		f.mu.Lock()
		if f.openings[id].runtime == o.runtime {
			delete(f.openings, id)
		}
		f.mu.Unlock()
		return release()
	}
	return sess, info, nil
}

func (f *Server) openingModel(o openingState, name string) (core.ModelInfo, bool) {
	if f.roots == nil || o.runtime == f.runtime {
		return f.modelFor(name)
	}
	if model, ok := lookupModel(o.runtime.Models, o.qualified, name); ok {
		return model, true
	}
	model, err := o.runtime.Catalog.Resolve(name)
	return model, err == nil
}

// projectRuntime resolves and builds a fresh runtime for one opening's working
// directory. Unlike runtimeFor, it intentionally avoids memoizing per directory
// so edits to a repository's settings, skills, CLI registry, or models file
// take effect on the next session open without restarting the shared server;
// base HTTP transport and identical base catalogs are still reused via
// opts.BaseRuntime.
func (f *Server) projectRuntime(dir, profileName, model, requestedMode string, restoring bool) (openingState, error) {
	opts := f.build
	opts.WorkingDir = dir
	opts.BaseRuntime = f.runtime
	opts.ProjectSkills = true
	var err error
	_, opts.Settings, err = config.DiscoverAndLoad(f.explicitSettings, dir, false)
	if err != nil {
		return openingState{}, err
	}
	if f.runtime.SessionMode == string(session.ModeDurable) &&
		config.StoreBackendDirless(f.runtime.Settings.DurableSettings().Store) &&
		config.SessionMode(opts.Settings, opts.Overrides) == string(session.ModeLogged) {
		if requestedMode == string(session.ModeEphemeral) {
			opts.Overrides.SessionMode = string(session.ModeEphemeral)
		} else {
			return openingState{}, f.refuseDirlessSessionMode(string(session.ModeLogged))
		}
	}
	if opts.Overrides.SessionDir == "" && opts.Settings.Session.Dir != nil {
		root, err := config.SessionDirectory(opts.Settings, opts.Overrides)
		if err != nil {
			return openingState{}, err
		}
		if !filepath.IsAbs(root) {
			opts.Overrides.SessionDir = filepath.Join(dir, root)
		}
	}
	aliases, err := qualifiedModelNames(opts.Settings, nil)
	if err != nil {
		return openingState{}, err
	}
	if key, ok := aliases[model]; ok {
		model = key
	}
	if profileName != "" {
		knownProfile := false
		for _, p := range opts.Profiles {
			if p.Name == profileName {
				knownProfile = true
				break
			}
		}
		if !knownProfile && opts.Settings.Profiles != nil {
			_, knownProfile = opts.Settings.Profiles[profileName]
		}
		if !knownProfile {
			return openingState{}, core.ErrUnknownProfile
		}
		opts.Overrides.Profile = profileName
	}
	var r *config.Runtime
	if model != "" {
		tryOpts := opts
		tryOpts.Overrides.Model = model
		tryOpts.Overrides.ModelSource = "wire"
		r, err = config.Build(tryOpts)
		if err != nil {
			var unresolved *catalog.UnresolvedError
			var opErr *catalog.OpError
			if errors.As(err, &unresolved) || errors.As(err, &opErr) {
				if restoring {
					r, err = config.Build(opts)
				} else {
					return openingState{}, core.ErrUnknownModel
				}
			}
		}
	} else {
		r, err = config.Build(opts)
	}
	if err != nil {
		return openingState{}, err
	}
	qualified, err := qualifiedModelNames(r.Settings, r.Models)
	if err != nil {
		return openingState{}, err
	}
	if err := f.decorateRuntime(r); err != nil {
		return openingState{}, err
	}
	return openingState{runtime: r, qualified: qualified}, nil
}

// refuseDirlessSessionMode refuses a session mode the server's durable
// directory-less store cannot hold. Such a store serves only durable
// sessions, so a logged session would be unreachable after creation or
// reopening.
func (f *Server) refuseDirlessSessionMode(mode string) error {
	if f.runtime.SessionMode != string(session.ModeDurable) {
		return nil
	}
	store := f.runtime.Settings.DurableSettings().Store
	if !config.StoreBackendDirless(store) {
		return nil
	}
	return &config.Error{
		Code:    config.CodeUnsupported,
		Field:   "session.mode",
		Message: fmt.Sprintf("this server's store %q keeps no directory: it serves no %q session", store, mode),
	}
}

// refuseUndiscoverableDirlessProject refuses a durable session on a shared
// server whose configured durable store keeps no directory while the server
// serves another mode. Lookup and listing search the configured store in the
// server's own mode, so a session cannot be discovered or reached there.
func (f *Server) refuseUndiscoverableDirlessProject(runtime *config.Runtime, mode string) error {
	if f.roots == nil || mode != string(session.ModeDurable) || f.runtime.SessionMode == string(session.ModeDurable) {
		return nil
	}
	store := runtime.Settings.DurableSettings().Store
	if !config.StoreBackendDirless(store) {
		return nil
	}
	return &config.Error{
		Code:    config.CodeUnsupported,
		Field:   "session.mode",
		Message: fmt.Sprintf("this server is in the %q mode: it cannot discover a session in its %q store", f.runtime.SessionMode, store),
	}
}

func (f *Server) checkDurableStore(runtime *config.Runtime, mode string) error {
	if f.roots == nil || mode != string(session.ModeDurable) {
		return nil
	}
	got, want := runtime.Settings.DurableSettings(), f.runtime.Settings.DurableSettings()
	if got.Store != want.Store {
		return &config.Error{
			Code:    config.CodeUnsupported,
			Field:   "session.durable.store",
			Message: fmt.Sprintf("project store %q differs from server store %q", got.Store, want.Store),
		}
	}
	if !config.StoreBackendDirless(got.Store) {
		return nil
	}
	if got.RemoteURL != want.RemoteURL {
		return &config.Error{
			Code:    config.CodeUnsupported,
			Field:   "session.durable.remote.url",
			Message: "project remote store URL differs from the server remote store URL",
		}
	}
	if got.RemoteCredentialEnv != want.RemoteCredentialEnv {
		return &config.Error{
			Code:    config.CodeUnsupported,
			Field:   "session.durable.remote.credential_env",
			Message: fmt.Sprintf("project credential environment variable %q differs from server %q", got.RemoteCredentialEnv, want.RemoteCredentialEnv),
		}
	}
	return nil
}

// runtimeFor returns the runtime a session runs under.
//
// A session names the profile it is built from and the model it talks
// to, and the two decide the tools it offers and the policy it runs
// with. The runtimes are built once and kept: a second session with
// the same profile and model gets the same runtime.
func (f *Server) runtimeFor(profileName, model string) (*config.Runtime, error) {
	if model == "" && (profileName == "" || profileName == f.DefaultProfile()) {
		return f.runtime, nil
	}
	if profileName != "" && !f.runtime.HasProfile(profileName) {
		return nil, core.ErrUnknownProfile
	}
	if model != "" {
		resolved, ok := f.modelFor(model)
		if !ok {
			return nil, core.ErrUnknownModel
		}
		model = resolved.Name
	}
	key := runtimeKey{profile: profileName, model: model}
	f.mu.Lock()
	defer f.mu.Unlock()
	if runtime, ok := f.runtimes[key]; ok {
		return runtime, nil
	}
	settings := *f.settings
	// The build is the one New made, carried whole: the launcher the
	// binary linked reaches this per-profile build the same way, so a
	// session under any profile starts what that profile selects. The
	// wire's model sits above the launch defaults, so it is an override
	// rather than a change to the settings' roles.
	opts := f.build
	opts.Settings = &settings
	if profileName != "" {
		opts.Overrides.Profile = profileName
	}
	if model != "" {
		opts.Overrides.Model = model
		opts.Overrides.ModelSource = "wire"
	}
	runtime, err := config.Build(opts)
	if err != nil {
		return nil, err
	}
	if err := f.decorateRuntime(runtime); err != nil {
		return nil, err
	}
	f.runtimes[key] = runtime
	return runtime, nil
}

// Profiles returns the profiles the binary offers.
func (f *Server) Profiles() []protocol.ProfileInfo {
	runtime, err := f.runtimeFor("", "")
	if err != nil {
		return []protocol.ProfileInfo{}
	}
	out := make([]protocol.ProfileInfo, 0, len(runtime.Profiles))
	for _, p := range runtime.Profiles {
		info := protocol.ProfileInfo{Name: p.Name, Unmatched: p.Unmatched}
		// A profile with no tools writes none: the handshake's profile
		// list says null for a profile that offers nothing, and the
		// session's own tool list says [] for a session with none.
		if len(p.Tools) > 0 {
			info.Tools = toolInfos(p.Tools)
		}
		out = append(out, info)
	}
	return out
}

// DefaultProfile returns the profile a session runs under when its
// params name none.
//
// It is the profile the default runtime was resolved to, which is the
// runtime session/create falls back to.
func (f *Server) DefaultProfile() string { return f.runtime.Profile.Name }

// ObservationEnabled reports whether any available profile permits observation.
func (f *Server) ObservationEnabled() bool {
	for _, p := range f.runtime.Profiles {
		if f.runtime.Observable(p.Name) {
			return true
		}
	}
	return false
}

// Capabilities returns what this binary can do.
func (f *Server) Capabilities() protocol.Capabilities {
	runtime, err := f.runtimeFor("", "")
	if err != nil {
		return protocol.Capabilities{}
	}
	modes := []string{"ephemeral"}
	switch runtime.SessionMode {
	case string(session.ModeLogged):
		modes = []string{"ephemeral", "logged"}
	case string(session.ModeDurable):
		// The durable mode is offered only when the settings' store
		// name has a registered backend: a binary that links no
		// backend for the name cannot open the sessions it would
		// announce.
		if config.StoreBackendRegistered(runtime.Settings.DurableSettings().Store) {
			modes = []string{"ephemeral", "durable"}
		}
	}
	decider := false
	if _, err := runtime.DeciderModel(); err == nil {
		decider = true
	}
	return protocol.Capabilities{
		Decider:     decider,
		Compaction:  runtime.Options.Compactor != nil,
		Persistence: modes,
		Jobs:        f.jobs(),
		Feeds:       f.feeds(),
		// The history is this core's projection, so every item it
		// answers with carries its record's origin.
		HistoryOrigin: true,
		// The wire layer serves session/live_state snapshots and
		// invalidation hints for negotiated clients.
		LiveState: true,
	}
}

// ProbeEnv is where a command the binary runs on a session's behalf runs
// under the settings' own runtime: its executor, and the environment a tool's
// child gets. A view host reads a session's repository there.
func (f *Server) ProbeEnv() hook.ProbeEnv { return f.runtime.ProbeEnv() }

// Registry is the CLI registry the settings built, nil when they name none.
// A view host runs a plugin slash command's registered command through it.
func (f *Server) Registry() *cli.Catalog { return f.runtime.Registry }

// feeds reports whether the binary runs the feeds its settings name.
//
// A feed is a command, so a binary that links no executor runs none.
// Nothing else about a feed is the binary's to leave out: config builds
// the feeds a settings file names, so the executor is the whole of what
// makes them reachable.
func (f *Server) feeds() bool { return f.build.Executors != nil }

// jobs reports whether a tool the binary offers may run in the
// background.
//
// The capability is about the binary, not about the profile the
// settings name: a session may be created under any profile the
// handshake offers.
func (f *Server) jobs() bool {
	for _, profile := range f.Profiles() {
		for _, tool := range profile.Tools {
			if tool.Background != string(core.BackgroundNever) {
				return true
			}
		}
	}
	return false
}

// Roles returns the models this binary talks to.
func (f *Server) Roles() protocol.ModelRoles {
	runtime, err := f.runtimeFor("", "")
	if err != nil {
		return protocol.ModelRoles{}
	}
	return rolesOf(nil, runtime)
}

// rolesOf returns the models a session talks to.
//
// The session's own chat and decision models come first. A session that
// has no decision model reports the runtime's, which is the role the
// settings name.
func rolesOf(sess *core.Session, runtime *config.Runtime) protocol.ModelRoles {
	roles := protocol.ModelRoles{}
	if sess != nil {
		if name := sess.ChatModel().RoleName(); name != "" {
			roles.Chat = name
		}
		if model, ok := sess.DeciderModel(); ok {
			roles.Decider = model.RoleName()
		}
		if model, ok := sess.CompactionModel(); ok {
			roles.Compaction = model.RoleName()
		}
	} else if model, err := runtime.ChatModel(); err == nil {
		roles.Chat = model.RoleName()
	}
	if roles.Decider == "" {
		if model, err := runtime.DeciderModel(); err == nil {
			roles.Decider = model.RoleName()
		}
	}
	if roles.Compaction == "" {
		if model, err := runtime.CompactionModel(); err == nil {
			roles.Compaction = model.RoleName()
		}
	}
	return roles
}

// Create builds a session.
func (f *Server) Create(ctx context.Context, params protocol.CreateParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	// The name is checked before anything is opened: a name the log cannot
	// hold leaves no session behind.
	name, err := core.ValidateSessionName(params.Name)
	if err != nil {
		return nil, nil, err
	}
	model := ""
	deciderName := ""
	if params.Models != nil {
		model = params.Models.Chat
		deciderName = params.Models.Decider
	}
	workDir := params.WorkingDir
	if workDir == "" {
		workDir = f.workDir
	}
	var opening openingState
	if f.roots != nil {
		workDir, err = filepath.Abs(workDir)
		if err == nil {
			opening, err = f.projectRuntime(workDir, params.Profile, model, params.Mode, false)
		}
	} else {
		var r *config.Runtime
		r, err = f.runtimeFor(params.Profile, model)
		opening = openingState{runtime: r}
	}
	if err != nil {
		return nil, nil, err
	}
	runtime := opening.runtime
	// The decision model must be one the settings name, and it is built
	// before the session is so a bad name leaves nothing behind. The
	// header says which model decides: the one the runtime holds, and
	// the one the request names, which the runtime does not know.
	var requestDecider *core.ModelInfo
	var deciderModel core.ModelInfo
	var decider decide.Decider
	if deciderName != "" {
		resolved, ok := f.openingModel(opening, deciderName)
		if !ok {
			return nil, nil, core.ErrUnknownModel
		}
		deciderModel, decider, err = runtime.DeciderFor(resolved.Name)
		if err != nil {
			return nil, nil, err
		}
		requestDecider = &deciderModel
	}
	mode := params.Mode
	if mode == "" {
		mode = runtime.SessionMode
	}
	if err := f.checkDurableStore(runtime, mode); err != nil {
		return nil, nil, err
	}
	if err := f.refuseUndiscoverableDirlessProject(runtime, mode); err != nil {
		return nil, nil, err
	}
	if mode == string(session.ModeLogged) {
		if err := f.refuseDirlessSessionMode(mode); err != nil {
			return nil, nil, err
		}
	}
	// The modes this process can serve are the ones the handshake
	// announced. In multi-repo mode each project runtime owns its own
	// persistence mode alongside ephemeral, matching Load.
	modeAllowed := contains(f.Capabilities().Persistence, mode)
	if f.roots != nil {
		modeAllowed = mode == string(session.ModeEphemeral) || mode == runtime.SessionMode
	}
	if !modeAllowed {
		return nil, nil, &config.Error{
			Code:    config.CodeUnsupported,
			Field:   "session.mode",
			Message: fmt.Sprintf("this process does not serve the %q mode", mode),
		}
	}
	// Factory configuration (prompt overrides and decider) runs before
	// session construction finishes so no producer starts and no baseline
	// publishes before configuration succeeds.
	createOpts := []core.Option{
		core.WithObserver(env.Observer), runtime.ViewFeedsOption(env.LiveState),
		core.WithPolicy(runtime.Policy.WithWireClient(env.Client)),
	}
	if params.PromptOverrides != nil {
		edits, err := runtime.ApplyPromptOverrides(promptOverrides(params.PromptOverrides))
		if err != nil {
			return nil, nil, err
		}
		for _, edit := range edits {
			createOpts = append(createOpts, core.WithPrompt(edit))
		}
	}
	if deciderName != "" {
		createOpts = append(createOpts, core.WithDecider(deciderModel, decider))
	}
	store, err := runtime.OpenStore(mode, params.SessionDir)
	if err != nil {
		return nil, nil, err
	}
	// The recorder keeps the records the session writes, so the server
	// can project them into the session's history.
	recorder := &session.Recording{Store: store}

	// The header is the runtime's, and the request's decider is the one
	// fact the runtime does not hold: the session runs with it, so the
	// header names it.
	created := runtime.CreatedRecord(mode, workDir, session.NewID())
	if requestDecider != nil {
		logged := session.LoggedModel(*requestDecider)
		created.Roles.Decider = &logged
	}
	sess, err := runtime.CreateSession(ctx, recorder, created, createOpts...)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	// The name is the request's, recorded as the session's first
	// session.named record: the header is not where a name lives, so a
	// rename and a create write the same record. A store that refuses the
	// record fails the create rather than answer with a session that has
	// no name the client asked for.
	if name != "" {
		if err := sess.SetName(ctx, name); err != nil {
			_ = sess.Close()
			_ = store.Close()
			return nil, nil, err
		}
	}
	info := &wire.Info{
		Observable: runtime.Observable(runtime.Profile.Name),
		Mode:       mode,
		Name:       sess.Name(),
		Tools:      toolInfos(runtime.Profile.Tools),
		Skills:     skillInfos(runtime.Skills),
		Models:     rolesOf(sess, runtime),
		// The records are the session's, and the store is what holds
		// the session's lock.
		Records:    recorder.Records,
		Timestamps: recorder.Timestamps,
		Release:    store.Close,
	}
	// The client reads the warning with the session it built: a client
	// that cannot answer is told why every ask falls back.
	if warning := perm.WireClientWarning(runtime.Policy, runtime.Askers, env.Client); warning != "" {
		info.Warnings = append(info.Warnings, warning)
	}
	// The session's own start may carry warnings of its own: the family
	// guidance a profile opted into rides the variant the session
	// renders in, and the session knows whether it does.
	info.Warnings = append(info.Warnings, sess.StartWarnings()...)
	if mode == string(session.ModeLogged) || mode == string(session.ModeDurable) {
		info.SessionDir = session.StoreDir(store)
	}
	return f.bind(sess, info, opening, true)
}

// Load opens a recorded session.
func (f *Server) Load(ctx context.Context, params protocol.LoadParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	if err := f.refuseEphemeral(); err != nil {
		return nil, nil, err
	}
	if err := session.ValidateID(params.SessionID); err != nil {
		return nil, nil, err
	}
	store, meta, dir, err := f.sessionStore(ctx, params.SessionID, params.SessionDir)
	if err != nil {
		return nil, nil, err
	}
	opening, err := f.runtimeForLoad(meta)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	runtime := opening.runtime
	if err := f.checkDurableStore(runtime, string(meta.Mode)); err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	// The header's mode is the session's own. The open by that mode is the
	// refusal's one owner, so a process that does not serve the session's
	// mode answers CodeUnsupported. Shared servers reopen even for the same
	// mode so the project controls lease and recovery settings.
	if f.roots != nil || string(meta.Mode) != f.runtime.SessionMode {
		_ = store.Close()
		// The store is the session's own mode: a durable session's records
		// go to the store the settings open, and its unsettled run is
		// planned for a continuation by the store's recovery.
		store, err = runtime.OpenStore(string(meta.Mode), dir)
		if err != nil {
			return nil, nil, err
		}
	}
	// The header records the decider the session ran with, which may
	// override the settings' default. Resolve it before construction so
	// no producer or auto-resume starts if this build cannot build it.
	resumeOpts := []core.Option{
		core.WithObserver(env.Observer), runtime.ViewFeedsOption(env.LiveState),
		core.WithPolicy(runtime.Policy.WithWireClient(env.Client)),
	}
	if role := meta.Roles.Decider; role != nil && role.Name != "" {
		if runtime.Options.Decider == nil || runtime.Options.DeciderModel.Name != role.Name {
			deciderModel, decider, err := runtime.DeciderFor(role.Name)
			if err != nil {
				_ = store.Close()
				return nil, nil, &core.IncompatibleError{
					Code: core.CodeSessionIncompatible,
					Message: fmt.Sprintf("poo: the session ran with the %q decider, and this build cannot build one from it",
						role.Name),
					Differences: []string{err.Error()},
				}
			}
			resumeOpts = append(resumeOpts, core.WithDecider(deciderModel, decider))
		}
	}
	recorder := &session.Recording{Store: store}
	resumed, err := runtime.ResumeSession(ctx, recorder, params.SessionID, resumeOpts...)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	loaded := resumed.Loaded
	var lastSeq int64
	for _, rec := range loaded.Records {
		if seq := rec.Meta().Seq; seq > lastSeq {
			lastSeq = seq
		}
	}
	loadedCreatedAt, loadedLastActivity := session.RecordTimestamps(loaded.Records)
	info := &wire.Info{
		Observable:       runtime.Observable(runtime.Profile.Name),
		Mode:             string(loaded.Metadata.Mode),
		Name:             resumed.Session.Name(),
		SessionDir:       session.StoreDir(store),
		Tools:            toolInfos(runtime.Profile.Tools),
		Skills:           skillInfos(runtime.Skills),
		Models:           rolesOf(resumed.Session, runtime),
		RecoveredTail:    loaded.RecoveredTail,
		InterruptedRuns:  resumed.Restored.Interrupted,
		Warnings:         resumed.Restored.Warnings,
		HistoryBeforeSeq: lastSeq + 1,
		Lineage:          loaded.Metadata.Lineage,
		Records:          func() []core.Record { return recorder.RecordsWith(loaded.Records) },
		Timestamps:       func() (string, string) { return recorder.TimestampsWith(loadedCreatedAt, loadedLastActivity) },
		Release:          store.Close,
	}
	// The client reads the warning with the session it opened: a client
	// that cannot answer is told why every ask falls back.
	if warning := perm.WireClientWarning(runtime.Policy, runtime.Askers, env.Client); warning != "" {
		info.Warnings = append(info.Warnings, warning)
	}
	// A session that has run renders its recorded prompt and carries no
	// start warnings: nothing re-renders it, so there is nothing to
	// warn about again. A session that never ran is still on the
	// build's prompt, and opening it says what creating it did.
	info.Warnings = append(info.Warnings, resumed.Session.StartWarnings()...)
	return f.bind(resumed.Session, info, opening, params.SessionDir == "")
}

// Fork copies a session up to a cut into a new session.
//
// The source is read without taking its authority, so a session another
// client has open can be forked. The new session lives beside the source,
// and it is opened and served the way a loaded one is.
func (f *Server) Fork(ctx context.Context, params protocol.ForkParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	if err := f.refuseEphemeral(); err != nil {
		return nil, nil, err
	}
	if err := session.ValidateID(params.SessionID); err != nil {
		return nil, nil, err
	}
	store, meta, dir, err := f.sessionStore(ctx, params.SessionID, params.SessionDir)
	if err != nil {
		return nil, nil, err
	}
	backend, native := store.(interface {
		Fork(context.Context, string, int64, core.BuildInfo) (session.Metadata, error)
		Discard(context.Context, string) error
	})
	var closeErr error
	if native {
		defer store.Close()
	} else {
		closeErr = store.Close()
	}

	if closeErr != nil {
		return nil, nil, closeErr
	}
	if f.roots == nil && !contains(f.Capabilities().Persistence, string(meta.Mode)) {
		return nil, nil, &config.Error{
			Code:    config.CodeUnsupported,
			Field:   "session.mode",
			Message: fmt.Sprintf("this process does not serve the %q mode", meta.Mode),
		}
	}
	var forked session.Metadata
	if native {
		forked, err = backend.Fork(ctx, params.SessionID, params.AtSeq, f.runtime.Build)
	} else {
		forked, err = session.Fork(ctx, dir, params.SessionID, params.AtSeq, f.runtime.Build)
	}
	if err != nil {
		if !native && errors.Is(err, session.ErrSessionNotFound) {
			// The store holds the session, and the fork copies the
			// session's JSONL log: these records are kept another way,
			// and the fork is not served for them.
			return nil, nil, &config.Error{
				Code:    config.CodeUnsupported,
				Field:   "session.durable.store",
				Message: "the fork reads the session's JSONL log, and this session's store keeps none",
			}
		}
		return nil, nil, err
	}
	sess, info, err := f.Load(ctx, protocol.LoadParams{SessionID: forked.SessionID, SessionDir: dir}, env)
	if err != nil {
		var cleanupErr error
		if native {
			cleanupErr = backend.Discard(context.WithoutCancel(ctx), forked.SessionID)
		} else {
			cleanupErr = session.Discard(dir, forked.SessionID)
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("discarding fork %s: %w", forked.SessionID, cleanupErr))
		}
		return nil, nil, err
	}
	return sess, info, nil
}

// discoverStores visits the stores session lookup and listing search, in
// order, with the directory each store keeps its sessions in. It closes
// the stores the visit does not keep.
//
// A durable backend that keeps no directory is opened once and ignores
// any directory hint, reporting an empty directory. An unregistered
// durable backend is refused before any directory is stated.
func (f *Server) discoverStores(explicit string, visit func(store session.Store, dir string) (keep bool, err error)) error {
	if f.runtime.SessionMode == string(session.ModeDurable) {
		name := f.runtime.Settings.DurableSettings().Store
		if !config.StoreBackendRegistered(name) {
			return &config.Error{
				Code:    config.CodeUnsupported,
				Field:   "session.durable.store",
				Message: "no store backend is registered for " + name,
			}
		}
		if config.StoreBackendDirless(name) {
			store, err := f.runtime.OpenStore(f.runtime.SessionMode, "")
			if err != nil {
				return err
			}
			keep, err := visit(store, "")
			if !keep || err != nil {
				_ = store.Close()
			}
			return err
		}
	}
	dirs := f.roots.dirs(f.runtime.SessionDir)
	if explicit != "" {
		dirs = []string{explicit}
	}
	for _, dir := range dirs {
		stores, err := f.existingStores(dir)
		if errors.Is(err, session.ErrSessionNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		for i, store := range stores {
			keep, err := visit(store, dir)
			if err != nil || keep {
				if !keep || err != nil {
					_ = store.Close()
				}
				for _, extra := range stores[i+1:] {
					_ = extra.Close()
				}
				return err
			}
			_ = store.Close()
		}
	}
	return nil
}

func (f *Server) existingStores(dir string) ([]session.Store, error) {
	// Opening a missing store would recreate a deleted root.
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) && !pathRunsThroughFile(dir) {
			return nil, session.ErrSessionNotFound
		}
		return nil, &session.Error{Code: session.CodeStoreError, Message: "stating " + dir, Err: err}
	}
	primary, err := f.runtime.OpenStore(f.runtime.SessionMode, dir)
	if err != nil {
		return nil, err
	}
	stores := []session.Store{primary}
	if f.roots != nil && f.runtime.SessionMode == string(session.ModeDurable) &&
		f.runtime.Settings.DurableSettings().Store != "file" {
		// On a non-file durable server (for example sqlite), recorded project
		// roots may still hold JSONL logged sessions servable via Load.
		fileStore, err := session.NewStore(dir)
		if err != nil {
			_ = primary.Close()
			return nil, err
		}
		stores = append(stores, fileStore)
	}
	return stores, nil
}

// pathRunsThroughFile reports whether path is absent because an ancestor is a
// regular file rather than a directory. Windows reports that as a not-exist
// error where Unix reports ENOTDIR, so a missing-path check that only tests
// fs.ErrNotExist would misread a broken path as an absent store there.
func pathRunsThroughFile(path string) bool {
	for {
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		info, err := os.Stat(parent)
		if err == nil {
			return !info.IsDir()
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		path = parent
	}
}

func (f *Server) sessionStore(ctx context.Context, id, explicit string) (session.Store, session.Metadata, string, error) {
	var (
		found session.Store
		meta  session.Metadata
		dir   string
	)
	err := f.discoverStores(explicit, func(store session.Store, storeDir string) (bool, error) {
		m, err := store.Metadata(ctx, id)
		if err == nil {
			found, meta, dir = store, m, storeDir
			return true, nil
		}
		if errors.Is(err, session.ErrSessionNotFound) {
			return false, nil
		}
		return false, err
	})
	if err != nil {
		return nil, session.Metadata{}, "", err
	}
	if found == nil {
		return nil, session.Metadata{}, "", session.ErrSessionNotFound
	}
	if meta.Mode != session.ModeDurable {
		if err := f.refuseDirlessSessionMode(string(meta.Mode)); err != nil {
			_ = found.Close()
			return nil, session.Metadata{}, "", err
		}
	}
	if err := f.refuseUndiscoverableDirlessProject(f.runtime, string(meta.Mode)); err != nil {
		_ = found.Close()
		return nil, session.Metadata{}, "", err
	}
	return found, meta, dir, nil
}

func (f *Server) refuseEphemeral() error {
	if f.runtime.SessionMode != string(session.ModeEphemeral) {
		return nil
	}
	return &config.Error{
		Code:    config.CodeUnsupported,
		Field:   "session.mode",
		Message: fmt.Sprintf("this process is in the %q mode: it serves no recorded session", f.runtime.SessionMode),
	}
}

// runtimeForLoad returns the runtime a recorded session is restored
// with.
//
// The session's own profile decides the tools it runs with, and its own
// model decides the endpoint it talks to. A model the settings do not
// name is left to the restore's own check: the session does not fit
// this build.
func (f *Server) runtimeForLoad(meta session.Metadata) (openingState, error) {
	model := ""
	if meta.Roles.Chat != nil {
		model = meta.Roles.Chat.Name
	}
	if f.roots != nil {
		dir := meta.WorkingDir
		if dir == "" {
			dir = f.workDir
		}
		dir, err := filepath.Abs(dir)
		if err != nil {
			return openingState{}, err
		}
		return f.projectRuntime(dir, meta.Profile, model, string(meta.Mode), true)
	}
	if model != "" && !f.servesModel(model) {
		model = ""
	}
	r, err := f.runtimeFor(meta.Profile, model)
	return openingState{runtime: r}, err
}

// Configure applies a configuration change to a session.
//
// The prompt overrides are the settings' own prompt changes, the models
// are the ones the settings offer, and the reasoning level is one the
// session's chat model takes. A model the settings do not name is refused,
// and so is a level the model does not take.
//
// The models come first: a switch may move the session to a model whose
// levels differ, and the level is checked against the model the session
// talks to once the switch is done. A level the new model does not take is
// reset by the switch itself, so the result says what the session runs
// at.
func sameChatModel(a, b core.ModelInfo) bool {
	return a.Name == b.Name && a.Provider == b.Provider && a.Endpoint == b.Endpoint &&
		a.ModelID == b.ModelID && a.API == b.API
}

func (f *Server) Configure(ctx context.Context, sess *core.Session, params protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	opening := f.openingFor(sess.ID())
	runtime := opening.runtime
	roles := rolesOf(sess, runtime)
	var (
		cfg     core.Configuration
		prepErr error
		hasWork bool
	)
	if params.PromptOverrides != nil {
		edits, err := runtime.ApplyPromptOverrides(promptOverrides(params.PromptOverrides))
		if err != nil {
			return protocol.ConfigureResult{}, err
		}
		if len(edits) > 0 {
			cfg.PromptEdits = edits
			hasWork = true
		}
	}
	if params.Models != nil && params.Models.Chat != "" {
		model, ok := f.openingModel(opening, params.Models.Chat)
		if !ok {
			prepErr = core.ErrUnknownModel
		} else {
			var transport core.ChatTransport
			if !sameChatModel(sess.ChatModel(), model) {
				resolved, err := runtime.Transport(model)
				if err != nil {
					prepErr = err
				} else {
					transport = resolved
				}
			}
			if prepErr == nil {
				cfg.Chat = &core.ModelConfiguration{Info: model, Transport: transport}
				hasWork = true
			}
		}
	}
	if prepErr == nil && params.Models != nil && params.Models.Decider != "" {
		resolved, ok := f.openingModel(opening, params.Models.Decider)
		if !ok {
			prepErr = core.ErrUnknownModel
		} else if model, decider, err := runtime.DeciderFor(resolved.Name); err != nil {
			prepErr = err
		} else {
			cfg.Decider = &core.DeciderConfiguration{Info: model, Decider: decider}
			roles.Decider = model.Name
			hasWork = true
		}
	}
	// An empty level is "leave it alone" on the wire, so a session that
	// has taken a level cannot be returned to its never-set state; off
	// is the level that behaves the same at the transport.
	if prepErr == nil && params.Reasoning != "" {
		level := params.Reasoning
		cfg.Reasoning = &level
		hasWork = true
	}
	if !hasWork {
		if prepErr != nil {
			return protocol.ConfigureResult{}, prepErr
		}
		return protocol.ConfigureResult{Models: roles, Reasoning: sess.ReasoningLevel()}, nil
	}
	res, err := sess.Configure(cfg)
	if err != nil {
		return protocol.ConfigureResult{}, err
	}
	if prepErr != nil {
		return protocol.ConfigureResult{}, prepErr
	}
	if res.ModelSwitch != nil {
		roles.Chat = res.ModelSwitch.To
	}
	return protocol.ConfigureResult{Models: roles, Reasoning: res.Reasoning}, nil
}

var _ wire.StartupDiscovery = (*Server)(nil)

// RefreshStartupModels captures a connection's need for discovery before it
// can read the catalog. The returned work can run after the handshake.
func (f *Server) RefreshStartupModels() func(context.Context) (bool, error) {
	if f.startupDone.Load() {
		return nil
	}
	return f.refreshStartupModels
}

func (f *Server) refreshStartupModels(ctx context.Context) (bool, error) {
	f.refreshMu.Lock()
	defer f.refreshMu.Unlock()
	if f.startupDone.Load() {
		return f.startupChanged, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cat := f.runtime.Catalog
	before := cat.List()
	if err := cat.RefreshCommandBacked(ctx); err != nil {
		return false, err
	}
	if !reflect.DeepEqual(before, cat.List()) {
		if err := f.adoptCatalog(f.runtime); err != nil {
			return false, err
		}
		f.startupChanged = true
	}
	f.startupDone.Store(ctx.Err() == nil)
	return f.startupChanged, ctx.Err()
}

// Models returns the effective model catalog.
func (f *Server) Models(ctx context.Context, refresh bool) ([]protocol.ModelInfo, error) {
	runtime, err := f.runtimeFor("", "")
	if err != nil {
		return nil, err
	}
	if refresh {
		f.refreshMu.Lock()
		defer f.refreshMu.Unlock()
		if err := runtime.Catalog.Reprobe(ctx); err != nil {
			return nil, err
		}
		if err := f.adoptCatalog(runtime); err != nil {
			return nil, err
		}
	}
	models := runtime.Catalog.List()
	out := make([]protocol.ModelInfo, 0, len(models))
	for _, model := range models {
		// A model that says nothing about its reasoning control is one
		// that cannot move: the catalog says so rather than leaving a
		// client to read the empty string either way.
		mode := model.Reasoning.Mode.WireName()
		out = append(out, protocol.ModelInfo{
			Name:            model.Name,
			ModelID:         model.ModelID,
			API:             string(model.API),
			Ops:             opNames(model.Ops),
			Inputs:          modalityNames(model.Inputs),
			ContextLimit:    model.ContextLimit,
			InputLimit:      model.InputLimit,
			MaxOutput:       model.MaxOutput,
			ToolsMode:       string(model.Tools.Mode),
			ReasoningLevels: model.ReasoningLevels,
			ReasoningMode:   mode,
		})
	}
	return out, nil
}

// Settings returns the effective settings, with the credentials
// redacted.
//
// The keys never leave the process: an endpoint's key comes from the
// environment it names or from the settings themselves, and the
// document carries neither — a base URL is redacted too, because one
// may carry credentials of its own.
func (f *Server) Settings(ctx context.Context) (map[string]any, error) {
	settings := f.effective
	redacted := *settings
	// The endpoints the catalog serves are the settings' own and the ones the models file
	// declares. A name both declare is the settings', which is the declaration that wins.
	layer := settings.CatalogOptions().File
	redacted.Endpoints = make(map[string]config.Endpoint, len(settings.Endpoints)+len(layer.Endpoints))
	for name, endpoint := range settings.Endpoints {
		redacted.Endpoints[name] = endpoint
	}
	for name, endpoint := range layer.Endpoints {
		if _, ok := redacted.Endpoints[name]; ok {
			continue
		}
		redacted.Endpoints[name] = config.Endpoint{
			Endpoint:  endpoint.Endpoint,
			APIKeyEnv: endpoint.APIKeyEnv,
			APIKey:    endpoint.APIKey,
			SkipProbe: endpoint.SkipProbe,
		}
	}
	// One redaction, over everything the document names: two loops that each redact a
	// field would drift the day one of them learns about a new one.
	for name, endpoint := range redacted.Endpoints {
		endpoint.Endpoint = session.LoggedEndpoint(endpoint.Endpoint)
		endpoint.APIKey = ""
		redacted.Endpoints[name] = endpoint
	}
	// The set variables are values the operator chose, not names the
	// document invents. One of them may hold a token a tool needs. The
	// document's reader has no call for the map, so it is dropped
	// whole: both the names and the values.
	redacted.Tools.Env.Set = nil
	encoded, err := json.Marshal(&redacted)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListSessions pages the sessions of the process's default store.
//
// A row carries what a picker needs from what `poo sessions list` prints:
// the id, name, working directory, mode, creation time, last activity and
// whether the session is open. The CLI's table adds the profile, run
// count, settle reason and size, which are not on the wire. Rows are
// newest id first: a session id is a ULID, so id order is creation order.
// Before is the exclusive upper bound, the last id of the page a client
// read, so paging walks older sessions. Open is whether a process holds
// the session now.
//
// The process's store and indexed project roots form one page. Missing
// directories are skipped without recreating them. The ephemeral mode
// serves no recorded session, and the list refuses it as the load does.
//
// The page's bounds are the wire's, which normalizes them before it calls a
// lister: this method pages exactly the limit it is given.
func (f *Server) ListSessions(ctx context.Context, params protocol.ListParams) (protocol.ListResult, error) {
	if f.runtime.SessionMode == string(session.ModeEphemeral) {
		return protocol.ListResult{}, &config.Error{
			Code:    config.CodeUnsupported,
			Field:   "session.mode",
			Message: fmt.Sprintf("this process is in the %q mode: it lists no recorded session", f.runtime.SessionMode),
		}
	}
	limit := params.Limit
	var listings []session.Listing
	seen := map[string]bool{}
	err := f.discoverStores("", func(store session.Store, _ string) (bool, error) {
		rows, err := store.List(ctx)
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if !seen[row.ID] {
				seen[row.ID] = true
				listings = append(listings, row)
			}
		}
		return false, nil
	})
	if err != nil {
		return protocol.ListResult{}, err
	}
	sort.Slice(listings, func(i, j int) bool { return listings[i].ID > listings[j].ID })
	result := protocol.ListResult{Sessions: []protocol.SessionRow{}}
	for _, listing := range listings {
		if params.Before != "" && listing.ID >= params.Before {
			continue
		}
		if len(result.Sessions) == limit {
			result.HasMore = true
			break
		}
		// A session whose records carry no timestamp has no last
		// activity, and the row says so with the empty string rather than
		// the zero time.
		lastSettledAt := ""
		if !listing.LastSettledAt.IsZero() {
			lastSettledAt = listing.LastSettledAt.UTC().Format(time.RFC3339Nano)
		}
		lastActivity := ""
		if !listing.LastActivity.IsZero() {
			lastActivity = listing.LastActivity.UTC().Format(time.RFC3339Nano)
		}
		result.Sessions = append(result.Sessions, protocol.SessionRow{
			SessionID:     listing.ID,
			Name:          listing.Name,
			WorkingDir:    listing.WorkingDir,
			Mode:          string(listing.Mode),
			CreatedAt:     listing.CreatedAt.UTC().Format(time.RFC3339Nano),
			LastActivity:  lastActivity,
			LastRunID:     listing.LastRunID,
			LastReason:    listing.LastReason,
			LastSettledAt: lastSettledAt,
			Open:          listing.Locked,
		})
	}
	return result, nil
}

// promptOverrides converts the wire's prompt overrides into the
// settings' own.
func promptOverrides(overrides *protocol.PromptOverrides) config.PromptOverrides {
	return config.PromptOverrides{
		BaseFile: overrides.BaseFile,
		Replace:  overrides.Replace,
		Append:   overrides.Append,
		Sections: overrides.Sections,
		Remove:   overrides.Remove,
	}
}

// toolInfos converts the core's tool descriptions into the wire's.
func toolInfos(tools []core.ToolInfo) []protocol.ToolInfo {
	out := make([]protocol.ToolInfo, 0, len(tools))
	for _, tool := range tools {
		out = append(out, protocol.ToolInfo{
			Name:       tool.Name,
			Class:      string(tool.Class),
			Background: string(tool.Background),
		})
	}
	return out
}

// skillInfos lists the skills a person can invoke by name, hidden ones
// included.
func skillInfos(set *skill.Set) []protocol.SkillInfo {
	var out []protocol.SkillInfo
	for _, s := range set.Skills() {
		out = append(out, protocol.SkillInfo{Name: s.Name, Description: s.Description})
	}
	return out
}

// opNames returns the names of a model's operations.
func opNames(ops []core.Op) []string {
	if len(ops) == 0 {
		return nil
	}
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, string(op))
	}
	return out
}

// modalityNames returns the names of a model's modalities.
func modalityNames(inputs []core.Modality) []string {
	if len(inputs) == 0 {
		return nil
	}
	out := make([]string, 0, len(inputs))
	for _, input := range inputs {
		out = append(out, string(input))
	}
	return out
}

// unattachedClient reserves the wire's place in the runtime's asker chain.
// Each opening binds its own client.
type unattachedClient struct{}

func (unattachedClient) Connected() bool         { return false }
func (unattachedClient) PermissionAnswers() bool { return false }
func (unattachedClient) Ask(context.Context, perm.Ask) (perm.Decision, error) {
	return perm.DecisionDefer, nil
}

// contains says whether the list holds the value.
func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
