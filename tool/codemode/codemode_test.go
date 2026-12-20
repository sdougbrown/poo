package codemode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
	"github.com/sdougbrown/poo/internal/caps"
	toolcodemode "github.com/sdougbrown/poo/tool/codemode"
)

// fakeEngine records the runs the tool asked for and answers them.
type fakeEngine struct {
	opts   codemode.RunOptions
	result codemode.RunResult
	err    error
	runs   int
}

func (e *fakeEngine) Run(ctx context.Context, opts codemode.RunOptions) (codemode.RunResult, error) {
	e.runs++
	e.opts = opts
	return e.result, e.err
}

// noopNested is a nested caller the tool tests pass; the fake engine
// never uses it.
type noopNested struct{}

func (noopNested) Call(ctx context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
	return make([]core.NestedResult, len(calls)), nil
}

// env builds the environment a call runs in, with the nested seam and
// the tools the session offers.
func env(nested core.NestedCaller, settings core.ToolSettings, tools ...core.ToolInfo) core.ToolEnv {
	return core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: "/tmp"},
		Handle:     "r7",
		Nested:     nested,
		Tools:      tools,
		Settings:   settings,
	}
}

// prepare validates a script for a call.
func prepare(t *testing.T, script string) core.Prepared {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"script": script})
	if err != nil {
		t.Fatalf("marshalling the arguments: %v", err)
	}
	prepared, err := toolcodemode.New(&fakeEngine{}).Prepare(raw, core.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return prepared
}

// TestTheToolRunsTheScriptOnItsEngine covers the wiring: the tool hands
// the engine the script and the seam, and shapes the result the model
// sees.
func TestTheToolRunsTheScriptOnItsEngine(t *testing.T) {
	engine := &fakeEngine{result: codemode.RunResult{
		Output: []string{"line one", "line two"},
		Value:  json.RawMessage(`{"answer": 42}`),
		Calls:  3,
	}}
	tool := toolcodemode.New(engine)
	res, err := tool.Call(context.Background(), prepare(t, "print('hi')"), env(noopNested{}, core.ToolSettings{}, core.ToolInfo{Name: "read", Class: core.ClassReadOnly}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if res.IsError {
		t.Errorf("the result is an error: %s", res.Text)
	}
	for _, want := range []string{"3 call(s)", "line one", "line two", `{"answer": 42}`} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the result is %q, want it to name %q", res.Text, want)
		}
	}
	if engine.opts.Script != "print('hi')" {
		t.Errorf("the engine got the script %q", engine.opts.Script)
	}
	if engine.opts.Nested == nil {
		t.Error("the engine got no nested caller")
	}
	if len(engine.opts.Tools) != 1 || engine.opts.Tools[0].Name != "read" {
		t.Errorf("the engine got the tools %+v, want the session's read tool", engine.opts.Tools)
	}
}

type feedbackNested struct{}

func (feedbackNested) Call(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
	results := make([]core.NestedResult, len(calls))
	for i, call := range calls {
		results[i] = map[string]core.NestedResult{
			"read": {Handle: "r8", Tool: "read", Outcome: core.OutcomeOK, Text: "unprinted success"},
			"edit": {Handle: "r9", Tool: "edit", Outcome: core.OutcomeDenied, Text: "unprinted denial"},
			"bash": {Handle: "r10", Tool: "bash", Outcome: core.OutcomeOK, Text: "unprinted command output", Structured: json.RawMessage(`{"returncode":7,"timed_out":false,"output":"body"}`)},
		}[call.Tool]
	}
	return results, nil
}

type signaledNested struct{}

func (signaledNested) Call(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
	payload, _ := json.Marshal(map[string]any{"returncode": nil, "timed_out": false, "output": "", "signal": strings.Repeat("oversized signal\n", 1000)})
	results := make([]core.NestedResult, len(calls))
	for i := range results {
		results[i] = core.NestedResult{Handle: fmt.Sprintf("r%d", i), Tool: "bash", Outcome: core.OutcomeError, IsError: true, Structured: payload}
	}
	return results, nil
}

func TestFailureSummaryKeepsOnlyBoundedDiagnostics(t *testing.T) {
	script := `await Promise.all(Array.from({length: 7}, () => tools.bash({}))); text("kept output");`
	res, err := toolcodemode.New(quickjs.New()).Call(t.Context(), prepare(t, script), env(signaledNested{}, core.ToolSettings{ObservationCapChars: 500}, core.ToolInfo{Name: "bash"}))
	if err != nil || res.IsError || !strings.Contains(res.Text, "7 nested calls failed") || !strings.Contains(res.Text, "+2 more") || !strings.Contains(res.Text, "kept output") {
		t.Fatalf("unexpected summary: %+v, %v", res, err)
	}
	if strings.Contains(res.Text, "oversized signal") || strings.Count(res.Text, "terminated by signal") != 5 {
		t.Fatalf("summary did not bound its diagnostics: %q", res.Text)
	}
}

func TestNestedFailuresAreVisibleWithoutPrintingTheirOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine codemode.Engine
		script string
	}{
		{"quickjs", quickjs.New(), `const r = await Promise.all([tools.read({}), tools.edit({}), tools.bash({})]); return r.map(x => x.ok);`},
		{"starlark", starlark.New(), `exit([r["ok"] for r in gather([("read", {}), ("edit", {}), ("bash", {})])])`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := toolcodemode.New(tc.engine).Call(t.Context(), prepare(t, tc.script), env(feedbackNested{}, core.ToolSettings{},
				core.ToolInfo{Name: "read"}, core.ToolInfo{Name: "edit"}, core.ToolInfo{Name: "bash"}))
			if err != nil || res.IsError {
				t.Fatalf("a nested failure should not fail the script: %+v, %v", res, err)
			}
			for _, want := range []string{"2 nested calls failed", "r9 edit: denied", "r10 bash: exit 7", "[true,false,false]"} {
				if !strings.Contains(res.Text, want) {
					t.Errorf("missing %q in %q", want, res.Text)
				}
			}
			if strings.Contains(res.Text, "unprinted") || strings.Contains(res.Text, "r8") {
				t.Errorf("the summary includes intermediate output: %q", res.Text)
			}
		})
	}
}

// TestTheToolLimitsComeFromTheSettings covers the settings: an unset
// limit takes the session's, and the tool's own wins over both.
func TestTheToolLimitsComeFromTheSettings(t *testing.T) {
	engine := &fakeEngine{}
	tool := toolcodemode.New(engine)
	prepared := prepare(t, "x=1")
	settings := core.ToolSettings{CodemodeTimeoutS: 30, CodemodeScriptMaxBytes: 1000, CodemodeOutputCapChars: 500, CodemodeExecSteps: 999}
	if _, err := tool.Call(context.Background(), prepared, env(noopNested{}, settings)); err != nil {
		t.Fatalf("calling: %v", err)
	}
	if engine.opts.Limits != (codemode.Limits{TimeoutS: 30, ScriptMaxBytes: 1000, OutputCapChars: 500, ExecSteps: 999}) {
		t.Errorf("the limits are %+v, want the session's", engine.opts.Limits)
	}
	tool = toolcodemode.New(engine)
	tool.Limits = codemode.Limits{TimeoutS: 5}
	if _, err := tool.Call(context.Background(), prepared, env(noopNested{}, settings)); err != nil {
		t.Fatalf("calling: %v", err)
	}
	if engine.opts.Limits.TimeoutS != 5 {
		t.Errorf("the timeout is %d, want the tool's own 5", engine.opts.Limits.TimeoutS)
	}
	if engine.opts.Limits.ExecSteps != 999 {
		t.Errorf("the exec steps are %d, want the session's 999", engine.opts.Limits.ExecSteps)
	}
}

// TestTheToolWithoutTheSeamIsARecoverableError covers the nesting
// depth: a script that calls codemode gets an error result it can look
// at, not a failure that ends the run.
func TestTheToolWithoutTheSeamIsARecoverableError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine codemode.Engine
		want   string
	}{
		{"starlark", &fakeEngine{}, "codemode runs only as a call the model makes: a script cannot run codemode itself; use call_script(name, args, input) to run a saved codemode script"},
		{"quickjs", quickjs.New(), "codemode runs only as a call the model makes: a script cannot run codemode itself; use await scripts.call(name, args, input) to run a saved codemode script"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := toolcodemode.New(tc.engine)
			res, err := tool.Call(context.Background(), prepare(t, "x=1"), core.ToolEnv{Handle: "r7"})
			if err != nil {
				t.Fatalf("the call failed: %v", err)
			}
			if !res.IsError {
				t.Error("the call without a seam is not an error result")
			}
			if res.Text != tc.want {
				t.Errorf("the result is %q, want %q", res.Text, tc.want)
			}
		})
	}
}

// TestTheToolKeepsWhatAFailedScriptDid covers the failed script: the
// result still says what the script did, so a script that timed out
// after an edit tells the model the edit happened.
func TestTheToolKeepsWhatAFailedScriptDid(t *testing.T) {
	engine := &fakeEngine{
		result: codemode.RunResult{Output: []string{"edited notes.txt"}, Calls: 2},
		err:    context.DeadlineExceeded,
	}
	tool := toolcodemode.New(engine)
	res, err := tool.Call(context.Background(), prepare(t, "while True:\n    pass"), env(noopNested{}, core.ToolSettings{}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Error("the failed run is not an error result")
	}
	count := strings.Index(res.Text, "2 call(s)")
	printed := strings.Index(res.Text, "edited notes.txt")
	failure := strings.Index(res.Text, context.DeadlineExceeded.Error())
	for name, at := range map[string]int{"the call count": count, "the printed line": printed, "the failure": failure} {
		if at < 0 {
			t.Fatalf("the result is %q, want it to name %s", res.Text, name)
		}
	}
	if !(count < printed && printed < failure) {
		t.Errorf("the result is %q, want the count, then the printed lines, then the failure", res.Text)
	}
}

// TestTheToolReportsACutOutput covers the cut's report: a run whose
// engine cut or dropped printed output says so, under the lines it kept.
func TestTheToolReportsACutOutput(t *testing.T) {
	engine := &fakeEngine{result: codemode.RunResult{Output: []string{"first", "half a line"}, Truncated: true}}
	tool := toolcodemode.New(engine)
	res, err := tool.Call(context.Background(), prepare(t, "print('x')"), env(noopNested{}, core.ToolSettings{}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	printed := strings.Index(res.Text, "half a line")
	cut := strings.Index(res.Text, "the printed output was cut at the output cap")
	if printed < 0 || cut < 0 {
		t.Fatalf("the result is %q, want the kept lines and the cut reported", res.Text)
	}
	if cut < printed {
		t.Errorf("the result is %q, want the cut reported after the kept lines", res.Text)
	}

	engine.result = codemode.RunResult{Output: []string{"first", "second"}}
	res, err = tool.Call(context.Background(), prepare(t, "print('x')"), env(noopNested{}, core.ToolSettings{}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if strings.Contains(res.Text, "cut at the output cap") {
		t.Errorf("the whole output is reported as cut: %q", res.Text)
	}
}

// TestTheToolCapsItsOutput covers the output cap: a script that prints
// past the budget is cut, with a note, and the cut keeps the text valid.
func TestTheToolCapsItsOutput(t *testing.T) {
	engine := &fakeEngine{result: codemode.RunResult{Output: []string{strings.Repeat("日本語", 100)}}}
	tool := toolcodemode.New(engine)
	res, err := tool.Call(context.Background(), prepare(t, "print('x')"), env(noopNested{}, core.ToolSettings{ObservationCapChars: 100}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	const note = "\n… the script's output was cut at the context budget"
	if !strings.HasSuffix(res.Text, note) {
		t.Errorf("the capped result does not say so: %q", res.Text)
	}
	if kept := utf8.RuneCountInString(strings.TrimSuffix(res.Text, note)); kept > 100 {
		t.Errorf("the result keeps %d chars, want it capped at 100", kept)
	}
	if !utf8.ValidString(res.Text) {
		t.Errorf("the capped result is not valid UTF-8: %q", res.Text)
	}
}

// TestTheToolCountsItsCapInCharacters covers the cap's unit: output that
// is 30 characters but 90 bytes under a 60 character cap is kept whole.
func TestTheToolCountsItsCapInCharacters(t *testing.T) {
	printed := strings.Repeat("日本語", 10)
	engine := &fakeEngine{result: codemode.RunResult{Output: []string{printed}}}
	tool := toolcodemode.New(engine)
	res, err := tool.Call(context.Background(), prepare(t, "print('x')"), env(noopNested{}, core.ToolSettings{ObservationCapChars: 60}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if strings.Contains(res.Text, "cut at the context budget") {
		t.Errorf("the result is cut, want the 30 characters kept under the 60 character cap: %q", res.Text)
	}
	if !strings.Contains(res.Text, printed) {
		t.Errorf("the result is %q, want the printed line whole", res.Text)
	}
}

// TestTheToolCapsItsOutputWithoutASetting covers the fallback: a
// session that sets no observation budget still caps the script's
// output, at the bound the sibling tools fall back to.
func TestTheToolCapsItsOutputWithoutASetting(t *testing.T) {
	engine := &fakeEngine{result: codemode.RunResult{Output: []string{strings.Repeat("x", 2*caps.ObservationMax)}}}
	tool := toolcodemode.New(engine)
	res, err := tool.Call(context.Background(), prepare(t, "print('x')"), env(noopNested{}, core.ToolSettings{}))
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if kept := utf8.RuneCountInString(res.Text); kept > caps.ObservationMax+100 {
		t.Errorf("the result is %d chars, want it capped at %d", kept, caps.ObservationMax)
	}
	if !strings.Contains(res.Text, "cut at the context budget") {
		t.Errorf("the capped result does not say so: %q", res.Text)
	}
}

// TestTheToolValidatesItsArguments covers the validation: an empty
// script is refused before anything runs.
func TestTheToolValidatesItsArguments(t *testing.T) {
	tool := toolcodemode.New(&fakeEngine{})
	if _, err := tool.Prepare(json.RawMessage(`{}`), core.PrepareEnv{}); err == nil {
		t.Error("an empty script prepared")
	}
	if _, err := tool.Prepare(json.RawMessage(`{"script": 42}`), core.PrepareEnv{}); err == nil {
		t.Error("a non-string script prepared")
	}
}

// TestTheGuidanceFollowsTheEngine covers the pairing of guidance to
// runtime: the engine names its script language, and the schema and the
// prompt section follow it. An engine that names no language keeps the
// Starlark guidance, the language the seam's first engine runs.
func TestTheGuidanceFollowsTheEngine(t *testing.T) {
	for _, test := range []struct {
		name          string
		engine        codemode.Engine
		schema, guide string
	}{
		{"starlark", starlark.New(), "A Starlark script", "Starlark"},
		{"quickjs", quickjs.New(), "The body of an async JavaScript function", "QuickJS"},
		{"unnamed engine", &fakeEngine{}, "A Starlark script", "Starlark"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tool := toolcodemode.New(test.engine)
			if schema := string(tool.Spec().Schema); !strings.Contains(schema, test.schema) {
				t.Errorf("the schema description does not say %q", test.schema)
			}
			if section := tool.PromptSection(prompt.Env{}); !strings.Contains(section, test.guide) {
				t.Errorf("the prompt section does not mention %q", test.guide)
			}
		})
	}
}
