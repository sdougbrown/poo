package codemode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
	"github.com/sdougbrown/poo/tool/bash"
)

// scriptNames maps every field of poo.NestedResult to the name the
// engines surface it under. A field with no entry fails the parity test,
// so a new NestedResult field cannot ship unseen by the engines' scripts.
var scriptNames = map[string]string{
	"Handle":     "handle",
	"Tool":       "tool",
	"Outcome":    "outcome",
	"Text":       "text",
	"Structured": "structured",
	"IsError":    "is_error",
}

// TestEveryNestedResultFieldReachesBothEngines pins the wire contract in
// one place: each engine shapes a nested result for the script, and both
// prompt files promise the same names. An engine that drops a field, or a
// prompt that promises one, fails here.
func TestEveryNestedResultFieldReachesBothEngines(t *testing.T) {
	typ := reflect.TypeOf(core.NestedResult{})
	for i := 0; i < typ.NumField(); i++ {
		if _, ok := scriptNames[typ.Field(i).Name]; !ok {
			t.Errorf("poo.NestedResult has a field %q with no script name for the engines", typ.Field(i).Name)
		}
	}
	canned := core.NestedResult{
		Handle:     "rX",
		Tool:       "read",
		Outcome:    core.OutcomeOK,
		Text:       "the result",
		Structured: json.RawMessage(`{"k":1}`),
	}
	for _, test := range []struct {
		name   string
		engine codemode.Engine
		script string
	}{
		{"starlark", starlark.New(), `exit(call("read", {}))`},
		{"quickjs", quickjs.New(), `return call("read", {});`},
	} {
		t.Run(test.name, func(t *testing.T) {
			res, err := test.engine.Run(t.Context(), codemode.RunOptions{
				Script: test.script,
				Nested: cannedNested{canned},
			})
			if err != nil {
				t.Fatalf("the run failed: %v", err)
			}
			var seen map[string]any
			if err := json.Unmarshal(res.Value, &seen); err != nil {
				t.Fatalf("the script returned no object: %v", err)
			}
			for _, name := range scriptNames {
				if _, ok := seen[name]; !ok {
					t.Errorf("the script cannot see the result's %q", name)
				}
			}
		})
	}
	for _, doc := range []string{"../../tool/codemode/prompt.md", "../../tool/codemode/quickjs.md"} {
		text, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("reading the prompt: %v", err)
		}
		for _, name := range scriptNames {
			if !strings.Contains(string(text), name) {
				t.Errorf("%s does not promise the result's %q", doc, name)
			}
		}
	}
}

// cannedNested answers every call with the one result it holds.
type cannedNested struct {
	result core.NestedResult
}

func (c cannedNested) Call(context.Context, []core.NestedCall) ([]core.NestedResult, error) {
	return []core.NestedResult{c.result}, nil
}

type savedSources map[string]string

func (s savedSources) ResolveScript(engine, name string) (core.Script, error) {
	if engine != core.ScriptEngineCodemode {
		return core.Script{}, fmt.Errorf("unexpected engine %s", engine)
	}
	source, ok := s[name]
	if !ok {
		return core.Script{}, fmt.Errorf("unknown saved script %q", name)
	}
	return core.Script{Name: name, Engine: engine, Source: source, Revision: 2, Sha256: name + "-hash"}, nil
}

type revisions struct{ calls int }

func (r *revisions) ResolveScript(engine, name string) (core.Script, error) {
	r.calls++
	rev := 1 + r.calls/2
	return core.Script{Name: name, Engine: engine, Source: fmt.Sprintf(`print("revision %d")`, rev), Revision: rev, Sha256: fmt.Sprintf("hash%d", rev)}, nil
}

func TestNestedScriptParity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine codemode.Engine
	}{{"quickjs", quickjs.New()}, {"starlark", starlark.New()}} {
		t.Run(tc.name, func(t *testing.T) {
			code := func(js, star string) string {
				if tc.name == "quickjs" {
					return js
				}
				return star
			}
			sources := savedSources{
				"outer":  code(`return scripts.call("middle", args, input);`, `exit(call_script("middle", args, input))`),
				"middle": code(`return scripts.call("change", args, input);`, `exit(call_script("change", args, input))`),
				"change": code(`args.x++; input.push(4); return [args.x, input];`, `args["x"] += 1
input.append(4)
exit([args["x"], input])`),
				"empty": code(`if (args !== null || input !== null) throw Error("not null");`, `if args != None or input != None: fail("not None")`),
				"deny": code(`text("child"); return (await tools.read({})).outcome;`, `print("child")
exit(call("read", {})["outcome"])`),
				"factorial": code(`return args === 1 ? 1 : args * await scripts.call("factorial", args-1);`, `exit(1 if args == 1 else args * call_script("factorial", args-1))`),
				"big":       strings.Repeat(" ", 200),
				"huge":      code(`return "x".repeat(1048576);`, `exit("x" * 1048576)`),
			}
			base := codemode.RunOptions{
				Scripts: sources, Tools: []core.ToolInfo{{Name: "read"}},
				Nested: cannedNested{core.NestedResult{Tool: "read", Outcome: core.OutcomeDenied, IsError: true}},
			}
			t.Run("fresh revisions", func(t *testing.T) {
				opts := base
				opts.Scripts = &revisions{}
				opts.Script = code(`for (let i=0; i<3; i++) await scripts.call("version");`, `for i in range(3): call_script("version")`)
				res, err := tc.engine.Run(t.Context(), opts)
				want := []core.ScriptRef{
					{Name: "version", Engine: core.ScriptEngineCodemode, Revision: 1, Sha256: "hash1"},
					{Name: "version", Engine: core.ScriptEngineCodemode, Revision: 2, Sha256: "hash2"},
				}
				if err != nil || !reflect.DeepEqual(res.ScriptDeps, want) || strings.Join(res.Output, ",") != "revision 1,revision 2,revision 2" {
					t.Fatalf("revisions = %+v, %v", res, err)
				}
			})
			t.Run("isolation and return", func(t *testing.T) {
				opts := base
				opts.Script = code(`const a = {x:1}, i = [3];
return [await scripts.call("outer", a, i), a.x, i, await scripts.call("empty")];`, `a = {"x":1}
i = [3]
exit([call_script("outer", args=a, input=i), a["x"], i, call_script("empty")])`)
				res, err := tc.engine.Run(t.Context(), opts)
				if err != nil || string(res.Value) != `[[2,[3,4]],1,[3],null]` {
					t.Fatalf("value = %s, %v", res.Value, err)
				}
				var names []string
				for _, dep := range res.ScriptDeps {
					names = append(names, dep.Name)
				}
				if strings.Join(names, ",") != "outer,middle,change,empty" {
					t.Fatalf("dependency order = %v", names)
				}
			})
			t.Run("shared output and tool calls", func(t *testing.T) {
				opts := base
				opts.Script = code(`print("a"); return scripts.call("deny");`, `print("a")
exit(call_script("deny"))`)
				opts.Limits.OutputCapChars = 5
				res, err := tc.engine.Run(t.Context(), opts)
				if err != nil || string(res.Value) != `"denied"` || res.Calls != 1 || res.FailedCalls != 1 || !res.Truncated || strings.Join(res.Output, ",") != "a,chi …" {
					t.Fatalf("nested denial = %+v, %s, %v", res, res.Value, err)
				}
			})
			factorial := code(`return scripts.call("factorial", 9);`, `exit(call_script("factorial", 9))`)
			many := code(`for (let i=0; i<65; i++) await scripts.call("empty"); return 65;`, `for i in range(65): call_script("empty")
exit(65)`)
			for _, c := range []struct {
				name, source   string
				limits         codemode.Limits
				failure, value string
			}{
				{"default depth", factorial, codemode.Limits{}, "tools.codemode.max_script_depth (8)", ""},
				{"raised depth", factorial, codemode.Limits{MaxScriptDepth: 9}, "", "362880"},
				{"default calls", many, codemode.Limits{}, "tools.codemode.max_script_calls (64)", ""},
				{"raised calls", many, codemode.Limits{MaxScriptCalls: 65}, "", "65"},
			} {
				t.Run(c.name, func(t *testing.T) {
					opts := base
					opts.Script, opts.Limits = c.source, c.limits
					res, err := tc.engine.Run(t.Context(), opts)
					if (err != nil) != (c.failure != "") || !strings.Contains(fmt.Sprint(err), c.failure) || string(res.Value) != c.value || len(res.ScriptDeps) != 1 {
						t.Fatalf("value = %s, deps = %v, error = %v", res.Value, res.ScriptDeps, err)
					}
				})
			}
			for _, c := range []struct{ name, arg, failure string }{
				{"unknown", `"missing"`, "unknown saved script"},
				{"unavailable", `"empty"`, "saved scripts are not available in this run"},
				{"empty name", `""`, "non-empty string"},
				{"not a string", `1`, "string"},
				{"source cap", `"big"`, "script_max_bytes"},
				{"return cap", `"huge"`, "1048576"},
				{"non-JSON args", `"empty", {"f": print}`, ""},
				{"non-JSON input", `"empty", null, {"f": print}`, ""},
			} {
				t.Run(c.name, func(t *testing.T) {
					opts := base
					if c.name == "unavailable" {
						opts.Scripts = nil
					}
					opts.Limits.ScriptMaxBytes = 150
					arg := c.arg
					if tc.name == "starlark" && c.name == "non-JSON input" {
						arg = `"empty", None, {"f": print}`
					}
					opts.Script = code(`return scripts.call(`+arg+`);`, `call_script(`+arg+`)`)
					res, err := tc.engine.Run(t.Context(), opts)
					if err == nil || !strings.Contains(err.Error(), c.failure) || (len(res.ScriptDeps) > 0) != (c.name == "return cap") {
						t.Fatalf("unexpected error %v or dependencies %v", err, res.ScriptDeps)
					}
				})
			}
			for _, neg := range []struct {
				name   string
				limits codemode.Limits
				want   string
			}{
				{"negative depth", codemode.Limits{MaxScriptDepth: -1}, "max_script_depth"},
				{"negative calls", codemode.Limits{MaxScriptCalls: -1}, "max_script_calls"},
			} {
				t.Run(neg.name, func(t *testing.T) {
					opts := base
					opts.Script = code(`return 1;`, `exit(1)`)
					opts.Limits = neg.limits
					if _, err := tc.engine.Run(t.Context(), opts); err == nil || !strings.Contains(err.Error(), neg.want) {
						t.Fatalf("%s: got %v", neg.name, err)
					}
				})
			}
		})
	}
}

// TestBashEnvelopeFieldsAcceptedByBothConsumers verifies that every
// bash.Envelope* field is accepted by both strict feedback decoding
// (shared by Starlark and QuickJS) and the QuickJS text() renderer.
func TestBashEnvelopeFieldsAcceptedByBothConsumers(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../../tool/bash/bash.go", nil, 0)
	if err != nil {
		t.Fatalf("parse tool/bash/bash.go: %v", err)
	}
	var declared []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Envelope") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				key, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", name.Name, err)
				}
				declared = append(declared, key)
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no Envelope* constants in tool/bash/bash.go")
	}

	code := 2
	wholeText, wholeJSON := bash.Envelope(bash.Observation{
		Signal:          "SIGTERM",
		Elapsed:         42 * time.Second,
		Output:          "out",
		Stderr:          "err",
		StdinIncomplete: true,
		Truncated:       true,
	})
	elidedText, elidedJSON := bash.Envelope(bash.Observation{
		ExitCode:        &code,
		Elapsed:         42 * time.Second,
		Output:          "stdout-xxxx-end",
		Stderr:          "stderr-xxxx-end",
		Cap:             12,
		Truncated:       true,
		StdinIncomplete: true,
	})
	spillJSON := json.RawMessage(`{"returncode":2,"timed_out":false,"output":"out","output_file":"/tmp/out.log","stderr_file":"/tmp/err.log","hint":"read saved"}`)

	cases := []struct {
		name      string
		text      string
		payload   json.RawMessage
		wantCause string
	}{
		{"whole", wholeText, wholeJSON, "terminated by signal"},
		{"elided", elidedText, elidedJSON, "exit 2"},
		{"spill", string(spillJSON), spillJSON, "exit 2"},
	}

	seen := make(map[string]bool)
	for _, tc := range cases {
		var obj map[string]any
		if err := json.Unmarshal(tc.payload, &obj); err != nil {
			t.Fatalf("%s: unmarshal payload: %v", tc.name, err)
		}
		for k := range obj {
			seen[k] = true
		}

		res := core.NestedResult{
			Handle:     "r1",
			Tool:       "bash",
			Outcome:    core.OutcomeOK,
			Text:       core.HandleLine("r1", "bash") + "\n" + tc.text,
			Structured: tc.payload,
		}
		for _, eng := range []struct {
			name   string
			engine codemode.Engine
			script string
		}{
			{"starlark", starlark.New(), `exit(call("bash", {})["ok"])`},
			{"quickjs", quickjs.New(), `const r = await tools.bash({}); text(r); return r.ok;`},
		} {
			t.Run(tc.name+"/"+eng.name, func(t *testing.T) {
				out, err := eng.engine.Run(t.Context(), codemode.RunOptions{
					Script: eng.script,
					Tools:  []core.ToolInfo{{Name: "bash"}},
					Nested: cannedNested{res},
				})
				if err != nil {
					t.Fatalf("run failed: %v", err)
				}
				if string(out.Value) != "false" {
					t.Fatalf("ok = %s, want false (strict decode rejected a field)", out.Value)
				}
				if len(out.FailureSamples) != 1 || !strings.Contains(out.FailureSamples[0], tc.wantCause) {
					t.Fatalf("failure samples = %v, want %q", out.FailureSamples, tc.wantCause)
				}
				if eng.name == "quickjs" {
					if len(out.Output) != 1 {
						t.Fatalf("output = %q, want 1 entry", out.Output)
					}
					if !strings.Contains(out.Output[0], "[bash "+tc.wantCause+"]") {
						t.Errorf("text() missing %q in %q", "[bash "+tc.wantCause+"]", out.Output[0])
					}
					if strings.Contains(out.Output[0], `"returncode"`) {
						t.Errorf("text() leaked raw JSON envelope: %q", out.Output[0])
					}
				}
			})
		}
	}

	for _, key := range declared {
		if !seen[key] {
			t.Errorf("tool/bash Envelope* key %q was not exercised by any test payload", key)
		}
	}
}
