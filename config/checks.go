package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// The checks the settings must pass.
//
// The generated check (settings_gen.go) carries the rules that cross
// fields and that the umpire spec v1.1.0 can express:
//
//   - the decide thresholds need a decider model: a `requires` rule
//     with the `has_decider` condition;
//   - `system_prompt.base_file` and `system_prompt.replace` are
//     mutually exclusive: a `disables` rule;
//   - the values the settings allow, such as the actions and the
//     ratios: `check` rules.
//
// The rules below are the ones the spec cannot carry. They are here
// because the settings' leaves are not the shapes the spec's fields
// have:
//
//   - a permission rule matches exactly one of a tool and a class, and
//     a command prefix names the tool it matches. A rule is an object in
//     a list, not a leaf, so the rules are checked by hand.
//   - the asker names are the ones the settings know. The spec's
//     `contains` tests a chain for one name, never every entry against a
//     set of names, so the rule is checked by hand.
//   - the roles are the ones the settings know. The roles are a map,
//     not a leaf, so the rule is checked by hand.
//   - the protected paths compile, and the files the settings name are
//     there. The rules depend on the filesystem, so they are checked
//     by hand.

// Check runs the checks the settings must pass.
//
// The generated check knows the rules that cross fields, and the
// hand-written ones know the rules that depend on the shape of a value
// or on the files the settings name.
//
// The check never changes the settings: it reads them and reports what
// it finds.
func (s *Settings) Check() error {
	if err := s.checkAvailability(); err != nil {
		return err
	}
	return s.checkValues()
}

// checkAvailability runs the generated check.
//
// A field the settings set but the check does not allow is a failure
// that names the field: the operator set it, and the other settings
// do not allow it there. The generated check's own account of the
// field is the failure's explanation.
//
// The check judges the settings for a runtime that has every
// capability. Settings are one file an operator shares between front
// doors, so the front door without a wire client must not refuse a
// chain that names the wire asker. The build judges the same settings
// with what it has, and warns about what that leaves out.
func (s *Settings) checkAvailability() error {
	fields := fieldsOf(s)
	conditions := conditionsOf(s)
	conditions.HasWireClient = true
	availability := Check(fields, conditions, SettingsFields{})

	value := reflect.ValueOf(fields)
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		status, ok := statusOf(availability, name)
		if !ok {
			continue
		}
		path := fieldPath(typ.Field(i))
		if value.Field(i).IsZero() {
			if status.Required {
				return &Error{
					Code:    CodeInvalid,
					Field:   path,
					Message: "the settings must have this field",
				}
			}
			continue
		}
		switch {
		case !status.Enabled:
			challenge := Challenge(name, fields, conditions, SettingsFields{})
			return &Error{
				Code:      CodeUnavailable,
				Field:     path,
				Message:   "the settings do not allow this field here",
				Challenge: challenge.Explanations,
			}
		case !status.Fair:
			challenge := Challenge(name, fields, conditions, SettingsFields{})
			return &Error{
				Code:      CodeInvalid,
				Field:     path,
				Message:   "the settings do not allow this value",
				Challenge: challenge.Explanations,
			}
		}
	}
	return nil
}

// checkValues runs the checks the generated check cannot run.
func (s *Settings) checkValues() error {
	if s.Server.Socket != "" {
		// depcheck keeps server->config disjoint from client, so this check
		// mirrors client.ValidateSocketPath; cmd/poo TestSocketPathValidationParity
		// pins both to the same rules.
		path := strings.TrimPrefix(s.Server.Socket, "unix://")
		if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || hasTraversalSegment(path) {
			return &Error{Code: CodeInvalid, Field: "server.socket", Message: "must be an absolute path without NUL or .. components"}
		}
		clean := filepath.Clean(path)
		if clean == filepath.VolumeName(clean)+string(filepath.Separator) {
			return &Error{Code: CodeInvalid, Field: "server.socket", Message: "must name a file path, not /"}
		}
		if len(path) > 103 {
			return &Error{Code: CodeInvalid, Field: "server.socket", Message: "exceeds 103 bytes"}
		}
	}
	if err := s.checkRoles(); err != nil {
		return err
	}
	if err := s.checkCLIEndpoints(); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(s.Models)) {
		model := s.Models[name]
		if err := model.Retry.Validate(); err != nil {
			var ce *core.ConfigError
			if errors.As(err, &ce) {
				field := "models." + name + ".retry." + ce.Field
				return &Error{Code: CodeInvalid, Field: field, Message: field + " must not be negative"}
			}
			return err
		}
	}
	if err := s.checkHooks(); err != nil {
		return err
	}
	if err := s.checkRules(); err != nil {
		return err
	}
	if err := s.checkProfilePermissions(); err != nil {
		return err
	}
	if err := s.checkWorkspaces(); err != nil {
		return err
	}
	if err := s.checkManifestPaths(); err != nil {
		return err
	}
	if err := s.checkManifestCommands(); err != nil {
		return err
	}
	if s.Feeds.MaxInstances < 0 {
		return &Error{Code: CodeInvalid, Field: "feeds.max_instances", Message: "must not be negative"}
	}
	if n := s.Feeds.Filter.MaxBytes; n != nil && *n < minFeedFilterBytes {
		return &Error{Code: CodeInvalid, Field: "feeds.filter.max_bytes", Message: fmt.Sprintf("must be at least %d bytes", minFeedFilterBytes)}
	}
	if err := s.checkAskers(); err != nil {
		return err
	}
	code := s.Tools.Codemode
	if n := code.MaxScriptDepth; n != nil && *n < 0 {
		return &Error{Code: CodeInvalid, Field: "tools.codemode.max_script_depth", Message: "must not be negative"}
	}
	if n := code.MaxScriptCalls; n != nil && *n < 0 {
		return &Error{Code: CodeInvalid, Field: "tools.codemode.max_script_calls", Message: "must not be negative"}
	}
	// An unset engine is the default one, so a settings file that names
	// no engine still cannot ask for a limit the engine it gets does not
	// honor.
	engine := DefaultCodemodeEngine
	if code.Engine != nil {
		engine = *code.Engine
	}
	if engine == "quickjs" && code.ExecSteps != nil && *code.ExecSteps != 0 {
		return &Error{
			Code:    CodeInvalid,
			Field:   "tools.codemode.exec_steps",
			Message: "quickjs does not support the exec_steps limit; use timeout_s, or set tools.codemode.engine to starlark",
		}
	}
	return s.checkFiles()
}

// hasTraversalSegment reports whether any segment is a parent-directory
// traversal, including the forms Win32 normalizes to ".." by trimming
// trailing dots and spaces. It mirrors client.hasTraversalSegment; config
// does not import the client package so the server stays off the client.
func hasTraversalSegment(path string) bool {
	for len(path) > 0 {
		var segment string
		if i := strings.IndexAny(path, `/\`); i >= 0 {
			segment, path = path[:i], path[i+1:]
		} else {
			segment, path = path, ""
		}
		if isTraversalSegment(segment) {
			return true
		}
	}
	return false
}

func isTraversalSegment(segment string) bool {
	if segment == "" || segment == "." {
		return false
	}
	if strings.TrimRight(segment, ". ") == ".." {
		return true
	}
	return strings.ContainsRune(segment, '.') && strings.Trim(segment, ". ") == ""
}

// checkWorkspaces validates the top-level and per-profile workspace blocks.
//
// Remote map entries are always validated as remote bindings, even when
// address is empty, so an absolute path cannot quietly pass local rules.
// The default's shape is checked, but its target may be a local workspace
// saved at runtime and its existence is not checked here. The credential
// environment names collected from every binding are reserved: a settings
// env set or a workspace preset cannot rebind one into a model-issued child.
func (s *Settings) checkWorkspaces() error {
	if err := checkWorkspaceOptions("workspaces", s.Workspaces); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(s.Profiles)) {
		if err := checkWorkspaceOptions("profiles."+name+".workspaces", s.Profiles[name].Workspaces); err != nil {
			return err
		}
	}
	names := workspaceCredentialEnvNames(s)
	if len(names) == 0 {
		return nil
	}
	reserved := make(map[string]bool, len(names))
	for _, name := range names {
		reserved[name] = true
		if _, ok := s.Tools.Env.Set[name]; ok {
			return &Error{
				Code:    CodeInvalid,
				Field:   "tools.env.set." + name,
				Message: fmt.Sprintf("the credential environment variable %q is reserved for a remote workspace and cannot be set here", name),
			}
		}
	}
	blocks := []struct {
		field   string
		options *core.WorkspaceOptions
	}{{field: "workspaces", options: s.Workspaces}}
	for _, name := range slices.Sorted(maps.Keys(s.Profiles)) {
		blocks = append(blocks, struct {
			field   string
			options *core.WorkspaceOptions
		}{field: "profiles." + name + ".workspaces", options: s.Profiles[name].Workspaces})
	}
	for _, block := range blocks {
		if block.options == nil {
			continue
		}
		for _, preset := range slices.Sorted(maps.Keys(block.options.Presets)) {
			for _, key := range slices.Sorted(maps.Keys(block.options.Presets[preset])) {
				if !reserved[key] {
					continue
				}
				return &Error{
					Code:    CodeInvalid,
					Field:   block.field + ".presets." + preset + "." + key,
					Message: fmt.Sprintf("the preset %q cannot set the workspace credential environment variable %q", preset, key),
				}
			}
		}
	}
	return nil
}

func checkWorkspaceOptions(field string, options *core.WorkspaceOptions) error {
	if options == nil {
		return nil
	}
	for _, preset := range slices.Sorted(maps.Keys(options.Presets)) {
		if preset == "" {
			return &Error{Code: CodeInvalid, Field: field + ".presets", Message: "a workspace preset name cannot be empty"}
		}
		if err := (core.RemoteWorkspace{Address: "unix:///preset", CredentialEnv: "POO_KEY", Preset: preset}).Validate(options); err != nil {
			return &Error{Code: CodeInvalid, Field: field + ".presets." + preset, Message: err.Error()}
		}
	}
	if options.Default != "" && !core.ValidWorkspaceName(options.Default) {
		return &Error{Code: CodeInvalid, Field: field + ".default", Message: "a workspace default must be a valid workspace name"}
	}
	for _, name := range slices.Sorted(maps.Keys(options.Remotes)) {
		binding := options.Remotes[name]
		remoteField := field + ".remotes." + name
		if !core.ValidWorkspaceName(name) {
			return &Error{Code: CodeInvalid, Field: remoteField, Message: "a remote workspace map key must be a valid workspace name"}
		}
		if binding.Name != "" && binding.Name != name {
			return &Error{Code: CodeInvalid, Field: remoteField + ".name", Message: fmt.Sprintf("the binding name %q must match its map key %q", binding.Name, name)}
		}
		if strings.TrimSpace(binding.Address) == "" {
			return &Error{Code: CodeInvalid, Field: remoteField + ".address", Message: "a remote workspace needs an address"}
		}
		if _, err := protocol.ParseAddress(binding.Address); err != nil {
			return &Error{Code: CodeInvalid, Field: remoteField + ".address", Message: err.Error()}
		}
		if err := binding.Validate(options); err != nil {
			return &Error{Code: CodeInvalid, Field: remoteField, Message: err.Error()}
		}
	}
	return nil
}

// checkRoles checks that the settings name the roles they know.
//
// The names are the catalog's vocabulary: a role lives here and in the
// catalog's opsForRole, and a new role name must join both in the same
// change — a name that stops here alone disables its operation check,
// for the catalog answers a role it does not know with no operations.
func (s *Settings) checkRoles() error {
	for name := range s.Roles {
		if roleKnown(name) {
			continue
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   "roles." + name,
			Message: "the settings do not have this role",
		}
	}
	return nil
}

// checkCLIEndpoints checks that command-backed and cli_agent declarations name
// the one endpoint that serves them.
func (s *Settings) checkCLIEndpoints() error {
	for _, name := range slices.Sorted(maps.Keys(s.Endpoints)) {
		if problem := commandEndpointProblem(name, s.Endpoints[name].Command); problem != "" {
			return &Error{Code: CodeInvalid, Field: "endpoints." + name + ".command", Message: problem}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Models)) {
		model := s.Models[name]
		endpoint := model.Endpoint
		api := core.API(model.API)
		if fileModel, ok := s.modelsFileLayer.Models[name]; ok {
			if endpoint == "" {
				endpoint = fileModel.Endpoint
			}
			if api == "" {
				api = fileModel.API
			}
		}
		if api == "" {
			api = s.modelsFileLayer.Endpoints[endpoint].API
		}
		if api == "" {
			api = core.APIChatCompletions
		}
		if problem := cliEndpointProblem(endpoint, api); problem != "" {
			field := "models." + name + ".api"
			if api == core.APICLIAgent {
				field = "models." + name + ".endpoint"
			}
			return &Error{Code: CodeInvalid, Field: field, Message: problem}
		}
	}
	return nil
}

// checkHooks checks the hooks the settings declare.
//
// A hook is a graph of questions with a terminal decision at each leaf,
// and the point it runs at decides which matchers, decisions and
// failure policies it may use. The check is the whole of that: a hook
// the check accepts is one a runner can execute, so a spec that cannot
// run is a load failure and not a hook that fails mid-run.
func (s *Settings) checkHooks() error {
	for _, name := range slices.Sorted(maps.Keys(s.Hooks)) {
		if name == "" {
			return &Error{Code: CodeInvalid, Field: "hooks", Message: "a hook name cannot be empty"}
		}
		if _, err := hook.Validate(name, s.Hooks[name]); err != nil {
			return &Error{Code: CodeInvalid, Field: "hooks." + name, Err: err}
		}
	}
	return nil
}

// checkRules checks the permission rules.
//
// A rule matches on the tool's name or on the tool's class, never on
// both, and a command matcher names the tool it matches: a prefix or a
// substring on a class rule would have no argument to match, and a
// rule that matches nothing is a rule the operator thinks is doing
// something.
func (s *Settings) checkRules() error {
	return checkPermissionRules("permission.rules", s.Permission.Rules)
}

// checkPermissionRules checks rules under the named field prefix.
//
// The prefix is the settings key the rules came from: permission.rules
// for the top-level policy, or profiles.<name>.permission.rules for a
// named profile. A rule that matches nothing, or that cannot be
// evaluated, is a failure that names the key the operator wrote.
func checkPermissionRules(field string, rules []Rule) error {
	for i, rule := range rules {
		where := fmt.Sprintf("%s[%d]", field, i)
		switch {
		case rule.ToolAction != "" && (rule.Tool == "" || rule.Class != ""):
			return &Error{
				Code:    CodeInvalid,
				Field:   where + ".tool_action",
				Message: "tool_action requires a tool and cannot match a class",
			}
		case rule.Tool == "" && rule.Class == "":
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: "the rule matches neither a tool nor a class",
			}
		case rule.Tool != "" && rule.Class != "":
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: "the rule matches both a tool and a class",
			}
		}
		if rule.Class != "" {
			switch rule.Class {
			case "read_only", "side_effecting":
			default:
				return &Error{
					Code:    CodeInvalid,
					Field:   where + ".class",
					Message: fmt.Sprintf("the class %q is not one the tools have", rule.Class),
				}
			}
		}
		if rule.CommandPrefix != "" && rule.Tool == "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   where + ".command_prefix",
				Message: "a command prefix is only valid on a rule that names a tool",
			}
		}
		if len(rule.CommandContains) > 0 && rule.Tool == "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   where + ".command_contains",
				Message: "a command substring is only valid on a rule that names a tool",
			}
		}
		if rule.CommandPrefix != "" && len(rule.CommandContains) > 0 {
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: "a rule carries a command prefix or command substrings, never both",
			}
		}
		for _, substring := range rule.CommandContains {
			if substring == "" {
				return &Error{
					Code:    CodeInvalid,
					Field:   where + ".command_contains",
					Message: "a command substring is empty, and a substring that matches everywhere matches everything",
				}
			}
		}
		switch rule.Action {
		case "allow", "ask", "deny":
		default:
			return &Error{
				Code:    CodeInvalid,
				Field:   where + ".action",
				Message: fmt.Sprintf("the action %q is not one of allow, ask, deny", rule.Action),
			}
		}
	}
	return nil
}

// checkProfilePermissions checks the permission and job fields a named profile
// may carry.
//
// The fields are checked under the profile's own key, so a malformed
// policy in a profiles file names the profile and not the top-level
// permission block.
func (s *Settings) checkProfilePermissions() error {
	for _, name := range slices.Sorted(maps.Keys(s.Profiles)) {
		definition := s.Profiles[name]
		field := "profiles." + name + ".permission"
		if err := checkPermissionUnmatched(field+".unmatched", definition.Permission.Unmatched); err != nil {
			return err
		}
		if err := checkPermissionRules(field+".rules", definition.Permission.Rules); err != nil {
			return err
		}
		if err := checkDoomLoop(field+".doom_loop", definition.Permission.DoomLoop); err != nil {
			return err
		}
		if err := checkProfileJobs("profiles."+name+".jobs", definition.Jobs); err != nil {
			return err
		}
	}
	return nil
}

func checkDoomLoop(field string, d DoomLoop) error {
	if d.Threshold != nil && *d.Threshold < 1 {
		return &Error{Code: CodeInvalid, Field: field + ".threshold", Message: field + ".threshold must be at least one repeat"}
	}
	if d.NearThreshold != nil && *d.NearThreshold < 1 {
		return &Error{Code: CodeInvalid, Field: field + ".near_threshold", Message: field + ".near_threshold must be at least one repeat"}
	}
	if d.Action != nil {
		switch *d.Action {
		case "allow", "ask", "deny":
		default:
			return &Error{Code: CodeInvalid, Field: field + ".action", Message: fmt.Sprintf("the action %q is not one of allow, ask, deny", *d.Action)}
		}
	}
	return nil
}

func checkProfileJobs(field string, j ProfileJobs) error {
	if j.AutoBackgroundS != nil && *j.AutoBackgroundS < 0 {
		return &Error{Code: CodeInvalid, Field: field + ".auto_background_s", Message: field + ".auto_background_s must not be negative"}
	}
	if j.WaitGuard.SleepThresholdS != nil && *j.WaitGuard.SleepThresholdS < 0 {
		return &Error{Code: CodeInvalid, Field: field + ".wait_guard.sleep_threshold_s", Message: field + ".wait_guard.sleep_threshold_s must not be negative"}
	}
	if j.WaitGuard.AutoWaitThreshold != nil && *j.WaitGuard.AutoWaitThreshold < 0 {
		return &Error{Code: CodeInvalid, Field: field + ".wait_guard.auto_wait_threshold", Message: field + ".wait_guard.auto_wait_threshold must not be negative"}
	}
	return nil
}

// checkManifestPaths checks the manifest paths a named profile adds.
//
// An empty path names nothing to load and is refused under the key the
// operator wrote.
func (s *Settings) checkManifestPaths() error {
	for _, name := range slices.Sorted(maps.Keys(s.Profiles)) {
		definition := s.Profiles[name]
		field := "profiles." + name
		if err := checkPaths(field+".cli_registry_paths", definition.CLIRegistryPaths); err != nil {
			return err
		}
		if err := checkPaths(field+".feeds_paths", definition.FeedsPaths); err != nil {
			return err
		}
	}
	return nil
}

// checkPaths checks one manifest path list under the field it came from.
func checkPaths(field string, paths []string) error {
	for i, path := range paths {
		if strings.TrimSpace(path) == "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   fmt.Sprintf("%s[%d]", field, i),
				Message: "a manifest path cannot be empty",
			}
		}
	}
	return nil
}

// checkManifestCommands checks the commands whose output is a manifest: the
// top-level lists and the ones a named profile replaces them with.
//
// A command is bare argv, so a list holds a program and its arguments. An
// empty list has no program to run, and an empty program is no program at
// all: both are failures that name the key the operator wrote, because a
// command that cannot run and slips this check leaves the build without
// the manifest it was to print.
func (s *Settings) checkManifestCommands() error {
	if err := checkCommands("cli_registry.commands", s.CLIRegistry.Commands); err != nil {
		return err
	}
	if err := checkCommands("feeds.commands", s.Feeds.Commands); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(s.Profiles)) {
		definition := s.Profiles[name]
		field := "profiles." + name
		if err := checkCommands(field+".cli_registry_commands", definition.CLIRegistryCommands); err != nil {
			return err
		}
		if err := checkCommands(field+".feeds_commands", definition.FeedsCommands); err != nil {
			return err
		}
	}
	return nil
}

// checkCommands checks one command list under the field it came from.
func checkCommands(field string, commands [][]string) error {
	for i, argv := range commands {
		where := fmt.Sprintf("%s[%d]", field, i)
		if len(argv) == 0 {
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: "the command has no argv, and a command with no program to run produces no manifest",
			}
		}
		if strings.TrimSpace(argv[0]) == "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: "the command's program is empty",
			}
		}
	}
	return nil
}

// checkPermissionUnmatched checks an unmatched action, when one is set.
func checkPermissionUnmatched(field string, action *string) error {
	if action == nil {
		return nil
	}
	switch *action {
	case "allow", "ask", "deny":
		return nil
	}
	return &Error{
		Code:    CodeInvalid,
		Field:   field,
		Message: fmt.Sprintf("the action %q is not one of allow, ask, deny", *action),
	}
}

// checkAskers checks the asker chain.
//
// The chain names the askers it holds, in order. A chain the settings
// name with no askers is a chain with no askers: every ask goes to the
// fallback. What a known asker needs is a rule in the schema, on
// permission.askers; a name with no rule at all is a typo.
func (s *Settings) checkAskers() error {
	for i, name := range s.Permission.Askers {
		if name == "decide" || name == "wire" {
			continue
		}
		return &Error{
			Code:    CodeInvalid,
			Field:   fmt.Sprintf("permission.askers[%d]", i),
			Message: fmt.Sprintf("the asker %q is not one the settings know", name),
		}
	}
	return nil
}

// checkFiles checks the files the settings name.
//
// A path in the settings is relative to the working directory, the
// same as every other path a command line takes — except the ones the
// load resolved: the prompt's base file and the finish schema arrive
// beside the settings file.
func (s *Settings) checkFiles() error {
	if len(s.Tools.ProtectedPaths) > 0 {
		if _, err := protect.Compile(s.Tools.ProtectedPaths); err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "tools.protected_paths",
				Message: "the protected paths do not compile",
				Err:     err,
			}
		}
	}
	if s.SystemPrompt.BaseFile != "" {
		if _, err := os.Stat(s.SystemPrompt.BaseFile); err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "system_prompt.base_file",
				Message: "the file is not there",
				Err:     err,
			}
		}
	}
	if value := s.Session.UserPromptFile; value != nil && *value != "" {
		path, err := expandHome(*value)
		if err == nil {
			_, err = os.Stat(path)
		}
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "session.user_prompt_file",
				Message: "the file is not there",
				Err:     err,
			}
		}
	}
	if s.Finish.SchemaFile != "" {
		data, err := os.ReadFile(s.Finish.SchemaFile)
		if err != nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   "finish.schema_file",
				Message: "the file is not there",
				Err:     err,
			}
		}
		if !json.Valid(data) {
			return &Error{
				Code:    CodeInvalid,
				Field:   "finish.schema_file",
				Message: "the file is not JSON",
			}
		}
	}
	return nil
}

// statusOf returns the availability of the named field.
//
// The availability and the fields have the same field names, so the
// name is the link between them.
func statusOf(availability SettingsAvailability, name string) (FieldStatus, bool) {
	field := reflect.ValueOf(availability).FieldByName(name)
	if !field.IsValid() {
		return FieldStatus{}, false
	}
	status, ok := field.Interface().(FieldStatus)
	return status, ok
}

// fieldPath returns the name the settings give a field.
//
// The generated fields carry the settings' own names in their tags, so
// the failure names the key the operator wrote.
func fieldPath(field reflect.StructField) string {
	tag := field.Tag.Get("json")
	if tag == "" {
		return field.Name
	}
	name, _, _ := strings.Cut(tag, ",")
	return name
}
