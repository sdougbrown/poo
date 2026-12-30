package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// Discovery layers the user's settings below the project's. Each file is
// decoded, checked for unknown keys and has its file-relative paths made
// absolute on its own; the decoded values are then merged, and the checks run
// on the result, so one file may refer to what the other declares.

// additiveLists are the lists the project's items are appended to.
var additiveLists = map[string]bool{
	"tools.disabled":        true,
	"tools.protected_paths": true,
	"tools.env.scrub":       true,
	"cli_registry.paths":    true,
	"feeds.paths":           true,
	"mcp.paths":             true,
	"lsp.paths":             true,
	"skills.paths":          true,
	"system_prompt.remove":  true,
	"profiles_files":        true,
	"hooks_files":           true,
}

// prependedLists are the lists the project's items go in front of: the first
// permission rule that matches wins.
var prependedLists = map[string]bool{"permission.rules": true}

// replacedLists are the slice-typed settings whose project list replaces the
// user's list whole. Keeping them listed beside additiveLists and
// prependedLists lets TestEverySettingsSliceFieldHasAMergeRule catch any newly
// added slice field before it silently falls into a default rule.
var replacedLists = map[string]bool{
	"permission.askers":     true,
	"tools.bwrap.ro_binds":  true,
	"tools.bwrap.rw_binds":  true,
	"tools.defer":           true,
	"tools.env.passthrough": true,
	"cli_registry.commands": true,
	"feeds.commands":        true,
}

type exclusivePair struct {
	trigger string
	target  string
}

var (
	exclusivePairsOnce sync.Once
	exclusivePairsList []exclusivePair
)

// exclusivePairs returns every field-exclusivity rule the merge clears when
// the project layer sets the trigger field: every "disables" rule in the
// generated ruleMeta (settings_gen.go), plus the runtime-checked auth_file /
// pi_auth_file pair enforced by Settings.resolveCredentialFile.
func exclusivePairs() []exclusivePair {
	exclusivePairsOnce.Do(func() {
		fieldPaths := map[string]string{}
		rt := reflect.TypeOf(SettingsFields{})
		for i := range rt.NumField() {
			field := rt.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && name != "-" {
				fieldPaths[field.Name] = name
			}
		}
		for _, rule := range ruleMeta {
			if rule.RuleType != "disables" {
				continue
			}
			target, ok := fieldPaths[rule.Field]
			if !ok {
				panic(fmt.Sprintf("config: disables rule targets unknown field %q", rule.Field))
			}
			triggerName, hasPrefix := strings.CutPrefix(rule.Expr, "f.")
			triggerName, hasSuffix := strings.CutSuffix(triggerName, " != nil")
			if !hasPrefix || !hasSuffix {
				continue
			}
			trigger, ok := fieldPaths[triggerName]
			if !ok {
				panic(fmt.Sprintf("config: disables rule references unknown field %q", triggerName))
			}
			exclusivePairsList = append(exclusivePairsList, exclusivePair{trigger: trigger, target: target})
		}
		// Runtime-checked exclusivity in Settings.resolveCredentialFile (config/modelsfile.go).
		exclusivePairsList = append(exclusivePairsList,
			exclusivePair{trigger: "auth_file", target: "pi_auth_file"},
			exclusivePair{trigger: "pi_auth_file", target: "auth_file"},
		)
	})
	return exclusivePairsList
}

// settingsLayer is one file's settings, before any merge.
type settingsLayer struct {
	settings *Settings
	// document is the file normalized to JSON: which keys it wrote.
	document map[string]any
	// modelsPath is the models file the layer names or has beside it.
	modelsPath string
}

// modelsRef is a models file a merge imports.
type modelsRef struct {
	// path is the file.
	path string
	// named is the models_file that named it, empty for one found beside.
	named string
	// project says the project's layer declared it.
	project bool
}

// DiscoverAndLoad finds the settings files for explicit and workingDir via
// FindSettingsFiles and loads them via LoadMerged, returning the discovered
// paths (lowest to highest precedence) alongside the loaded settings.
func DiscoverAndLoad(explicit, workingDir string, strict bool) ([]string, *Settings, error) {
	paths, err := FindSettingsFiles(explicit, workingDir)
	if err != nil {
		return nil, nil, err
	}
	settings, err := LoadMerged(paths, strict)
	if err != nil {
		return nil, nil, err
	}
	return paths, settings, nil
}

// LoadMerged loads the settings files discovery found, given from the lowest
// precedence to the highest, as FindSettingsFiles returns them. No path loads
// the defaults and one path loads that file alone. Strict refuses every key
// the settings do not have, in any of the files.
func LoadMerged(paths []string, strict bool) (*Settings, error) {
	switch len(paths) {
	case 0:
		return LoadDefaults()
	case 1:
		return readFile(paths[0], strict)
	}
	var merged *Settings
	var models []modelsRef
	roles := &roleLayers{}
	for i, path := range paths {
		layer, err := readLayer(path, strict)
		if err != nil {
			return nil, fmt.Errorf("config: %s: %w", path, err)
		}
		s := layer.settings
		if layer.modelsPath != "" && !slices.ContainsFunc(models, func(r modelsRef) bool { return r.path == layer.modelsPath }) {
			models = append(models, modelsRef{path: layer.modelsPath, named: s.ModelsFile, project: i > 0})
		}
		roles.addLayer(s)
		if i == 0 {
			merged = s
			continue
		}
		mergeSettings(merged, layer)
	}
	roles.snapshotMerged(merged)
	merged.roleLayers = roles
	err := merged.importModelsLayers(models)
	if err == nil {
		err = merged.Check()
	}
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", strings.Join(paths, " + "), err)
	}
	return merged, nil
}

// readLayer reads one file of a merge, with every path that answers to the
// file's own directory made absolute.
func readLayer(path string, strict bool) (*settingsLayer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	s, normalized, err := decode(data, FormatFor(path), dir, strict)
	if err != nil {
		return nil, err
	}
	// The merged check sees one version, so each file checks its own against
	// the generated schema rule before merging.
	if s.Version != 0 {
		fields := SettingsFields{Version: number(float64(s.Version))}
		if !Check(fields, SettingsConditions{}, SettingsFields{}).Version.Fair {
			challenge := Challenge("Version", fields, SettingsConditions{}, SettingsFields{})
			return nil, &Error{
				Code:      CodeInvalid,
				Field:     "version",
				Message:   "the settings do not allow this value",
				Challenge: challenge.Explanations,
			}
		}
	}
	layer := &settingsLayer{settings: s}
	if err := json.Unmarshal(normalized, &layer.document); err != nil {
		return nil, err
	}
	for i := range s.warnings {
		s.warnings[i] += " (in " + path + ")"
	}
	if layer.modelsPath, err = s.modelsFilePath(dir); err != nil {
		return nil, err
	}
	if s.ModelsFile != "" {
		s.ModelsFile = layer.modelsPath
	}
	named := []*string{&s.AuthFile, &s.PiAuthFile}
	for _, list := range [][]string{s.ProfilesFiles, s.HooksFiles} {
		for i := range list {
			named = append(named, &list[i])
		}
	}
	for _, p := range named {
		if *p == "" {
			continue
		}
		if *p, err = resolveBeside(*p, dir); err != nil {
			return nil, err
		}
	}
	return layer, nil
}

// mergeSettings overlays a layer's settings onto dst.
func mergeSettings(dst *Settings, layer *settingsLayer) {
	src := layer.settings
	// One side of an exclusive pair, set above, drops the other set below.
	dstVal := reflect.ValueOf(dst).Elem()
	for _, pair := range exclusivePairs() {
		if documentHasPath(layer.document, pair.trigger) {
			zeroStructPath(dstVal, pair.target)
		}
	}
	mergeStruct(dstVal, reflect.ValueOf(src).Elem(), layer.document, "")
	// An empty asker list appends nothing and decodes like an absent one, so
	// whether it was named is carried apart from the list.
	dst.Permission.askersNamed = dst.Permission.askersNamed || src.Permission.askersNamed
	dst.warnings = append(dst.warnings, src.warnings...)
}

// documentHasPath reports whether a normalized settings document sets the
// dotted key path to a non-nil value.
func documentHasPath(document map[string]any, dotted string) bool {
	parts := strings.Split(dotted, ".")
	current := document
	for i, part := range parts {
		val := documentValue(current, part)
		if val == nil {
			return false
		}
		if i == len(parts)-1 {
			return true
		}
		nested, ok := val.(map[string]any)
		if !ok {
			return false
		}
		current = nested
	}
	return false
}

// zeroStructPath clears the struct field named by a dotted JSON tag path.
func zeroStructPath(v reflect.Value, dotted string) {
	parts := strings.Split(dotted, ".")
	current := v
	for i, part := range parts {
		for current.Kind() == reflect.Pointer {
			if current.IsNil() {
				return
			}
			current = current.Elem()
		}
		if current.Kind() != reflect.Struct {
			return
		}
		var matched reflect.Value
		for j := range current.NumField() {
			field := current.Type().Field(j)
			if field.PkgPath != "" {
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == part {
				matched = current.Field(j)
				break
			}
		}
		if !matched.IsValid() {
			return
		}
		if i == len(parts)-1 {
			matched.Set(reflect.Zero(matched.Type()))
			return
		}
		current = matched
	}
}

// mergeStruct overlays one struct. A nested struct merges field by field and a
// map key by key; everything else is replaced when the document wrote its key.
// Maps merge whether or not the document wrote them: a companion file fills a
// profiles or hooks map the settings file never mentions.
func mergeStruct(dst, src reflect.Value, document map[string]any, prefix string) {
	for i := range dst.NumField() {
		field := dst.Type().Field(i)
		if field.PkgPath != "" {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		path := prefix + name
		value := documentValue(document, name)
		from, to := src.Field(i), dst.Field(i)
		switch {
		case field.Type.Kind() == reflect.Struct:
			nested, _ := value.(map[string]any)
			mergeStruct(to, from, nested, path+".")
		case field.Type.Kind() == reflect.Map:
			if from.Len() == 0 {
				continue
			}
			out := reflect.MakeMap(field.Type)
			for _, m := range []reflect.Value{to, from} {
				for _, key := range m.MapKeys() {
					out.SetMapIndex(key, m.MapIndex(key))
				}
			}
			to.Set(out)
		case value == nil:
			// An absent key, or an explicit null, inherits.
		case prependedLists[path]:
			to.Set(reflect.AppendSlice(from, to))
		case additiveLists[path]:
			list := slices.Concat(to.Interface().([]string), from.Interface().([]string))
			seen := map[string]bool{}
			list = slices.DeleteFunc(list, func(item string) bool {
				duplicate := seen[item]
				seen[item] = true
				return duplicate
			})
			to.Set(reflect.ValueOf(list))
		default:
			to.Set(from)
		}
	}
}

// documentValue returns a key's value, matching the name the way the decoder
// does: exactly, then without regard to case.
func documentValue(document map[string]any, name string) any {
	if value, ok := document[name]; ok {
		return value
	}
	for _, key := range slices.Sorted(maps.Keys(document)) {
		if strings.EqualFold(key, name) {
			return document[key]
		}
	}
	return nil
}

// importModelsLayers is importPi for merged settings: one credential file,
// the built-in providers, then each layer's models file from the lowest up.
func (s *Settings) importModelsLayers(models []modelsRef) error {
	var err error
	if s.credentialPath, err = s.mergedCredentialFile(models); err != nil {
		return err
	}
	if err := s.applyBuiltinProviders(os.Getenv(EnvBuiltinModels)); err != nil {
		return err
	}
	named := s.ModelsFile
	for _, ref := range models {
		s.ModelsFile = ref.named
		if err := s.importModelsFile(ref.path); err != nil {
			return err
		}
	}
	s.gateBuiltinEndpoints()
	s.ModelsFile = named
	return nil
}

// mergedCredentialFile selects the credential file of merged settings. A named
// file wins, then a credential beside the project's models file, then what the
// user's own setup answers: a project that declares a model does not sign the
// user out.
func (s *Settings) mergedCredentialFile(models []modelsRef) (string, error) {
	if s.AuthFile != "" || s.PiAuthFile != "" || len(models) == 0 {
		return s.resolveCredentialFile("", "")
	}
	top := models[len(models)-1]
	beside := besideCredentialFile(top.path)
	if !top.project || fileExists(beside) {
		return beside, nil
	}
	if !models[0].project {
		return besideCredentialFile(models[0].path), nil
	}
	if fallback := defaultCredentialFile(); fileExists(fallback) {
		return fallback, nil
	}
	return beside, nil
}
