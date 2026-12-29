package cli_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	cliregistry "github.com/sdougbrown/cli-registry"
	"github.com/sdougbrown/cli-registry/manifest"

	"github.com/sdougbrown/poo/ext/cli"
)

func writeManifestFile(t *testing.T, dir, name string, doc map[string]any) string {
	t.Helper()
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding %s: %v", name, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
	return path
}

func simpleTool(t *testing.T, description string) map[string]any {
	return map[string]any{
		"description": description,
		"command":     []string{testCommand(t)},
		"inputSchema": map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	}
}

func TestMultipleManifestsEachDeclareAvailability(t *testing.T) {
	dir := t.TempDir()
	writeManifestFile(t, dir, "a.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"pr-view": simpleTool(t, "View PR"),
			"pr-edit": simpleTool(t, "Edit PR"),
		},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
			"rules": []any{map[string]any{
				"type": "enabledWhen", "field": "pr-edit",
				"when":   map[string]any{"op": "cond", "condition": "profile_side_effecting"},
				"reason": "read-only profile",
			}},
		},
	})
	writeManifestFile(t, dir, "b.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"git-diff": simpleTool(t, "Diff repo"),
			"git-push": simpleTool(t, "Push repo"),
		},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
			"rules": []any{map[string]any{
				"type": "enabledWhen", "field": "git-push",
				"when":   map[string]any{"op": "cond", "condition": "profile_side_effecting"},
				"reason": "read-only profile",
			}},
		},
	})
	writeManifestFile(t, dir, "c.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"deploy": simpleTool(t, "Deploy service"),
		},
	})

	catalog, err := cli.Load(dir)
	if err != nil {
		t.Fatalf("loading multiple availability manifests: %v", err)
	}
	if inputs := catalog.AvailabilityInputs(); inputs["profile_side_effecting"] != "boolean" {
		t.Fatalf("AvailabilityInputs = %v, want boolean profile_side_effecting", inputs)
	}
	if catalog.IsGated("deploy") {
		t.Error("deploy from ungated manifest reported as gated")
	}
	for _, name := range []string{"pr-view", "pr-edit", "git-diff", "git-push"} {
		if !catalog.IsGated(name) {
			t.Errorf("%s from gated manifest reported as ungated", name)
		}
	}

	ro, err := catalog.FilterWith(map[string]any{"profile_side_effecting": false}, false)
	if err != nil {
		t.Fatalf("FilterWith read-only: %v", err)
	}
	if got := strings.Join(ro.Names(), ","); got != "git-diff,pr-view" {
		t.Errorf("FilterWith read-only = %q, want git-diff,pr-view", got)
	}

	rw, err := catalog.FilterWith(map[string]any{"profile_side_effecting": true}, true)
	if err != nil {
		t.Fatalf("FilterWith side-effecting: %v", err)
	}
	if got := strings.Join(rw.Names(), ","); got != "deploy,git-diff,git-push,pr-edit,pr-view" {
		t.Errorf("FilterWith side-effecting = %q, want all 5 entries", got)
	}

	// Default Filter keeps ungated entries for non-profile callers.
	defaultFiltered, err := catalog.Filter(map[string]any{"profile_side_effecting": false})
	if err != nil {
		t.Fatalf("Filter: %v", err)
	}
	if got := strings.Join(defaultFiltered.Names(), ","); got != "deploy,git-diff,pr-view" {
		t.Errorf("Filter = %q, want deploy,git-diff,pr-view", got)
	}

	// Planning still routes each entry to its owning compiled registry.
	if _, err := rw.Plan("deploy", map[string]any{}); err != nil {
		t.Errorf("Plan deploy: %v", err)
	}
	if _, err := rw.Plan("git-diff", map[string]any{}); err != nil {
		t.Errorf("Plan git-diff: %v", err)
	}
}

func TestConflictingConditionTypesAcrossManifestsFail(t *testing.T) {
	dir := t.TempDir()
	a := writeManifestFile(t, dir, "a.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"t1": simpleTool(t, "t1")},
		"availability": map[string]any{
			"conditions": map[string]any{"flag": map[string]any{"type": "boolean"}},
		},
	})
	b := writeManifestFile(t, dir, "b.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"t2": simpleTool(t, "t2")},
		"availability": map[string]any{
			"conditions": map[string]any{"flag": map[string]any{"type": "string"}},
		},
	})
	_, err := cli.Load(a, b)
	if err == nil {
		t.Fatal("expected conflicting condition types to fail load")
	}
	for _, want := range []string{"flag", "a.json", "b.json"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err.Error(), want)
		}
	}
}

func TestAvailabilityRulesForUnloadedToolsAreValidatedAndSkipped(t *testing.T) {
	dir := t.TempDir()
	writeManifestFile(t, dir, "a.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"pr-view": simpleTool(t, "View PR"),
			"pr-edit": simpleTool(t, "Edit PR"),
		},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
			"rules": []any{
				map[string]any{
					"type": "enabledWhen", "field": "supervisor-only",
					"when": map[string]any{"op": "cond", "condition": "profile_side_effecting"},
				},
				map[string]any{
					"type": "disables", "targets": []any{"pr-edit", "missing-target"},
					"when": map[string]any{"op": "not", "expr": map[string]any{"op": "cond", "condition": "profile_side_effecting"}},
				},
				map[string]any{
					"type": "anyOf",
					"rules": []any{
						map[string]any{
							"type": "requires", "field": "missing-in-anyof",
							"when": map[string]any{"op": "cond", "condition": "profile_side_effecting"},
						},
					},
				},
				map[string]any{
					"type": "eitherOf", "group": "dyn",
					"branches": map[string]any{
						"ghost": []any{
							map[string]any{
								"type": "enabledWhen", "field": "missing-branch",
								"when": map[string]any{"op": "cond", "condition": "profile_side_effecting"},
							},
						},
					},
				},
			},
		},
	})
	catalog, err := cli.Load(dir)
	if err != nil {
		t.Fatalf("expected unloaded rule targets to be skipped: %v", err)
	}
	ro, err := catalog.FilterWith(map[string]any{"profile_side_effecting": false}, false)
	if err != nil {
		t.Fatalf("FilterWith: %v", err)
	}
	if got := strings.Join(ro.Names(), ","); got != "pr-view" {
		t.Errorf("read-only entries = %q, want pr-view", got)
	}

	// Malformed rule targeting an unloaded tool must still fail load.
	badDir := t.TempDir()
	writeManifestFile(t, badDir, "bad.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"pr-view": simpleTool(t, "View PR")},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
			"rules": []any{map[string]any{
				"type": "enabledWhen", "field": "supervisor-only",
				"when": map[string]any{"op": "cond", "condition": "undeclared"},
			}},
		},
	})
	if _, err := cli.Load(badDir); err == nil {
		t.Fatal("expected malformed rule for unloaded tool to fail load")
	}
}

func TestCrossManifestRuleAndConditionsOnlyManifest(t *testing.T) {
	dir := t.TempDir()
	a := writeManifestFile(t, dir, "a.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"a-read": simpleTool(t, "Read A")},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
			"rules": []any{map[string]any{
				"type": "enabledWhen", "field": "b-write",
				"when":   map[string]any{"op": "cond", "condition": "profile_side_effecting"},
				"reason": "b-write writes",
			}},
		},
	})
	b := writeManifestFile(t, dir, "b.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"b-write": simpleTool(t, "Write B"),
			"b-other": simpleTool(t, "Other B"),
		},
	})
	catalog, err := cli.Load(a, b)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !catalog.IsGated("b-write") {
		t.Error("b-write targeted by a.json rule should be marked gated")
	}
	if catalog.IsGated("b-other") {
		t.Error("b-other with no manifest availability and no rule should remain ungated")
	}
	ro, err := catalog.FilterWith(map[string]any{"profile_side_effecting": false}, false)
	if err != nil {
		t.Fatalf("FilterWith: %v", err)
	}
	if got := strings.Join(ro.Names(), ","); got != "a-read" {
		t.Errorf("read-only entries = %q, want a-read", got)
	}
	// Duplicate paths to the same file deduplicate cleanly.
	dedup, err := cli.Load(a, b, a)
	if err != nil {
		t.Fatalf("load with duplicate path: %v", err)
	}
	if got := strings.Join(dedup.Names(), ","); got != "a-read,b-other,b-write" {
		t.Errorf("dedup entries = %q", got)
	}
}

func TestAvailabilityManifestPreservesRelativeCWDRoots(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	tool := simpleTool(t, "Scoped tool")
	tool["cwd"] = map[string]any{"mode": "allow", "roots": []string{"sub"}}
	writeManifestFile(t, dir, "scoped.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"scoped": tool},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
		},
	})
	catalog, err := cli.Load(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	plan, err := catalog.Plan("scoped", map[string]any{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	wantDir, err := filepath.EvalSymlinks(sub)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	if plan.Dir != wantDir {
		t.Errorf("plan.Dir = %q, want %q", plan.Dir, wantDir)
	}
}

func TestEmptyManifestWithUnloadedRuleValidatesConditionInputs(t *testing.T) {
	catalog, err := cli.LoadSources(cliregistry.Source{
		Name:   "empty.json",
		Format: cliregistry.FormatJSON,
		Data: []byte(`{
			"version": 1,
			"tools": {},
			"availability": {
				"conditions": {"profile_side_effecting": {"type": "boolean"}},
				"rules": [{
					"type": "enabledWhen",
					"field": "supervisor-tool",
					"when": {"op": "cond", "condition": "profile_side_effecting"}
				}]
			}
		}`),
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := catalog.Availability(nil); err == nil {
		t.Fatal("expected missing condition error even when no tools matched rules")
	}
}

func TestInMemoryYAMLWithNonYAMLSuffixAndDuplicateReasons(t *testing.T) {
	yamlManifest := []byte(fmt.Sprintf("version: 1\ntools:\n  ytool:\n    description: YAML tool\n    command: [%q]\n    inputSchema:\n      type: object\n      properties: {}\n      additionalProperties: false\navailability:\n  conditions:\n    flag:\n      type: boolean\n  rules:\n    - type: enabledWhen\n      field: ytool\n      when:\n        op: cond\n        condition: flag\n      reason: blocked by yaml\n", testCommand(t)))
	extraRule := []byte(`{
		"version": 1,
		"tools": {},
		"availability": {
			"conditions": {"flag": {"type": "boolean"}},
			"rules": [{
				"type": "enabledWhen",
				"field": "ytool",
				"when": {"op": "cond", "condition": "flag"},
				"reason": "blocked by extra"
			}]
		}
	}`)
	catalog, err := cli.LoadSources(
		cliregistry.Source{Name: "command: gen-yaml", Data: yamlManifest, Format: cliregistry.FormatYAML},
		cliregistry.Source{Name: "extra.json", Data: extraRule, Format: cliregistry.FormatJSON},
	)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	avail, err := catalog.Availability(map[string]any{"flag": false})
	if err != nil {
		t.Fatalf("Availability: %v", err)
	}
	got := avail["ytool"]
	if got.Available {
		t.Fatal("expected ytool to be unavailable")
	}
	wantReasons := []string{"blocked by yaml", "blocked by extra"}
	if !reflect.DeepEqual(got.Reasons, wantReasons) {
		t.Errorf("Reasons = %v, want %v", got.Reasons, wantReasons)
	}
}

func TestLoadSourcesParityWithCLIRegistry(t *testing.T) {
	dir := t.TempDir()
	gated := writeManifestFile(t, dir, "gated.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"read-it":  simpleTool(t, "Read it"),
			"write-it": simpleTool(t, "Write it"),
		},
		"availability": map[string]any{
			"conditions": map[string]any{"profile_side_effecting": map[string]any{"type": "boolean"}},
			"rules": []any{map[string]any{
				"type": "enabledWhen", "field": "write-it",
				"when":   map[string]any{"op": "cond", "condition": "profile_side_effecting"},
				"reason": "read-only profile",
			}},
		},
	})
	plain := writeManifestFile(t, dir, "plain.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"plain-it": simpleTool(t, "Plain it")},
	})
	dupDir := t.TempDir()
	dup := writeManifestFile(t, dupDir, "dup.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"plain-it": simpleTool(t, "Duplicate plain")},
	})
	badVerDir := t.TempDir()
	badVer := writeManifestFile(t, badVerDir, "v2.json", map[string]any{
		"version": 2,
		"tools":   map[string]any{"v2-it": simpleTool(t, "V2")},
	})
	command, err := json.Marshal(testCommand(t))
	if err != nil {
		t.Fatalf("encoding the test command: %v", err)
	}
	inMem := cliregistry.Source{
		Name:   "command: gen",
		Format: cliregistry.FormatJSON,
		Data:   []byte(`{"version":1,"tools":{"mem-it":{"description":"Mem","command":[` + string(command) + `],"inputSchema":{"type":"object","properties":{},"additionalProperties":false}}}}`),
	}
	malformed := cliregistry.Source{
		Name:   "command: bad",
		Format: cliregistry.FormatJSON,
		Data:   []byte(`{"version":1,"tools":{},"unknown_key":true}`),
	}

	// Valid multi-source load including dedup of repeated path and in-memory source.
	validSources := []cliregistry.Source{
		{Path: gated},
		{Path: plain},
		{Path: plain},
		inMem,
	}
	wantReg, err := cliregistry.LoadSources(validSources...)
	if err != nil {
		t.Fatalf("cliregistry.LoadSources: %v", err)
	}
	gotCat, err := cli.LoadSources(validSources...)
	if err != nil {
		t.Fatalf("cli.LoadSources: %v", err)
	}
	var wantNames []string
	for _, tool := range wantReg.Tools() {
		wantNames = append(wantNames, tool.Name)
	}
	if !reflect.DeepEqual(gotCat.Names(), wantNames) {
		t.Errorf("tool names = %v, want %v", gotCat.Names(), wantNames)
	}
	if !reflect.DeepEqual(gotCat.AvailabilityInputs(), wantReg.AvailabilityInputs()) {
		t.Errorf("AvailabilityInputs = %v, want %v", gotCat.AvailabilityInputs(), wantReg.AvailabilityInputs())
	}
	wantAvail, err := wantReg.Availability(map[string]any{"profile_side_effecting": false})
	if err != nil {
		t.Fatalf("wantReg.Availability: %v", err)
	}
	gotAvail, err := gotCat.Availability(map[string]any{"profile_side_effecting": false})
	if err != nil {
		t.Fatalf("gotCat.Availability: %v", err)
	}
	if !reflect.DeepEqual(gotAvail, wantAvail) {
		t.Errorf("Availability = %v, want %v", gotAvail, wantAvail)
	}

	// Error parity: duplicate tool, unsupported version, unknown top-level field.
	for _, tc := range []struct {
		name    string
		sources []cliregistry.Source
		wantErr error
	}{
		{name: "duplicate tool", sources: []cliregistry.Source{{Path: plain}, {Path: dup}}, wantErr: manifest.ErrDuplicateTool},
		{name: "unsupported version", sources: []cliregistry.Source{{Path: badVer}}, wantErr: manifest.ErrUnsupportedVersion},
		{name: "unknown top-level key", sources: []cliregistry.Source{malformed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, want := cliregistry.LoadSources(tc.sources...)
			_, got := cli.LoadSources(tc.sources...)
			if want == nil || got == nil {
				t.Fatalf("expected both loaders to fail: cliregistry=%v cli=%v", want, got)
			}
			if tc.wantErr != nil {
				if !errors.Is(want, tc.wantErr) || !errors.Is(got, tc.wantErr) {
					t.Errorf("expected %v: cliregistry=%v cli=%v", tc.wantErr, want, got)
				}
			}
		})
	}
}
