package core_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestMaxTokensUsesTheModelCeiling(t *testing.T) {
	info := core.ModelInfo{MaxOutput: 4096, ContextLimit: 32768}
	if got := core.MaxTokens(info, 1000); got != 4096 {
		t.Errorf("the output room is %d, want 4096", got)
	}
}

func TestMaxTokensFallsBackToTheCeilingTheWindowGets(t *testing.T) {
	info := core.ModelInfo{ContextLimit: 262144}
	if got := core.MaxTokens(info, 1000); got != 32768 {
		t.Errorf("the output room is %d, want 32768", got)
	}
}

func TestTheDefaultOutputLimitScalesWithTheWindow(t *testing.T) {
	cases := []struct {
		window int
		want   int
	}{
		{window: 0, want: 16384},
		{window: -1, want: 16384},
		{window: 4096, want: 8192},
		{window: 65535, want: 8192},
		{window: 65536, want: 16384},
		{window: 131071, want: 16384},
		{window: 131072, want: 32768},
		{window: 1048576, want: 32768},
	}
	for _, c := range cases {
		if got := core.DefaultMaxOutputFor(c.window); got != c.want {
			t.Errorf("a window of %d gets %d, want %d", c.window, got, c.want)
		}
	}
}

func TestMaxTokensIsCappedByTheRemainingWindow(t *testing.T) {
	info := core.ModelInfo{MaxOutput: 8192, ContextLimit: 4096}
	want := 4096 - 1000 - core.OutputReserve
	if got := core.MaxTokens(info, 1000); got != want {
		t.Errorf("the output room is %d, want %d", got, want)
	}
}

func TestMaxTokensIgnoresAnUnknownWindow(t *testing.T) {
	info := core.ModelInfo{MaxOutput: 2048}
	if got := core.MaxTokens(info, 1000); got != 2048 {
		t.Errorf("the output room is %d, want 2048", got)
	}
}

func TestMaxTokensMatchesTheSessionRule(t *testing.T) {
	info := core.ModelInfo{MaxOutput: 3000, ContextLimit: 8192}
	if got, want := info.MaxTokens(500), core.MaxTokens(info, 500); got != want {
		t.Errorf("the method gives %d and the function gives %d", got, want)
	}
}

func TestEffectiveSamplingOverridesFieldByField(t *testing.T) {
	model := core.ModelInfo{Sampling: core.Sampling{
		Temperature: ptr(0.7),
		TopP:        ptr(0.95),
	}}
	override := core.Sampling{Temperature: ptr(0.2)}
	got := model.EffectiveSampling(override)
	if got.Temperature == nil || *got.Temperature != 0.2 {
		t.Errorf("the temperature is %v, want 0.2", got.Temperature)
	}
	if got.TopP == nil || *got.TopP != 0.95 {
		t.Errorf("the top_p is %v, want the model's 0.95", got.TopP)
	}
}

func TestEffectiveSamplingDropsTheTemperatureOfAFixedModel(t *testing.T) {
	for _, mode := range []core.TempMode{core.TempFixed, core.TempUnsupported} {
		model := core.ModelInfo{
			Temperature: mode,
			Sampling:    core.Sampling{Temperature: ptr(0.7)},
		}
		got := model.EffectiveSampling(core.Sampling{Temperature: ptr(0.2)})
		if got.Temperature != nil {
			t.Errorf("the %s model sends the temperature %v", mode, *got.Temperature)
		}
	}
}

func TestEffectiveSamplingKeepsAFreeModelTemperature(t *testing.T) {
	model := core.ModelInfo{Temperature: core.TempFree, Sampling: core.Sampling{Temperature: ptr(0.7)}}
	got := model.EffectiveSampling(core.Sampling{})
	if got.Temperature == nil || *got.Temperature != 0.7 {
		t.Errorf("the temperature is %v, want the model's 0.7", got.Temperature)
	}
}

func TestReasoningFieldsMapTheSettingOntoTheRequest(t *testing.T) {
	tests := []struct {
		name    string
		model   core.ModelInfo
		setting string
		want    []core.ReasoningField
	}{
		{
			name:    "a toggle model is switched on",
			model:   core.ModelInfo{Name: "gemma4", Reasoning: core.ReasoningControl{Mode: core.ReasoningToggle}},
			setting: "low",
			want:    []core.ReasoningField{{Path: core.ReasoningPathToggle, Value: true}},
		},
		{
			name:    "a toggle model is switched off",
			model:   core.ModelInfo{Name: "gemma4", Reasoning: core.ReasoningControl{Mode: core.ReasoningToggle}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathToggle, Value: false}},
		},
		{
			name:    "a toggle model that declares levels takes them",
			model:   core.ModelInfo{Name: "gemma4", Reasoning: core.ReasoningControl{Mode: core.ReasoningToggle}, ReasoningLevels: []string{"off", "on"}},
			setting: "on",
			want:    []core.ReasoningField{{Path: core.ReasoningPathToggle, Value: true}},
		},
		{
			name:    "a declared off on a toggle model asks for the explicit off",
			model:   core.ModelInfo{Name: "gemma4", Reasoning: core.ReasoningControl{Mode: core.ReasoningToggle}, ReasoningLevels: []string{"off", "on"}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathToggle, Value: false}},
		},
		{
			name:    "an effort model takes the level",
			model:   core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}},
			setting: "high",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "high"}},
		},
		{
			name:    "a budget model takes the budget",
			model:   core.ModelInfo{Name: "claude", Reasoning: core.ReasoningControl{Mode: core.ReasoningBudget}},
			setting: "2048",
			want:    []core.ReasoningField{{Path: core.ReasoningPathBudget, Value: 2048}},
		},
		{
			name:    "an off setting asks for the model's off word",
			model:   core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "none"}},
		},
		{
			name:    "a model without a control takes the default",
			model:   core.ModelInfo{Name: "plain"},
			setting: "off",
			want:    nil,
		},
		{
			name:    "the default asks for no field on any model",
			model:   core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"off", "low", "high"}},
			setting: "default",
			want:    nil,
		},
		{
			name:    "a declared off word is sent as the model spells it",
			model:   core.ModelInfo{Name: "glm", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"none", "low", "high"}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "none"}},
		},
		{
			name:    "a declared off is sent as the model spells it",
			model:   core.ModelInfo{Name: "glm", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"off", "low", "high"}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "off"}},
		},
		{
			name:    "an effort model with no off word takes its quietest level",
			model:   core.ModelInfo{Name: "narrow", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"medium", "high"}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "medium"}},
		},
		{
			name:    "the persistent level is never the quietest level",
			model:   core.ModelInfo{Name: "astra", API: core.APIResponses, Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"persistent", "low", "high"}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "low"}},
		},
		{
			name:    "a persistent-only model is asked off with the off word",
			model:   core.ModelInfo{Name: "astra", API: core.APIResponses, Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"persistent"}},
			setting: "off",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "none"}},
		},
		{
			name:    "a declared level the model spells its own way is sent verbatim",
			model:   core.ModelInfo{Name: "glm", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"off", "low", "high", "max"}},
			setting: "max",
			want:    []core.ReasoningField{{Path: core.ReasoningPathEffort, Value: "max"}},
		},
		{
			name:    "the model spells the field itself",
			model:   core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort, Param: "reasoning.effort"}},
			setting: "medium",
			want:    []core.ReasoningField{{Path: "reasoning.effort", Value: "medium"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.model.ReasoningFields(tc.setting)
			if err != nil {
				t.Fatalf("the fields: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("the fields are %v, want %v", got, tc.want)
			}
			for i, field := range got {
				if field != tc.want[i] {
					t.Errorf("the field is %+v, want %+v", field, tc.want[i])
				}
			}
		})
	}
}

func TestReasoningFieldsRejectAnImpossibleSetting(t *testing.T) {
	tests := []struct {
		name    string
		model   core.ModelInfo
		setting string
	}{
		{
			name:    "a model without a control",
			model:   core.ModelInfo{Name: "plain", Reasoning: core.ReasoningControl{Mode: core.ReasoningNone}},
			setting: "high",
		},
		{
			name:    "an effort model with a budget",
			model:   core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}},
			setting: "2048",
		},
		{
			name:    "a budget model with an effort",
			model:   core.ModelInfo{Name: "claude", Reasoning: core.ReasoningControl{Mode: core.ReasoningBudget}},
			setting: "low",
		},
		{
			name:    "a setting that is not one",
			model:   core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}},
			setting: "some",
		},
		{
			name:    "persistent on a wire that does not carry it",
			model:   core.ModelInfo{Name: "glm", API: core.APIChatCompletions, Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"low", "persistent"}},
			setting: "persistent",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.model.ReasoningFields(tc.setting)
			if err == nil {
				t.Fatal("the setting was accepted")
			}
			var cfg *core.ConfigError
			if !errors.As(err, &cfg) {
				t.Fatalf("the error is %v, want a config error", err)
			}
			if cfg.Field != "reasoning.chat" {
				t.Errorf("the error names %q, want reasoning.chat", cfg.Field)
			}
		})
	}
}

func TestParseReasoning(t *testing.T) {
	for _, name := range core.ReasoningLevelNames {
		if name == "off" || name == "default" {
			continue
		}
		setting, err := core.ParseReasoning(strings.ToUpper(name))
		if err != nil {
			t.Fatalf("the setting %q: %v", name, err)
		}
		if setting.Effort != name || setting.Off || setting.Default {
			t.Errorf("the setting is %+v, want the %q effort", setting, name)
		}
	}
	setting, err := core.ParseReasoning("Medium")
	if err != nil {
		t.Fatalf("the setting: %v", err)
	}
	if setting.Effort != "medium" || setting.Off || setting.Default {
		t.Errorf("the setting is %+v, want the medium effort", setting)
	}
	setting, err = core.ParseReasoning("")
	if err != nil {
		t.Fatalf("the setting: %v", err)
	}
	if !setting.Default || setting.Off {
		t.Errorf("the setting is %+v, want the default", setting)
	}
	setting, err = core.ParseReasoning("Default")
	if err != nil {
		t.Fatalf("the setting: %v", err)
	}
	if !setting.Default || setting.Off {
		t.Errorf("the setting is %+v, want the default", setting)
	}
	setting, err = core.ParseReasoning("off")
	if err != nil {
		t.Fatalf("the setting: %v", err)
	}
	if !setting.Off || setting.Default {
		t.Errorf("the setting is %+v, want off", setting)
	}
	if _, err := core.ParseReasoning("-5"); err == nil {
		t.Error("a negative budget was accepted")
	}
	if _, err := core.ParseReasoning("none"); err == nil {
		t.Error("an undeclared off word was accepted as a level")
	}
}

// ptr returns a pointer to a float64.
func ptr(f float64) *float64 { return &f }

// TestCheckReasoningRefusesWhatTheModelCannotTake covers the check a
// client runs before it commits a level: an effort model refuses a
// token budget, a budget model refuses an effort name, and a string
// that is neither a level nor a budget is refused outright.
func TestCheckReasoningRefusesWhatTheModelCannotTake(t *testing.T) {
	effort := core.ModelInfo{Name: "gpt-5", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}}
	if err := effort.CheckReasoning("2048"); err == nil {
		t.Error("an effort model took a token budget")
	} else if !strings.Contains(err.Error(), "effort level") {
		t.Errorf("the refusal does not name the mismatch: %v", err)
	}
	if err := effort.CheckReasoning("high"); err != nil {
		t.Errorf("an effort model refused its own level: %v", err)
	}
	// A model with no declared levels still refuses a setting that is
	// neither a level nor a budget: the parse comes first.
	if err := effort.CheckReasoning("gibberish"); err == nil {
		t.Error("an effort model took a gibberish setting")
	}

	budget := core.ModelInfo{Name: "claude", Reasoning: core.ReasoningControl{Mode: core.ReasoningBudget}}
	if err := budget.CheckReasoning("high"); err == nil {
		t.Error("a budget model took an effort name")
	} else if !strings.Contains(err.Error(), "token budget") {
		t.Errorf("the refusal does not name the mismatch: %v", err)
	}
	if err := budget.CheckReasoning("2048"); err != nil {
		t.Errorf("a budget model refused its own budget: %v", err)
	}

	// A budget model that declares a named level is contradictory: the
	// name is in its list, but its control can only send a budget. The
	// check has to refuse it here, or the run refuses it later.
	declaredBudget := core.ModelInfo{Name: "declared-budget", Reasoning: core.ReasoningControl{Mode: core.ReasoningBudget}, ReasoningLevels: []string{"off", "high"}}
	if err := declaredBudget.CheckReasoning("high"); err == nil {
		t.Error("a budget model took a declared effort name")
	} else if !strings.Contains(err.Error(), "off, high") {
		t.Errorf("the refusal is %q, want it to name the model's levels", err)
	}
	if err := declaredBudget.CheckReasoning("2048"); err == nil {
		t.Error("a budget model that declares levels took a raw budget")
	}
	// Off is the one setting every control can send: on a budget model
	// it is the request that carries no field.
	if err := declaredBudget.CheckReasoning("off"); err != nil {
		t.Errorf("a budget model refused off: %v", err)
	}
	// The default is beside the list too: it names the request poo
	// sends, not the model's thinking.
	if err := declaredBudget.CheckReasoning("default"); err != nil {
		t.Errorf("a budget model refused the default: %v", err)
	}

	levels := core.ModelInfo{Name: "gemma4", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"off", "low"}}
	if err := levels.CheckReasoning("2048"); err == nil {
		t.Error("a model that declares levels took a budget")
	}
	// A word that is neither a level nor a budget is refused before
	// the model's own kind is consulted.
	if err := levels.CheckReasoning("gibberish"); err == nil {
		t.Error("a gibberish setting was accepted")
	}
	// The persistent mode is refused by the model's own list when it
	// does not declare it, not by the vocabulary.
	if err := levels.CheckReasoning(core.ReasoningLevelPersistent); err == nil {
		t.Error("a model took the persistent level without declaring it")
	} else if !strings.Contains(err.Error(), "off, low") {
		t.Errorf("the refusal is %q, want it to name the model's levels", err)
	}
	persistent := core.ModelInfo{Name: "astra", API: core.APIResponses, Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"low", core.ReasoningLevelPersistent}}
	if err := persistent.CheckReasoning(core.ReasoningLevelPersistent); err != nil {
		t.Errorf("a declaring model refused the persistent level: %v", err)
	}
	plain := core.ModelInfo{Name: "plain"}
	if err := plain.CheckReasoning("gibberish"); err == nil {
		t.Error("a model without reasoning took a level")
	}
	if err := plain.CheckReasoning("off"); err != nil {
		t.Errorf("a model without reasoning refused off: %v", err)
	}
	if err := plain.CheckReasoning("default"); err != nil {
		t.Errorf("a model without reasoning refused the default: %v", err)
	}
	if err := plain.CheckReasoning("high"); err == nil {
		t.Error("a model without reasoning took a level")
	}
	// A model that declares none as its off word takes the word it
	// declares, not poo's.
	glmr := core.ModelInfo{Name: "glm", Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}, ReasoningLevels: []string{"none", "low", "high"}}
	if err := glmr.CheckReasoning("off"); err != nil {
		t.Errorf("an effort model refused off: %v", err)
	}
	if err := glmr.CheckReasoning("none"); err != nil {
		t.Errorf("an effort model refused its own off word: %v", err)
	}
	if err := glmr.CheckReasoning("minimal"); err == nil {
		t.Error("a model that declares levels took a level outside them")
	}
}

// TestTheForcedEffortControlSpeaksTheModelWire pins the one spelling rule
// the launch's --reasoning-effort and a restore's recorded level share:
// a control that already speaks effort keeps its path, a Messages model
// gets the Messages API's output config, and everything else gets the
// chat wire's effort field. The launch and restore paths read this one
// method, so a drift in either is a failure here.
func TestTheForcedEffortControlSpeaksTheModelWire(t *testing.T) {
	cases := []struct {
		name  string
		model core.ModelInfo
		want  string
	}{
		{"no control, chat wire", core.ModelInfo{}, core.ReasoningPathEffort},
		{"no control, Messages wire", core.ModelInfo{API: core.APIAnthropicMessages}, core.ReasoningPathMessagesEffort},
		{"toggle control", core.ModelInfo{Reasoning: core.ReasoningControl{Mode: core.ReasoningToggle, Param: core.ReasoningPathToggle}}, core.ReasoningPathEffort},
		{"effort control, chat path", core.ModelInfo{Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort}}, core.ReasoningPathEffort},
		{"effort control, Messages path", core.ModelInfo{Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathMessagesEffort}}, core.ReasoningPathMessagesEffort},
		{"effort mode, empty path, Messages wire", core.ModelInfo{API: core.APIAnthropicMessages, Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort}}, core.ReasoningPathMessagesEffort},
	}
	for _, c := range cases {
		if got := c.model.ForcedEffortControl().Param; got != c.want {
			t.Errorf("%s: the forced param is %q, want %q", c.name, got, c.want)
		}
		if got := c.model.ForcedEffortControl().Mode; got != core.ReasoningEffort {
			t.Errorf("%s: the forced mode is %q, want effort", c.name, got)
		}
	}
}

func TestNormalizeReasoningLevels(t *testing.T) {
	cases := []struct {
		name   string
		levels []string
		want   []string
	}{
		{
			name:   "the list is kept as it is",
			levels: []string{"low", "high"},
			want:   []string{"low", "high"},
		},
		{
			name:   "the same level under two spellings is one level",
			levels: []string{"low", "High", " high ", "max"},
			want:   []string{"low", "high", "max"},
		},
		{
			name:   "off and none are one setting, the first declared stays",
			levels: []string{"none", "low", "off"},
			want:   []string{"none", "low"},
		},
		{
			name:   "off first keeps off",
			levels: []string{"off", "low", "none"},
			want:   []string{"off", "low"},
		},
		{
			name:   "the empty names drop out",
			levels: []string{"", "  ", "low"},
			want:   []string{"low"},
		},
		{
			name:   "the empty list stays empty",
			levels: nil,
			want:   []string{},
		},
	}
	for _, c := range cases {
		if got := core.NormalizeReasoningLevels(c.levels); !slices.Equal(got, c.want) {
			t.Errorf("%s: the levels are %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCheckReasoningTreatsTheDeclaredOffWordAsOneSetting(t *testing.T) {
	info := core.ModelInfo{
		Name:            "flash",
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"none", "low", "high", "off"},
	}
	if err := info.CheckReasoning("none"); err != nil {
		t.Errorf("the off word none: %v", err)
	}
	if err := info.CheckReasoning("off"); err != nil {
		t.Errorf("off, the other spelling of it: %v", err)
	}
	fields, err := info.ReasoningFields("off")
	if err != nil {
		t.Fatalf("the fields: %v", err)
	}
	if len(fields) != 1 || fields[0].Value != "none" {
		t.Errorf("off is sent as %v, want the model's own word none", fields)
	}
}

// TestTheOffSettingOnAListThatSpellsOffFirst covers the setting aliases:
// a model whose list declares "off" before "none" takes the "none"
// setting, and the word on the wire is the list's own "off".
func TestTheOffSettingOnAListThatSpellsOffFirst(t *testing.T) {
	info := core.ModelInfo{
		Name:            "retained",
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "low", "high"},
	}
	if err := info.CheckReasoning("none"); err != nil {
		t.Fatalf("the none setting: %v", err)
	}
	fields, err := info.ReasoningFields("none")
	if err != nil {
		t.Fatalf("the fields: %v", err)
	}
	if len(fields) != 1 || fields[0].Value != "off" {
		t.Errorf("none is sent as %v, want the model's own word off", fields)
	}
}
