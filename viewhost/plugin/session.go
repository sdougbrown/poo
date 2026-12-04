package plugin

import (
	"fmt"
	"maps"

	"go.starlark.net/starlark"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Session is one session's run of a set: every plugin's self and its fault.
//
// A session's projection owner is its only caller, so its methods run one at
// a time and the state needs no lock.
type Session struct {
	set       *Set
	instances []*instance
}

// instance is one plugin's state in a session.
type instance struct {
	plugin *plugin
	self   map[string]starlark.Value
	// fault is why the plugin stopped, nil while it runs.
	fault *protocol.Diagnostic
}

// View is what a call into a plugin reads of its session: the state the host
// assembled and the size of the view it renders into.
type View struct {
	State         client.State
	Width, Height int
}

// Session starts a session's run of the set: each plugin's self at the
// values it declared.
func (s *Set) Session() *Session {
	session := &Session{set: s}
	for _, p := range s.plugins {
		session.instances = append(session.instances, &instance{plugin: p, self: maps.Clone(p.state)})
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
		result, err := s.call(inst, o.render, ui.value())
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

// call runs a plugin's render with self first, under the set's limits.
func (s *Session) call(inst *instance, fn starlark.Callable, args ...starlark.Value) (starlark.Value, error) {
	thread, done := s.set.thread(inst.plugin.file, &call{phase: phaseRender, set: s.set, session: s, instance: inst})
	defer done()
	return starlark.Call(thread, fn, append(starlark.Tuple{&self{instance: inst}}, args...), nil)
}

// fault stops a plugin for the session: its slots go empty, with a
// diagnostic naming where it failed.
func (s *Session) fault(inst *instance, err error) {
	d := diagnosticOf(inst.plugin.file, err)
	inst.fault = &d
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
