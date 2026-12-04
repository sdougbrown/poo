package plugin

import (
	"fmt"
	"time"

	"go.starlark.net/starlark"

	"github.com/sdougbrown/poo/client"
)

// minInterval is the shortest interval a timer may take.
const minInterval = 50 * time.Millisecond

// timer is one every(...) declaration.
type timer struct {
	interval time.Duration
	call     starlark.Callable
	// when names the condition the timer waits for; empty runs it always.
	when string
}

// everyBuiltin declares a timer: every(interval, call, when = condition?).
// The interval is a duration such as "120ms", and when names a condition of
// the intent table's, such as "run_active".
func everyBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	s, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var (
		interval string
		fn       starlark.Callable
		when     string
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "interval", &interval, "call", &fn, "when?", &when); err != nil {
		return nil, err
	}
	d, err := time.ParseDuration(interval)
	if err != nil {
		return nil, fmt.Errorf("every's interval: %w", err)
	}
	if d < minInterval {
		return nil, fmt.Errorf("every's interval %s is under the %s minimum", d, minInterval)
	}
	if when != "" && !s.conditions[when] {
		return nil, fmt.Errorf("every's when names no condition %q", when)
	}
	p.timers = append(p.timers, timer{interval: d, call: fn, when: when})
	return starlark.None, nil
}

// Start schedules every timer one interval from now: the view opened, and
// timers run only while one is.
func (s *Session) Start(now time.Time) {
	for _, inst := range s.instances {
		for i, t := range inst.plugin.timers {
			inst.due[i] = now.Add(t.interval)
		}
	}
}

// Next is when the next timer that can run is due, and zero when none is: a
// faulted plugin's timers have stopped, and a timer whose condition does not
// hold waits for a state that holds it rather than wake the owner to skip.
func (s *Session) Next(state client.State) time.Time {
	var (
		next       time.Time
		conditions map[string]any
	)
	for _, inst := range s.instances {
		if inst.fault != nil {
			continue
		}
		for i, t := range inst.plugin.timers {
			if t.when != "" {
				if conditions == nil {
					conditions = client.Conditions(state)
				}
				if conditions[t.when] != true {
					continue
				}
			}
			if next.IsZero() || inst.due[i].Before(next) {
				next = inst.due[i]
			}
		}
	}
	return next
}

// Tick runs the timers due at now whose conditions hold, and reports whether
// any changed what a render reads: a plugin's self, a published value, or a
// fault that empties a plugin's slots. A late timer runs once and is
// scheduled an interval from now, so a stalled owner never catches up in a
// burst.
func (s *Session) Tick(now time.Time, view View) bool {
	var conditions map[string]any
	var ui *uiState
	s.changed = false
	for _, inst := range s.instances {
		for i, t := range inst.plugin.timers {
			if inst.fault != nil || now.Before(inst.due[i]) {
				continue
			}
			if t.when != "" {
				if conditions == nil {
					conditions = client.Conditions(view.State)
				}
				if conditions[t.when] != true {
					continue
				}
			}
			inst.due[i] = now.Add(t.interval)
			if ui == nil {
				ui = s.uiState(view)
			}
			if _, err := s.call(inst, phaseHandler, t.call, ui.value(s)); err != nil {
				s.fault(inst, err)
			}
		}
	}
	return s.changed
}
