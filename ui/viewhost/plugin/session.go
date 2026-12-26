package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.starlark.net/starlark"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Session is one session's run of a set: every plugin's self, the values the
// plugins publish, their timers and their faults.
//
// A session's projection owner is its only caller, so its methods run one at
// a time and the state needs no lock.
type Session struct {
	set       *Set
	instances []*instance
	// published are the values the plugins publish, by "<plugin>.<key>".
	published map[string]starlark.Value
	// changed says a call changed what a render reads.
	changed bool
	// renames are the names the plugins asked for, in the order they asked.
	// The host takes them after the call and applies them off the owner, so
	// a handler never waits on the session's store, and one plugin's name
	// never displaces another's.
	renames []Rename
}

// Rename is one name a plugin asked the host to apply.
type Rename struct {
	// Plugin names the plugin that asked, so a refusal reaches it.
	Plugin string
	// Name is the requested name, already validated.
	Name string
}

// TakeRenames returns the pending names and clears them, oldest first.
//
// It runs on the session's owner, where every call into the plugins runs:
// the pending names are the projection's state, and the host takes them
// before the owner is released.
func (s *Session) TakeRenames() []Rename {
	if len(s.renames) == 0 {
		return nil
	}
	pending := s.renames
	s.renames = nil
	return pending
}

// RefuseRename faults the plugin whose rename the session refused, with the
// refusal as the diagnostic. It runs on the owner.
func (s *Session) RefuseRename(pending Rename, message string) {
	for _, inst := range s.instances {
		if inst.plugin.name == pending.Plugin {
			s.fault(inst, errors.New(message))
			return
		}
	}
}

// instance is one plugin's state in a session.
type instance struct {
	plugin *plugin
	self   map[string]starlark.Value
	// due is when each of the plugin's timers runs next.
	due []time.Time
	// fault is why the plugin stopped, nil while it runs.
	fault *protocol.Diagnostic
}

// View is what a call into a plugin reads of its session: the state the host
// assembled, the size of the view it renders into, and the other sessions the
// host serves.
type View struct {
	State         client.State
	Width, Height int
	// Siblings are the other sessions on the connection, empty when the host
	// renders one session alone.
	//
	// A row is built from that session's own state by the host that owns
	// it, and carries what a sibling's chrome needs to draw it: no
	// conversation, no tool arguments, no asks.
	Siblings []Sibling
}

// Sibling is one other session as a plugin reads it.
type Sibling struct {
	// ID is the session's id.
	ID string
	// Dir is the directory the session works in, as its header names it.
	Dir string
	// Focus is the repository root the session's writes land in, empty when
	// it works where it was opened.
	Focus string
	// Branch is the branch checked out at the focus root, empty when the
	// host has no repository to report.
	Branch string
	// Linked says the focus root is a linked worktree.
	Linked bool
	// Run reports a run under way, and Phase says where it is.
	Run   bool
	Phase string
	// Admission is whether the session takes a prompt.
	Admission string
	// Model is the chat model the session runs.
	Model string
}

// Session starts a session's run of the set: each plugin's self at the
// values it declared, nothing published, no timer scheduled.
func (s *Set) Session() *Session {
	session := &Session{set: s, published: map[string]starlark.Value{}}
	for _, p := range s.plugins {
		session.instances = append(session.instances, &instance{
			plugin: p,
			self:   maps.Clone(p.state),
			due:    make([]time.Time, len(p.timers)),
		})
	}
	return session
}

// Render renders every slot a plugin owns, and answers the plugins'
// diagnostics beside them. A plugin that faults, now or before, renders its
// slots empty: its output replaces the built-in chrome either way, and an
// empty slot says the plugin stopped where a fallback would hide it.
func (s *Session) Render(view View) (map[string]protocol.Slot, []protocol.Diagnostic) {
	if len(s.set.owners) == 0 {
		return nil, s.Diagnostics()
	}
	slots := make(map[string]protocol.Slot, len(s.set.owners))
	ui := s.uiState(view)
	for _, o := range s.set.owners {
		inst := s.instances[o.plugin]
		if inst.fault != nil {
			continue
		}
		result, err := s.call(inst, phaseRender, o.render, ui.value(s))
		var lines []protocol.Line
		if err == nil {
			lines, err = linesOf(result)
		}
		if err != nil {
			s.fault(inst, err)
			continue
		}
		slots[o.slot] = protocol.Slot{Lines: lines}
	}
	// A plugin that faulted partway through the pass had rendered its
	// earlier slots: they go empty with the rest.
	for _, o := range s.set.owners {
		if s.instances[o.plugin].fault != nil {
			slots[o.slot] = protocol.Slot{Lines: []protocol.Line{}}
		}
	}
	return slots, s.Diagnostics()
}

// Diagnostics are the files that failed to load and the plugins that
// faulted, in file-name order.
func (s *Session) Diagnostics() []protocol.Diagnostic {
	out := s.set.Diagnostics()
	for _, inst := range s.instances {
		if inst.fault != nil {
			out = append(out, *inst.fault)
		}
	}
	return out
}

// Availability says which plugin intents can run: all of them, but a faulted
// plugin's.
func (s *Session) Availability() map[string]protocol.Availability {
	out := map[string]protocol.Availability{}
	for _, inst := range s.instances {
		for id := range inst.plugin.intents {
			availability := protocol.Availability{Enabled: true}
			if inst.fault != nil {
				availability = protocol.Availability{Reason: fmt.Sprintf("the %s plugin stopped: %s", inst.plugin.name, inst.fault.Message)}
			}
			out[IntentPrefix+inst.plugin.name+"."+id] = availability
		}
	}
	return out
}

// LivePanel identifies the slot a successful panel intent opens.
func (s *Session) LivePanel(id string) *protocol.Panel {
	_, decl, ok := s.intent(id)
	if ok && decl.panel && decl.slash == nil {
		return &protocol.Panel{Title: decl.title, Slot: id}
	}
	return nil
}

// Intent runs a plugin intent's handler with its arguments, and reports
// whether it changed what a render reads. A handler that faults is not a
// refusal: the intent was the plugin's to run, and the fault is reported where
// every plugin failure is, in the diagnostics.
func (s *Session) Intent(id string, raw json.RawMessage, view View) (bool, *protocol.Error) {
	inst, decl, ok := s.intent(id)
	if !ok {
		return false, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownIntent, "no plugin declares the intent %q", id)
	}
	if inst.fault != nil {
		return false, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "the %s plugin stopped: %s", inst.plugin.name, inst.fault.Message)
	}
	if decl.slash != nil {
		// The host runs a slash command's registered command, off the
		// owner: reaching here would mean a path that starts a process
		// where the plugins run.
		return false, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "the intent %q runs a registered command, which only a person's slash command invokes", id)
	}
	args, rerr := decodeArgs(id, decl.args, raw)
	if rerr != nil {
		return false, rerr
	}
	if decl.panel {
		return false, nil
	}
	s.changed = false
	if _, err := s.call(inst, phaseHandler, decl.call, s.uiState(view).value(s), args); err != nil {
		s.fault(inst, err)
	}
	return s.changed, nil
}

// SlashCall is a registered CLI command a slash command asks the host to
// run.
type SlashCall struct {
	// Command names the registry entry.
	Command string
	// Args are the registry arguments: the plugin's fixed ones, and the
	// typed value bound to the argument it declared.
	Args map[string]any
}

// SlashRun is what a slash command's intent asks of the host.
type SlashRun struct {
	// Call is the registered command and its arguments, run when Handled is
	// set and no error is returned.
	Call SlashCall
	// Commands replaces Call when a renderer consumes JSON results.
	Commands []string
	// Handled reports that the intent is a slash command's.
	Handled bool
	// Changed reports that the before-handler changed what a render reads:
	// it wrote the plugin's state, published a value, or faulted.
	Changed bool
}

// SlashIntent reads id as a slash command's intent and builds the
// registered-command call it asks for, or reports Handled false when the
// intent is an ordinary handler's.
//
// It runs on the session's owner, where every call into the plugins runs, and
// starts nothing: the host runs the command off the owner, so a long command
// never holds the view's rendering. The typed arguments are checked against
// the intent's own schema here, and the registry's schema is the host's check.
func (s *Session) SlashIntent(id string, raw json.RawMessage, view View) (SlashRun, *protocol.Error) {
	inst, decl, ok := s.intent(id)
	if !ok || decl.slash == nil {
		return SlashRun{}, nil
	}
	if inst.fault != nil {
		return SlashRun{Handled: true}, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "the %s plugin stopped: %s", inst.plugin.name, inst.fault.Message)
	}
	args, rerr := decodeArgs(id, decl.args, raw)
	if rerr != nil {
		return SlashRun{Handled: true}, rerr
	}
	if decl.slash.render != nil {
		return SlashRun{Handled: true, Commands: slices.Clone(decl.slash.commands)}, nil
	}
	call := SlashCall{Command: decl.slash.commands[0], Args: maps.Clone(decl.slash.fixed)}
	if call.Args == nil {
		call.Args = map[string]any{}
	}
	if decl.slash.arg != "" {
		dict, ok := args.(*starlark.Dict)
		if !ok {
			return SlashRun{Handled: true}, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataViewArgsInvalid, "%s: the arguments are not an object", id)
		}
		value, _, _ := dict.Get(starlark.String(decl.slash.arg))
		text, _ := starlark.AsString(value)
		if strings.TrimSpace(text) == "" {
			return SlashRun{Handled: true}, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataViewArgsInvalid, "%s: %s needs a value", id, decl.slash.arg)
		}
		call.Args[decl.slash.arg] = text
	}
	// The before-handler runs on the owner, before the host starts the
	// command: it is where a plugin names the session, or records what it
	// is about to run. A handler that faults stops the command. Its effect
	// is the run's too, so the view re-renders when it wrote state or
	// faulted.
	s.changed = false
	if decl.slash.before != nil {
		typed := ""
		if decl.slash.arg != "" {
			typed, _ = call.Args[decl.slash.arg].(string)
		}
		if _, err := s.call(inst, phaseHandler, decl.slash.before, s.uiState(view).value(s), starlark.String(typed)); err != nil {
			s.fault(inst, err)
			return SlashRun{Handled: true, Changed: s.changed}, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable,
				"%s: the before-handler failed: %v", id, err)
		}
	}
	return SlashRun{Call: call, Handled: true, Changed: s.changed}, nil
}

// intent finds a plugin intent by its full id.
func (s *Session) intent(id string) (*instance, intentDecl, bool) {
	rest, ok := strings.CutPrefix(id, IntentPrefix)
	if !ok {
		return nil, intentDecl{}, false
	}
	name, local, ok := strings.Cut(rest, ".")
	if !ok {
		return nil, intentDecl{}, false
	}
	for _, inst := range s.instances {
		if inst.plugin.name == name {
			decl, ok := inst.plugin.intents[local]
			return inst, decl, ok
		}
	}
	return nil, intentDecl{}, false
}

// call runs one of a plugin's functions with self first, under the set's
// limits.
func (s *Session) call(inst *instance, ph phase, fn starlark.Callable, args ...starlark.Value) (starlark.Value, error) {
	thread, done := s.set.thread(inst.plugin.file, &call{phase: ph, set: s.set, session: s, instance: inst})
	defer done()
	me := &self{session: s, instance: inst, writable: ph == phaseHandler}
	return starlark.Call(thread, fn, append(starlark.Tuple{me}, args...), nil)
}

// fault stops a plugin for the session: its slots go empty, its timers stop,
// and its intents turn unavailable, with a diagnostic naming where it failed.
func (s *Session) fault(inst *instance, err error) {
	d := diagnosticOf(inst.plugin.file, err)
	inst.fault = &d
	s.changed = true
}

// publishQuota is the distinct keys one plugin may hold in the published
// values: a timer that publishes a fresh key every tick would otherwise grow
// the pub dict without bound, and the owner that rebuilds it on every call
// would slow with the session's age.
const publishQuota = 1024

// mayPublish says whether the plugin name may add key to the published
// values: a key the plugin already publishes always fits, and a new one does
// only while the plugin holds fewer than its quota.
func (s *Session) mayPublish(name, key string) bool {
	if _, ok := s.published[name+"."+key]; ok {
		return true
	}
	n := 0
	for k := range s.published {
		if strings.HasPrefix(k, name+".") {
			n++
		}
	}
	return n < publishQuota
}

// store writes a value into a plugin's self or the published values, and
// notes a change when the value differs from what was there.
func (s *Session) store(m map[string]starlark.Value, key string, value starlark.Value) {
	if old, ok := m[key]; ok {
		if equal, err := starlark.Equal(old, value); err == nil && equal {
			return
		}
	}
	m[key] = value
	s.changed = true
}

// linesOf reads what a render returned: a line, a list of lines, or None for
// none.
func linesOf(v starlark.Value) ([]protocol.Line, error) {
	switch v := v.(type) {
	case starlark.NoneType:
		return []protocol.Line{}, nil
	case *line:
		return []protocol.Line{v.line}, nil
	case starlark.Indexable:
		lines := make([]protocol.Line, 0, v.Len())
		for i := range v.Len() {
			l, ok := v.Index(i).(*line)
			if !ok {
				return nil, fmt.Errorf("render returned a list holding %s, where lines go", v.Index(i).Type())
			}
			lines = append(lines, l.line)
		}
		return lines, nil
	}
	return nil, fmt.Errorf("render returns a line, a list of lines or None, not %s", v.Type())
}

// decodeArgs checks an intent's arguments strictly against what it declares
// — every declared argument, of its type, and nothing else — and decodes them
// into the dict its handler reads.
func decodeArgs(id string, types map[string]string, raw json.RawMessage) (starlark.Value, *protocol.Error) {
	invalid := func(format string, args ...any) *protocol.Error {
		return protocol.Errorf(protocol.CodeInvalidParams, protocol.DataViewArgsInvalid, "%s: "+format, append([]any{id}, args...)...)
	}
	fields := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &fields); err != nil {
			return nil, invalid("the arguments are not an object")
		}
	}
	for name := range fields {
		if _, ok := types[name]; !ok {
			return nil, invalid("takes no argument %q", name)
		}
	}
	for name, kind := range types {
		value, ok := fields[name]
		if !ok {
			return nil, invalid("takes the argument %q", name)
		}
		if !isJSONType(value, kind) {
			return nil, invalid("the argument %q is not a %s", name, kind)
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, invalid("%v", err)
	}
	args, err := decodeJSON(nil, encoded)
	if err != nil {
		return nil, invalid("%v", err)
	}
	args.Freeze()
	return args, nil
}

// isJSONType reports that a JSON value has one of the types an intent's
// argument may take.
func isJSONType(raw json.RawMessage, kind string) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return false
	}
	switch v := value.(type) {
	case string:
		return kind == "string"
	case bool:
		return kind == "boolean"
	case json.Number:
		if kind == "number" {
			return true
		}
		_, err := v.Int64()
		return kind == "integer" && err == nil
	}
	return false
}
