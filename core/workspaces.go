package core

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"github.com/sdougbrown/poo/core/prompt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sdougbrown/poo/internal/jsonutil"
)

const WorkspacesToolName = "workspaces"

// WorkspaceOptions lets a profile opt into local folders and specific environment keys.
type WorkspaceOptions struct {
	Enabled bool                         `json:"enabled"`
	Presets map[string]map[string]string `json:"presets,omitempty"`
}

// Workspace describes a local directory, not a permission grant.
type Workspace struct {
	Name        string `json:"name"`
	Path        string `json:"path,omitempty"`
	Preset      string `json:"preset,omitempty"`
	Description string `json:"description,omitempty"`
}

// WorkspaceRemovedRecord releases a name.
type WorkspaceRemovedRecord struct {
	RecordMeta
	Name string `json:"name"`
}

// WorkspaceSavedRecord binds a name to a local directory.
type WorkspaceSavedRecord struct {
	RecordMeta
	Workspace
}

//go:embed workspaces.md
var workspaceSectionText string
var workspaceSection = prompt.MustCompile(WorkspacesToolName, workspaceSectionText, nil)

func (workspaceTool) PromptSection(env prompt.Env) string { return workspaceSection.Render(env) }

type workspaceTool struct{ session *Session }
type workspaceCall struct {
	Action string `json:"action"`
	Workspace
}

func (t workspaceTool) Spec() ToolSpec {
	return ToolSpec{Name: WorkspacesToolName, Class: ClassSideEffecting, Description: "Save, list, inspect or remove local workspace names.", Schema: json.RawMessage(`{"type":"object","properties":{
 "action":{"type":"string","enum":["save","list","inspect","remove"]},
 "name":{"type":"string"},"path":{"type":"string","description":"Absolute local directory on save."},
 "description":{"type":"string","maxLength":160},
 "preset":{"type":"string","description":"Name of a Bash environment preset in the profile. Never pass environment values."}
 },"required":["action"],"additionalProperties":false}`)}
}
func (c workspaceCall) CallAction() string { return c.Action }
func (c workspaceCall) CallClass() ToolKind {
	if c.Action == "list" || c.Action == "inspect" {
		return ClassReadOnly
	}
	return ClassSideEffecting
}
func (c workspaceCall) Summary() string {
	return strings.TrimSpace(c.Action + " workspace " + c.summary())
}
func (w Workspace) summary() string {
	if w.Path == "" {
		return w.Name
	}
	text := fmt.Sprintf("%s → %q", w.Name, w.Path)
	if w.Preset != "" {
		text += " (preset: " + w.Preset + ")"
	}
	if w.Description != "" {
		text += " — " + w.Description
	}
	return text
}

var workspaceKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

func (w Workspace) validate(options *WorkspaceOptions) error {
	if !filepath.IsAbs(w.Path) || strings.ContainsAny(w.Path, "\x00\n\r") {
		return InvalidArgsf("workspaces: use an absolute local path")
	}
	if utf8.RuneCountInString(w.Description) > 160 || strings.IndexFunc(w.Description, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return InvalidArgsf("workspaces: use a short one-line description")
	}
	if w.Preset != "" {
		if _, ok := options.Presets[w.Preset]; !ok {
			return InvalidArgsf("unknown workspace preset %q", w.Preset)
		}
	}
	for k, v := range options.Presets[w.Preset] {
		if !workspaceKey.MatchString(k) || strings.IndexByte(v, 0) >= 0 {
			return InvalidArgsf("workspaces: invalid or disallowed environment key %q", k)
		}
	}
	return nil
}
func (t workspaceTool) Prepare(raw json.RawMessage, _ PrepareEnv) (Prepared, error) {
	var c workspaceCall
	if err := jsonutil.DecodeStrict(raw, &c); err != nil {
		return nil, InvalidArgsf("workspaces: %v", err)
	}
	if c.Action != "list" && (len(c.Name) > MaxScriptNameLen || !scriptNamePattern.MatchString(c.Name)) {
		return nil, InvalidArgsf("workspaces: invalid workspace name")
	}
	if c.Action != "save" && (c.Path != "" || c.Preset != "" || c.Description != "") {
		return nil, InvalidArgsf("workspaces: only save takes path, preset or description")
	}
	switch c.Action {
	case "save":
		if err := c.validate(t.session.opts.Workspaces); err != nil {
			return nil, err
		}
	case "list", "inspect", "remove":
	default:
		return nil, InvalidArgsf("workspaces: unknown action")
	}
	return c, nil
}
func (s *Session) workspaceListLocked() string {
	var b strings.Builder
	if len(s.workspaces) == 0 {
		b.WriteString("No saved workspaces.")
	} else {
		b.WriteString("Saved workspaces:")
	}
	for _, name := range slices.Sorted(maps.Keys(s.workspaces)) {
		b.WriteString("\n- " + s.workspaces[name].summary())
	}
	if presets := s.opts.Workspaces.Presets; len(presets) > 0 {
		b.WriteString("\nPresets: " + strings.Join(slices.Sorted(maps.Keys(presets)), ", "))
	}
	return b.String()
}
func (s *Session) applyWorkspace(record Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.Workspaces == nil || !s.opts.Workspaces.Enabled {
		return
	}
	if s.workspaces == nil {
		s.workspaces = make(map[string]Workspace)
	}
	switch r := record.(type) {
	case *WorkspaceRemovedRecord:
		delete(s.workspaces, r.Name)
	case *WorkspaceSavedRecord:
		s.workspaces[r.Name] = r.Workspace
	}
	s.workspaceNotice = true
}
func (t workspaceTool) Call(ctx context.Context, in Prepared, _ ToolEnv) (ToolResult, error) {
	c, ok := in.(workspaceCall)
	if !ok {
		return ToolResult{}, InvalidArgsf("workspaces: the call was not prepared")
	}
	s := t.session
	if c.Action == "list" {
		s.mu.Lock()
		defer s.mu.Unlock()
		return ToolResult{Text: s.workspaceListLocked()}, nil
	}
	// Serialize mutations with their records, as for saved scripts.
	if c.Action != "inspect" {
		select {
		case s.scriptMu <- struct{}{}:
			defer func() { <-s.scriptMu }()
		case <-ctx.Done():
			return ToolResult{}, ctx.Err()
		}
	}
	if c.Action != "save" {
		s.mu.Lock()
		w, ok := s.workspaces[c.Name]
		s.mu.Unlock()
		if !ok {
			return ToolResult{Text: "Unknown workspace: " + c.Name, IsError: true}, nil
		}
		if c.Action == "inspect" {
			return ToolResult{Text: w.summary()}, nil
		}
	}
	var rec Record = &WorkspaceSavedRecord{RecordMeta: NewRecordMeta("workspace.saved"), Workspace: c.Workspace}
	if c.Action == "remove" {
		rec = &WorkspaceRemovedRecord{RecordMeta: NewRecordMeta("workspace.removed"), Name: c.Name}
	}
	if err := s.write(ctx, rec); err != nil {
		return ToolResult{}, err
	}
	s.applyWorkspace(rec)
	return ToolResult{Text: rec.Meta().Record + ": " + c.summary()}, nil
}

type workspaceTarget struct {
	pathKey     string
	defaultRoot bool
}

var workspaceTargets = map[string]workspaceTarget{"bash": {}, "read": {pathKey: "path"}, "edit": {pathKey: "path"}, "write": {pathKey: "path"}, "grep": {pathKey: "path", defaultRoot: true}}

func (target workspaceTarget) schema(raw json.RawMessage) json.RawMessage {
	var schema map[string]any
	if json.Unmarshal(raw, &schema) != nil {
		return raw
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return raw
	}
	description := "Saved workspace for this call only."
	if target.pathKey == "" {
		description = "Start Bash in this workspace with its environment preset for this call only."
	} else if path, ok := props[target.pathKey].(map[string]any); ok {
		if target.defaultRoot {
			path["description"] = "File or directory to search. With a workspace, use a relative path or omit it to search the workspace root. Otherwise, the default is the working directory and ~/ expands to home."
		} else {
			base, _ := path["description"].(string)
			path["description"] = base + " With a workspace, use a path relative to its root."
		}
	}
	props["workspace"] = map[string]any{"type": "string", "description": description}
	data, _ := json.Marshal(schema)
	return data
}
func (s *Session) workspaceArgs(tool string, raw json.RawMessage, env *PrepareEnv) (json.RawMessage, error) {
	target, enabled := workspaceTargets[tool]
	if !enabled || !s.workspaceEnabled() {
		return raw, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return raw, nil
	}
	value, ok := fields["workspace"]
	if !ok {
		return raw, nil
	}
	var name string
	if json.Unmarshal(value, &name) != nil || name == "" {
		return nil, InvalidArgsf("%s: expected a workspace name", tool)
	}
	s.mu.Lock()
	w, found := s.workspaces[name]
	s.mu.Unlock()
	if !found {
		return nil, InvalidArgsf("%s: unknown workspace %q", tool, name)
	}
	if err := w.validate(s.opts.Workspaces); err != nil {
		return nil, err
	}
	delete(fields, "workspace")
	if target.pathKey == "" {
		env.Workspace = &w
		if w.Preset != "" {
			env.WorkspaceEnv = maps.Clone(s.opts.Workspaces.Presets[w.Preset])
		}
	} else {
		path := ""
		if target.defaultRoot {
			path = "."
		}
		if p, ok := fields[target.pathKey]; ok && json.Unmarshal(p, &path) != nil {
			return nil, InvalidArgsf("%s: invalid workspace path", tool)
		}
		if !filepath.IsLocal(path) {
			return nil, InvalidArgsf("%s: use a relative path within the workspace", tool)
		}
		// Keep the original working directory for every permission and root check.
		fields[target.pathKey], _ = json.Marshal(filepath.Join(w.Path, path))
	}
	return json.Marshal(fields)
}
func (s *Session) workspaceEnabled() bool {
	return s.opts.Workspaces != nil && s.opts.Workspaces.Enabled
}
