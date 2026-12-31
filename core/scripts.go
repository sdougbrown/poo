package core

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/internal/jsonutil"
)

//go:embed scripts.md
var scriptsSectionText string

var scriptsSection = prompt.MustCompile(ScriptsToolName, scriptsSectionText, nil)

// The core's saved-script vocabulary.
const (
	// ScriptsToolName is the name of the core's tool for saving,
	// listing, inspecting and removing named scripts.
	ScriptsToolName = "scripts"
	// ScriptEngineBash names a saved Bash command.
	ScriptEngineBash = "bash"
	// ScriptEngineCodemode names a saved codemode program.
	ScriptEngineCodemode = "codemode"
)

// scriptNamePattern is the shape of a saved script's name.
var scriptNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// MaxScriptNameLen is the longest saved script name.
const MaxScriptNameLen = 64

// DefaultCodemodeScriptMaxBytes is the codemode engine's default source
// limit, matching ext/codemode/internal/script.DefaultScriptMaxBytes.
const DefaultCodemodeScriptMaxBytes = 64 * 1024

// Script is one saved script definition.
type Script struct {
	// Description tells callers how to use this revision.
	Description string `json:"description,omitempty"`
	// Name is the name the definition was saved under.
	Name string `json:"name"`
	// Engine is the tool that executes the definition.
	Engine string `json:"engine"`
	// Source is the definition's source code.
	Source string `json:"source,omitempty"`
	// Revision counts saves of the name, from 1.
	Revision int `json:"revision"`
	// Sha256 is the hex SHA-256 of Source.
	Sha256 string `json:"sha256"`
}

// ScriptRef names the exact saved definition a call resolved to.
type ScriptRef struct {
	// Name is the saved definition's name.
	Name string `json:"name"`
	// Engine is the tool that executes it.
	Engine string `json:"engine"`
	// Revision is the definition revision the call resolved.
	Revision int `json:"revision"`
	// Sha256 is the hex SHA-256 of the resolved source.
	Sha256 string `json:"sha256"`
}

// ScriptResolver resolves saved script names for a tool.
type ScriptResolver interface {
	// ResolveScript returns the named definition for the engine. An
	// unknown name or a definition of another engine is an error.
	ResolveScript(engine, name string) (Script, error)
}

// ScriptUser is implemented by a prepared call that used a saved script.
type ScriptUser interface {
	// ScriptUse names the saved definition the call resolved to.
	ScriptUse() *ScriptRef
}

// cloneScriptRef copies a script reference, so a reader of a record
// cannot change the session's own value.
func cloneScriptRef(ref *ScriptRef) *ScriptRef {
	if ref == nil {
		return nil
	}
	copied := *ref
	return &copied
}

func cloneScriptRefs(refs []ScriptRef) []ScriptRef { return slices.Clone(refs) }

// ResolvedArgumenter is implemented by a prepared call whose arguments
// change when a saved script is resolved. The core reads the resolved
// form for permission matching and hook evidence.
type ResolvedArgumenter interface {
	// ResolvedArguments returns the call's arguments after script
	// resolution, as a JSON object.
	ResolvedArguments() json.RawMessage
}

// scriptDef is one stored definition.
type scriptDef struct {
	script  Script
	removed bool
}

// ScriptSavedRecord records one saved script definition revision.
type ScriptSavedRecord struct {
	RecordMeta
	// Description tells callers how to use this revision.
	Description string `json:"description,omitempty"`
	// Name is the definition's name.
	Name string `json:"name"`
	// Engine is the executing tool: "bash" or "codemode".
	Engine string `json:"engine"`
	// Source is the definition's source code.
	Source string `json:"source"`
	// Sha256 is the hex SHA-256 of Source.
	Sha256 string `json:"sha256"`
	// Revision counts saves of the name, from 1.
	Revision int `json:"revision"`
}

// ScriptRemovedRecord records that a saved script name was removed.
type ScriptRemovedRecord struct {
	RecordMeta
	// Name is the removed definition's name.
	Name string `json:"name"`
	// Revision is the revision that was current when it was removed.
	Revision int `json:"revision"`
}

// ResolveScript returns a saved definition for the engine.
func (s *Session) ResolveScript(engine, name string) (Script, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	def, ok := s.scripts[name]
	if !ok || def.removed {
		return Script{}, fmt.Errorf("unknown saved script %q", name)
	}
	if def.script.Engine != engine {
		return Script{}, fmt.Errorf("saved script %q is a %s script, not %s", name, def.script.Engine, engine)
	}
	return def.script, nil
}

func scriptHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

func checkScriptName(name string) error {
	if name == "" {
		return errors.New("a script name is required")
	}
	if len(name) > MaxScriptNameLen || !scriptNamePattern.MatchString(name) {
		return fmt.Errorf("the script name %q must start with a letter or digit and hold only letters, digits, '_', '.' and '-', at most %d characters", name, MaxScriptNameLen)
	}
	return nil
}

func checkScriptEngine(engine string) error {
	switch engine {
	case ScriptEngineBash, ScriptEngineCodemode:
		return nil
	}
	return fmt.Errorf("the script engine %q is neither %q nor %q", engine, ScriptEngineBash, ScriptEngineCodemode)
}

func checkScriptSource(source string) error {
	if strings.TrimSpace(source) == "" {
		return errors.New("the script source is empty")
	}
	return nil
}

// saveScript stores a definition and records its revision.
func (s *Session) saveScript(name, engine, source, description string) (Script, error) {
	if err := checkScriptName(name); err != nil {
		return Script{}, err
	}
	if err := checkScriptEngine(engine); err != nil {
		return Script{}, err
	}
	if err := checkScriptSource(source); err != nil {
		return Script{}, err
	}
	if _, ok := s.opts.Tools[engine]; !ok {
		return Script{}, fmt.Errorf("the %s engine is not offered by this session", engine)
	}
	if engine == ScriptEngineCodemode {
		limit := s.opts.Settings.CodemodeScriptMaxBytes
		if limit <= 0 {
			limit = DefaultCodemodeScriptMaxBytes
		}
		if len(source) > limit {
			return Script{}, fmt.Errorf("the codemode script is %d bytes, over the %d byte limit", len(source), limit)
		}
	}
	s.scriptMu <- struct{}{}
	defer func() { <-s.scriptMu }()

	hash := scriptHash(source)
	s.mu.Lock()
	revision := 1
	if prev, ok := s.scripts[name]; ok {
		revision = prev.script.Revision + 1
	}
	if s.closed {
		s.mu.Unlock()
		return Script{}, ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return Script{}, ErrSessionBroken
	}
	gate, ok := s.beginWriteLocked("script.saved")
	if !ok {
		s.mu.Unlock()
		return Script{}, ErrSessionClosed
	}
	s.mu.Unlock()
	rec := &ScriptSavedRecord{
		RecordMeta:  NewRecordMeta("script.saved"),
		Name:        name,
		Engine:      engine,
		Source:      source,
		Description: description,
		Sha256:      hash,
		Revision:    revision,
	}
	if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
		return Script{}, err
	}
	def := Script{Name: name, Engine: engine, Source: source, Description: description, Revision: revision, Sha256: hash}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Script{}, ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return Script{}, ErrSessionBroken
	}
	s.scripts[name] = &scriptDef{script: def}
	s.mu.Unlock()
	return def, nil
}

// removeScript removes a saved name and records the removal.
func (s *Session) removeScript(name string) (Script, error) {
	if err := checkScriptName(name); err != nil {
		return Script{}, err
	}
	s.scriptMu <- struct{}{}
	defer func() { <-s.scriptMu }()

	s.mu.Lock()
	def, ok := s.scripts[name]
	if !ok || def.removed {
		s.mu.Unlock()
		return Script{}, fmt.Errorf("unknown saved script %q", name)
	}
	if s.closed {
		s.mu.Unlock()
		return Script{}, ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return Script{}, ErrSessionBroken
	}
	gate, ok := s.beginWriteLocked("script.removed")
	if !ok {
		s.mu.Unlock()
		return Script{}, ErrSessionClosed
	}
	prev := def.script
	s.mu.Unlock()
	rec := &ScriptRemovedRecord{
		RecordMeta: NewRecordMeta("script.removed"),
		Name:       name,
		Revision:   prev.Revision,
	}
	if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
		return Script{}, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Script{}, ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return Script{}, ErrSessionBroken
	}
	def.removed = true
	s.mu.Unlock()
	return prev, nil
}

// listScripts returns the live definitions in name order.
func (s *Session) listScripts() []Script {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listScriptsLocked()
}

func (s *Session) listScriptsLocked() []Script {
	out := make([]Script, 0, len(s.scripts))
	for _, def := range s.scripts {
		if !def.removed {
			out = append(out, def.script)
		}
	}
	slices.SortFunc(out, func(a, b Script) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// inspectScript returns one live definition.
func (s *Session) inspectScript(name string) (Script, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	def, ok := s.scripts[name]
	if !ok || def.removed {
		return Script{}, fmt.Errorf("unknown saved script %q", name)
	}
	return def.script, nil
}

// applyScriptRecord folds one script record into the registry.
func (s *Session) applyScriptRecord(rec Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r := rec.(type) {
	case *ScriptSavedRecord:
		s.scripts[r.Name] = &scriptDef{script: Script{
			Name: r.Name, Engine: r.Engine, Source: r.Source, Description: r.Description, Revision: r.Revision, Sha256: r.Sha256,
		}}
		s.scriptsNoticeQueued = true
	case *ScriptRemovedRecord:
		if def, ok := s.scripts[r.Name]; ok {
			def.removed = true
		} else {
			s.scripts[r.Name] = &scriptDef{script: Script{Name: r.Name, Revision: r.Revision}, removed: true}
		}
		s.scriptsNoticeQueued = true
	}
}

func (d Script) descriptionSuffix() string {
	if d.Description == "" {
		return ""
	}
	return " — " + d.Description
}

// libraryNotice snapshots both registries under the same lock.
func (s *Session) libraryNotice() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text, _ := s.scriptLibraryNoticeLocked()
	if s.workspaceNotice {
		s.workspaceNotice = false
		if text != "" {
			text += "\n"
		}
		text += s.workspaceListLocked()
	}
	return text, text != ""
}

func (s *Session) scriptLibraryNoticeLocked() (string, bool) {
	if !s.scriptsNoticeQueued {
		return "", false
	}
	s.scriptsNoticeQueued = false
	if _, offered := s.opts.Tools[ScriptsToolName]; !offered || len(s.scripts) == 0 {
		return "", false
	}
	defs := s.listScriptsLocked()
	if len(defs) == 0 {
		return "No saved scripts remain in this session.", true
	}
	var b strings.Builder
	b.WriteString("Saved scripts in this session. Use `scripts` to inspect them. If the engine is available, call it with `saved` plus fresh args and input.\n")
	for _, def := range defs {
		status := ""
		if _, available := s.opts.Tools[def.Engine]; !available {
			status = ", engine unavailable"
		}
		fmt.Fprintf(&b, "- %s (%s, revision %d%s)%s\n", def.Name, def.Engine, def.Revision, status, def.descriptionSuffix())
	}
	return strings.TrimRight(b.String(), "\n"), true
}

func (s *Session) queueLibraryNotice() {
	s.mu.Lock()
	s.workspaceNotice = s.workspaceCountLocked()
	s.scriptsNoticeQueued = true
	s.mu.Unlock()
}

// ScriptsTool is the core's own tool for managing saved scripts.
type ScriptsTool struct {
	session *Session
}

// Spec describes the tool.
func (t *ScriptsTool) Spec() ToolSpec {
	return ToolSpec{
		Name: ScriptsToolName,
		Description: "Save, list, inspect or remove named scripts for this session. A saved script is bound to a name and an engine " +
			"(bash or codemode); call it with bash or codemode using \"saved\" plus fresh args and input.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["save", "list", "inspect", "remove"], "description": "The operation to perform."},
    "name": {"type": "string", "description": "The script's name."},
    "engine": {"type": "string", "enum": ["bash", "codemode"], "description": "Optional explicit engine on save; it is inferred from command or script when omitted."},
    "description": {"type": "string", "maxLength": 160, "description": "Optional one-line usage hint on save, including expected arguments."},
    "command": {"type": "string", "description": "Bash source code to save under name. Use $1, $2, ... for args and stdin for input."},
    "script": {"type": "string", "description": "Codemode source code to save under name. Read args and input as values."}
  },
  "required": ["action"],
  "additionalProperties": false
}`),
		Class: ClassSideEffecting,
	}
}

type scriptsArgs struct {
	Description string `json:"description"`
	Action      string `json:"action"`
	Name        string `json:"name"`
	Engine      string `json:"engine"`
	Command     string `json:"command"`
	Script      string `json:"script"`
}

type scriptsPrepared struct {
	args scriptsArgs
}

func (p *scriptsPrepared) CallAction() string { return p.args.Action }

func (p *scriptsPrepared) CallClass() ToolKind {
	if p.args.Action == "list" || p.args.Action == "inspect" {
		return ClassReadOnly
	}
	return ClassSideEffecting
}

func (p *scriptsPrepared) Summary() string {
	if p.args.Name == "" {
		return "scripts: " + p.args.Action
	}
	return fmt.Sprintf("scripts: %s %s", p.args.Action, p.args.Name)
}

// Prepare validates the call. It has no side effects.
func (t *ScriptsTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	var a scriptsArgs
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, InvalidArgsf("%s: %v", ScriptsToolName, err)
	}
	if a.Description != "" {
		if a.Action != "save" {
			return nil, InvalidArgsf("scripts: only save accepts a description")
		}
		if utf8.RuneCountInString(a.Description) > 160 || strings.IndexFunc(a.Description, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return nil, InvalidArgsf("scripts: use at most 160 printable characters for the description")
		}
		a.Description = strings.TrimSpace(a.Description)
	}
	switch a.Action {
	case "save":
		if err := checkScriptName(a.Name); err != nil {
			return nil, InvalidArgsf("%s: %v", ScriptsToolName, err)
		}
		if a.Command != "" && a.Script != "" {
			return nil, InvalidArgsf("%s: save takes either command or script, not both", ScriptsToolName)
		}
		if a.Command == "" && a.Script == "" {
			return nil, InvalidArgsf("%s: save needs command or script", ScriptsToolName)
		}
		inferred := ScriptEngineBash
		if a.Script != "" {
			inferred = ScriptEngineCodemode
		}
		if a.Engine != "" && a.Engine != inferred {
			return nil, InvalidArgsf("%s: engine %q does not match the %s source", ScriptsToolName, a.Engine, inferred)
		}
		a.Engine = inferred
		source := a.Command
		if a.Script != "" {
			source = a.Script
		}
		if err := checkScriptSource(source); err != nil {
			return nil, InvalidArgsf("%s: %v", ScriptsToolName, err)
		}
	case "list":
	case "inspect", "remove":
		if a.Name == "" {
			return nil, InvalidArgsf("%s: %s needs a name", ScriptsToolName, a.Action)
		}
	default:
		return nil, InvalidArgsf("%s: unknown action %q; use save, list, inspect or remove", ScriptsToolName, a.Action)
	}
	return &scriptsPrepared{args: a}, nil
}

// Call runs the call's operation.
func (t *ScriptsTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	p, ok := in.(*scriptsPrepared)
	if !ok {
		return ToolResult{}, InvalidArgsf("%s: the call was not prepared", ScriptsToolName)
	}
	a := p.args
	switch a.Action {
	case "save":
		source := a.Command
		if a.Script != "" {
			source = a.Script
		}
		def, err := t.session.saveScript(a.Name, a.Engine, source, a.Description)
		if err != nil {
			if errors.Is(err, ErrSessionClosed) || errors.Is(err, ErrSessionBroken) {
				return ToolResult{}, err
			}
			return ToolResult{Text: fmt.Sprintf("%s: %v", ScriptsToolName, err), IsError: true}, nil
		}
		return ToolResult{Text: fmt.Sprintf("Saved %s script %q at revision %d (sha256 %s).", def.Engine, def.Name, def.Revision, def.Sha256)}, nil
	case "list":
		defs := t.session.listScripts()
		if len(defs) == 0 {
			return ToolResult{Text: "No saved scripts in this session."}, nil
		}
		var b strings.Builder
		for _, def := range defs {
			fmt.Fprintf(&b, "%s · %s · revision %d · sha256 %s%s\n", def.Name, def.Engine, def.Revision, def.Sha256, def.descriptionSuffix())
		}
		return ToolResult{Text: strings.TrimRight(b.String(), "\n")}, nil
	case "inspect":
		def, err := t.session.inspectScript(a.Name)
		if err != nil {
			return ToolResult{Text: fmt.Sprintf("%s: %v", ScriptsToolName, err), IsError: true}, nil
		}
		return ToolResult{Text: fmt.Sprintf("%s · %s · revision %d · sha256 %s%s\n%s", def.Name, def.Engine, def.Revision, def.Sha256, def.descriptionSuffix(), def.Source)}, nil
	case "remove":
		def, err := t.session.removeScript(a.Name)
		if err != nil {
			if errors.Is(err, ErrSessionClosed) || errors.Is(err, ErrSessionBroken) {
				return ToolResult{}, err
			}
			return ToolResult{Text: fmt.Sprintf("%s: %v", ScriptsToolName, err), IsError: true}, nil
		}
		return ToolResult{Text: fmt.Sprintf("Removed %s script %q (revision %d).", def.Engine, def.Name, def.Revision)}, nil
	}
	return ToolResult{Text: fmt.Sprintf("%s: unknown action %q", ScriptsToolName, a.Action), IsError: true}, nil
}

// PromptSection renders the tool's guidance for the system prompt.
func (t *ScriptsTool) PromptSection(env prompt.Env) string {
	return scriptsSection.Render(env)
}

// registerScriptTool adds the scripts tool when the session offers a
// script engine (bash or codemode) and saved scripts are not disabled.
func (s *Session) registerScriptTool() error {
	if _, taken := s.opts.Tools[ScriptsToolName]; taken {
		return fmt.Errorf("poo: the tool %q is the core's own", ScriptsToolName)
	}
	if s.opts.DisableScripts {
		return nil
	}
	_, hasBash := s.opts.Tools[ScriptEngineBash]
	_, hasCodemode := s.opts.Tools[ScriptEngineCodemode]
	if !hasBash && !hasCodemode {
		return nil
	}
	s.opts.Tools[ScriptsToolName] = &ScriptsTool{session: s}
	s.opts.ToolOrder = append(s.opts.ToolOrder, ScriptsToolName)
	return nil
}
