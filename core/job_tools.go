package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
)

// coreToolNames reserves the core's names even when a session does not
// offer the corresponding tools.
var coreToolNames = map[string]struct{}{
	FinishToolName:     {},
	JobsToolName:       {},
	"cancel_job":       {}, // Retired core name: legacy calls must replay through jobs.
	FeedsToolName:      {},
	"subscribe_feed":   {}, // Retired core name: legacy calls must replay through feeds.
	ScriptsToolName:    {},
	WorkspacesToolName: {},
}

// nestedRefusal reports why a codemode script may not call a tool by
// name, or "" when it may.
//
// A script may manage the library, but it cannot settle the run, manage
// jobs or start a feed. Nested calls run in their parent's turn.
func nestedRefusal(name string, spec ToolSpec) string {
	_, core := coreToolNames[name]
	if (core && name != ScriptsToolName) || spec.Background == BackgroundAlways {
		return fmt.Sprintf("the tool %q cannot run as a nested call", name)
	}
	return ""
}

// nestedCallable reports whether a codemode script may call a tool by
// name.
func nestedCallable(name string, spec ToolSpec) bool {
	return nestedRefusal(name, spec) == ""
}

// PreviewTools returns prompt options and tool definitions from the same registration.
// Use the returned options for rendering only, not to start a session.
// Registration mutates the tool inventory, so preview it on a private copy.
func PreviewTools(opts Options) (Options, []ToolSpec, error) {
	opts.Tools = maps.Clone(opts.Tools)
	opts.ToolOrder = slices.Clone(opts.ToolOrder)
	s := Session{opts: opts}
	if err := s.registerJobTools(); err != nil {
		return Options{}, nil, err
	}
	return s.opts, s.toolSpecs(), nil
}

// registerJobTools adds the core's own job tools, checks that every
// linked tool may be registered, and compiles the schemas every call
// is held to.
//
// Sessions with background tools or feeds offer jobs to list and stop
// them. Model feeds also have a dedicated feeds tool.
//
// A tool whose own schema defines the reserved background argument
// cannot be registered: the core would not know whether the model meant
// the tool's argument or its own.
func (s *Session) registerJobTools() error {
	s.optionalFeeds = map[string]FeedSpec{}
	s.indexOptionalFeeds()
	hasBackground := false
	s.canDetachTools = make(map[string]bool)
	for name, tool := range s.opts.Tools {
		if _, reserved := coreToolNames[name]; reserved && name != FinishToolName && name != ScriptsToolName {
			return fmt.Errorf("poo: the tool %q is the core's own", name)
		}
		if tool == nil {
			return fmt.Errorf("poo: the tool %q is nil", name)
		}
		spec := tool.Spec()
		if spec.Name == "" {
			return fmt.Errorf("poo: the tool %q has no name", name)
		}
		switch spec.Background {
		case BackgroundNever, BackgroundAllowed, BackgroundAlways:
		default:
			return fmt.Errorf("poo: the tool %q has an unknown background mode %q", name, spec.Background)
		}
		if spec.Background != BackgroundNever && SchemaDefinesBackground(spec.Schema) {
			return fmt.Errorf("poo: the tool %q defines the reserved %q argument", name, BackgroundArgName)
		}
		if !s.opts.Jobs.Disabled && spec.Background != BackgroundNever {
			hasBackground = true
			if d, ok := tool.(DetachableTool); ok && d.CanDetachService() {
				s.canDetachTools[name] = true
				s.canDetach = true
			}
		}
	}
	if s.workspaceEnabled() {
		if s.opts.Tools == nil {
			s.opts.Tools = map[string]Tool{}
		}
		s.opts.Tools[WorkspacesToolName] = workspaceTool{session: s}
		s.opts.ToolOrder = append(s.opts.ToolOrder, WorkspacesToolName)
	}
	hasFeeds := s.hasModelFeeds() || s.adHocFeedsAvailable()
	if !hasBackground && !hasFeeds {
		if err := s.registerScriptTool(); err != nil {
			return err
		}
		return s.compileToolSchemas()
	}
	if s.opts.Tools == nil {
		s.opts.Tools = make(map[string]Tool, 2)
	}
	s.opts.Tools[JobsToolName] = &JobTool{session: s}
	s.opts.ToolOrder = append(s.opts.ToolOrder, JobsToolName)
	if hasFeeds {
		s.opts.Tools[FeedsToolName] = &FeedsTool{session: s}
		s.opts.ToolOrder = append(s.opts.ToolOrder, FeedsToolName)
	}
	if err := s.registerScriptTool(); err != nil {
		return err
	}

	// The tool schemas compile once, at registration. A schema that
	// does not compile is a tool bug, and the construction fails
	// naming it. The compiled schemas hold every call to the contract
	// the model was given.
	return s.compileToolSchemas()
}

// compileToolSchemas compiles the input schemas of every tool the
// session offers, the core's own included.
func (s *Session) compileToolSchemas() error {
	s.deferredTools = deferredToolSet(s.opts.ToolOrder, s.opts.DeferredTools)
	specs := make([]ToolSpec, 0, len(s.opts.Tools))
	for name := range s.opts.Tools {
		specs = append(specs, s.toolSpecFor(name))
	}
	schemas, err := compileToolSpecs(specs)
	if err != nil {
		return err
	}
	s.argSchemas = schemas
	return nil
}

const (
	findToolName     = "find_tool"
	deferredStubHint = " Schema deferred: call find_tool with this tool's name to load its argument schema and usage before first use."
)

var deferredStubSchema = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":true}`)

// deferredToolSet resolves Options.DeferredTools against the offered tool
// order. Entries may be exact tool names, "*"/"all", or path.Match globs
// (for example "avenor_*"). Entries containing "/" target qualified MCP tools
// and are ignored here. find_tool itself is never deferred.
func deferredToolSet(toolOrder, requested []string) map[string]bool {
	if len(requested) == 0 {
		return nil
	}
	deferAll := false
	var patterns []string
	for _, raw := range requested {
		pat := strings.TrimSpace(raw)
		if pat == "" || strings.Contains(pat, "/") {
			continue
		}
		if pat == "*" || strings.EqualFold(pat, "all") {
			deferAll = true
			continue
		}
		if pat != findToolName {
			patterns = append(patterns, pat)
		}
	}
	out := make(map[string]bool)
	for _, name := range toolOrder {
		if name == findToolName {
			continue
		}
		if deferAll || matchesAnyPattern(name, patterns) {
			out[name] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func matchesAnyPattern(name string, patterns []string) bool {
	for _, pat := range patterns {
		if matched, err := path.Match(pat, name); err == nil && matched {
			return true
		}
	}
	return false
}

// wireToolSpecFor returns the ToolSpec sent to the model provider on the wire.
// Deferred tools keep their name and description with a minimal open schema so
// the model can load the full schema and guidance via find_tool without
// mutating the provider's cached tool prefix.
func (s *Session) wireToolSpecFor(name string) ToolSpec {
	spec := s.toolSpecFor(name)
	if !s.deferredTools[name] {
		return spec
	}
	spec.Description = strings.TrimSpace(spec.Description) + deferredStubHint
	spec.Schema = deferredStubSchema
	return spec
}

// deferredToolDefs builds the full capability-adapted specs and rendered
// prompt guidance for every deferred tool in offer order.
func (s *Session) deferredToolDefs() []DeferredTool {
	if len(s.deferredTools) == 0 {
		return nil
	}
	s.mu.Lock()
	env := s.promptBuilder.Env()
	env.Variant = s.promptVariant
	s.mu.Unlock()
	defs := make([]DeferredTool, 0, len(s.deferredTools))
	for _, name := range s.opts.ToolOrder {
		if !s.deferredTools[name] {
			continue
		}
		tool, ok := s.opts.Tools[name]
		if !ok || tool == nil {
			continue
		}
		spec := s.toolSpecFor(name)
		var guidance string
		if vc, ok := tool.(PromptVariantContributor); ok && env.Variant != "" {
			if text, found := vc.PromptVariants(env)[env.Variant]; found {
				guidance = text
			}
		}
		if guidance == "" {
			if pc, ok := tool.(PromptContributor); ok {
				guidance = pc.PromptSection(env)
			}
		}
		defs = append(defs, DeferredTool{
			Name:        spec.Name,
			Description: spec.Description,
			Schema:      slices.Clone(spec.Schema),
			Guidance:    strings.TrimSpace(guidance),
			Class:       spec.Class,
			Background:  spec.Background,
		})
	}
	return defs
}

// coerceDeferredArgs coerces string-encoded scalars and JSON containers back
// into the types declared by a deferred tool's real schema. Inference servers
// that parse XML or text tool calls (for example Qwen on vLLM) rely on wire
// property types to cast integers, booleans, arrays, and objects; when a
// deferred tool sends an empty stub schema on the wire, those parsers emit
// every parameter value as a JSON string.
func coerceDeferredArgs(raw, schema json.RawMessage) json.RawMessage {
	if len(raw) == 0 || len(schema) == 0 {
		return raw
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || len(args) == 0 {
		return raw
	}
	var sch struct {
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schema, &sch); err != nil || len(sch.Properties) == 0 {
		return raw
	}
	changed := false
	for key, val := range args {
		prop, ok := sch.Properties[key]
		if !ok {
			continue
		}
		var str string
		if err := json.Unmarshal(val, &str); err != nil {
			continue
		}
		types := schemaTypes(prop.Type)
		if len(types) == 0 || slices.Contains(types, "string") {
			continue
		}
		if coerced, ok := coerceStringToSchemaType(str, types); ok {
			args[key] = coerced
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(args)
	if err != nil {
		return raw
	}
	return out
}

func schemaTypes(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func coerceStringToSchemaType(s string, types []string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, false
	}
	if slices.Contains(types, "boolean") {
		switch strings.ToLower(trimmed) {
		case "true":
			return json.RawMessage("true"), true
		case "false":
			return json.RawMessage("false"), true
		}
	}
	if slices.Contains(types, "integer") {
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return json.RawMessage(strconv.FormatInt(n, 10)), true
		}
	}
	if slices.Contains(types, "number") {
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return json.RawMessage(strconv.FormatFloat(f, 'f', -1, 64)), true
		}
	}
	if slices.Contains(types, "array") && strings.HasPrefix(trimmed, "[") && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed), true
	}
	if slices.Contains(types, "object") && strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed), true
	}
	return nil, false
}

// toolSpecFor returns the spec the model sees for a tool.
//
// A tool that may run in the background is offered the reserved
// background argument, so the model knows it may ask for a job.
func (s *Session) toolSpecFor(name string) ToolSpec {
	tool, ok := s.opts.Tools[name]
	if !ok {
		return ToolSpec{Name: name}
	}
	spec := shownSpecFor(tool, SpecOptions{
		JobsDisabled:    s.opts.Jobs.Disabled,
		ScriptsDisabled: s.opts.DisableScripts,
	})
	if target, ok := workspaceTargets[name]; ok && s.workspaceEnabled() {
		spec.Schema = target.schema(spec.Schema)
	}
	return spec
}

// shownSpec returns the spec the model sees for a tool with default capabilities.
func shownSpec(tool Tool) ToolSpec { return shownSpecFor(tool, SpecOptions{}) }

// shownSpecFor returns the spec the model sees for a tool.
//
// A tool that may run in the background is offered the reserved
// background argument, so the schema the model reads, the schema the
// session validates against, and the vocabulary a refusal renders are
// one and the same. A tool with no schema opts out of all of it.
func shownSpecFor(tool Tool, opts SpecOptions) ToolSpec {
	var spec ToolSpec
	if configurable, ok := tool.(ConfigurableSpecTool); ok {
		spec = configurable.SpecFor(opts)
	} else {
		spec = tool.Spec()
	}
	if opts.JobsDisabled {
		spec.Background = BackgroundNever
		return spec
	}
	if spec.Background == BackgroundAllowed && len(spec.Schema) > 0 {
		spec.Schema = withBackgroundSchema(spec.Schema)
	}
	return spec
}

// backgroundModeOf returns a tool's background mode.
func (s *Session) backgroundModeOf(name string) Background {
	if s.opts.Jobs.Disabled {
		return BackgroundNever
	}
	tool, ok := s.opts.Tools[name]
	if !ok {
		return BackgroundNever
	}
	return tool.Spec().Background
}

// callBecomesJob reports whether a call runs as a job.
//
// A tool that says always makes every call a job. A tool that says
// allowed makes a job of the calls that ask for one.
func (s *Session) callBecomesJob(name string, asked bool) bool {
	switch s.backgroundModeOf(name) {
	case BackgroundAlways:
		return true
	case BackgroundAllowed:
		return asked
	default:
		return false
	}
}
