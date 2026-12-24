package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sdougbrown/poo/provider/catalog"
)

// RoleResolution holds the effective role assignments and their sources.
type RoleResolution struct {
	// Roles are the effective role assignments, by role name.
	Roles map[catalog.Role]string
	// Sources are the settings or flag each assignment came from, by
	// role name.
	Sources map[catalog.Role]string
	// Reasoning is the effective chat reasoning level. It is empty when
	// the launch sends no reasoning field.
	Reasoning string
	// ReasoningSource names the scope that decided Reasoning. It is
	// empty when no scope set a level.
	ReasoningSource string
}

// Apply overlays the resolved roles and reasoning without changing s.
func (r *RoleResolution) Apply(s *Settings) *Settings {
	effective := *s
	roles := make(map[string]string, len(r.Roles))
	for role, model := range r.Roles {
		roles[string(role)] = model
	}
	effective.Roles = roles
	if r.Reasoning == "" {
		effective.Reasoning.Chat = nil
	} else {
		level := r.Reasoning
		effective.Reasoning.Chat = &level
	}
	// The resolved roles are the whole answer.
	if effective.roleLayers != nil {
		applied := &roleLayers{
			layers: []roleLayer{{
				roles:     maps.Clone(effective.Roles),
				reasoning: cloneStringPtr(effective.Reasoning.Chat),
			}},
		}
		applied.snapshotMerged(&effective)
		effective.roleLayers = applied
	}
	return &effective
}

// roleLayer is one file's inline roles, chat reasoning, and roles_file.
type roleLayer struct {
	roles     map[string]string
	reasoning *string
	rolesFile string
}

// roleLayers keeps each merged file's role layer apart so an earlier file's
// roles_file does not outrank a later file's inline roles or reasoning. It
// also records the load-time merged fields so any post-load mutation to s.Roles,
// s.Reasoning.Chat, or s.RolesFile still applies on top, matching single-file
// resolution.
type roleLayers struct {
	layers          []roleLayer
	mergedRoles     map[string]string
	mergedReasoning *string
	mergedRolesFile string
}

// addLayer appends one file's inline roles, chat reasoning, and roles_file.
func (l *roleLayers) addLayer(s *Settings) {
	l.layers = append(l.layers, roleLayer{
		roles:     maps.Clone(s.Roles),
		reasoning: cloneStringPtr(s.Reasoning.Chat),
		rolesFile: s.RolesFile,
	})
}

// snapshotMerged records the merged settings' live role fields right after
// LoadMerged finishes so ResolveLaunchRoles can detect post-load mutations.
func (l *roleLayers) snapshotMerged(s *Settings) {
	l.mergedRoles = maps.Clone(s.Roles)
	l.mergedReasoning = cloneStringPtr(s.Reasoning.Chat)
	l.mergedRolesFile = s.RolesFile
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ResolveLaunchRoles resolves the roles and reasoning a launch runs with.
//
// Precedence runs from settings to file defaults to the exact profile entry
// to explicit overrides. Profile ancestry does not affect assignments.
// Merged settings run that sequence per file from lowest to highest precedence,
// then apply any post-load mutations made to the live Settings fields. An
// explicit --roles-file replaces the settings' roles_file layers, matching
// single-file mode.
func (s *Settings) ResolveLaunchRoles(overrides Overrides, profile string) (*RoleResolution, error) {
	resolution := &RoleResolution{
		Roles:   map[catalog.Role]string{},
		Sources: map[catalog.Role]string{},
	}

	if layers := s.roleLayers; layers != nil {
		for _, layer := range layers.layers {
			applyRoleScope(resolution, roleScope{
				roles:          layer.roles,
				reasoning:      layer.reasoning,
				roleSource:     "roles",
				reasoningField: "reasoning.chat",
			})
			if overrides.RolesFile == "" {
				if err := applyRolesFile(resolution, layer.rolesFile, "roles_file", profile); err != nil {
					return nil, err
				}
			}
		}
		// Apply any post-load mutations made to the live Settings fields.
		var mutatedRoles map[string]string
		for role, model := range s.Roles {
			if prev, existed := layers.mergedRoles[role]; !existed || prev != model {
				if mutatedRoles == nil {
					mutatedRoles = map[string]string{}
				}
				mutatedRoles[role] = model
			}
		}
		var mutatedReasoning *string
		if !equalStringPtr(s.Reasoning.Chat, layers.mergedReasoning) {
			mutatedReasoning = s.Reasoning.Chat
		}
		if len(mutatedRoles) > 0 || mutatedReasoning != nil {
			applyRoleScope(resolution, roleScope{
				roles:          mutatedRoles,
				reasoning:      mutatedReasoning,
				roleSource:     "roles",
				reasoningField: "reasoning.chat",
			})
		}
		if overrides.RolesFile == "" && s.RolesFile != layers.mergedRolesFile && s.RolesFile != "" {
			if err := applyRolesFile(resolution, s.RolesFile, "roles_file", profile); err != nil {
				return nil, err
			}
		}
		if err := applyRolesFile(resolution, overrides.RolesFile, "--roles-file", profile); err != nil {
			return nil, err
		}
	} else {
		applyRoleScope(resolution, roleScope{
			roles:          s.Roles,
			reasoning:      s.Reasoning.Chat,
			roleSource:     "roles",
			reasoningField: "reasoning.chat",
		})
		path, field := overrides.RolesFile, "--roles-file"
		if path == "" {
			path, field = s.RolesFile, "roles_file"
		}
		if err := applyRolesFile(resolution, path, field, profile); err != nil {
			return nil, err
		}
	}

	if overrides.Model != "" {
		source := overrides.ModelSource
		if source == "" {
			source = "model"
		}
		resolution.Roles[catalog.RoleChat] = overrides.Model
		resolution.Sources[catalog.RoleChat] = source
		if overrides.Reasoning != "" {
			resolution.Reasoning = overrides.Reasoning
			resolution.ReasoningSource = "--reasoning-effort"
		} else {
			resolution.Reasoning = ""
			resolution.ReasoningSource = source
		}
	} else if overrides.Reasoning != "" {
		resolution.Reasoning = overrides.Reasoning
		resolution.ReasoningSource = "--reasoning-effort"
	}
	return resolution, nil
}

// applyRolesFile overlays a roles file's defaults and its entry for the
// profile. An empty path applies nothing.
func applyRolesFile(resolution *RoleResolution, path, field, profile string) error {
	if path == "" {
		return nil
	}
	resolved, err := resolvePath(path, "", false)
	if err != nil {
		return &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the roles file cannot be resolved",
			Err:     err,
		}
	}
	file, err := readRolesDocument(resolved, field)
	if err != nil {
		return err
	}
	applyRoleScope(resolution, roleScope{
		roles:          file.Roles,
		reasoning:      file.Reasoning.Chat,
		roleSource:     "roles_file.roles",
		reasoningField: "roles_file.reasoning.chat",
	})
	if profile != "" {
		if entry, ok := file.Profiles[profile]; ok {
			prefix := "roles_file.profiles." + profile
			applyRoleScope(resolution, roleScope{
				roles:          entry.Roles,
				reasoning:      entry.Reasoning.Chat,
				roleSource:     prefix + ".roles",
				reasoningField: prefix + ".reasoning.chat",
			})
		}
	}
	return nil
}

// roleScope is one layer of role and reasoning assignments.
type roleScope struct {
	// roles are the scope's assignments, by role name.
	roles map[string]string
	// reasoning is the scope's chat reasoning level, when it names one.
	reasoning *string
	// roleSource is the prefix an assignment's source is reported
	// under, e.g. roles_file.profiles.reviewer.roles.
	roleSource string
	// reasoningField is the field the scope's reasoning came from.
	reasoningField string
}

// applyRoleScope overlays one scope. A new chat assignment without a
// reasoning level resets reasoning to the model default.
func applyRoleScope(resolution *RoleResolution, scope roleScope) {
	chatAssigned := false
	for _, name := range slices.Sorted(maps.Keys(scope.roles)) {
		model := strings.TrimSpace(scope.roles[name])
		if model == "" || !roleKnown(name) {
			continue
		}
		role := catalog.Role(name)
		resolution.Roles[role] = model
		resolution.Sources[role] = scope.roleSource + "." + name
		if role == catalog.RoleChat {
			chatAssigned = true
		}
	}
	if scope.reasoning != nil && strings.TrimSpace(*scope.reasoning) != "" {
		resolution.Reasoning = strings.TrimSpace(*scope.reasoning)
		resolution.ReasoningSource = scope.reasoningField
		return
	}
	if chatAssigned {
		resolution.Reasoning = ""
		resolution.ReasoningSource = resolution.Sources[catalog.RoleChat]
	}
}

// roleKnown reports whether a role name is one the catalog holds.
func roleKnown(name string) bool {
	switch catalog.Role(name) {
	case catalog.RoleChat, catalog.RoleDecider, catalog.RoleCompaction, catalog.RoleEmbed:
		return true
	}
	return false
}

// rolesDocument is a roles file: the launch defaults, the optional chat
// reasoning level, and the per-profile entries.
//
// The document is decoded strictly: a key this file does not have is a
// failure that names it, rather than a value with no effect.
type rolesDocument struct {
	// Roles are the file's default assignments, by role name.
	Roles map[string]string `json:"roles,omitempty"`
	// Reasoning is the file's default chat reasoning level.
	Reasoning Reasoning `json:"reasoning,omitempty"`
	// Profiles are the entries that apply to one exact profile name.
	Profiles map[string]rolesProfile `json:"profiles,omitempty"`
}

// rolesProfile is one profile's entry in a roles file.
type rolesProfile struct {
	// Roles are the entry's assignments, by role name.
	Roles map[string]string `json:"roles,omitempty"`
	// Reasoning is the entry's chat reasoning level.
	Reasoning Reasoning `json:"reasoning,omitempty"`
}

// readRolesDocument reads and validates a roles file.
//
// The file is YAML, with JSON read as the same shape. A file that does
// not decode, names an unknown key or role, or leaves an assignment
// empty is refused here, before any build reads it.
func readRolesDocument(path, field string) (*rolesDocument, error) {
	document, err := readYAMLDocument(path, "the roles file")
	if err != nil {
		return nil, &Error{Code: CodeInvalid, Field: field, Err: err}
	}
	var file rolesDocument
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the roles file does not decode",
			Err:     err,
		}
	}
	if err := file.validate(); err != nil {
		return nil, locateRoleError(err, field)
	}
	if file.empty() {
		return nil, &Error{
			Code:    CodeInvalid,
			Field:   field,
			Message: "the roles file declares no roles, reasoning or profiles",
		}
	}
	return &file, nil
}

// empty reports whether the document carries nothing to apply.
func (f *rolesDocument) empty() bool {
	return len(f.Roles) == 0 && f.Reasoning.Chat == nil && len(f.Profiles) == 0
}

// validate checks the document's role names, assignments and reasoning
// keys.
func (f *rolesDocument) validate() error {
	if err := validateRoleAssignments(f.Roles, "roles"); err != nil {
		return err
	}
	if err := validateReasoning(f.Reasoning, "reasoning"); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(f.Profiles)) {
		if strings.TrimSpace(name) == "" {
			return &Error{Code: CodeInvalid, Field: "profiles", Message: "a profile name cannot be empty"}
		}
		entry := f.Profiles[name]
		prefix := "profiles." + name
		if err := validateRoleAssignments(entry.Roles, prefix+".roles"); err != nil {
			return err
		}
		if err := validateReasoning(entry.Reasoning, prefix+".reasoning"); err != nil {
			return err
		}
		if len(entry.Roles) == 0 && entry.Reasoning.Chat == nil {
			return &Error{
				Code:    CodeInvalid,
				Field:   prefix,
				Message: "the profile declares no roles and no reasoning",
			}
		}
	}
	return nil
}

// validateRoleAssignments checks a scope's role names and model refs.
func validateRoleAssignments(roles map[string]string, field string) error {
	for _, name := range slices.Sorted(maps.Keys(roles)) {
		where := field + "." + name
		if !roleKnown(name) {
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: fmt.Sprintf("%q is not a role the catalog holds", name),
			}
		}
		if strings.TrimSpace(roles[name]) == "" {
			return &Error{
				Code:    CodeInvalid,
				Field:   where,
				Message: "the assignment names no model",
			}
		}
	}
	return nil
}

// validateReasoning checks a scope's reasoning key.
func validateReasoning(reasoning Reasoning, field string) error {
	if reasoning.Chat != nil && strings.TrimSpace(*reasoning.Chat) == "" {
		return &Error{
			Code:    CodeInvalid,
			Field:   field + ".chat",
			Message: "the reasoning level is empty",
		}
	}
	return nil
}

// locateRoleError puts the roles file's own field under the setting or
// flag that named the file.
func locateRoleError(err error, field string) error {
	var located *Error
	if !errors.As(err, &located) || located.Field == "" {
		return err
	}
	name := located.Field
	if name == field || strings.HasPrefix(name, field+".") {
		return err
	}
	copied := *located
	copied.Field = field + "." + name
	return &copied
}
