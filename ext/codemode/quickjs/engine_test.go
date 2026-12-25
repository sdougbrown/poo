package quickjs_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/tool/bash"
)

type nested func(context.Context, []core.NestedCall) ([]core.NestedResult, error)

func (n nested) Call(ctx context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
	return n(ctx, calls)
}

func noCalls(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
	panic("unexpected tool call: " + calls[0].Tool)
}

type jsScripts map[string]string

func (s jsScripts) ResolveScript(engine, name string) (core.Script, error) {
	return core.Script{Name: name, Engine: engine, Source: s[name]}, nil
}

func TestConcurrentSavedScriptsKeepTheirFrames(t *testing.T) {
	const branch = `await 0; if (globalThis.args !== undefined || globalThis.input !== undefined) throw Error("leaked globals"); const n = await scripts.call("sum", args, input); return [args, input, n];`
	opts := codemode.RunOptions{
		Script: `if (globalThis.__pooResolveScript || globalThis.args !== undefined || globalThis.input !== undefined || Object.getPrototypeOf(scripts) || !Object.isFrozen(scripts)) throw Error("bridge");
const values = await Promise.all([scripts.call("a", 1, 10), scripts.call("b", 2, 20)]);
return [args, input, values];`,
		Args: json.RawMessage(`3`), Input: json.RawMessage(`30`), Nested: nested(noCalls),
		Scripts: jsScripts{"a": branch, "b": branch, "sum": `await 0; return args + input;`},
		Limits:  codemode.Limits{MaxScriptDepth: 2, MaxScriptCalls: 4},
	}
	res, err := quickjs.New().Run(t.Context(), opts)
	if err != nil || string(res.Value) != `[3,30,[[1,10,11],[2,20,22]]]` {
		t.Fatalf("value = %s, %v", res.Value, err)
	}
	opts.Limits.MaxScriptCalls = 3
	if _, err := quickjs.New().Run(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "tools.codemode.max_script_calls (3)") {
		t.Fatalf("expected run-wide call limit refusal across siblings, got %v", err)
	}
}

func TestSavedScriptCallBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, script, failure string }{
		{"collector", `await parallel(() => [scripts.call("helper")]);`, "parallel callback"},
		{"cycle", `const a = {}; a.cycle = a; await scripts.call("helper", a);`, "circular"},
		{"returned frame", `await scripts.call("hold"); await globalThis.later();`, "after returning"},
		{"inflight after return", `await scripts.call("race"); await globalThis.pending;`, "after returning"},
		{"non-JSON return", `return await scripts.call("badret");`, "JSON values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
				Script: tc.script, Nested: nested(noCalls),
				Scripts: jsScripts{
					"hold":   `globalThis.later = () => scripts.call("helper");`,
					"race":   `globalThis.pending = scripts.call("helper");`,
					"badret": `return () => 1;`,
					"helper": `print("unexpected");`,
				},
			})
			if err == nil || !strings.Contains(err.Error(), tc.failure) || len(res.Output) != 0 {
				t.Fatalf("output = %v, %v", res.Output, err)
			}
		})
	}
}

func TestQuickJSReportsOnlyWhatTheScriptKeeps(t *testing.T) {
	var batches [][]core.NestedCall
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `
const r = await tools.read({path: "input.txt"});
const [matches, denied] = await Promise.all([tools.grep({pattern: r.structured.word}), tools.blocked({})]);
print("日本語日本語");
return {matches: matches.text.split("\n").length, denied: denied.is_error};
`,
		Limits: codemode.Limits{OutputCapChars: 3},
		Tools:  []core.ToolInfo{{Name: "read"}, {Name: "grep"}, {Name: "blocked"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			batches = append(batches, calls)
			if len(batches) == 1 && len(calls) == 1 {
				return []core.NestedResult{{Structured: json.RawMessage(`{"word":"needle"}`)}}, nil
			}
			return []core.NestedResult{{Text: "one\ntwo"}, {Outcome: core.OutcomeDenied, IsError: true}}, nil
		}),
	})
	if err != nil || res.Calls != 3 || string(res.Value) != `{"matches":2,"denied":true}` {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if len(res.Output) != 1 || res.Output[0] != "日本語 …" || !res.Truncated {
		t.Fatalf("printed = %q (truncated=%v)", res.Output, res.Truncated)
	}
	if len(batches) != 2 || len(batches[0]) != 1 || len(batches[1]) != 2 ||
		batches[0][0].Tool != "read" || string(batches[0][0].Arguments) != `{"path":"input.txt"}` ||
		batches[1][0].Tool != "grep" || string(batches[1][0].Arguments) != `{"pattern":"needle"}` || batches[1][1].Tool != "blocked" {
		t.Fatalf("nested batches = %+v", batches)
	}
}

// TestTheAwaitedCallsNameTheTools covers the surface the spike exists
// for: the session's tools arrive as named properties, a chain of
// awaited calls reads one call's result to decide the next, and each
// awaited call reaches the seam as its own batch.
func TestTheAwaitedCallsNameTheTools(t *testing.T) {
	var batches [][]core.NestedCall
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `
const first = await tools.read({});
const second = await tools[first.is_error ? "blocked" : "grep"]({word: first.structured.k});
return [first.tool, second.tool, second.text];
`,
		Tools: []core.ToolInfo{{Name: "read"}, {Name: "grep"}, {Name: "blocked"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			batches = append(batches, calls)
			if calls[0].Tool == "read" {
				return []core.NestedResult{{Tool: "read", Structured: json.RawMessage(`{"k":1}`)}}, nil
			}
			return []core.NestedResult{{Tool: calls[0].Tool, Text: "the grep text"}}, nil
		}),
	})
	if err != nil || string(res.Value) != `["read","grep","the grep text"]` {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if len(batches) != 2 || batches[0][0].Tool != "read" || batches[1][0].Tool != "grep" ||
		string(batches[1][0].Arguments) != `{"word":1}` {
		t.Fatalf("nested batches = %+v", batches)
	}
}

func TestTextShowsBashOutputAndKeepsDiagnostics(t *testing.T) {
	seven, zero := 7, 0
	observations := []bash.Observation{
		{ExitCode: &zero, Output: "left\x00right", Stderr: "stderr remains"},
		{ExitCode: &seven, Output: "leftxxxxright", Stderr: "oops", Cap: 8, Truncated: true},
		{TimedOut: true, Output: "partial"},
		{Signal: "SIGTERM", Output: "interrupted"},
	}
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `
await tools.bash({}).then(text);
await tools.registered({}).then(text);
await tools.bash({}).then(text);
await tools.bash({}).then(text);
await tools.bash({}).then(text);
text("selected line");`,
		Tools: []core.ToolInfo{{Name: "bash"}, {Name: "registered"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			if len(observations) == 0 {
				return []core.NestedResult{{Tool: "bash", Outcome: core.OutcomeDenied, Text: "denied by policy"}}, nil
			}
			o := observations[0]
			observations = observations[1:]
			text, payload := bash.Envelope(o)
			outcome := core.OutcomeOK
			if o.ExitCode == nil || calls[0].Tool == "registered" {
				outcome = core.OutcomeError
			}
			if o.TimedOut {
				text += "\nnotice from an after-tool hook"
			}
			tool := calls[0].Tool
			return []core.NestedResult{{Handle: "r2", Tool: tool, Outcome: outcome, Text: core.HandleLine("r2", tool) + "\n" + text, Structured: payload, IsError: outcome == core.OutcomeError}}, nil
		}),
	})
	if err != nil || len(res.Output) != 6 || res.Output[0] != "left\\0right\n[stderr]\nstderr remains" || res.Output[5] != "selected line" {
		t.Fatalf("unexpected output: %q, %v", res.Output, err)
	}
	for i, cause := range []string{"exit 7", "timed out", "terminated by signal"} {
		if len(res.FailureSamples) != 4 || !strings.HasSuffix(res.FailureSamples[i], ": "+cause) || !strings.Contains(res.Output[i+1], " "+cause+"]") {
			t.Errorf("cause %q: printed %q, summary %q", cause, res.Output[i+1], res.FailureSamples)
		}
	}
	joined := strings.Join(res.Output, "\n")
	for _, want := range []string{"[registered exit 7]", "truncated", "elided", "[stderr]\noops", "timed out", "partial", "notice from an after-tool hook", "denied by policy"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, `"returncode"`) {
		t.Errorf("bash envelope leaked into output: %q", joined)
	}
}

func TestTextRendersBashEnvelopesWithSavedFilesAndElapsedTime(t *testing.T) {
	const payload = `{"returncode":0,"timed_out":false,"output_head":"first\n","output_tail":"last\n","elided_chars":120,"truncated":true,"output_file":"/tmp/poo-out.log","stderr_file":"/tmp/poo-err.log","elapsed_s":42.3,"hint":"Read the saved files."}`
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `await tools.bash({}).then(text);`,
		Tools:  []core.ToolInfo{{Name: "bash"}},
		Nested: nested(func(_ context.Context, _ []core.NestedCall) ([]core.NestedResult, error) {
			return []core.NestedResult{{
				Handle:     "r1",
				Tool:       "bash",
				Outcome:    core.OutcomeOK,
				Text:       core.HandleLine("r1", "bash") + "\n" + payload,
				Structured: json.RawMessage(payload),
			}}, nil
		}),
	})
	if err != nil || len(res.Output) != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	got := res.Output[0]
	for _, want := range []string{"output truncated", "elided 120 characters", "Read the saved files.", "first", "last"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, `"returncode"`) {
		t.Errorf("bash envelope leaked into output: %q", got)
	}
}

func TestTextRendersBashEnvelopesWithStdinIncomplete(t *testing.T) {
	code := 2
	recorded, payload := bash.Envelope(bash.Observation{
		ExitCode:        &code,
		Output:          "early exit",
		StdinIncomplete: true,
	})
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `await tools.bash({}).then(text);`,
		Tools:  []core.ToolInfo{{Name: "bash"}},
		Nested: nested(func(_ context.Context, _ []core.NestedCall) ([]core.NestedResult, error) {
			return []core.NestedResult{{
				Handle:     "r1",
				Tool:       "bash",
				Outcome:    core.OutcomeOK,
				Text:       core.HandleLine("r1", "bash") + "\n" + recorded,
				Structured: payload,
			}}, nil
		}),
	})
	if err != nil || len(res.Output) != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if len(res.FailureSamples) != 1 || !strings.Contains(res.FailureSamples[0], "exit 2") {
		t.Fatalf("failure samples = %v, want exit 2", res.FailureSamples)
	}
	got := res.Output[0]
	for _, want := range []string{"[bash exit 2]", bash.StdinIncompleteHint, "early exit"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, `"returncode"`) || strings.Contains(got, `"stdin_incomplete"`) {
		t.Errorf("bash envelope leaked into output: %q", got)
	}
}

func TestRegisteredCommandCanSucceedWithNonzeroExit(t *testing.T) {
	code := 3
	recorded, payload := bash.Envelope(bash.Observation{ExitCode: &code, Output: "accepted"})
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const r = await tools.registered({}); text(r); return r.ok;`,
		Tools:  []core.ToolInfo{{Name: "registered"}},
		Nested: nested(func(_ context.Context, _ []core.NestedCall) ([]core.NestedResult, error) {
			return []core.NestedResult{{Tool: "registered", Outcome: core.OutcomeOK, Text: recorded, Structured: payload}}, nil
		}),
	})
	if err != nil || !slices.Equal(res.Output, []string{"accepted"}) || string(res.Value) != "true" || res.FailedCalls != 0 {
		t.Fatalf("registered command success should be preserved: %+v, %v", res, err)
	}
}

func TestTextKeepsJSONWithoutACommandEnvelope(t *testing.T) {
	const extra = `{"returncode":7,"timed_out":false,"output":"ready","items":[1,2]}`
	const malformed = `{"returncode":7,"timed_out":false,"output":"ready","stderr":{"detail":"x"}}`
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const a = await tools.lookup({}); const b = await tools.lookup({fail: true}); const c = await tools.lookup({fail: true, malformed: true}); text(a); text(b); text(c); return [a.ok, b.ok, c.ok];`,
		Tools:  []core.ToolInfo{{Name: "lookup"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			outcome, raw := core.OutcomeOK, extra
			if strings.Contains(string(calls[0].Arguments), "fail") {
				outcome = core.OutcomeError
			}
			if strings.Contains(string(calls[0].Arguments), "malformed") {
				raw = malformed
			}
			return []core.NestedResult{{Handle: "r1", Tool: "lookup", Outcome: outcome, Text: raw, Structured: json.RawMessage(raw)}}, nil
		}),
	})
	if err != nil || !slices.Equal(res.Output, []string{extra, extra, malformed}) || string(res.Value) != "[true,false,false]" ||
		res.FailedCalls != 2 || !slices.Equal(res.FailureSamples, []string{"r1 lookup: error", "r1 lookup: error"}) {
		t.Fatalf("ordinary JSON should stay unchanged: %+v, %v", res, err)
	}
}

func TestAResultWithoutAPayloadIsNull(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const r = await tools.read({path: "input.txt"}); return r.structured === null;`,
		Tools:  []core.ToolInfo{{Name: "read"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			return []core.NestedResult{{Text: "no payload"}}, nil
		}),
	})
	if err != nil || string(res.Value) != "true" {
		t.Fatalf("run = %+v, %v; want the script to see a null payload", res, err)
	}
}

func TestAnArrayPayloadArrivesAsAJSArray(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const r = await tools.read({path: "input.txt"}); return [Array.isArray(r.structured), r.structured[0], r.structured[1]];`,
		Tools:  []core.ToolInfo{{Name: "read"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			return []core.NestedResult{{Structured: json.RawMessage(`[1,2]`)}}, nil
		}),
	})
	if err != nil || string(res.Value) != `[true,1,2]` {
		t.Fatalf("run = %+v, %v; want the payload as a native JS array", res, err)
	}
}

// TestInvalidStructuredBytesStayAString covers the payload's
// fallback: bytes that are not valid JSON stay a string, and they do
// not fail the batch: the batch's other results come back as they
// were.
func TestInvalidStructuredBytesStayAString(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `
const [a, b] = await Promise.all([tools.read({path: "a"}), tools.read({path: "b"})]);
return [typeof a.structured, a.structured, b.structured.k];
`,
		Tools: []core.ToolInfo{{Name: "read"}},
		Nested: nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			var results []core.NestedResult
			for _, call := range calls {
				var args struct{ Path string }
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return nil, err
				}
				if args.Path == "a" {
					results = append(results, core.NestedResult{Structured: json.RawMessage(`{not json`)})
				} else {
					results = append(results, core.NestedResult{Structured: json.RawMessage(`{"k":1}`)})
				}
			}
			return results, nil
		}),
	})
	if err != nil || string(res.Value) != `["string","{not json",1]` {
		t.Fatalf("run = %+v, %v; want the invalid bytes as a string and the batch's other result intact", res, err)
	}
}

type parallelNested struct {
	nested
	parallel nested
}

func (n parallelNested) CallParallel(ctx context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
	return n.parallel(ctx, calls)
}

func TestToolBatchesRunInSubmissionOrder(t *testing.T) {
	var batches [][]string
	record := func(mode string) nested {
		return func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
			paths := []string{mode}
			results := make([]core.NestedResult, len(calls))
			for i, call := range calls {
				var args struct{ Path string }
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return nil, err
				}
				paths = append(paths, args.Path)
				results[i].Text = args.Path
			}
			batches = append(batches, paths)
			return results, nil
		}
	}
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `
const args = {path: "first"};
const first = tools.read(args);
args.path = "second";
const second = tools.read(args);
args.path = "write";
const batch = parallel(() => {
  const write = tools.write(args);
  const other = tools.write({path: "other"});
  return [other, write];
});
if (!(batch instanceof Promise)) throw new Error("parallel did not return a promise");
args.path = "last";
const last = tools.read(args);
const legacy = call("read", {path: "legacy"});
const [a, b, writes, c] = await Promise.all([first, second, batch, last]);
return [a.text, b.text, writes.map(r => r.text), c.text, legacy.text];
`,
		Tools:  []core.ToolInfo{{Name: "read"}, {Name: "write"}},
		Nested: parallelNested{nested: record("default"), parallel: record("parallel")},
	})
	if err != nil || res.Calls != 6 || string(res.Value) != `["first","second",["other","write"],"last","legacy"]` {
		t.Fatalf("run = %+v, %v", res, err)
	}
	want := [][]string{{"default", "first", "second"}, {"parallel", "other", "write"}, {"default", "last"}, {"default", "legacy"}}
	if !slices.EqualFunc(batches, want, slices.Equal[[]string]) {
		t.Fatalf("batches = %v, want %v", batches, want)
	}
}

func TestOversizedNamedBatchRejectsEveryCall(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `
const calls = Array.from({length: 17}, () => tools.read({}));
const results = await Promise.allSettled(calls);
return results.every(r => r.status === "rejected" && String(r.reason).includes("takes at most"));
`,
		Tools:  []core.ToolInfo{{Name: "read"}},
		Nested: nested(noCalls),
	})
	if err != nil || res.Calls != 0 || string(res.Value) != "true" {
		t.Fatalf("run = %+v, %v", res, err)
	}
}

func TestExplicitParallelDoesNotFallBackToOrdinaryScheduling(t *testing.T) {
	_, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `await parallel(() => [tools.write({})]);`,
		Tools:  []core.ToolInfo{{Name: "write"}},
		Nested: nested(noCalls),
	})
	if err == nil || !strings.Contains(err.Error(), "does not support explicit parallel batches") {
		t.Fatalf("run error = %v", err)
	}
}

// TestAnAwaitThatNeverSettlesStopsAtTheDeadline covers the async bound:
// the run blocks inside the guest's own loop, and the deadline closing
// the guest is what stops it.
func TestAnAwaitThatNeverSettlesStopsAtTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := quickjs.New().Run(ctx, codemode.RunOptions{
		Script: `await new Promise(() => {});`,
		Limits: codemode.Limits{TimeoutS: 1},
		Nested: nested(noCalls),
	})
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") || ctx.Err() != nil {
		t.Fatalf("run error = %v; want the deadline before parent timeout", err)
	}
}

// TestTheDynamicImportDoorIsOpenButContained pins what the eval's own
// loop pump reopens: an async script can import the compiled-in
// modules. Their file operations still meet the inert mount, so the
// boundary is the mount, and the globals deletion is not a barrier in
// its place. Closing the door needs a loader hook qjs does not offer.
func TestTheDynamicImportDoorIsOpenButContained(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const std = await import("qjs:std"); return typeof std.open;`,
		Nested: nested(noCalls),
	})
	if err != nil || string(res.Value) != `"function"` {
		t.Fatalf("the import probe: run = %+v, %v", res, err)
	}
	_, err = quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const std = await import("qjs:std"); std.open("input.txt", "r"); return "read";`,
		Nested: nested(noCalls),
	})
	if err == nil || !strings.Contains(err.Error(), "the QuickJS runtime stopped unexpectedly") {
		t.Fatalf("the file probe: run error = %v; want the inert mount to stop it", err)
	}
}

func TestQuickJSRunawayStopsAndNextScriptRuns(t *testing.T) {
	engine := quickjs.New()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := engine.Run(ctx, codemode.RunOptions{
			Script: `call("started"); while (true) {}`,
			Nested: nested(func(context.Context, []core.NestedCall) ([]core.NestedResult, error) {
				close(started)
				return []core.NestedResult{{}}, nil
			}),
		})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("script stopped before the loop: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("script did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop QuickJS")
	}
	res, err := engine.Run(t.Context(), codemode.RunOptions{Script: `return 42;`, Nested: nested(noCalls)})
	if err != nil || string(res.Value) != "42" {
		t.Fatalf("next run = %+v, %v", res, err)
	}
}

func TestInvalidParallelCallbacksDoNotDispatch(t *testing.T) {
	for _, test := range []struct{ name, callback, want string }{
		{"async", `async () => { await 0; return [tools.write({})]; }`, "synchronous callback"},
		{"throws", `() => { tools.write({}); throw new Error("discard batch"); }`, "discard batch"},
		{"omits call", `() => { tools.write({}); return []; }`, "exactly once"},
		{"duplicates call", `() => { const a = tools.write({}); tools.write({}); return [a, a]; }`, "exactly once"},
		{"foreign promise", `() => { tools.write({}); return [Promise.resolve()]; }`, "exactly once"},
		{"returns promise", `() => Promise.all([tools.write({})])`, "return an array"},
		{"synchronous call", `() => [call("write", {})]`, "use named tools"},
		{"nested batch", `() => [parallel(() => [tools.write({})])]`, "cannot be nested"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var handed []string
			record := nested(func(_ context.Context, calls []core.NestedCall) ([]core.NestedResult, error) {
				for _, call := range calls {
					handed = append(handed, call.Tool)
				}
				return make([]core.NestedResult, len(calls)), nil
			})
			res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
				Script: `try { await parallel(` + test.callback + `); } catch (error) {
  await tools.read({});
  return String(error);
}
return "batch unexpectedly succeeded";`,
				Tools:  []core.ToolInfo{{Name: "read"}, {Name: "write"}},
				Nested: parallelNested{nested: record, parallel: record},
			})
			if err != nil || !strings.Contains(string(res.Value), test.want) {
				t.Fatalf("run = %+v, %v; want %q", res, err, test.want)
			}
			if !slices.Equal(handed, []string{"read"}) {
				t.Fatalf("tools dispatched = %v, want only the read after recovery", handed)
			}
		})
	}
}

func TestQuickJSBoundsGuestExecution(t *testing.T) {
	for _, test := range []struct {
		name, script string
		limits       codemode.Limits
		want         string
	}{
		{"deadline", `while (true) {}`, codemode.Limits{TimeoutS: 1}, "deadline exceeded"},
		{"memory", `return new ArrayBuffer(128 * 1024 * 1024).byteLength;`, codemode.Limits{}, "out of memory"},
		{"step budget", `return 1;`, codemode.Limits{ExecSteps: 100}, "does not support the exec_steps limit"},
		{"batch width", `await parallel(() => Array.from({length: 17}, () => tools.read({})));`, codemode.Limits{}, "tool batch takes at most"},
		{"oversized return", `return "x".repeat(2097152);`, codemode.Limits{}, "print a summary instead"},
		{"call after return", `return {toJSON() { call("read", {}); return 1; }};`, codemode.Limits{}, "after returning"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := quickjs.New().Run(ctx, codemode.RunOptions{Script: test.script, Tools: []core.ToolInfo{{Name: "read"}}, Nested: nested(noCalls), Limits: test.limits})
			if err == nil || !strings.Contains(err.Error(), test.want) || ctx.Err() != nil {
				t.Fatalf("run error = %v; want %q before parent timeout", err, test.want)
			}
		})
	}
}

func TestQuickJSLeavesNoHostGlobalsInTheScript(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		// Every global the wrapper must have removed, plus the ones a
		// QuickJS bump could reintroduce under a familiar name. The
		// snapshot fails loudly when a dependency upgrade re-exposes one.
		Script: `return Object.getOwnPropertyNames(globalThis);`,
		Nested: nested(noCalls),
	})
	if err != nil {
		t.Fatalf("run = %+v, %v", res, err)
	}
	var names []string
	if err := json.Unmarshal(res.Value, &names); err != nil {
		t.Fatalf("the globals snapshot is not a list: %v", err)
	}
	for _, danger := range []string{
		"std", "os", "bjson", "print", "console", "scriptArgs",
		"setTimeout", "setInterval", "clearTimeout", "clearInterval",
		"QJS_PROXY_VALUE", "performance", "Date", "navigator", "gc", "eval",
		"fetch", "process", "require", "module", "__pooTools", "__pooPrint",
	} {
		if slices.Contains(names, danger) {
			t.Errorf("the script can see the global %q", danger)
		}
	}
}

// TestAScriptThatReturnsNothingIsASuccess covers the print-only script:
// like a Starlark script that never exits, it is a clean run whose
// printed lines are the whole result, with no return value.
func TestAScriptThatReturnsNothingIsASuccess(t *testing.T) {
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `print("kept line"); print("dropped");`,
		Nested: nested(noCalls),
	})
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if res.Value != nil {
		t.Fatalf("the run returned a value: %s", res.Value)
	}
	if len(res.Output) != 2 || res.Output[0] != "kept line" || res.Output[1] != "dropped" {
		t.Fatalf("the run's output is %q", res.Output)
	}
}

// TestAnAwaitedCallThatFailsFailsTheRun covers the awaited call's error
// branch: a refused batch is data, but a nested caller that returns an
// error ends the script with that error instead of leaving it to hang.
func TestAnAwaitedCallThatFailsFailsTheRun(t *testing.T) {
	_, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `const r = await tools.read({path: "input.txt"}); return r.text;`,
		Tools:  []core.ToolInfo{{Name: "read"}},
		Nested: nested(func(context.Context, []core.NestedCall) ([]core.NestedResult, error) {
			return nil, errors.New("the seam refused the batch")
		}),
	})
	if err == nil || !strings.Contains(err.Error(), "the seam refused the batch") {
		t.Fatalf("run error = %v; want the seam's error surfaced", err)
	}
}

func TestAPanickingToolCallReportsNoHostStack(t *testing.T) {
	_, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `call("panic", {})`,
		Nested: nested(func(context.Context, []core.NestedCall) ([]core.NestedResult, error) {
			panic("a host bug")
		}),
	})
	if err == nil || !strings.Contains(err.Error(), "the tool bridge failed") {
		t.Fatalf("run error = %v", err)
	}
	for _, leak := range []string{"goroutine", ".go", "/home/"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the error leaks host details: %q", err.Error())
		}
	}
}

func TestQuickJSParsesArgsAndInputAsJSON(t *testing.T) {
	// "1e3" and "-0" are valid JSON numbers whose JavaScript literal
	// meanings differ, and "__proto__" is a JSON key that an object
	// literal cannot set as an own property.
	res, err := quickjs.New().Run(t.Context(), codemode.RunOptions{
		Script: `return {n: args.n, negZero: Object.is(args.neg, -0), own: Object.prototype.hasOwnProperty.call(args, "__proto__"), polluted: ({}).polluted === true, list: input.list};`,
		Args:   json.RawMessage(`{"n":1e3,"neg":-0,"__proto__":{"polluted":true}}`),
		Input:  json.RawMessage(`{"list":[1,2]}`),
		Nested: nested(noCalls),
	})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	var got struct {
		N        float64 `json:"n"`
		NegZero  bool    `json:"negZero"`
		Own      bool    `json:"own"`
		Polluted bool    `json:"polluted"`
		List     []int   `json:"list"`
	}
	if err := json.Unmarshal(res.Value, &got); err != nil {
		t.Fatalf("decoding %s: %v", res.Value, err)
	}
	if got.N != 1000 || !got.NegZero || got.List[1] != 2 || !got.Own || got.Polluted {
		t.Errorf("JSON payload decoded wrong: %s", res.Value)
	}
}
