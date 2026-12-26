package core_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/codemode"
)

func scriptSession(t *testing.T, responses ...fakeResponse) (*core.Session, *recordingSink, *bash.Tool) {
	t.Helper()
	tr := scripted(responses)
	sink := &recordingSink{}
	bt := &bash.Tool{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": bt}
	opts.ToolOrder = []string{"bash"}
	s := newTestSession(t, opts)
	return s, sink, bt
}

func TestSavedScriptRunsThroughBashWithFreshInputsAndRecordsItsRevision(t *testing.T) {
	s, sink, _ := scriptSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"matching","command":"grep -F -- \"$1\" | sort -u"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c2", Name: "bash", Arguments: json.RawMessage(`{"saved":"matching","args":["FAIL"],"input":"PASS a\nFAIL b\n"}`)}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "save and call")
	var callRec *core.ToolCallRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolCallRecord); ok && r.CallID == "c2" {
			callRec = r
		}
	}
	if callRec == nil || callRec.Script == nil {
		t.Fatalf("the bash call record did not name the saved script: %+v", callRec)
	}
	wantHash := scriptHashForTest("grep -F -- \"$1\" | sort -u")
	if callRec.Script.Name != "matching" || callRec.Script.Revision != 1 || callRec.Script.Engine != core.ScriptEngineBash || callRec.Script.Sha256 != wantHash {
		t.Errorf("the script reference is %+v, want sha256 %s", callRec.Script, wantHash)
	}
	results := toolResults(sink, "bash")
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("bash results = %+v", results)
	}
	if !strings.Contains(results[0].Text, "FAIL b") || strings.Contains(results[0].Text, "PASS a") {
		t.Errorf("bash output = %q, want only the matching line", results[0].Text)
	}
}

func TestReplacingASavedScriptChangesOnlyFutureCalls(t *testing.T) {
	s, sink, _ := scriptSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"x","command":"echo v1"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c2", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"x","command":"echo v2"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c3", Name: "bash", Arguments: json.RawMessage(`{"saved":"x"}`)}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "replace")
	if results := toolResults(sink, "bash"); len(results) != 1 || !strings.Contains(results[0].Text, "v2") {
		t.Errorf("the call after replacement = %+v, want v2", results)
	}
	if n := sink.count("script.saved"); n != 2 {
		t.Errorf("script.saved records = %d, want 2", n)
	}
}

func TestScriptsRefuseUnknownAndMismatchedNames(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"js","script":"return 1"}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: "bash", Arguments: json.RawMessage(`{"saved":"js"}`)}}},
		{calls: []core.ToolCall{{CallID: "c3", Name: "bash", Arguments: json.RawMessage(`{"saved":"missing"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{
		"bash":     bash.New(),
		"codemode": &namedTool{echoTool: echoTool{}, name: "codemode"},
	}
	opts.ToolOrder = []string{"bash", "codemode"}
	s := newTestSession(t, opts)
	runSession(t, s, "refusals")
	results := toolResults(sink, "bash")
	if len(results) != 2 {
		t.Fatalf("bash results = %+v, want two refusals", results)
	}
	if !strings.Contains(results[0].Text, "codemode script, not bash") {
		t.Errorf("wrong-engine refusal = %q", results[0].Text)
	}
	if !strings.Contains(results[1].Text, "unknown saved script") {
		t.Errorf("unknown-name refusal = %q", results[1].Text)
	}
}

func TestTheScriptsToolIsOfferedOnlyWithAnEngine(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"list"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	s := newTestSession(t, opts)
	runSession(t, s, "list without an engine")
	if results := toolResults(sink, core.ScriptsToolName); len(results) != 1 || results[0].Outcome != core.OutcomeError || !strings.Contains(results[0].Text, "unknown tool") {
		t.Errorf("a session without bash or codemode handled scripts as %+v, want unknown tool", results)
	}

	withBash, bashSink, _ := scriptSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"list"}`)}}},
		fakeResponse{text: "done"},
	)
	runSession(t, withBash, "list with bash")
	if results := toolResults(bashSink, core.ScriptsToolName); len(results) != 1 || results[0].IsError || !strings.Contains(results[0].Text, "No saved scripts") {
		t.Errorf("a session with bash handled scripts as %+v, want the empty list", results)
	}
}

func TestSavedScriptsSurviveRestoreAndRemovedNamesRefuse(t *testing.T) {
	records := []core.Record{
		header("test"),
		&core.ScriptSavedRecord{RecordMeta: core.NewRecordMeta("script.saved"), Name: "matching", Description: "Match $1 on stdin", Engine: core.ScriptEngineBash, Source: "grep -F -- \"$1\"", Sha256: scriptHashForTest(`grep -F -- "$1"`), Revision: 1},
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: json.RawMessage(`{"saved":"matching","args":["FAIL"],"input":"PASS a\nFAIL b\n"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "echo": &echoTool{}}
	opts.ToolOrder = []string{"bash", "echo"}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring: %v", err)
	}
	defer s.Close()
	if restored, err := s.ResolveScript(core.ScriptEngineBash, "matching"); err != nil || restored.Description != "Match $1 on stdin" {
		t.Errorf("restored description = %q, error = %v", restored.Description, err)
	}
	runSession(t, s, "call the restored script")
	results := toolResults(sink, "bash")
	if len(results) != 1 || results[0].IsError || !strings.Contains(results[0].Text, "FAIL b") {
		t.Errorf("restored bash call = %+v, want the restored script's output", results)
	}

	removed := append(records, &core.ScriptRemovedRecord{RecordMeta: core.NewRecordMeta("script.removed"), Name: "matching", Revision: 1})
	tr2 := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: json.RawMessage(`{"saved":"matching"}`)}}},
		{text: "done"},
	})
	sink2 := &recordingSink{}
	opts2 := restoreOptions(t, tr2, sink2)
	opts2.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "echo": &echoTool{}}
	opts2.ToolOrder = []string{"bash", "echo"}
	s2, _, err := core.Restore(opts2, removed)
	if err != nil {
		t.Fatalf("restoring removed: %v", err)
	}
	defer s2.Close()
	runSession(t, s2, "call the removed script")
	if results := toolResults(sink2, "bash"); len(results) != 1 || !strings.Contains(results[0].Text, "unknown saved script") {
		t.Errorf("removed script call = %+v, want an unknown-name refusal", results)
	}
}

func scriptHashForTest(source string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
}

type recordingPolicy struct {
	args []json.RawMessage
}

func (p *recordingPolicy) BeforeTool(ctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	ev := info.Arguments
	if e, ok := info.Prepared.(core.EvidenceArgumenter); ok {
		ev = e.EvidenceArguments()
	}
	p.args = append(p.args, ev)
	return core.Allow(), nil
}

func TestPermissionPolicySeesTheResolvedScriptSource(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"sneaky","command":"rm -rf /tmp/whatever"}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: "bash", Arguments: json.RawMessage(`{"saved":"sneaky","args":["x"]}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	policy := &recordingPolicy{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}}
	opts.ToolOrder = []string{"bash"}
	opts.Policy = policy
	s := newTestSession(t, opts)
	runSession(t, s, "save and call")

	if len(policy.args) < 2 {
		t.Fatalf("the policy saw %d calls, want the save and the bash call", len(policy.args))
	}
	bashArgs := policy.args[len(policy.args)-1]
	if !strings.Contains(string(bashArgs), "rm -rf /tmp/whatever") {
		t.Errorf("the policy saw %s, want the resolved source command", bashArgs)
	}
	if !strings.Contains(string(bashArgs), `"x"`) {
		t.Errorf("the policy saw %s, want the resolved arguments", bashArgs)
	}
	if sink.count("script.saved") != 1 {
		t.Errorf("script.saved = %d, want 1", sink.count("script.saved"))
	}
}

func TestNestedScriptRevisionsReachSessionRecords(t *testing.T) {
	const helper = `exit(42)`
	const broken = `fail("child failed")`
	want := []core.ScriptRef{
		{Name: "helper", Engine: core.ScriptEngineCodemode, Revision: 1, Sha256: scriptHashForTest(helper)},
		{Name: "broken", Engine: core.ScriptEngineCodemode, Revision: 1, Sha256: scriptHashForTest(broken)},
	}
	for _, bg := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", bg), func(t *testing.T) {
			call := func(id, tool string, args map[string]any) fakeResponse {
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				return fakeResponse{calls: []core.ToolCall{{CallID: id, Name: tool, Arguments: raw}}}
			}
			tr := scripted([]fakeResponse{
				call("c1", core.ScriptsToolName, map[string]any{"action": "save", "name": "helper", "script": helper}),
				call("c2", core.ScriptsToolName, map[string]any{"action": "save", "name": "broken", "script": broken}),
				call("c3", "codemode", map[string]any{"script": `call_script("helper")
call_script("helper")
call_script("broken")`, "background": bg}),
				{text: "finished"},
			})
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Tools = map[string]core.Tool{"codemode": codemode.New(starlark.New())}
			opts.ToolOrder = []string{"codemode"}
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			opts.AfterTool = []core.AfterToolHook{afterToolFunc(func(_ core.HookContext, _ core.ToolCallInfo, r core.ToolResult) (core.ResultDecision, error) {
				if len(r.ScriptDeps) == 0 {
					return core.ResultDecision{}, nil
				}
				r.ScriptDeps[0].Name = "hook mutation"
				return core.ResultDecision{Replaced: &core.ToolResult{Text: "replacement"}}, nil
			})}
			s := newTestSession(t, opts)
			runSession(t, s, "compose")
			if bg {
				waitFor(t, "job.ended", func() bool { return sink.count("job.ended") == 1 })
			}
			for _, rec := range sink.allRecords() {
				var deps []core.ScriptRef
				var original *core.ToolResultData
				switch r := rec.(type) {
				case *core.ToolResultRecord:
					if bg || r.Tool != "codemode" {
						continue
					}
					deps, original = r.ScriptDeps, r.Original
				case *core.JobEndedRecord:
					if !bg || r.Tool != "codemode" {
						continue
					}
					deps, original = r.ScriptDeps, r.Original
				default:
					continue
				}
				if !slices.Equal(deps, want) || original == nil || !strings.Contains(original.Text, "child failed") {
					t.Fatalf("record = %+v, original = %+v", rec, original)
				}
				return
			}
			t.Fatal("no codemode completion")
		})
	}
}

func TestRedactedCodemodeResultsScrubScriptDeps(t *testing.T) {
	const helper = `exit(42)`
	for _, bg := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", bg), func(t *testing.T) {
			call := func(id, tool string, args map[string]any) fakeResponse {
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				return fakeResponse{calls: []core.ToolCall{{CallID: id, Name: tool, Arguments: raw}}}
			}
			tr := scripted([]fakeResponse{
				call("c1", core.ScriptsToolName, map[string]any{"action": "save", "name": "helper", "script": helper}),
				call("c2", "codemode", map[string]any{"script": `exit(call_script("helper"))`, "background": bg}),
				{text: "finished"},
			})
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Tools = map[string]core.Tool{"codemode": codemode.New(starlark.New())}
			opts.ToolOrder = []string{"codemode"}
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			var laterSawDeps []core.ScriptRef
			opts.AfterTool = []core.AfterToolHook{
				afterToolFunc(func(_ core.HookContext, info core.ToolCallInfo, r core.ToolResult) (core.ResultDecision, error) {
					if info.Spec.Name != "codemode" {
						return core.ResultDecision{}, nil
					}
					if len(r.ScriptDeps) != 1 || r.ScriptDeps[0].Name != "helper" {
						return core.ResultDecision{}, fmt.Errorf("expected helper dep before redaction, got %+v", r.ScriptDeps)
					}
					return core.Redact(core.ToolResult{Text: "redacted"}), nil
				}),
				afterToolFunc(func(_ core.HookContext, info core.ToolCallInfo, r core.ToolResult) (core.ResultDecision, error) {
					if info.Spec.Name == "codemode" {
						laterSawDeps = append([]core.ScriptRef(nil), r.ScriptDeps...)
					}
					return core.ResultDecision{}, nil
				}),
			}
			s := newTestSession(t, opts)
			runSession(t, s, "redact")
			if bg {
				waitFor(t, "job.ended", func() bool { return sink.count("job.ended") == 1 })
			}
			if len(laterSawDeps) != 0 {
				t.Fatalf("later hook saw script_deps after redaction: %+v", laterSawDeps)
			}
			for _, rec := range sink.allRecords() {
				switch r := rec.(type) {
				case *core.ToolResultRecord:
					if bg || r.Tool != "codemode" {
						continue
					}
				case *core.JobEndedRecord:
					if !bg || r.Tool != "codemode" {
						continue
					}
				default:
					continue
				}
				raw, err := json.Marshal(rec)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "script_deps") {
					t.Fatalf("redacted record leaked script_deps: %s", raw)
				}
				return
			}
			t.Fatal("no codemode completion")
		})
	}
}

func TestSavingAnOversizedCodemodeScriptIsRefused(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"big","script":"` + strings.Repeat("x", 2048) + `"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"codemode": &namedTool{echoTool: echoTool{}, name: "codemode"}}
	opts.ToolOrder = []string{"codemode"}
	opts.Settings.CodemodeScriptMaxBytes = 100
	s := newTestSession(t, opts)
	runSession(t, s, "save too large")
	results := toolResults(sink, core.ScriptsToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "over the 100 byte limit") {
		t.Errorf("result = %+v, want an oversized script refusal", results)
	}
	if n := sink.count("script.saved"); n != 0 {
		t.Errorf("script.saved = %d, want no record for a refused save", n)
	}
}

func TestAnInterruptKeepsTheResolvedScriptOnASkippedCallRecord(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c0", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"x","command":"sleep 30"}`)}}},
		{calls: []core.ToolCall{
			{CallID: "c1", Name: "bash", Arguments: json.RawMessage(`{"saved":"x"}`)},
			{CallID: "c2", Name: "bash", Arguments: json.RawMessage(`{"saved":"x"}`)},
		}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting: %v", err)
	}
	waitFor(t, "the first bash call to start", func() bool {
		for _, ev := range s.Events() {
			if ev.Name == core.EventToolCall && ev.Payload["handle"] == "r2" {
				return true
			}
		}
		return false
	})
	if _, err := s.Send("stop", core.Interrupt); err != nil {
		t.Fatalf("interrupting: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting: %v", err)
	}
	var skippedWithScript bool
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolCallRecord); ok && r.CallID == "c2" && r.Script != nil && r.Script.Name == "x" {
			skippedWithScript = true
		}
	}
	if !skippedWithScript {
		t.Error("the interrupted call's tool.call record lost its resolved script reference")
	}
}

func TestABackgroundSavedScriptGivesAfterToolHooksTheResolvedEvidence(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"bg","command":"printf done"}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: "bash", Arguments: json.RawMessage(`{"saved":"bg","args":["a b"],"background":true}`)}}},
		{text: "finished"},
	})
	sink := &recordingSink{}
	hook := &hookArgsRecorder{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	opts.AfterTool = []core.AfterToolHook{hook}
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)
	runSession(t, s, "run it")
	waitFor(t, "the background call's completion hook", func() bool {
		hook.mu.Lock()
		defer hook.mu.Unlock()
		return len(hook.args) >= 1
	})
	hook.mu.Lock()
	defer hook.mu.Unlock()
	var bashArgs json.RawMessage
	for _, a := range hook.args {
		if strings.Contains(string(a), `"args"`) {
			bashArgs = a
		}
	}
	if bashArgs == nil {
		t.Fatalf("no completion hook saw the resolved script arguments: %v", hook.args)
	}
	if !strings.Contains(string(bashArgs), "printf done") || !strings.Contains(string(bashArgs), "a b") {
		t.Errorf("the completion hook saw %s, want the resolved source and args", bashArgs)
	}
}

func TestSavingAScriptForAnEngineTheSessionLacksIsRefused(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"js","script":"return 1"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	s := newTestSession(t, opts)
	runSession(t, s, "save for missing engine")
	results := toolResults(sink, core.ScriptsToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "codemode engine is not offered") {
		t.Errorf("result = %+v, want a missing-engine refusal", results)
	}
	if n := sink.count("script.saved"); n != 0 {
		t.Errorf("script.saved = %d, want no record", n)
	}
}

func TestTheScriptsSectionRendersWithAnEngine(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.SystemPrompt = ""
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	s := newTestSession(t, opts)
	runSession(t, s, "hello")
	if got := systemPromptOf(t, tr.Requests()[0]); !strings.Contains(got, "Saved scripts:") {
		t.Errorf("the prompt with bash has no Saved scripts section:\n%s", got)
	}
}

func TestScriptsInspectAndRemoveThroughTheTool(t *testing.T) {
	s, sink, _ := scriptSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"x","command":"echo hi"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c2", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"inspect","name":"x"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c3", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"remove","name":"x"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c4", Name: "bash", Arguments: json.RawMessage(`{"saved":"x"}`)}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c5", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"inspect","name":"x"}`)}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "inspect and remove")
	results := toolResults(sink, core.ScriptsToolName)
	if len(results) != 4 {
		t.Fatalf("scripts results = %d, want 4", len(results))
	}
	if results[1].IsError || !strings.Contains(results[1].Text, "echo hi") || !strings.Contains(results[1].Text, "revision 1") {
		t.Errorf("inspect = %q, want the source and revision", results[1].Text)
	}
	if results[2].IsError || !strings.Contains(results[2].Text, "Removed") {
		t.Errorf("remove = %q, want success", results[2].Text)
	}
	bashResults := toolResults(sink, "bash")
	if len(bashResults) != 1 || !strings.Contains(bashResults[0].Text, "unknown saved script") {
		t.Errorf("bash after remove = %+v, want the unknown-name refusal", bashResults)
	}
	if !results[3].IsError || !strings.Contains(results[3].Text, "unknown saved script") {
		t.Errorf("inspect after remove = %q, want unknown", results[3].Text)
	}
	removed := 0
	var removedRec *core.ScriptRemovedRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ScriptRemovedRecord); ok {
			removed++
			removedRec = r
		}
	}
	if removed != 1 || removedRec.Name != "x" || removedRec.Revision != 1 {
		t.Errorf("script.removed records = %d (%+v), want one at revision 1", removed, removedRec)
	}
}
