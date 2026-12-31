package perm

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
)

// Ask is the internal view of a permission ask, paired with poo.PermissionAsk,
// the public view. It carries the policy-only context the public view leaves
// out.
//
// The ask carries what a client needs to answer it: the run that is
// waiting, the call, and why the call is being asked about. The history
// and the working directory are the model's own, and they never leave
// the process except through the evidence a decision model is asked
// about.
type Ask struct {
	// SessionID identifies the session the run belongs to.
	SessionID string `json:"session_id"`
	// RunID identifies the run that is waiting.
	RunID string `json:"run_id"`
	// AskID names the logical ask within the session.
	AskID string `json:"ask_id"`
	// Tool is the name of the tool the model called.
	Tool string `json:"tool"`
	// Action is the prepared action, when the tool names one.
	Action string `json:"action,omitempty"`
	// Summary describes the call, as the ask shows it.
	Summary string `json:"summary"`
	// Class is the tool's class: "read_only" or "side_effecting".
	Class core.ToolKind `json:"class"`
	// Reason is why the call is being asked about: "policy" or
	// "doom_loop".
	Reason core.AskReason `json:"reason"`
	// RepeatCount holds the doom loop's counts. It is set for a
	// doom-loop ask, and absent for a policy ask.
	RepeatCount *core.RepeatCounts `json:"repeat_count,omitempty"`
	// Script names the saved script definition the call resolved, when
	// the call used one.
	Script *core.ScriptRef `json:"script,omitempty"`
	// Arguments are the call's arguments, as the tool allows a decision
	// model to see them. A tool that names none exposes the raw
	// arguments the model wrote.
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// HistoryView is the model's history, for an asker that reads
	// evidence.
	HistoryView core.View `json:"-"`
	// WorkingDir is the directory the run works in.
	WorkingDir string `json:"-"`
	// Workspace is the sanitized resolved remote workspace for the call:
	// name, effective path, preset and description. It is absent for a
	// local call and never carries connection metadata.
	Workspace *core.WorkspaceProjection `json:"workspace,omitempty"`
	// Interrupted reports that an interrupt ended the activity while
	// the ask was pending. Such an ask resolves as interrupted rather
	// than cancelled.
	Interrupted bool `json:"-"`
}
