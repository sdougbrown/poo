package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	cliregistry "github.com/sdougbrown/cli-registry"
	"github.com/sdougbrown/cli-registry/manifest"
	"github.com/umpire-tools/umpire-go"
)

// availabilityRuleTypes are the rule shapes a manifest's availability block
// accepts, mirroring cli-registry: rules reference declared conditions only,
// never other tools' values.
var availabilityRuleTypes = map[string]bool{
	"requires": true, "enabledWhen": true, "disables": true, "anyOf": true, "eitherOf": true,
}

type manifestUnit struct {
	source    cliregistry.Source
	doc       *manifest.Document
	fileDir   string
	toolNames []string
}

type catalogAvailability struct {
	conditions     map[string]string
	conditionOwner map[string]string
	gated          map[string]bool
	units          []availabilityUnit
}

type availabilityUnit struct {
	engine     *umpire.Umpire
	scope      []string
	conditions map[string]string
}

// loadManifestUnits expands sources into individual manifests while keeping
// manifest.LoadSources' ordering, deduplication, version checks, and
// duplicate-tool errors.
func loadManifestUnits(sources ...cliregistry.Source) ([]manifestUnit, map[string]bool, error) {
	var units []manifestUnit
	seen := map[string]bool{}
	toolSource := map[string]string{}
	allLoaded := map[string]bool{}
	version := 0

	addUnit := func(unit manifestUnit) error {
		if version == 0 {
			version = unit.doc.Version
		} else if unit.doc.Version != version {
			return &cliregistry.LoadError{
				Err: fmt.Errorf("manifest %s: version %d conflicts with %d: %w", unit.doc.Path, unit.doc.Version, version, manifest.ErrUnsupportedVersion),
			}
		}
		names := make([]string, 0, len(unit.doc.Tools))
		for name := range unit.doc.Tools {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if prev, dup := toolSource[name]; dup {
				return &cliregistry.LoadError{
					Err: fmt.Errorf("tool %q defined in both %s and %s: %w", name, prev, unit.doc.Path, manifest.ErrDuplicateTool),
				}
			}
			toolSource[name] = unit.doc.Path
			allLoaded[name] = true
		}
		unit.toolNames = names
		units = append(units, unit)
		return nil
	}

	for i, src := range sources {
		if err := validateSource(i, src); err != nil {
			return nil, nil, &cliregistry.LoadError{Err: err}
		}
		if src.Path != "" {
			files, err := manifest.Discover(src.Path)
			if err != nil {
				return nil, nil, &cliregistry.LoadError{Err: err}
			}
			for _, f := range files {
				abs, err := filepath.Abs(f)
				if err != nil {
					return nil, nil, &cliregistry.LoadError{Err: err}
				}
				if seen[abs] {
					continue
				}
				seen[abs] = true
				doc, err := manifest.Parse(abs)
				if err != nil {
					return nil, nil, &cliregistry.LoadError{Err: err}
				}
				if err := addUnit(manifestUnit{
					source:  cliregistry.Source{Path: abs},
					doc:     doc,
					fileDir: filepath.Dir(abs),
				}); err != nil {
					return nil, nil, err
				}
			}
			continue
		}
		data := src.Data
		if src.Reader != nil {
			b, err := io.ReadAll(src.Reader)
			if err != nil {
				return nil, nil, &cliregistry.LoadError{Err: fmt.Errorf("manifest %s: read: %w", src.Name, err)}
			}
			data = b
		}
		doc, err := parseInMemoryManifest(src.Name, src.Format, data)
		if err != nil {
			return nil, nil, &cliregistry.LoadError{Err: err}
		}
		if err := addUnit(manifestUnit{
			source: cliregistry.Source{Name: src.Name, Data: data, Format: src.Format},
			doc:    doc,
		}); err != nil {
			return nil, nil, err
		}
	}
	return units, allLoaded, nil
}

func validateSource(index int, s cliregistry.Source) error {
	set := 0
	if s.Path != "" {
		set++
	}
	if s.Data != nil {
		set++
	}
	if s.Reader != nil {
		set++
	}
	if set == 0 {
		return fmt.Errorf("manifest source #%d: set exactly one of Path, Data or Reader", index+1)
	}
	if set > 1 {
		label := s.Path
		if label == "" {
			label = s.Name
		}
		if label == "" {
			label = "unnamed"
		}
		return fmt.Errorf("manifest source #%d (%s): set only one of Path, Data or Reader", index+1, label)
	}
	if s.Path == "" {
		if s.Name == "" {
			return fmt.Errorf("manifest source #%d: an in-memory or stream source requires Name", index+1)
		}
		if s.Format != cliregistry.FormatJSON && s.Format != cliregistry.FormatYAML && s.Format != cliregistry.FormatTOML {
			return fmt.Errorf("manifest source #%d (%s): unknown format %d", index+1, s.Name, s.Format)
		}
	}
	return nil
}

func parseInMemoryManifest(name string, format cliregistry.Format, data []byte) (*manifest.Document, error) {
	var env struct {
		Version      int                        `json:"version"`
		Tools        map[string]json.RawMessage `json:"tools"`
		Availability json.RawMessage            `json:"availability"`
	}
	decodeName := name
	if format != cliregistry.FormatAuto && manifest.DetectFormat(name) != format {
		switch format {
		case cliregistry.FormatYAML:
			decodeName = "manifest.yaml"
		case cliregistry.FormatTOML:
			decodeName = "manifest.toml"
		default:
			decodeName = "manifest.json"
		}
	}
	if err := manifest.Decode(decodeName, data, &env); err != nil {
		if decodeName != name {
			return nil, fmt.Errorf("%s", strings.ReplaceAll(err.Error(), decodeName, name))
		}
		return nil, err
	}
	if env.Version != manifest.SupportedManifestVersion {
		return nil, fmt.Errorf("manifest %s: version %d: %w", name, env.Version, manifest.ErrUnsupportedVersion)
	}
	if env.Tools == nil {
		env.Tools = map[string]json.RawMessage{}
	}
	doc := &manifest.Document{
		Path:          name,
		Version:       env.Version,
		Tools:         env.Tools,
		ToolSource:    map[string]string{},
		ToolSourceDir: map[string]string{},
		Availability:  env.Availability,
	}
	for tool := range env.Tools {
		doc.ToolSource[tool] = name
	}
	return doc, nil
}

// toolOnlySource returns a Source carrying the unit's version and tools without
// its availability block so cli-registry compiles tools while ext/cli owns
// per-manifest availability evaluation. Relative cwd.roots on file-backed
// manifests are resolved against unit.fileDir first because in-memory sources
// have no directory on disk.
func toolOnlySource(unit manifestUnit) (cliregistry.Source, error) {
	tools := unit.doc.Tools
	if unit.fileDir != "" {
		rewritten := make(map[string]json.RawMessage, len(unit.doc.Tools))
		for name, raw := range unit.doc.Tools {
			updated, err := resolveToolCWDRoots(raw, unit.fileDir)
			if err != nil {
				return cliregistry.Source{}, err
			}
			rewritten[name] = updated
		}
		tools = rewritten
	}
	payload, err := json.Marshal(struct {
		Version int                        `json:"version"`
		Tools   map[string]json.RawMessage `json:"tools"`
	}{
		Version: unit.doc.Version,
		Tools:   tools,
	})
	if err != nil {
		return cliregistry.Source{}, err
	}
	return cliregistry.Source{
		Name:   unit.doc.Path,
		Data:   payload,
		Format: cliregistry.FormatJSON,
	}, nil
}

// resolveToolCWDRoots resolves relative string entries in cwd.roots against
// base using json.RawMessage containers so all other JSON tokens (including
// integers beyond 2^53 and decimal formatting) remain byte-identical.
// Malformed cwd shapes are left intact so cli-registry reports its own
// DefinitionError.
func resolveToolCWDRoots(raw json.RawMessage, base string) (json.RawMessage, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return raw, nil
	}
	cwdRaw, ok := body["cwd"]
	if !ok {
		return raw, nil
	}
	var cwd map[string]json.RawMessage
	if err := json.Unmarshal(cwdRaw, &cwd); err != nil {
		return raw, nil
	}
	rootsRaw, ok := cwd["roots"]
	if !ok {
		return raw, nil
	}
	var roots []json.RawMessage
	if err := json.Unmarshal(rootsRaw, &roots); err != nil {
		return raw, nil
	}
	changed := false
	for i, item := range roots {
		var root string
		if err := json.Unmarshal(item, &root); err != nil || root == "" || filepath.IsAbs(root) {
			continue
		}
		encoded, err := json.Marshal(filepath.Join(base, root))
		if err != nil {
			return nil, err
		}
		roots[i] = encoded
		changed = true
	}
	if !changed {
		return raw, nil
	}
	newRoots, err := json.Marshal(roots)
	if err != nil {
		return nil, err
	}
	cwd["roots"] = newRoots
	newCWD, err := json.Marshal(cwd)
	if err != nil {
		return nil, err
	}
	body["cwd"] = newCWD
	return json.Marshal(body)
}

func compileCatalogAvailability(units []manifestUnit, allLoaded map[string]bool) (*catalogAvailability, error) {
	ca := &catalogAvailability{
		conditions:     map[string]string{},
		conditionOwner: map[string]string{},
		gated:          map[string]bool{},
	}
	for _, unit := range units {
		if unit.doc.Availability == nil {
			continue
		}
		compiled, conds, err := compileUnitAvailability(unit, allLoaded)
		if err != nil {
			return nil, &cliregistry.LoadError{
				Err: fmt.Errorf("manifest %s: availability block: %w", unit.doc.Path, err),
			}
		}
		for _, name := range slices.Sorted(maps.Keys(conds)) {
			typ := conds[name]
			if prev, exists := ca.conditions[name]; exists && prev != typ {
				return nil, &cliregistry.LoadError{
					Err: fmt.Errorf(
						"manifest %s: availability condition %q declared as %q conflicts with %q in %s",
						unit.doc.Path, name, typ, prev, ca.conditionOwner[name],
					),
				}
			}
			ca.conditions[name] = typ
			ca.conditionOwner[name] = unit.doc.Path
		}
		for _, name := range compiled.scope {
			ca.gated[name] = true
		}
		ca.units = append(ca.units, compiled)
	}
	if len(ca.conditions) == 0 && len(ca.units) == 0 {
		return nil, nil
	}
	return ca, nil
}

func compileUnitAvailability(unit manifestUnit, allLoaded map[string]bool) (availabilityUnit, map[string]string, error) {
	var block struct {
		Conditions map[string]json.RawMessage `json:"conditions"`
		Rules      []json.RawMessage          `json:"rules"`
	}
	if err := json.Unmarshal(unit.doc.Availability, &block); err != nil {
		return availabilityUnit{}, nil, fmt.Errorf("decode availability: %w", err)
	}
	conditions := map[string]string{}
	for name, defRaw := range block.Conditions {
		var def struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(defRaw, &def); err != nil {
			return availabilityUnit{}, nil, fmt.Errorf("decode availability condition %q: %w", name, err)
		}
		if !slices.Contains(cliregistry.ConditionTypes, def.Type) {
			return availabilityUnit{}, nil, fmt.Errorf(
				"availability condition %q has type %q; consumer-typed conditions are %s",
				name, def.Type, strings.Join(cliregistry.ConditionTypes, ", "),
			)
		}
		conditions[name] = def.Type
	}
	for i, ruleRaw := range block.Rules {
		if err := validateAvailabilityRule(ruleRaw); err != nil {
			return availabilityUnit{}, nil, fmt.Errorf("availability rule %d: %w", i, err)
		}
	}

	var generic map[string]any
	if err := json.Unmarshal(unit.doc.Availability, &generic); err != nil {
		return availabilityUnit{}, nil, fmt.Errorf("decode availability: %w", err)
	}
	for key := range generic {
		if key != "conditions" && key != "rules" {
			return availabilityUnit{}, nil, fmt.Errorf(
				"availability block has unknown member %q; only conditions and rules are supported", key,
			)
		}
	}
	generic["version"] = float64(1)
	if _, hasRules := generic["rules"]; !hasRules {
		generic["rules"] = []any{}
	}
	rawRules, _ := generic["rules"].([]any)

	// Validate the unfiltered block against local tools plus every tool the
	// rules reference, so syntax or condition errors in rules targeting
	// currently unloaded tools still fail the load.
	validationFields := map[string]any{}
	for _, name := range unit.toolNames {
		validationFields[name] = map[string]any{}
	}
	for _, rule := range rawRules {
		collectRuleTargets(rule, validationFields)
	}
	full := maps.Clone(generic)
	full["fields"] = validationFields
	if err := validateUmpireObject(full); err != nil {
		return availabilityUnit{}, nil, err
	}

	// Keep only rules targeting loaded tools; rules naming unloaded tools
	// (such as dynamic or supervisor-injected entries) are skipped.
	filteredRules := make([]any, 0, len(rawRules))
	scopeSet := map[string]bool{}
	for _, name := range unit.toolNames {
		scopeSet[name] = true
	}
	for _, rule := range rawRules {
		filtered, kept := filterRuleForLoaded(rule, allLoaded, scopeSet)
		if kept {
			filteredRules = append(filteredRules, filtered)
		}
	}
	scope := slices.Sorted(maps.Keys(scopeSet))
	// Umpire requires at least one field; when a manifest has no local tools
	// and all of its rules targeted unloaded tools, keep the declared
	// conditions so Availability still checks caller inputs.
	if len(scope) == 0 {
		return availabilityUnit{conditions: conditions}, conditions, nil
	}
	fields := make(map[string]any, len(scope))
	for _, name := range scope {
		fields[name] = map[string]any{}
	}
	compiledObj := maps.Clone(generic)
	compiledObj["fields"] = fields
	compiledObj["rules"] = filteredRules
	schema, err := umpire.SchemaFromObject(compiledObj)
	if err != nil {
		return availabilityUnit{}, nil, fmt.Errorf("availability: %w", err)
	}
	engine, err := umpire.NewFromSchema(schema)
	if err != nil {
		return availabilityUnit{}, nil, fmt.Errorf("availability: %w", err)
	}
	return availabilityUnit{engine: engine, scope: scope, conditions: conditions}, conditions, nil
}

// validateConditionInputs checks that inputs provides every declared condition
// with a matching Umpire v1 type when a unit has no compiled engine.
func validateConditionInputs(conditions map[string]string, inputs map[string]any) error {
	for _, name := range slices.Sorted(maps.Keys(conditions)) {
		val, ok := inputs[name]
		if !ok {
			return fmt.Errorf("missing required availability condition %q", name)
		}
		typ := conditions[name]
		valid := false
		switch typ {
		case "boolean":
			_, valid = val.(bool)
		case "string":
			_, valid = val.(string)
		case "number":
			switch val.(type) {
			case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
				valid = true
			}
		case "string[]":
			switch s := val.(type) {
			case []string:
				valid = true
			case []any:
				valid = true
				for _, item := range s {
					if _, ok := item.(string); !ok {
						valid = false
						break
					}
				}
			}
		case "number[]":
			switch s := val.(type) {
			case []float64, []int:
				valid = true
			case []any:
				valid = true
				for _, item := range s {
					switch item.(type) {
					case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
					default:
						valid = false
					}
					if !valid {
						break
					}
				}
			}
		}
		if !valid {
			return fmt.Errorf("availability condition %q expects type %s, got %T", name, typ, val)
		}
	}
	return nil
}

func validateUmpireObject(obj map[string]any) error {
	schema, err := umpire.SchemaFromObject(obj)
	if err != nil {
		return fmt.Errorf("availability: %w", err)
	}
	if _, err := umpire.NewFromSchema(schema); err != nil {
		return fmt.Errorf("availability: %w", err)
	}
	return nil
}

func validateAvailabilityRule(raw json.RawMessage) error {
	var rule map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rule); err != nil {
		return fmt.Errorf("decode rule: %w", err)
	}
	var ruleType string
	if err := json.Unmarshal(rule["type"], &ruleType); err != nil {
		return fmt.Errorf("rule requires a string type")
	}
	if !availabilityRuleTypes[ruleType] {
		return fmt.Errorf(
			"rule type %q is not an availability rule; availability rules reference declared conditions only",
			ruleType,
		)
	}
	if ruleType == "requires" {
		if _, has := rule["dependency"]; has {
			return fmt.Errorf(`"requires" must use "when" with a condition expression; availability rules do not read tool fields`)
		}
		if _, has := rule["dependencies"]; has {
			return fmt.Errorf(`"requires" must use "when" with a condition expression; availability rules do not read tool fields`)
		}
	}
	if ruleType == "disables" {
		if _, has := rule["source"]; has {
			return fmt.Errorf(`"disables" must use "when" with a condition expression; availability rules do not read tool fields`)
		}
	}
	if when, has := rule["when"]; has {
		return validateConditionExpr(when)
	}
	switch ruleType {
	case "anyOf":
		var inner struct {
			Rules []json.RawMessage `json:"rules"`
		}
		if err := json.Unmarshal(raw, &inner); err != nil {
			return fmt.Errorf("decode anyOf rules: %w", err)
		}
		for i, innerRule := range inner.Rules {
			if err := validateAvailabilityRule(innerRule); err != nil {
				return fmt.Errorf("anyOf rule %d: %w", i, err)
			}
		}
	case "eitherOf":
		var inner struct {
			Branches map[string][]json.RawMessage `json:"branches"`
		}
		if err := json.Unmarshal(raw, &inner); err != nil {
			return fmt.Errorf("decode eitherOf branches: %w", err)
		}
		for branchName, branchRules := range inner.Branches {
			for i, innerRule := range branchRules {
				if err := validateAvailabilityRule(innerRule); err != nil {
					return fmt.Errorf("eitherOf branch %q rule %d: %w", branchName, i, err)
				}
			}
		}
	}
	return nil
}

func validateConditionExpr(raw json.RawMessage) error {
	var expr map[string]json.RawMessage
	if err := json.Unmarshal(raw, &expr); err != nil {
		return fmt.Errorf("decode expression: %w", err)
	}
	var op string
	if err := json.Unmarshal(expr["op"], &op); err != nil {
		return fmt.Errorf("expression requires a string op")
	}
	switch op {
	case "cond", "condEq", "condIn":
		var condition string
		if err := json.Unmarshal(expr["condition"], &condition); err != nil {
			return fmt.Errorf("%q expression requires a string condition", op)
		}
	case "and", "or":
		var inner struct {
			Exprs []json.RawMessage `json:"exprs"`
		}
		if err := json.Unmarshal(raw, &inner); err != nil {
			return fmt.Errorf("decode %q exprs: %w", op, err)
		}
		for i, innerExpr := range inner.Exprs {
			if err := validateConditionExpr(innerExpr); err != nil {
				return fmt.Errorf("%q expr %d: %w", op, i, err)
			}
		}
	case "not":
		var inner struct {
			Expr json.RawMessage `json:"expr"`
		}
		if err := json.Unmarshal(raw, &inner); err != nil {
			return fmt.Errorf("decode not expr: %w", err)
		}
		return validateConditionExpr(inner.Expr)
	default:
		return fmt.Errorf(
			"expression op %q is not a condition expression; availability rules reference declared conditions only",
			op,
		)
	}
	return nil
}

func collectRuleTargets(raw any, fields map[string]any) {
	rule, ok := raw.(map[string]any)
	if !ok {
		return
	}
	switch rule["type"] {
	case "requires", "enabledWhen":
		if field, ok := rule["field"].(string); ok && field != "" {
			fields[field] = map[string]any{}
		}
	case "disables":
		if targets, ok := rule["targets"].([]any); ok {
			for _, item := range targets {
				if target, ok := item.(string); ok && target != "" {
					fields[target] = map[string]any{}
				}
			}
		}
	case "anyOf":
		if rules, ok := rule["rules"].([]any); ok {
			for _, inner := range rules {
				collectRuleTargets(inner, fields)
			}
		}
	case "eitherOf":
		if branches, ok := rule["branches"].(map[string]any); ok {
			for _, rawBranch := range branches {
				if branch, ok := rawBranch.([]any); ok {
					for _, inner := range branch {
						collectRuleTargets(inner, fields)
					}
				}
			}
		}
	}
}

func filterRuleForLoaded(raw any, allLoaded, scope map[string]bool) (any, bool) {
	rule, ok := raw.(map[string]any)
	if !ok {
		return raw, true
	}
	switch rule["type"] {
	case "requires", "enabledWhen":
		field, ok := rule["field"].(string)
		if !ok || !allLoaded[field] {
			return nil, false
		}
		scope[field] = true
		return rule, true
	case "disables":
		targets, ok := rule["targets"].([]any)
		if !ok {
			return nil, false
		}
		kept := make([]any, 0, len(targets))
		for _, item := range targets {
			target, ok := item.(string)
			if !ok || !allLoaded[target] {
				continue
			}
			scope[target] = true
			kept = append(kept, target)
		}
		if len(kept) == 0 {
			return nil, false
		}
		cloned := maps.Clone(rule)
		cloned["targets"] = kept
		return cloned, true
	case "anyOf":
		rules, ok := rule["rules"].([]any)
		if !ok {
			return nil, false
		}
		kept := make([]any, 0, len(rules))
		for _, inner := range rules {
			filtered, keep := filterRuleForLoaded(inner, allLoaded, scope)
			if keep {
				kept = append(kept, filtered)
			}
		}
		if len(kept) == 0 {
			return nil, false
		}
		cloned := maps.Clone(rule)
		cloned["rules"] = kept
		return cloned, true
	case "eitherOf":
		branches, ok := rule["branches"].(map[string]any)
		if !ok {
			return nil, false
		}
		keptBranches := make(map[string]any, len(branches))
		for name, rawBranch := range branches {
			branch, ok := rawBranch.([]any)
			if !ok {
				continue
			}
			keptRules := make([]any, 0, len(branch))
			for _, inner := range branch {
				filtered, keep := filterRuleForLoaded(inner, allLoaded, scope)
				if keep {
					keptRules = append(keptRules, filtered)
				}
			}
			if len(keptRules) > 0 {
				keptBranches[name] = keptRules
			}
		}
		if len(keptBranches) == 0 {
			return nil, false
		}
		cloned := maps.Clone(rule)
		cloned["branches"] = keptBranches
		return cloned, true
	default:
		return rule, true
	}
}
