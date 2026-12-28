// Package plugin runs the view host's UI plugins: Starlark files a person
// installs to decorate the chrome.
//
// A plugin reads state and renders. Its builtins are the view surface's
// contract and nothing more: none runs a process, reads a file or reaches a
// session, so a plugin's only effects are its own self, the values it
// publishes, the segments, bindings, palette entries, slash commands and
// theme tokens it hands the host, and the registered command a person's own
// slash command runs. That last one is the person's action, not the plugin's:
// a declaration names the registered command and its argument mapping, the
// host validates and runs it, and no render or timer can reach it.
//
// A Set is the files loaded once, when the host starts: their declarations
// and the frozen functions behind them. Each session's projection runs its
// own Session over the set, which holds what a session changes — every
// plugin's self, the published values, the faults and the timers — and every
// call into a session's plugins runs on that projection's owner goroutine, so
// no two calls into one session's plugin overlap. Sessions share only frozen
// values, which Starlark lets any thread read.
package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Limits bound one call into a plugin: a file's load, a render, a timer's
// handler or an intent's.
type Limits struct {
	// Steps is the most Starlark computation steps one call may take.
	Steps uint64
	// Wall is the longest one call may run.
	Wall time.Duration
}

// DefaultLimits are the limits Load applies.
//
// The step budget is the limit a runaway plugin meets: it counts the same on
// every machine. The wall clock is the backstop for what steps do not count,
// and it is generous, because a fault lasts the session and a healthy render
// on a loaded machine must not earn one.
var DefaultLimits = Limits{Steps: 1_000_000, Wall: time.Second}

// maxFileBytes is the largest plugin file a load reads.
const maxFileBytes = 1 << 20

// IntentPrefix opens every intent a plugin declares: plugin.<name>.<id>.
const IntentPrefix = "plugin."

// slotNames are the slots a plugin may render: the view surface's own
// vocabulary, the one list the client declares and the loader reads.
var slotNames = protocol.DeclaredSlots

// nameRE is what a plugin's name and its intents' ids are written in, so an
// intent id splits back into its plugin and its own id at the dots.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// fileOptions are explicit, not syntax.LegacyFileOptions, so a plugin's powers
// never follow the process-global resolver flags. Top-level code may branch
// and loop to build its constants, but no loop runs without bound: while and
// recursion are off, so the step budget is the only limit a loop needs.
var fileOptions = &syntax.FileOptions{TopLevelControl: true}

// scopes are the focus scopes the base keymap binds: the scopes a client
// draws, and so the ones a binding can name.
var scopes = func() map[string]bool {
	var keymap struct {
		Bindings []protocol.KeyBinding `json:"bindings"`
	}
	if err := json.Unmarshal(base.Keymap, &keymap); err != nil {
		panic(fmt.Sprintf("plugin: the base keymap does not decode: %v", err))
	}
	out := map[string]bool{}
	for _, binding := range keymap.Bindings {
		out[binding.Scope] = true
	}
	return out
}()

// askScope is the scope the client's own ask UI draws, which no plugin binds.
const askScope = "overlay.ask"

// Set is the plugins loaded from one directory.
//
// The zero Set holds no plugin, so a host built with it renders exactly its
// built-in chrome.
type Set struct {
	limits  Limits
	plugins []*plugin
	// reserved are the slash names a plugin may not take: the client's own
	// command vocabulary.
	reserved map[string]bool
	// owners are the slots the plugins render, each with the plugin that
	// renders it: the last file to declare a slot owns it.
	owners []owner
	// known are the intents a plugin may name: the base table's, less the
	// protected ones, and every intent a loaded plugin declares.
	known map[string]bool
	// conditions are the conditions a timer's when may name.
	conditions map[string]bool
	// diagnostics name the files that failed to load.
	diagnostics []protocol.Diagnostic
}

// plugin is one loaded file's declarations.
type plugin struct {
	// file is the file's name, the source its diagnostics name.
	file string
	// name is the name plugin() declared.
	name         string
	state        map[string]starlark.Value
	slots        []owner
	timers       []timer
	intents      map[string]intentDecl
	bindings     []protocol.KeyBinding
	commands     []protocol.PaletteEntry
	theme        map[string]protocol.ThemeToken
	toolDisplays map[string]protocol.ToolDisplay
	feedMarker   *string
}

// owner is a slot and the plugin that renders it.
type owner struct {
	slot   string
	plugin int
	render starlark.Callable
}

// intentDecl is one intent a plugin declares.
type intentDecl struct {
	call  starlark.Callable
	title string
	// args are the argument names and their JSON types.
	args map[string]string
	// slash is set when the intent is a slash command's: the host runs the
	// registered command it names instead of call.
	slash *slashDecl
	panel bool
}

// livePanel is whether the intent opens a named live panel. A slash command
// that presents a panel is not one: its result carries the snapshot's lines.
func (d intentDecl) livePanel() bool { return d.panel && d.slash == nil }

// slashDecl is one slash command a plugin declares: the registered command
// it runs and how the typed argument maps into it.
type slashDecl struct {
	// name is the command as typed, "/rename".
	name     string
	commands []string
	render   starlark.Callable
	// arg is the registry argument the typed text binds to, empty when the
	// command takes none.
	arg string
	// fixed are the registry arguments the plugin supplies.
	fixed map[string]any
	// before runs on the owner before the registered command, with the
	// typed text. It is where a plugin records the invocation, or names
	// the session it is about.
	before starlark.Callable
}

// Option adjusts a load.
type Option func(*loadConfig)

// loadConfig is what the options build.
type loadConfig struct {
	reserved []string
}

// WithReserved names the slash commands a plugin may not take: the client's
// own command vocabulary, which a plugin extends and never shadows.
func WithReserved(names ...string) Option {
	return func(c *loadConfig) { c.reserved = append(c.reserved, names...) }
}

// Load reads the *.star files in dir, in file-name order, with the default
// limits. A directory that does not exist holds no plugins; a file that fails
// to load is named in the set's diagnostics and skipped.
func Load(dir string, opts ...Option) *Set {
	return LoadLimits(dir, DefaultLimits, opts...)
}

// LoadLimits is Load with the limits every call into the plugins takes.
func LoadLimits(dir string, limits Limits, opts ...Option) *Set {
	config := loadConfig{}
	for _, opt := range opts {
		opt(&config)
	}
	s := &Set{limits: limits, known: map[string]bool{}, conditions: map[string]bool{}, reserved: map[string]bool{}}
	for _, name := range config.reserved {
		s.reserved[name] = true
	}
	evaluator, err := client.NewIntentEvaluator()
	if err != nil {
		panic(fmt.Sprintf("plugin: %v", err))
	}
	for _, id := range evaluator.Order() {
		if !slices.Contains(base.ProtectedIntents, id) {
			s.known[id] = true
		}
	}
	for name, value := range client.Conditions(client.State{}) {
		if _, ok := value.(bool); ok {
			s.conditions[name] = true
		}
	}
	if dir == "" {
		return s
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return s
	}
	if err != nil {
		s.diagnostics = append(s.diagnostics, protocol.Diagnostic{Source: "host", Message: sanitize.Line("reading the plugin directory: " + err.Error())})
		return s
	}
	// ReadDir answers in file-name order, the order plugins load in.
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".star" {
			continue
		}
		p, err := s.load(filepath.Join(dir, entry.Name()))
		if err != nil {
			s.diagnostics = append(s.diagnostics, diagnosticOf(entry.Name(), err))
			continue
		}
		s.add(p)
	}
	return s
}

// load runs one file's top level, which declares the plugin.
func (s *Set) load(path string) (*plugin, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(src) > maxFileBytes {
		return nil, fmt.Errorf("the file is over the %d-byte limit a plugin may take", maxFileBytes)
	}
	file := filepath.Base(path)
	l := &loader{set: s, file: file}
	thread, done := s.thread(file, &call{set: s, loader: l})
	defer done()
	globals, err := starlark.ExecFileOptions(fileOptions, thread, file, src, builtins)
	if err != nil {
		return nil, err
	}
	if l.plugin == nil {
		return nil, errors.New("the file never calls plugin(name, ...)")
	}
	// The file's top-level names are module state every session would share:
	// a handler that wrote one would carry the value into another session's
	// chrome. Freezing them keeps the per-session state — self and the
	// published values — the only state a plugin run holds, and a write
	// faults with a diagnostic instead of silently leaking.
	for _, v := range globals {
		v.Freeze()
	}
	return l.plugin, nil
}

// add makes a loaded plugin part of the set: its intents become ones a later
// file may name, and its slots take over from any earlier file's.
func (s *Set) add(p *plugin) {
	index := len(s.plugins)
	s.plugins = append(s.plugins, p)
	for id := range p.intents {
		s.known[IntentPrefix+p.name+"."+id] = true
	}
	for _, o := range p.slots {
		o.plugin = index
		s.owners = slices.DeleteFunc(s.owners, func(held owner) bool { return held.slot == o.slot })
		s.owners = append(s.owners, o)
	}
}

// phase is what a call into a plugin is doing, which decides what its
// builtins may do.
type phase int

const (
	// phaseLoad runs a file's top level: the declarations.
	phaseLoad phase = iota
	// phaseRender renders a slot: self is read-only and nothing publishes.
	phaseRender
	// phaseHandler runs a timer or an intent: self is writable, and the
	// plugin may publish.
	phaseHandler
)

// localCall is the thread-local key a call's builtins find it under.
const localCall = "poo.plugin.call"

// call is what a builtin reads of the call it runs in.
type call struct {
	phase phase
	set   *Set
	// loader is the file a load declares, during phaseLoad.
	loader *loader
	// session and instance are the plugin a render or a handler runs for.
	session  *Session
	instance *instance
}

// callOf returns the call a builtin runs in.
func callOf(thread *starlark.Thread) *call {
	c, _ := thread.Local(localCall).(*call)
	return c
}

// thread starts a thread for one call, under the set's limits. The returned
// func stops the wall clock; the caller runs it when the call returns.
func (s *Set) thread(file string, c *call) (*starlark.Thread, func()) {
	thread := &starlark.Thread{
		Name:  file,
		Print: func(*starlark.Thread, string) {},
		Load: func(*starlark.Thread, string) (starlark.StringDict, error) {
			return nil, errors.New("a plugin cannot load modules")
		},
	}
	thread.SetLocal(localCall, c)
	if s.limits.Steps > 0 {
		thread.SetMaxExecutionSteps(s.limits.Steps)
	}
	if s.limits.Wall <= 0 {
		return thread, func() {}
	}
	wall := s.limits.Wall
	timer := time.AfterFunc(wall, func() { thread.Cancel(fmt.Sprintf("the call ran past its %s limit", wall)) })
	return thread, func() { timer.Stop() }
}

// diagnosticOf names a failure by the file and, when the failure has one, the
// line in it.
func diagnosticOf(file string, err error) protocol.Diagnostic {
	d := protocol.Diagnostic{Source: file, Message: err.Error()}
	var (
		evalErr    *starlark.EvalError
		syntaxErr  syntax.Error
		resolveErr resolve.ErrorList
	)
	switch {
	case errors.As(err, &evalErr):
		d.Message = evalErr.Msg
		// The innermost frame in the file is the line that failed: a
		// builtin's own frame has no line of the plugin's.
		for i := range evalErr.CallStack {
			if frame := evalErr.CallStack.At(i); frame.Pos.Filename() == file {
				d.Line = int(frame.Pos.Line)
				break
			}
		}
	case errors.As(err, &syntaxErr):
		d.Line, d.Message = int(syntaxErr.Pos.Line), syntaxErr.Msg
	case errors.As(err, &resolveErr) && len(resolveErr) > 0:
		d.Line, d.Message = int(resolveErr[0].Pos.Line), resolveErr[0].Msg
	}
	d.Message = sanitize.Line(d.Message)
	return d
}

// checkIntent refuses an intent a plugin may not name: a protected one, or one
// neither the base table nor a plugin loaded before it declares. own is the
// plugin that names it, whose intents declared so far count.
func (s *Set) checkIntent(id string, own *plugin) error {
	if slices.Contains(base.ProtectedIntents, id) {
		return fmt.Errorf("%s answers a permission ask, which only the client's own ask UI may do", id)
	}
	if s.known[id] {
		return nil
	}
	if own != nil {
		if local, ok := strings.CutPrefix(id, IntentPrefix+own.name+"."); ok {
			if _, declared := own.intents[local]; declared {
				return nil
			}
		}
	}
	return fmt.Errorf("no intent %q is declared: a plugin names the base table's intents, its own, or an earlier plugin's", id)
}

// Diagnostics name the files that failed to load.
func (s *Set) Diagnostics() []protocol.Diagnostic {
	return slices.Clone(s.diagnostics)
}

// Theme returns the tokens the plugins set. Plugins load in file-name order
// and the last word on a token wins.
func (s *Set) Theme() map[string]protocol.ThemeToken {
	out := map[string]protocol.ThemeToken{}
	for _, p := range s.plugins {
		for name, token := range p.theme {
			out[name] = token
		}
	}
	return out
}

// FeedMarker returns the feed wake marker override, or nil when no plugin
// changed it. As with theme tokens, the last declaration in file-name order
// wins.
func (s *Set) FeedMarker() *string {
	var marker *string
	for _, p := range s.plugins {
		if p.feedMarker != nil {
			value := *p.feedMarker
			marker = &value
		}
	}
	return marker
}

// ToolDisplays returns static declarations by exact tool name. As with theme
// tokens, the last declaration in file-name order wins.
func (s *Set) ToolDisplays() map[string]protocol.ToolDisplay {
	out := map[string]protocol.ToolDisplay{}
	for _, p := range s.plugins {
		for name, display := range p.toolDisplays {
			display.Fields = slices.Clone(display.Fields)
			out[name] = display
		}
	}
	return out
}

// Bindings returns the plugins' key bindings in the order a keymap reads them,
// ahead of the base keymap: every bind prepends, so the last one declared
// comes first.
func (s *Set) Bindings() []protocol.KeyBinding {
	var out []protocol.KeyBinding
	for _, p := range s.plugins {
		for _, binding := range p.bindings {
			out = append([]protocol.KeyBinding{binding}, out...)
		}
	}
	return out
}

// Commands returns the plugins' palette entries, in file-name order. A slash
// command rides the palette too: it is one command shape, and the entry's
// Slash and Arg are what the client types it by.
func (s *Set) Commands() []protocol.PaletteEntry {
	var out []protocol.PaletteEntry
	for _, p := range s.plugins {
		out = append(out, p.commands...)
	}
	return out
}

// Intents returns the intents the plugins declare, by id, as a client shows
// them: the title, the schema of the arguments and whether the intent opens a
// named live panel.
func (s *Set) Intents() map[string]protocol.IntentInfo {
	out := map[string]protocol.IntentInfo{}
	for _, p := range s.plugins {
		for id, decl := range p.intents {
			out[IntentPrefix+p.name+"."+id] = protocol.IntentInfo{
				Title: decl.title,
				Args:  argsSchema(decl.args),
				Panel: decl.livePanel(),
			}
		}
	}
	return out
}

// argsSchema is the JSON schema of an intent's arguments: every declared
// argument, required, and nothing else. An intent that takes none has none.
func argsSchema(args map[string]string) json.RawMessage {
	if len(args) == 0 {
		return nil
	}
	properties := map[string]any{}
	required := make([]string, 0, len(args))
	for name, kind := range args {
		properties[name] = map[string]string{"type": kind}
		required = append(required, name)
	}
	slices.Sort(required)
	schema, err := json.Marshal(map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             required,
		"additionalProperties": false,
	})
	if err != nil {
		return nil
	}
	return schema
}

// loader is one file's load: the plugin its declarations build.
type loader struct {
	set    *Set
	file   string
	plugin *plugin
}

// declaring returns the plugin a declaration adds to, and refuses one made
// outside a load or before plugin().
func declaring(thread *starlark.Thread, b *starlark.Builtin) (*Set, *plugin, error) {
	c := callOf(thread)
	if c == nil || c.phase != phaseLoad {
		return nil, nil, fmt.Errorf("%s declares at load, not in a render or a handler", b.Name())
	}
	if c.loader.plugin == nil {
		return nil, nil, fmt.Errorf("%s comes after plugin(name, ...)", b.Name())
	}
	return c.set, c.loader.plugin, nil
}

// pluginBuiltin declares the file's plugin: plugin(name, state = {...}).
func pluginBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		name  string
		state *starlark.Dict
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "state?", &state); err != nil {
		return nil, err
	}
	c := callOf(thread)
	if c == nil || c.phase != phaseLoad {
		return nil, errors.New("plugin declares at load, not in a render or a handler")
	}
	if c.loader.plugin != nil {
		return nil, errors.New("plugin runs once per file")
	}
	if !nameRE.MatchString(name) {
		return nil, fmt.Errorf("plugin name %q is not letters, digits, - and _", name)
	}
	for _, other := range c.set.plugins {
		if other.name == name {
			return nil, fmt.Errorf("%s already loads a plugin named %q", other.file, name)
		}
	}
	p := &plugin{file: c.loader.file, name: name, state: map[string]starlark.Value{},
		intents: map[string]intentDecl{}, theme: map[string]protocol.ThemeToken{}}
	if state != nil {
		for _, item := range state.Items() {
			key, ok := starlark.AsString(item[0])
			if !ok {
				return nil, fmt.Errorf("plugin state's key %s is not a string", item[0])
			}
			value, err := copyJSON(thread, item[1])
			if err != nil {
				return nil, fmt.Errorf("plugin state %q: %w", key, err)
			}
			p.state[key] = value
		}
	}
	c.loader.plugin = p
	return starlark.None, nil
}

// slotBuiltin declares a slot the plugin renders: slot(name, render).
func slotBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	_, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var (
		name   string
		render starlark.Callable
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "render", &render); err != nil {
		return nil, err
	}
	if !slices.Contains(slotNames, name) {
		return nil, fmt.Errorf("slot %q is not one of %v", name, slotNames)
	}
	p.slots = slices.DeleteFunc(p.slots, func(o owner) bool { return o.slot == name })
	p.slots = append(p.slots, owner{slot: name, render: render})
	return starlark.None, nil
}

func panelBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	_, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var id, title string
	var render starlark.Callable
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "id", &id, "render", &render, "title?", &title); err != nil {
		return nil, err
	}
	if !nameRE.MatchString(id) {
		return nil, fmt.Errorf("invalid panel id %q", id)
	}
	if _, ok := p.intents[id]; ok {
		return nil, fmt.Errorf("intent %q is declared twice", id)
	}
	title = sanitize.Line(title)
	if title == "" {
		title = id
	}
	key := IntentPrefix + p.name + "." + id
	p.intents[id] = intentDecl{title: title, panel: true}
	p.slots = append(p.slots, owner{slot: key, render: render})
	p.commands = append(p.commands, protocol.PaletteEntry{ID: key, Title: title, Intent: key, Group: p.name})
	return starlark.None, nil
}

// argTypes are the JSON types an intent's argument may take.
var argTypes = []string{"string", "integer", "number", "boolean"}

// intentBuiltin declares a plugin-local intent:
// intent(id, call, title = ?, args = {name: type}).
func intentBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	_, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var (
		id    string
		fn    starlark.Callable
		title string
		types *starlark.Dict
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "id", &id, "call", &fn, "title?", &title, "args?", &types); err != nil {
		return nil, err
	}
	if !nameRE.MatchString(id) {
		return nil, fmt.Errorf("intent id %q is not letters, digits, - and _", id)
	}
	if _, ok := p.intents[id]; ok {
		return nil, fmt.Errorf("intent %q is declared twice", id)
	}
	decl := intentDecl{call: fn, title: sanitize.Line(title), args: map[string]string{}}
	if decl.title == "" {
		decl.title = id
	}
	if types != nil {
		for _, item := range types.Items() {
			name, ok := starlark.AsString(item[0])
			kind, isString := starlark.AsString(item[1])
			if !ok || !isString || !slices.Contains(argTypes, kind) {
				return nil, fmt.Errorf("intent %q's args map names to one of %v", id, argTypes)
			}
			decl.args[name] = kind
		}
	}
	p.intents[id] = decl
	return starlark.None, nil
}

// bindBuiltin binds a key to intents: bind(scope, key, [intent ids]).
func bindBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	s, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var (
		scope, key string
		ids        *starlark.List
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "scope", &scope, "key", &key, "intents", &ids); err != nil {
		return nil, err
	}
	if scope == askScope {
		return nil, fmt.Errorf("bind cannot reach the %s scope: only the client's own ask UI answers an ask", askScope)
	}
	if !scopes[scope] {
		return nil, fmt.Errorf("bind names no focus scope %q", scope)
	}
	if key == "" || ids.Len() == 0 {
		return nil, errors.New("bind takes a key and at least one intent")
	}
	binding := protocol.KeyBinding{Scope: scope, Key: key}
	for i := range ids.Len() {
		id, ok := starlark.AsString(ids.Index(i))
		if !ok {
			return nil, fmt.Errorf("bind's intent %s is not a string", ids.Index(i))
		}
		if err := s.checkIntent(id, p); err != nil {
			return nil, err
		}
		binding.Do = append(binding.Do, id)
	}
	p.bindings = append(p.bindings, binding)
	return starlark.None, nil
}

// commandBuiltin adds a palette entry: command(title, intent, args = ?).
func commandBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	s, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var (
		title, id string
		value     starlark.Value = starlark.None
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "title", &title, "intent", &id, "args?", &value); err != nil {
		return nil, err
	}
	if err := s.checkIntent(id, p); err != nil {
		return nil, err
	}
	entry := protocol.PaletteEntry{
		ID:     fmt.Sprintf("%s%s/%d", IntentPrefix, p.name, len(p.commands)+1),
		Title:  sanitize.Line(title),
		Intent: id,
		Group:  p.name,
	}
	if value != starlark.None {
		raw, err := encodeJSON(thread, value)
		if err != nil {
			return nil, fmt.Errorf("command %q's args: %w", title, err)
		}
		entry.Args = raw
	}
	p.commands = append(p.commands, entry)
	return starlark.None, nil
}

// slashBuiltin declares a slash command that runs a registered CLI command:
// slash(name, command, arg = ?, fixed = ?, before = ?, help = ?).
//
// The declaration names the registered command and how the typed text maps
// into its arguments; it never names an executable or a shell string. The
// host validates the arguments against the registry's schema and runs the
// command, and only a person's own invocation reaches it: a plugin's renders
// and timers cannot.
func slashBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	s, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var (
		name, command string
		entries       *starlark.List
		render        starlark.Callable
		arg           string
		fixed         starlark.Value = starlark.None
		before        starlark.Value = starlark.None
		help          string
		display       string
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "command?", &command, "arg?", &arg, "fixed?", &fixed, "before?", &before, "help?", &help, "commands?", &entries, "render?", &render, "display?", &display); err != nil {
		return nil, err
	}
	if display != "" && (display != "panel" || render == nil) {
		return nil, errors.New("slash display requires 'panel' and a renderer")
	}
	var beforeFn starlark.Callable
	if before != starlark.None {
		call, ok := before.(starlark.Callable)
		if !ok {
			return nil, fmt.Errorf("slash %s before is a function, not %s", name, before.Type())
		}
		beforeFn = call
	}
	if !strings.HasPrefix(name, "/") || !nameRE.MatchString(strings.TrimPrefix(name, "/")) {
		return nil, fmt.Errorf("slash name %q is / then letters, digits, - and _", name)
	}
	commands := []string{command}
	if entries != nil {
		if command != "" || render == nil || entries.Len() < 1 || entries.Len() > 8 {
			return nil, errors.New("slash commands requires render and 1–8 entries instead of command")
		}
		commands = nil
		for i := range entries.Len() {
			entry, ok := starlark.AsString(entries.Index(i))
			if !ok || strings.TrimSpace(entry) == "" || slices.Contains(commands, entry) {
				return nil, errors.New("slash commands must be distinct nonempty strings")
			}
			commands = append(commands, entry)
		}
	} else if command == "" {
		return nil, errors.New("slash names the registered command to run")
	}
	if render != nil && (beforeFn != nil || arg != "" || fixed != starlark.None) {
		return nil, errors.New("slash render takes no before, arg or fixed")
	}
	if s.reserved[name] {
		return nil, fmt.Errorf("slash name %q is a built-in command", name)
	}
	// The same slash name twice is one command with two meanings: across
	// the files loaded so far, and within this one.
	for _, other := range s.plugins {
		for _, decl := range other.intents {
			if decl.slash != nil && decl.slash.name == name {
				return nil, fmt.Errorf("%s already declares the slash command %s", other.file, name)
			}
		}
	}
	for _, decl := range p.intents {
		if decl.slash != nil && decl.slash.name == name {
			return nil, fmt.Errorf("slash command %s is declared twice", name)
		}
	}
	fixedArgs := map[string]any{}
	if fixed != starlark.None {
		raw, err := encodeJSON(thread, fixed)
		if err != nil {
			return nil, fmt.Errorf("slash %s args: %w", name, err)
		}
		if err := json.Unmarshal(raw, &fixedArgs); err != nil {
			return nil, fmt.Errorf("slash %s args is an object of registry arguments: %v", name, err)
		}
	}
	if arg != "" {
		if _, ok := fixedArgs[arg]; ok {
			return nil, fmt.Errorf("slash %s binds the typed argument to %q, which fixed already names", name, arg)
		}
	}
	id := "slash-" + strings.TrimPrefix(name, "/")
	if _, ok := p.intents[id]; ok {
		return nil, fmt.Errorf("slash command %s's intent %q is already declared", name, id)
	}
	info := intentDecl{title: name, panel: display == "panel", args: map[string]string{}, slash: &slashDecl{name: name, commands: commands, render: render, arg: arg, fixed: fixedArgs, before: beforeFn}}
	if help != "" {
		info.title = sanitize.Line(help)
	}
	if arg != "" {
		info.args[arg] = "string"
	}
	p.intents[id] = info
	p.commands = append(p.commands, protocol.PaletteEntry{
		ID:     fmt.Sprintf("%s%s/slash/%s", IntentPrefix, p.name, strings.TrimPrefix(name, "/")),
		Title:  info.title,
		Intent: IntentPrefix + p.name + "." + id,
		Slash:  name,
		Arg:    arg,
		Group:  p.name,
	})
	return starlark.None, nil
}

// themeBuiltin adds or overrides theme tokens: theme(name = 235, other =
// "#d7af00"). An index or an RGB value replaces the whole token.
func themeBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	_, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	if len(args) > 0 {
		return nil, errors.New("theme takes its tokens by name: theme(ink = 235)")
	}
	for _, kwarg := range kwargs {
		name := string(kwarg[0].(starlark.String))
		if name == "tool_marker" {
			marker, ok := starlark.AsString(kwarg[1])
			if !ok {
				return nil, errors.New("tool_marker needs a string")
			}
			p.setToolDisplay("", protocol.ToolDisplay{Fields: []protocol.ToolField{}, Marker: sanitize.Line(marker)})
			continue
		}
		if name == "feed_marker" {
			marker, ok := starlark.AsString(kwarg[1])
			if !ok {
				return nil, errors.New("feed_marker needs a string")
			}
			clean := sanitize.Line(marker)
			p.feedMarker = &clean
			continue
		}
		color, err := colorOf(kwarg[1])
		if err != nil {
			return nil, fmt.Errorf("theme token %s: %w", name, err)
		}
		token := protocol.ThemeToken{}
		if index, ok := color.Index(); ok {
			token.Index = &index
		} else if rgb, ok := color.RGB(); ok {
			token.RGB = rgb
		} else {
			return nil, fmt.Errorf("theme token %s is a 0–255 index or #rrggbb, not another token", name)
		}
		p.theme[name] = token
	}
	return starlark.None, nil
}
