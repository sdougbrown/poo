package codemode_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	engext "github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
	toolcodemode "github.com/sdougbrown/poo/tool/codemode"
)

type scriptResolver map[string]core.Script

func (s scriptResolver) ResolveScript(engine, name string) (core.Script, error) {
	def, ok := s[name]
	if !ok || def.Engine != engine {
		return core.Script{}, errUnknown{name}
	}
	return def, nil
}

type errUnknown struct{ name string }

func (e errUnknown) Error() string { return "unknown saved script " + e.name }

func TestSavedCodemodeScriptReadsArgsAndInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine interface {
			Run(ctx context.Context, opts engext.RunOptions) (engext.RunResult, error)
		}
		source string
		want   string
	}{
		{"quickjs", quickjs.New(), `return [args.state, input.checks[0].state];`, `["failed","ok"]`},
		{"starlark", starlark.New(), `exit([args["state"], input["checks"][0]["state"]])`, `["failed","ok"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := scriptResolver{"by_state": {Name: "by_state", Engine: core.ScriptEngineCodemode, Revision: 1, Sha256: "h", Source: tc.source}}
			tool := toolcodemode.New(tc.engine)
			raw, _ := json.Marshal(map[string]any{
				"saved": "by_state",
				"args":  map[string]any{"state": "failed"},
				"input": map[string]any{"checks": []map[string]any{{"state": "ok"}}},
			})
			prepared, err := tool.Prepare(raw, core.PrepareEnv{Scripts: resolver})
			if err != nil {
				t.Fatalf("preparing: %v", err)
			}
			use, ok := prepared.(core.ScriptUser)
			if !ok || use.ScriptUse() == nil || use.ScriptUse().Name != "by_state" {
				t.Fatalf("the prepared call carries no script reference")
			}
			res, err := tool.Call(t.Context(), prepared, env(noopNested{}, core.ToolSettings{}))
			if err != nil {
				t.Fatalf("calling: %v", err)
			}
			if res.IsError || !strings.Contains(res.Text, "returned: "+tc.want) {
				t.Errorf("result = %q, want returned %s", res.Text, tc.want)
			}
		})
	}
}

func TestCodemodeRefusesBothOrNeitherSource(t *testing.T) {
	tool := toolcodemode.New(quickjs.New())
	for _, raw := range []string{
		`{"script":"return 1","saved":"x"}`,
		`{}`,
		`{"saved":"missing"}`,
		`{"script":"return 1","args":{"a":1},"input":{"b":2}}`,
	} {
		_, err := tool.Prepare([]byte(raw), core.PrepareEnv{Scripts: scriptResolver{}})
		if raw == `{"script":"return 1","args":{"a":1},"input":{"b":2}}` {
			if err != nil {
				t.Errorf("inline args/input refused: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("Prepare(%s) succeeded, want a refusal", raw)
		}
	}
}

func TestSavedCodemodeSummaryNamesTheScript(t *testing.T) {
	resolver := scriptResolver{"check": {Name: "check", Engine: core.ScriptEngineCodemode, Revision: 1, Sha256: "h", Source: "return 1"}}
	tool := toolcodemode.New(quickjs.New())
	prepared, err := tool.Prepare([]byte(`{"saved":"check"}`), core.PrepareEnv{Scripts: resolver})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if got := prepared.Summary(); !strings.Contains(got, "check") {
		t.Errorf("saved summary = %q, want it to name the saved script", got)
	}
	inline, err := tool.Prepare([]byte(`{"script":"return 1"}`), core.PrepareEnv{Scripts: resolver})
	if err != nil {
		t.Fatalf("preparing inline: %v", err)
	}
	if inline.Summary() == prepared.Summary() {
		t.Errorf("inline and saved summaries are identical: %q", inline.Summary())
	}
}
