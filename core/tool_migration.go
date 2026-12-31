package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// ToolMigration maps a recorded tool to a linked tool during restore.
// Both classes must be set to permit that exact change in the header.
// RewriteArgs receives the original arguments on every replay. It must
// be deterministic and have no side effects. When From == To, return
// (nil, nil) for a current-format call to replay it without migration.
type ToolMigration struct {
	From, To           string
	FromClass, ToClass ToolKind
	RewriteArgs        func(json.RawMessage) (json.RawMessage, error)
}

var coreToolMigrations = []ToolMigration{
	{From: "subscribe_feed", To: FeedsToolName, FromClass: ClassReadOnly, ToClass: ClassReadOnly, RewriteArgs: rewriteSubscribeFeedArgs},
	{From: "cancel_job", To: JobsToolName, FromClass: ClassReadOnly, ToClass: ClassSideEffecting, RewriteArgs: rewriteCancelJobArgs},
	{From: JobsToolName, To: JobsToolName, FromClass: ClassReadOnly, ToClass: ClassSideEffecting, RewriteArgs: rewriteListArgs},
}

func rewriteSubscribeFeedArgs(raw json.RawMessage) (json.RawMessage, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return nil, fmt.Errorf("expected a subscription object")
	}
	if v, ok := args["action"]; ok {
		var action string
		if json.Unmarshal(v, &action) != nil || action != "subscribe" {
			return nil, fmt.Errorf("conflicting subscription action")
		}
	}
	args["action"] = json.RawMessage(`"subscribe"`)
	return json.Marshal(args)
}

func rewriteCancelJobArgs(raw json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Job string `json:"job"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"action": "cancel", "job": a.Job})
}

func rewriteListArgs(raw json.RawMessage) (json.RawMessage, error) {
	var args map[string]json.RawMessage
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
	}
	if len(args) != 0 {
		return nil, nil
	}
	return json.RawMessage(`{"action":"list"}`), nil
}

func (s *Session) indexToolMigrations() error {
	for _, m := range s.opts.ToolMigrations {
		for _, name := range []string{m.From, m.To} {
			if _, reserved := coreToolNames[name]; reserved {
				return fmt.Errorf("poo: cannot register a migration for core tool %q", name)
			}
		}
	}
	migrations := slices.Clone(s.opts.ToolMigrations)
	for _, m := range coreToolMigrations {
		if _, linked := s.opts.Tools[m.To]; linked {
			migrations = append(migrations, m)
		}
	}
	for _, m := range migrations {
		if s.toolMigrations == nil {
			s.toolMigrations = make(map[string]ToolMigration)
		}
		if m.From == "" || m.To == "" {
			return fmt.Errorf("poo: a tool migration needs both tool names")
		}
		if _, ok := s.toolMigrations[m.From]; ok {
			return fmt.Errorf("poo: duplicate migration from tool %q", m.From)
		}
		// A rename goes directly from an unlinked name to a linked one,
		// so no intermediate name can form a chain or a cycle.
		if _, linked := s.opts.Tools[m.To]; !linked {
			return fmt.Errorf("poo: migration from %q targets unlinked tool %q", m.From, m.To)
		}
		if _, linked := s.opts.Tools[m.From]; linked && m.From != m.To {
			return fmt.Errorf("poo: cannot migrate the linked tool %q", m.From)
		}
		if (m.FromClass == "") != (m.ToClass == "") {
			return fmt.Errorf("poo: migration from %q must specify both classes or neither", m.From)
		}
		if m.FromClass != "" && (!m.FromClass.valid() || !m.ToClass.valid()) {
			return fmt.Errorf("poo: migration from %q has invalid classes %q to %q", m.From, m.FromClass, m.ToClass)
		}
		s.toolMigrations[m.From] = m
	}
	return nil
}

// planReplay prepares both pending calls and the calls behind live asks.
// The original tool.call stays on disk, so another crash will still use
// its class to decide whether an effect can be repeated.
func (s *Session) planReplay(ctx context.Context, call PlannedCall, messageOnlyClass ToolKind, index int, jobs []string) callPlan {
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
			if m.From == m.To && args == nil {
				migrate = false
				if messageOnlyClass.valid() {
					call.Class = messageOnlyClass
				}
			} else {
				tool.Arguments = args
			}
		}
	}
	plan := s.planOneCall(ctx, call.Handle, index, tool, false, false, jobs)
	plan.replayed = true
	class := call.Class
	if migrate && class == "" {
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
