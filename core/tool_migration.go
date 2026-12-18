package core

import (
	"encoding/json"
	"fmt"
	"slices"
)

// ToolMigration maps a recorded tool to a linked tool during restore.
// Both classes must be set to permit that exact change in the header.
// RewriteArgs receives the original arguments on every replay. It must
// be deterministic and have no side effects.
type ToolMigration struct {
	From, To           string
	FromClass, ToClass ToolKind
	RewriteArgs        func(json.RawMessage) (json.RawMessage, error)
}

var coreToolMigrations []ToolMigration

func (s *Session) indexToolMigrations() error {
	for _, m := range slices.Concat(coreToolMigrations, s.opts.ToolMigrations) {
		if s.toolMigrations == nil {
			s.toolMigrations = make(map[string]ToolMigration)
		}
		if m.From == "" || m.To == "" {
			return fmt.Errorf("poo: a tool migration needs both tool names")
		}
		if _, ok := s.toolMigrations[m.From]; ok {
			return fmt.Errorf("poo: duplicate migration from tool %q", m.From)
		}
		if _, linked := s.opts.Tools[m.From]; linked && m.From != m.To {
			return fmt.Errorf("poo: cannot migrate the linked tool %q", m.From)
		}
		if (m.FromClass == "") != (m.ToClass == "") {
			return fmt.Errorf("poo: migration from %q must specify both classes or neither", m.From)
		}
		s.toolMigrations[m.From] = m
	}
	return nil
}

// planReplay prepares both pending calls and the calls behind live asks.
// The original tool.call stays on disk, so another crash will still use
// its class to decide whether an effect can be repeated.
func (s *Session) planReplay(call PlannedCall, index int, jobs []string) callPlan {
	tool := ToolCall{CallID: call.CallID, Name: call.Tool, Arguments: call.Arguments}
	m, migrate := s.toolMigrations[call.Tool]
	if migrate {
		tool.Name = m.To
		if m.RewriteArgs != nil {
			args, err := m.RewriteArgs(cloneArguments(call.Arguments))
			if err != nil {
				return callPlan{
					handle: call.Handle, index: index, call: tool, class: call.Class,
					complete: true, replayed: true,
					replayError: fmt.Errorf("cannot migrate %q to %q: %w", m.From, m.To, err),
				}
			}
			tool.Arguments = args
		}
	}
	plan := s.planOneCall(call.Handle, index, tool, false, false, jobs)
	plan.replayed = true
	class := call.Class
	if class == "" {
		class = m.FromClass
	}
	switch {
	case migrate && plan.prepareErr != nil:
		plan.replayError = plan.prepareErr
	case class == ClassReadOnly && plan.class == ClassSideEffecting:
		plan.replayError = fmt.Errorf("cannot replay the read-only %q call as a side-effecting %q call", call.Tool, tool.Name)
	}
	return plan
}
