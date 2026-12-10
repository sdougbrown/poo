package core_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/provider/openai"
)

// The prompt is rendered in a variant: a section that offers an
// alternative for that variant renders it, and a section that does not
// renders its default text. The variant is fixed for the length of a
// run, like the prompt itself.

// variantTool is a tool that brings a section of its own and offers an
// alternative text for it.
type variantTool struct {
	echoTool
}

// PromptSection renders the tool's own section.
func (t *variantTool) PromptSection(env prompt.Env) string {
	return "the tool section"
}

// PromptVariants renders the tool's alternative texts.
func (t *variantTool) PromptVariants(env prompt.Env) map[string]string {
	return map[string]string{
		"small-local": "the small local tool section",
	}
}

// variantOptions builds the options for a session that renders its
// prompt in a variant.
func variantOptions(t *testing.T, tr core.ChatTransport, tool core.Tool) core.Options {
	t.Helper()
	return core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"echo": tool},
		ToolOrder:  []string{"echo"},
		Sink:       &recordingSink{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
}

// withVariantSections puts a base section and its alternative in the
// builder.
func withVariantSections(b *prompt.Builder) {
	b.Set("base", "the default base")
	b.SetVariant("base", "small-local", "the small local base")
}

// TestAWarningRidesTheVariantChange covers the session's own variant
// change: a session that carries the family section warns when the
// variant it changes to renders none of the guidance, and warns on an
// empty variant only when POO_DEBUG is enabled.
func TestAWarningRidesTheVariantChange(t *testing.T) {
	first := core.ModelInfo{
		Name:          "m",
		ModelID:       "m",
		API:           core.APIChatCompletions,
		Ops:           []core.Op{core.OpChat},
		ContextLimit:  32768,
		PromptVariant: "gpt-6.2",
		Tools:         core.ToolCalling{Mode: core.ToolsNative},
	}
	oldServer := newBodyServer(t)
	tr := openai.New(openai.Options{Endpoint: oldServer.URL, Model: first.ModelID, ModelInfo: first})
	s := newTestSession(t, core.Options{
		Transport:   tr,
		Tools:       map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:   []string{"echo"},
		SessionID:   "s1",
		Model:       first,
		ModelFamily: true,
		WorkingDir:  t.TempDir(),
	})
	warnings, err := s.SetPromptVariant("made-up-family")
	if err != nil {
		t.Fatalf("setting the variant: %v", err)
	}
	if !slices.Contains(warnings, `the prompt variant "made-up-family" names no family the prompt ships, so the model family's guidance does not render in a session that keeps it`) {
		t.Errorf("the change's warnings are %v, want the family note", warnings)
	}
	warnings, err = s.SetPromptVariant("")
	if err != nil {
		t.Fatalf("setting the variant: %v", err)
	}
	if slices.Contains(warnings, "the prompt renders with no variant, so the model family's guidance does not render") {
		t.Errorf("the change warned %v without POO_DEBUG; want no variantless warning by default", warnings)
	}

	t.Setenv("POO_DEBUG", "true")
	warnings, err = s.SetPromptVariant("")
	if err != nil {
		t.Fatalf("setting the variant under POO_DEBUG: %v", err)
	}
	if !slices.Contains(warnings, "the prompt renders with no variant, so the model family's guidance does not render") {
		t.Errorf("the change's warnings under POO_DEBUG are %v, want the no-variant note", warnings)
	}
}

// TestASessionCarriesItsStartWarning covers the session's own start: a
// session pinned to a variant that renders no family guidance carries
// the family's note from its first moment, the way a variant change
// would say it later, and a session that renders in the model's own
// variant carries none.
func TestASessionCarriesItsStartWarning(t *testing.T) {
	first := core.ModelInfo{
		Name:          "m",
		ModelID:       "m",
		API:           core.APIChatCompletions,
		Ops:           []core.Op{core.OpChat},
		ContextLimit:  32768,
		PromptVariant: "gpt-6.2",
		Tools:         core.ToolCalling{Mode: core.ToolsNative},
	}
	oldServer := newBodyServer(t)
	tr := openai.New(openai.Options{Endpoint: oldServer.URL, Model: first.ModelID, ModelInfo: first})
	s := newTestSession(t, core.Options{
		Transport:   tr,
		Tools:       map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:   []string{"echo"},
		SessionID:   "s1",
		Model:       first,
		ModelFamily: true,
		WorkingDir:  t.TempDir(),
	}, core.WithPromptVariant("made-up-family"))
	warnings := s.StartWarnings()
	if !slices.Contains(warnings, `the prompt variant "made-up-family" names no family the prompt ships, so the model family's guidance does not render in a session that keeps it`) {
		t.Errorf("the session's start warnings are %v, want the family note", warnings)
	}
	plain := newTestSession(t, core.Options{
		Transport:     tr,
		Tools:         map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:     []string{"echo"},
		SessionID:     "s2",
		Model:         first,
		ModelFamily:   true,
		PromptVariant: "gpt-6.2",
		WorkingDir:    t.TempDir(),
	})
	if got := plain.StartWarnings(); len(got) != 0 {
		t.Errorf("the session's start warnings are %v, want none", got)
	}

	variantless := newTestSession(t, core.Options{
		Transport:   tr,
		Tools:       map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:   []string{"echo"},
		SessionID:   "s3",
		Model:       first,
		ModelFamily: true,
		WorkingDir:  t.TempDir(),
	})
	if got := variantless.StartWarnings(); len(got) != 0 {
		t.Errorf("variantless session start warnings = %v without POO_DEBUG, want none", got)
	}

	t.Setenv("POO_DEBUG", "true")
	variantlessDebug := newTestSession(t, core.Options{
		Transport:   tr,
		Tools:       map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:   []string{"echo"},
		SessionID:   "s4",
		Model:       first,
		ModelFamily: true,
		WorkingDir:  t.TempDir(),
	})
	if got := variantlessDebug.StartWarnings(); !slices.Contains(got, "the prompt renders with no variant, so the model family's guidance does not render") {
		t.Errorf("variantless session start warnings under POO_DEBUG = %v, want no-variant note", got)
	}
}

// TestTheVariantRendersTheSectionsAlternative covers the rule that the
// session's variant picks the alternative text of the sections that
// offer one.
func TestTheVariantRendersTheSectionsAlternative(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := variantOptions(t, tr, &echoTool{})
	s := newTestSession(t, opts,
		core.WithPrompt(withVariantSections),
		core.WithPromptVariant("small-local"))
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	got := systemPromptOf(t, reqs[0])
	if !strings.Contains(got, "the small local base") {
		t.Errorf("the prompt does not carry the variant's base: %q", got)
	}
	if strings.Contains(got, "the default base") {
		t.Errorf("the prompt carries the default base as well: %q", got)
	}
}

// TestTheDefaultPromptRendersTheDefaultTextWithoutAVariant covers the
// rule that a session that names no variant renders the default text of
// every section.
func TestTheDefaultPromptRendersTheDefaultTextWithoutAVariant(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := variantOptions(t, tr, &echoTool{})
	s := newTestSession(t, opts, core.WithPrompt(withVariantSections))
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	got := systemPromptOf(t, reqs[0])
	if !strings.Contains(got, "the default base") {
		t.Errorf("the prompt does not carry the default base: %q", got)
	}
	if strings.Contains(got, "the small local base") {
		t.Errorf("the prompt carries the variant's base as well: %q", got)
	}
}

// TestAVariantNoSectionOffersChangesNothing covers the rule that a
// variant no section offers leaves the prompt as it is.
func TestAVariantNoSectionOffersChangesNothing(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := variantOptions(t, tr, &echoTool{})
	s := newTestSession(t, opts,
		core.WithPrompt(withVariantSections),
		core.WithPromptVariant("reasoning"))
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	got := systemPromptOf(t, reqs[0])
	if !strings.Contains(got, "the default base") {
		t.Errorf("the prompt does not carry the default base: %q", got)
	}
}

// TestTheToolContributesItsVariants covers the rule that a tool's
// section renders the alternative the tool offers for the variant.
func TestTheToolContributesItsVariants(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := variantOptions(t, tr, &variantTool{})
	s := newTestSession(t, opts, core.WithPromptVariant("small-local"))
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	got := systemPromptOf(t, reqs[0])
	if !strings.Contains(got, "the small local tool section") {
		t.Errorf("the prompt does not carry the tool's variant: %q", got)
	}
	if strings.Contains(got, "the tool section") {
		t.Errorf("the prompt carries the tool's default section as well: %q", got)
	}
}

// TestTheToolContributesItsDefaultWithoutAVariant covers the rule that a
// tool that offers variants keeps its default text when no variant is
// named.
func TestTheToolContributesItsDefaultWithoutAVariant(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := variantOptions(t, tr, &variantTool{})
	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	got := systemPromptOf(t, reqs[0])
	if !strings.Contains(got, "the tool section") {
		t.Errorf("the prompt does not carry the tool's section: %q", got)
	}
	if strings.Contains(got, "the small local tool section") {
		t.Errorf("the prompt carries the tool's variant as well: %q", got)
	}
}

// TestTheVariantIsFixedForTheRun covers the rule that the prompt a run
// carries is rendered once: a variant that changes while the run goes
// on does not reach it.
func TestTheVariantIsFixedForTheRun(t *testing.T) {
	tr := scripted([]fakeResponse{
		{text: "the answer", calls: []core.ToolCall{{Name: "echo", Arguments: []byte(`{}`)}}},
		{text: "the answer"},
	})
	var s *core.Session
	tool := &echoTool{result: "echoed", call: func(ctx context.Context) (core.ToolResult, error) {
		if _, err := s.SetPromptVariant("other"); err != nil {
			return core.ToolResult{}, err
		}
		return core.ToolResult{Text: "echoed"}, nil
	}}
	opts := variantOptions(t, tr, tool)
	s = newTestSession(t, opts,
		core.WithPrompt(withVariantSections),
		core.WithPromptVariant("small-local"))
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	for i, req := range reqs {
		got := systemPromptOf(t, req)
		if !strings.Contains(got, "the small local base") {
			t.Errorf("the prompt of the request %d does not carry the run's variant: %q", i, got)
		}
	}
}

// TestTheVariantChangesBetweenTheRuns covers the rule that the variant
// may change between the runs: the next run renders the prompt in the
// new variant.
func TestTheVariantChangesBetweenTheRuns(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := variantOptions(t, tr, &echoTool{})
	s := newTestSession(t, opts,
		core.WithPrompt(withVariantSections),
		core.WithPromptVariant("small-local"))
	runSession(t, s, "do the thing")

	if _, err := s.SetPromptVariant(""); err != nil {
		t.Fatalf("changing the variant: %v", err)
	}
	runSession(t, s, "do the thing again")

	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	if got := systemPromptOf(t, reqs[0]); !strings.Contains(got, "the small local base") {
		t.Errorf("the first prompt does not carry the variant: %q", got)
	}
	if got := systemPromptOf(t, reqs[1]); !strings.Contains(got, "the default base") {
		t.Errorf("the second prompt does not carry the default base: %q", got)
	}
}

// promptOverrideHook overrides the tools section in BeforeRun.
type promptOverrideHook struct{}

func (*promptOverrideHook) BeforeRun(core.HookContext, core.RunTrigger) (core.StartDecision, error) {
	return core.StartDecision{SystemPrompt: func(s prompt.Sections) {
		s.Set("tools.echo", "consumer override")
	}}, nil
}

// TestHookSetWinsOverAVariant covers the rule that a later layer's Set
// overrides the effective section whatever variant the prompt renders in.
func TestHookSetWinsOverAVariant(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := variantOptions(t, tr, &variantTool{})
	opts.BeforeRun = []core.BeforeRunHook{&promptOverrideHook{}}
	s := newTestSession(t, opts, core.WithPromptVariant("small-local"))
	runSession(t, s, "start")
	got := systemPromptOf(t, tr.Requests()[0])
	if !strings.Contains(got, "consumer override") {
		t.Fatalf("later BeforeRun Set ignored by tool variant: %q", got)
	}
}

// TestAConsumerReplacementKeepsTheFamilyWarning covers the rule that the
// session reads the family's start warning before the consumer's edits
// land: a session whose variant names no family says so even when a
// WithPrompt override puts its own text in the family section, and the
// run carries the consumer's text.
func TestAConsumerReplacementKeepsTheFamilyWarning(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := variantOptions(t, tr, &echoTool{})
	opts.ModelFamily = true
	s := newTestSession(t, opts,
		core.WithPromptVariant("made-up-family"),
		core.WithPrompt(func(b *prompt.Builder) {
			b.Set(prompt.FamilySection, "the consumer's own family note")
		}),
	)
	warnings := s.StartWarnings()
	if !slices.Contains(warnings, `the prompt variant "made-up-family" names no family the prompt ships, so the model family's guidance does not render in a session that keeps it`) {
		t.Errorf("the session's start warnings are %v, want the family note", warnings)
	}
	runSession(t, s, "start")
	if got := systemPromptOf(t, tr.Requests()[0]); !strings.Contains(got, "the consumer's own family note") {
		t.Errorf("the prompt does not carry the consumer's family text: %q", got)
	}
}
