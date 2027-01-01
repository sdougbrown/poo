package core

import (
	"errors"
	"fmt"
)

// errWorkspaceRelativeRefused marks a refusal that stays true while the
// session selects a remote workspace by default. A feed supervisor treats
// the refusal as terminal instead of retrying the same attempt.
var errWorkspaceRelativeRefused = errors.New("unsupported with remote workspace")

// workspaceDisposition says how a tool or process surface behaves when a
// remote workspace is selected.
type workspaceDisposition string

const (
	// workspaceRouted surfaces run through the remote seam when a remote
	// workspace is selected.
	workspaceRouted workspaceDisposition = "routed"
	// workspaceRefused surfaces depend on the local working directory and
	// are refused before their local runner when a remote workspace is
	// selected.
	workspaceRefused workspaceDisposition = "refused"
	// workspacePreserved surfaces are management, network-only or native
	// support and stay available beside a remote workspace.
	workspacePreserved workspaceDisposition = "preserved"
	// workspaceConditional surfaces keep their management actions and
	// refuse only the workspace-dependent actions.
	workspaceConditional workspaceDisposition = "conditional"
)

type workspaceSurfaceEntry struct {
	name     string
	kind     workspaceDisposition
	detail   string
	toolName bool
}

// workspaceSurfaceInventory is the disposition inventory for the process
// and file surfaces in a session. Routed tools travel through the remote
// seam. Refused surfaces have a local runner only and stop before it when
// a remote workspace is selected. Preserved surfaces are management,
// history, network-only and support tools outside the checkout inventory.
var workspaceSurfaceInventory = []workspaceSurfaceEntry{
	{name: "bash", toolName: true, kind: workspaceRouted, detail: "Bash tool and saved scripts"},
	{name: "read", toolName: true, kind: workspaceRouted, detail: "file read"},
	{name: "write", toolName: true, kind: workspaceRouted, detail: "file write"},
	{name: "edit", toolName: true, kind: workspaceRouted, detail: "file edit"},
	{name: "grep", toolName: true, kind: workspaceRouted, detail: "tree search; its Git subprocess runs on the host beside grep"},
	{name: "patch", toolName: true, kind: workspaceRouted, detail: "patch application (remote-only workspace selection)"},
	{name: "codegraph", toolName: true, kind: workspaceRouted, detail: "tree-only codegraph; no local language server is launched for a remote call"},
	{name: "call_cli", toolName: true, kind: workspaceRefused, detail: "CLI registry dispatcher runs a local process"},
	{name: "direct CLI entry", kind: workspaceRefused, detail: "a registered CLI entry tool runs a local process (dynamic; LocalWorkspaceSurfaceTool)"},
	{name: "call_mcp", toolName: true, kind: workspaceRefused, detail: "MCP calls reach a separately launched local server"},
	{name: "ad-hoc command feed", kind: workspaceRefused, detail: "commands and their filters run in the local working directory"},
	{name: "command feed subscription", kind: workspaceRefused, detail: "workspace-relative file and command feeds run locally"},
	{name: "hook command probe", kind: workspaceRefused, detail: "a command probe associated with a remote invocation"},
	{name: "nested call", kind: workspaceRouted, detail: "nested calls plan through the same seam and cannot bypass routing"},
	{name: "workspaces", toolName: true, kind: workspacePreserved, detail: "workspace management (save/list/inspect/remove)"},
	{name: "scripts", toolName: true, kind: workspacePreserved, detail: "script management"},
	{name: "jobs", toolName: true, kind: workspacePreserved, detail: "job management"},
	{name: "history", toolName: true, kind: workspacePreserved, detail: "record history"},
	{name: "finish", toolName: true, kind: workspacePreserved, detail: "typed result"},
	{name: "find_tool", toolName: true, kind: workspacePreserved, detail: "catalog search"},
	{name: "fetch", toolName: true, kind: workspacePreserved, detail: "network-only fetch"},
	{name: "codemode", toolName: true, kind: workspacePreserved, detail: "orchestration; its nested effects take the routed/refused path"},
	{name: "feeds", toolName: true, kind: workspaceConditional, detail: "management stays; command/workspace-dependent subscriptions refuse"},
}

// workspaceDispositions returns the tool-name disposition map derived from
// the inventory, so the table and the dispatch check cannot disagree.
func workspaceDispositions() map[string]workspaceDisposition {
	out := make(map[string]workspaceDisposition, len(workspaceSurfaceInventory))
	for _, entry := range workspaceSurfaceInventory {
		if entry.toolName {
			out[entry.name] = entry.kind
		}
	}
	return out
}

// defaultRemoteWorkspace returns the remote workspace a workspace-dependent
// surface uses when it cannot name one itself and the session selects one
// by default.
func (s *Session) defaultRemoteWorkspace() (string, bool) {
	if s.opts.Workspaces == nil {
		return "", false
	}
	name := s.opts.Workspaces.Default
	if name == "" {
		return "", false
	}
	if _, ok := s.opts.Workspaces.Remotes[name]; !ok {
		return "", false
	}
	return name, true
}

// workspaceSurfaceLabel names the local surface for a refusal. A dynamic
// tool (a direct CLI entry) declares its own label through
// LocalWorkspaceSurfaceTool; the static inventory covers the rest.
func workspaceSurfaceLabel(tool string, implementation Tool) (string, bool) {
	if implementation != nil {
		if local, ok := implementation.(LocalWorkspaceSurfaceTool); ok {
			return local.LocalWorkspaceSurface(), true
		}
	}
	switch workspaceDispositions()[tool] {
	case workspaceRefused:
		return "the " + tool + " surface", true
	}
	return "", false
}

// refuseUnsupportedRemoteSurface returns the refusal for a local surface
// when a remote workspace is selected by default. A workspace target is
// routed by workspaceArgs, so it never receives this refusal.
func (s *Session) refuseUnsupportedRemoteSurface(tool string, implementation Tool) error {
	name, remote := s.defaultRemoteWorkspace()
	if !remote {
		return nil
	}
	label, refused := workspaceSurfaceLabel(tool, implementation)
	if !refused {
		return nil
	}
	return InvalidArgsf("%s: unsupported with remote workspace %q: %s runs on the local working directory", tool, name, label)
}

// refuseWorkspaceRelativeFeed returns the refusal shared by feed
// subscriptions and feed attempts when a remote workspace is selected by
// default. The caller adds the tool prefix where its message needs one.
func (s *Session) refuseWorkspaceRelativeFeed(what string) error {
	name, remote := s.defaultRemoteWorkspace()
	if !remote {
		return nil
	}
	return fmt.Errorf("%s is %w %q", what, errWorkspaceRelativeRefused, name)
}

// refuseWorkspaceSubscription returns the refusal for a prepared feed
// subscription whose action depends on the local working directory while a
// remote workspace is selected by default. It runs while the call is
// prepared, before before-tool hooks can run a local command probe.
func (s *Session) refuseWorkspaceSubscription(prepared Prepared) error {
	p, ok := prepared.(*feedsPrepared)
	if !ok || p.action != "subscribe" {
		return nil
	}
	if p.sub.adHoc {
		return s.refuseWorkspaceRelativeFeed("an ad-hoc command feed")
	}
	if spec, ok := s.optionalFeeds[p.sub.feed]; ok && spec.WorkspaceDependent {
		return s.refuseWorkspaceRelativeFeed(fmt.Sprintf("the feed %q", p.sub.feed))
	}
	return nil
}
