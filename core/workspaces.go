package core

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/internal/jsonutil"
)

const WorkspacesToolName = "workspaces"

// WorkspaceOptions lets a profile opt into local folders, remote bindings
// and specific environment keys.
type WorkspaceOptions struct {
	Enabled bool                         `json:"enabled,omitempty"`
	Presets map[string]map[string]string `json:"presets,omitempty"`
	// Remotes maps a workspace name to a settings-owned remote binding.
	Remotes map[string]RemoteWorkspace `json:"remotes,omitempty"`
	// Default names the workspace a call uses when it omits workspace.
	Default string `json:"default,omitempty"`
}

// Active reports whether the session offers workspace selection at all.
// A remote binding or a nonempty default enables it even when Enabled is
// false. A default-only block therefore resolves instead of falling back
// to the local directory.
func (o *WorkspaceOptions) Active() bool {
	return o != nil && (o.Enabled || len(o.Remotes) > 0 || o.Default != "")
}

// Workspace describes a local directory, not a permission grant.
type Workspace struct {
	Name        string `json:"name"`
	Path        string `json:"path,omitempty"`
	Preset      string `json:"preset,omitempty"`
	Description string `json:"description,omitempty"`
}

// RemoteWorkspace is a settings-owned binding to a remote workspace host.
// Connection metadata stays here and in the dial path; the tool-facing
// projection carries only the sanitized name, effective path, preset and
// description.
type RemoteWorkspace struct {
	// Name is optional and, when set, must equal the map key.
	Name          string `json:"name,omitempty"`
	Address       string `json:"address"`
	CredentialEnv string `json:"credential_env"`
	// Path is an optional directory below the host root.
	Path        string `json:"path,omitempty"`
	Preset      string `json:"preset,omitempty"`
	Description string `json:"description,omitempty"`
}

// WorkspaceProjection is the sanitized tool-facing view of a resolved
// workspace: its name, effective path, preset and description. It never
// carries connection metadata such as a host address or credential variable
// name.
type WorkspaceProjection struct {
	Name        string `json:"name"`
	Path        string `json:"path,omitempty"`
	Preset      string `json:"preset,omitempty"`
	Description string `json:"description,omitempty"`
}

// Location returns the sanitized workspace label a tool shows before its
// call: "[name: \"path\" preset \"preset\"] ". A nil projection has no
// label.
func (w *WorkspaceProjection) Location() string {
	if w == nil {
		return ""
	}
	return fmt.Sprintf("[%s: %q preset %q] ", w.Name, w.Path, w.Preset)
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
	return ToolSpec{Name: WorkspacesToolName, Class: ClassSideEffecting, Description: "Save, list, inspect or remove local workspace names and inspect settings-bound remote workspaces.", Schema: json.RawMessage(`{"type":"object","properties":{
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

func workspaceLine(w Workspace, isDefault bool) string {
	text := w.summary()
	if isDefault {
		text += " (default)"
	}
	return text
}

func remoteWorkspaceSummary(name string, r RemoteWorkspace, isDefault bool) string {
	text := name + " → remote"
	if r.Path != "" {
		text += " " + fmt.Sprintf("%q", r.Path)
	}
	var flags []string
	if isDefault {
		flags = append(flags, "default")
	}
	if r.Preset != "" {
		flags = append(flags, "preset: "+r.Preset)
	}
	if len(flags) > 0 {
		text += " (" + strings.Join(flags, ", ") + ")"
	}
	if r.Description != "" {
		text += " — " + r.Description
	}
	return text
}

var workspaceKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

// ValidWorkspaceName reports whether name is a legal workspace name.
func ValidWorkspaceName(name string) bool {
	return len(name) <= MaxScriptNameLen && scriptNamePattern.MatchString(name)
}

// Validate checks a local workspace binding.
func (w Workspace) Validate(options *WorkspaceOptions) error {
	if !filepath.IsAbs(w.Path) || strings.ContainsAny(w.Path, "\x00\n\r") {
		return InvalidArgsf("workspaces: use an absolute local path")
	}
	if err := validateWorkspaceDescription(w.Description); err != nil {
		return err
	}
	return validateWorkspacePreset(w.Preset, options)
}

// Validate checks a remote workspace binding. It requires an address the
// workspace host accepts, a credential environment variable name and a
// valid optional preset and description.
func (r RemoteWorkspace) Validate(options *WorkspaceOptions) error {
	if r.Name != "" && !ValidWorkspaceName(r.Name) {
		return InvalidArgsf("workspaces: invalid workspace name")
	}
	if strings.TrimSpace(r.Address) == "" {
		return InvalidArgsf("workspaces: remote workspace needs an address")
	}
	if err := validateRemoteAddress(r.Address); err != nil {
		return InvalidArgsf("workspaces: %v", err)
	}
	if !workspaceKey.MatchString(r.CredentialEnv) {
		return InvalidArgsf("workspaces: remote workspace needs a credential environment variable name")
	}
	if strings.ContainsAny(r.Path, "\x00\n\r") {
		return InvalidArgsf("workspaces: remote workspace path must not contain control characters")
	}
	if err := validateWorkspaceDescription(r.Description); err != nil {
		return err
	}
	return validateWorkspacePreset(r.Preset, options)
}

func validateWorkspaceDescription(description string) error {
	if utf8.RuneCountInString(description) > 160 || strings.IndexFunc(description, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return InvalidArgsf("workspaces: use a short one-line description")
	}
	return nil
}

func validateWorkspacePreset(preset string, options *WorkspaceOptions) error {
	if preset == "" {
		return nil
	}
	if options == nil {
		return InvalidArgsf("unknown workspace preset %q", preset)
	}
	if _, ok := options.Presets[preset]; !ok {
		return InvalidArgsf("unknown workspace preset %q", preset)
	}
	for k, v := range options.Presets[preset] {
		if !workspaceKey.MatchString(k) || strings.IndexByte(v, 0) >= 0 {
			return InvalidArgsf("workspaces: invalid or disallowed environment key %q", k)
		}
	}
	return nil
}

// validateRemoteAddress mirrors workspace/protocol.ParseAddress, which core
// cannot import without breaking its stdlib-only dependency boundary.
func validateRemoteAddress(raw string) error {
	if hasControlChars(raw) {
		return fmt.Errorf("workspace address: contains control characters")
	}
	if strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("workspace address: takes no query or fragment")
	}
	switch {
	case strings.HasPrefix(raw, "unix://"):
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("workspace address: malformed unix address")
		}
		if u.User != nil || u.Host != "" || u.Opaque != "" {
			return fmt.Errorf("workspace address: unix address takes no host, query or fragment")
		}
		if hasControlChars(u.Path) {
			return fmt.Errorf("workspace address: contains control characters")
		}
		if u.Path == "" || !strings.HasPrefix(u.Path, "/") {
			return fmt.Errorf("workspace address: unix address needs an absolute path")
		}
		return nil
	case strings.HasPrefix(raw, "tcp://"):
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("workspace address: malformed tcp address")
		}
		if u.User != nil || u.Path != "" || u.Opaque != "" {
			return fmt.Errorf("workspace address: tcp address takes no user, path, query or fragment")
		}
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil || host == "" || strings.TrimSpace(host) != host || hasControlChars(host) || hasControlChars(port) {
			return fmt.Errorf("workspace address: tcp address needs host:port")
		}
		number, err := strconv.Atoi(port)
		if err != nil || number < 0 || number > 65535 {
			return fmt.Errorf("workspace address: tcp address has an invalid port")
		}
		return nil
	default:
		return fmt.Errorf("workspace address: scheme must be unix or tcp")
	}
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
func (t workspaceTool) Prepare(raw json.RawMessage, _ PrepareEnv) (Prepared, error) {
	var c workspaceCall
	if err := jsonutil.DecodeStrict(raw, &c); err != nil {
		return nil, InvalidArgsf("workspaces: %v", err)
	}
	if c.Action != "list" && !ValidWorkspaceName(c.Name) {
		return nil, InvalidArgsf("workspaces: invalid workspace name")
	}
	if c.Action != "save" && (c.Path != "" || c.Preset != "" || c.Description != "") {
		return nil, InvalidArgsf("workspaces: only save takes path, preset or description")
	}
	switch c.Action {
	case "save":
		if t.session.workspaceBound(c.Name) {
			return nil, InvalidArgsf("workspaces: %q is bound by settings and cannot be changed here", c.Name)
		}
		if err := c.Workspace.Validate(t.session.opts.Workspaces); err != nil {
			return nil, err
		}
	case "remove":
		if t.session.workspaceBound(c.Name) {
			return nil, InvalidArgsf("workspaces: %q is bound by settings and cannot be changed here", c.Name)
		}
	case "list", "inspect":
	default:
		return nil, InvalidArgsf("workspaces: unknown action")
	}
	return c, nil
}

func (s *Session) remoteWorkspace(name string) (RemoteWorkspace, bool) {
	if s.opts.Workspaces == nil {
		return RemoteWorkspace{}, false
	}
	r, ok := s.opts.Workspaces.Remotes[name]
	return r, ok
}

func (s *Session) workspaceBound(name string) bool {
	_, ok := s.remoteWorkspace(name)
	return ok
}

func (s *Session) workspaceDefault() string {
	if s.opts.Workspaces == nil {
		return ""
	}
	return s.opts.Workspaces.Default
}

func (s *Session) workspaceNamesLocked() []string {
	names := map[string]struct{}{}
	if s.opts.Workspaces != nil {
		for name := range s.opts.Workspaces.Remotes {
			names[name] = struct{}{}
		}
	}
	for name := range s.workspaces {
		if _, bound := s.remoteWorkspace(name); bound {
			continue
		}
		names[name] = struct{}{}
	}
	return slices.Sorted(maps.Keys(names))
}

func (s *Session) workspaceCountLocked() bool {
	return len(s.workspaceNamesLocked()) > 0
}

func (s *Session) workspaceListLocked() string {
	var b strings.Builder
	names := s.workspaceNamesLocked()
	if len(names) == 0 {
		b.WriteString("No saved workspaces.")
	} else {
		b.WriteString("Saved workspaces:")
	}
	for _, name := range names {
		if remote, ok := s.remoteWorkspace(name); ok {
			b.WriteString("\n- " + remoteWorkspaceSummary(name, remote, s.workspaceDefault() == name))
			continue
		}
		b.WriteString("\n- " + workspaceLine(s.workspaces[name], s.workspaceDefault() == name))
	}
	if s.opts.Workspaces != nil {
		if presets := s.opts.Workspaces.Presets; len(presets) > 0 {
			b.WriteString("\nPresets: " + strings.Join(slices.Sorted(maps.Keys(presets)), ", "))
		}
	}
	return b.String()
}

func (s *Session) applyWorkspace(record Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.opts.Workspaces.Active() {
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
	if c.Action == "save" || c.Action == "remove" {
		if s.workspaceBound(c.Name) {
			return ToolResult{}, InvalidArgsf("workspaces: %q is bound by settings and cannot be changed here", c.Name)
		}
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
	if c.Action == "inspect" {
		if remote, ok := s.remoteWorkspace(c.Name); ok {
			return ToolResult{Text: remoteWorkspaceSummary(c.Name, remote, s.workspaceDefault() == c.Name)}, nil
		}
		s.mu.Lock()
		w, ok := s.workspaces[c.Name]
		s.mu.Unlock()
		if !ok {
			return ToolResult{Text: "Unknown workspace: " + c.Name, IsError: true}, nil
		}
		return ToolResult{Text: workspaceLine(w, s.workspaceDefault() == c.Name)}, nil
	}
	if c.Action != "save" {
		s.mu.Lock()
		_, ok := s.workspaces[c.Name]
		s.mu.Unlock()
		if !ok {
			return ToolResult{Text: "Unknown workspace: " + c.Name, IsError: true}, nil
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

type workspaceTargetKind string

const (
	workspaceTargetBash  workspaceTargetKind = "bash"
	workspaceTargetPath  workspaceTargetKind = "path"
	workspaceTargetPatch workspaceTargetKind = "patch"
)

type workspaceTarget struct {
	kind        workspaceTargetKind
	pathKey     string
	defaultRoot bool
}

var workspaceTargets = map[string]workspaceTarget{
	"bash":      {kind: workspaceTargetBash},
	"read":      {kind: workspaceTargetPath, pathKey: "path"},
	"edit":      {kind: workspaceTargetPath, pathKey: "path"},
	"write":     {kind: workspaceTargetPath, pathKey: "path"},
	"grep":      {kind: workspaceTargetPath, pathKey: "path", defaultRoot: true},
	"codegraph": {kind: workspaceTargetPath, pathKey: "path", defaultRoot: true},
	"patch":     {kind: workspaceTargetPatch},
}

func (target workspaceTarget) schema(raw json.RawMessage) json.RawMessage {
	var schema map[string]any
	if json.Unmarshal(raw, &schema) != nil {
		return raw
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return raw
	}
	description := "Saved or remote workspace for this call only."
	switch target.kind {
	case workspaceTargetBash:
		description = "Start Bash in this workspace with its environment preset for this call only."
	case workspaceTargetPatch:
		description = "Apply the patch in this workspace for this call only; patch accepts only a remote workspace."
	case workspaceTargetPath:
		if path, ok := props[target.pathKey].(map[string]any); ok {
			base, _ := path["description"].(string)
			if target.defaultRoot {
				path["description"] = base + " With a workspace, use a relative path or omit it to search the workspace root."
			} else {
				path["description"] = base + " With a workspace, use a path relative to its root."
			}
		}
	}
	props["workspace"] = map[string]any{"type": "string", "description": description}
	data, _ := json.Marshal(schema)
	return data
}

// workspaceArgObject decodes a call's arguments as an object.
//
// Omitted arguments are the empty object, as the schema check treats
// them. A nonempty input that is not a JSON object, including an
// explicit JSON null, is an error the caller may refuse.
func workspaceArgObject(tool string, raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, InvalidArgsf("%s: the arguments: %v", tool, err)
	}
	if fields == nil {
		return nil, InvalidArgsf("%s: the arguments: expected a JSON object", tool)
	}
	return fields, nil
}

func (s *Session) workspaceArgs(ctx context.Context, tool string, raw json.RawMessage, env *PrepareEnv) (json.RawMessage, *remoteCall, error) {
	target, enabled := workspaceTargets[tool]
	if !enabled || !s.workspaceEnabled() {
		return raw, nil, nil
	}
	fields, err := workspaceArgObject(tool, raw)
	if err != nil {
		// A default applies even when the arguments do not decode, so
		// never fall back to local execution.
		if s.workspaceDefault() != "" {
			return nil, nil, err
		}
		return raw, nil, nil
	}
	name := ""
	value, ok := fields["workspace"]
	switch {
	case ok:
		if json.Unmarshal(value, &name) != nil || name == "" {
			return nil, nil, InvalidArgsf("%s: expected a workspace name", tool)
		}
	case s.workspaceDefault() != "":
		name = s.workspaceDefault()
	default:
		return raw, nil, nil
	}
	if binding, remote := s.remoteWorkspace(name); remote {
		if binding.Name != "" && binding.Name != name {
			return nil, nil, InvalidArgsf("%s: remote workspace %q has a mismatched name %q", tool, name, binding.Name)
		}
		if err := binding.Validate(s.opts.Workspaces); err != nil {
			return nil, nil, err
		}
		targetValue := WorkspaceTarget{
			Name: name, Address: binding.Address, CredentialEnv: binding.CredentialEnv,
			Path: binding.Path, Preset: binding.Preset, Description: binding.Description,
		}
		client, err := s.workspaceClientFor(ctx, targetValue)
		if err != nil {
			return nil, nil, err
		}
		root := client.Info().Root
		if root == "" || !filepath.IsAbs(root) {
			return nil, nil, workspaceNamedError(name, errInvalidWorkspaceRoot)
		}
		delete(fields, "workspace")
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
		preset := maps.Clone(s.opts.Workspaces.Presets[binding.Preset])
		projection := &WorkspaceProjection{Name: name, Path: root, Preset: binding.Preset, Description: binding.Description}
		env.Remote = true
		env.WorkingDir = root
		env.Workspace = nil
		env.WorkspaceProjection = projection
		switch target.kind {
		case workspaceTargetBash:
			env.WorkspaceEnv = maps.Clone(preset)
		case workspaceTargetPath:
			path := ""
			if target.defaultRoot {
				path = "."
			}
			if p, ok := fields[target.pathKey]; ok {
				if json.Unmarshal(p, &path) != nil {
					return nil, nil, InvalidArgsf("%s: invalid workspace path", tool)
				}
			} else if target.defaultRoot {
				encoded, _ := json.Marshal(path)
				fields[target.pathKey] = encoded
			}
			if !filepath.IsLocal(path) {
				return nil, nil, InvalidArgsf("%s: use a relative path within the workspace", tool)
			}
		case workspaceTargetPatch:
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, nil, err
		}
		return encoded, &remoteCall{Workspace: name, BindingPath: binding.Path, Root: root, Preset: preset, Projection: *projection, Client: client}, nil
	}
	s.mu.Lock()
	w, found := s.workspaces[name]
	s.mu.Unlock()
	if !found {
		return nil, nil, InvalidArgsf("%s: unknown workspace %q", tool, name)
	}
	if err := w.Validate(s.opts.Workspaces); err != nil {
		return nil, nil, err
	}
	delete(fields, "workspace")
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	switch target.kind {
	case workspaceTargetBash:
		env.Workspace = &w
		if w.Preset != "" {
			env.WorkspaceEnv = maps.Clone(s.opts.Workspaces.Presets[w.Preset])
		}
	case workspaceTargetPath:
		path := ""
		if target.defaultRoot {
			path = "."
		}
		if p, ok := fields[target.pathKey]; ok && json.Unmarshal(p, &path) != nil {
			return nil, nil, InvalidArgsf("%s: invalid workspace path", tool)
		}
		if !filepath.IsLocal(path) {
			return nil, nil, InvalidArgsf("%s: use a relative path within the workspace", tool)
		}
		// Keep the original working directory for every permission and root check.
		encoded, _ := json.Marshal(filepath.Join(w.Path, path))
		fields[target.pathKey] = encoded
	case workspaceTargetPatch:
		return nil, nil, InvalidArgsf("patch: a workspace selection is only supported for a remote workspace")
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	return encoded, nil, nil
}

func (s *Session) workspaceEnabled() bool {
	return s.opts.Workspaces.Active()
}
