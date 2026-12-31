package core

import "testing"

// TestWorkspaceSurfaceInventoryCoversTheProcessAndFileSurfaces pins the
// disposition inventory. Every routed target and every refused local
// surface from the finding 5 list needs one disposition. Every management
// or support surface kept beside a remote workspace needs one too.
func TestWorkspaceSurfaceInventoryCoversTheProcessAndFileSurfaces(t *testing.T) {
	want := map[string]workspaceDisposition{
		"bash":                      workspaceRouted,
		"read":                      workspaceRouted,
		"write":                     workspaceRouted,
		"edit":                      workspaceRouted,
		"grep":                      workspaceRouted,
		"patch":                     workspaceRouted,
		"codegraph":                 workspaceRouted,
		"nested call":               workspaceRouted,
		"call_cli":                  workspaceRefused,
		"direct CLI entry":          workspaceRefused,
		"call_mcp":                  workspaceRefused,
		"ad-hoc command feed":       workspaceRefused,
		"command feed subscription": workspaceRefused,
		"hook command probe":        workspaceRefused,
		"workspaces":                workspacePreserved,
		"scripts":                   workspacePreserved,
		"jobs":                      workspacePreserved,
		"history":                   workspacePreserved,
		"finish":                    workspacePreserved,
		"find_tool":                 workspacePreserved,
		"fetch":                     workspacePreserved,
		"codemode":                  workspacePreserved,
		"feeds":                     workspaceConditional,
	}
	seen := map[string]workspaceDisposition{}
	for _, entry := range workspaceSurfaceInventory {
		if entry.name == "" || entry.kind == "" {
			t.Errorf("inventory entry %+v is incomplete", entry)
		}
		if _, dup := seen[entry.name]; dup {
			t.Errorf("inventory names %q twice", entry.name)
		}
		seen[entry.name] = entry.kind
	}
	for name, kind := range want {
		got, ok := seen[name]
		if !ok {
			t.Errorf("inventory is missing %q", name)
			continue
		}
		if got != kind {
			t.Errorf("inventory %s disposition = %q, want %q", name, got, kind)
		}
	}
	dispositions := workspaceDispositions()
	if dispositions["call_cli"] != workspaceRefused || dispositions["call_mcp"] != workspaceRefused || dispositions["read"] != workspaceRouted {
		t.Errorf("derived tool dispositions = %+v", dispositions)
	}
	// The dynamic and tool-less inventory rows are not tool names: a tool
	// called "hook command probe" must not be caught by the static map.
	if _, ok := dispositions["hook command probe"]; ok {
		t.Error("a tool-less surface row leaked into the tool disposition map")
	}
}
