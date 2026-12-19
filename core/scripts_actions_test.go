package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestScriptsActionPermissions(t *testing.T) {
	const read, write = core.ClassReadOnly, core.ClassSideEffecting
	calls := []struct {
		action, args string
		class        core.ToolKind
	}{
		{"save", `{"action":"save","name":"x","command":"echo hi"}`, write},
		{"list", `{"action":"list"}`, read},
		{"inspect", `{"action":"inspect","name":"x"}`, read},
		{"remove", `{"action":"remove","name":"x"}`, write},
	}
	for _, call := range calls {
		t.Run(call.action, func(t *testing.T) {
			p, err := (&core.ScriptsTool{}).Prepare(json.RawMessage(call.args), core.PrepareEnv{})
			if err != nil {
				t.Fatal(err)
			}
			if got := p.(core.CallClassifier).CallClass(); got != call.class {
				t.Errorf("class = %q, want %q", got, call.class)
			}
			if got := p.(core.CallActioner).CallAction(); got != call.action {
				t.Errorf("action = %q, want %q", got, call.action)
			}
		})
	}

	const ok, denied = core.OutcomeOK, core.OutcomeDenied
	for _, tc := range []struct {
		name  string
		rules []perm.Rule
		want  []core.Outcome
	}{
		{"unmatched", nil, []core.Outcome{denied, ok, ok, denied}},
		{"class", []perm.Rule{
			{Class: read, Action: perm.ActionDeny},
			{Class: write, Action: perm.ActionAllow},
		}, []core.Outcome{ok, denied, denied, ok}},
		{"actions", []perm.Rule{
			{Tool: "scripts", ToolAction: "save", Action: perm.ActionAllow},
			{Tool: "scripts", ToolAction: "list", Action: perm.ActionAllow},
			{Tool: "scripts", ToolAction: "inspect", Action: perm.ActionAllow},
			{Tool: "scripts", ToolAction: "remove", Action: perm.ActionAllow},
			{Tool: "scripts", Action: perm.ActionDeny},
		}, []core.Outcome{ok, ok, ok, ok}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := perm.New(perm.Options{Rules: tc.rules, Unmatched: perm.ActionDeny})
			if err != nil {
				t.Fatal(err)
			}
			var batch []core.ToolCall
			for _, c := range calls {
				batch = append(batch, core.ToolCall{CallID: c.action, Name: core.ScriptsToolName, Arguments: json.RawMessage(c.args)})
			}
			sink := &recordingSink{}
			tr := scripted([]fakeResponse{{calls: batch}, {text: "done"}})
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Tools["bash"] = &bash.Tool{}
			opts.ToolOrder = append(opts.ToolOrder, "bash")
			opts.Policy = policy
			runSession(t, newTestSession(t, opts), "manage scripts")
			results := toolResults(sink, core.ScriptsToolName)
			if len(results) != len(calls) {
				t.Fatalf("got %d results, want %d", len(results), len(calls))
			}
			for i, r := range results {
				if r.CallID != calls[i].action || r.Outcome != tc.want[i] || r.Class != calls[i].class {
					t.Errorf("%s: got %s/%s (%s), want %s/%s", calls[i].action, r.Outcome, r.Class, r.Text, tc.want[i], calls[i].class)
				}
			}
		})
	}
}

func TestScriptsNameIsReserved(t *testing.T) {
	for _, tc := range []struct {
		name      string
		engine    bool
		migration *core.ToolMigration
	}{
		{"custom tool", true, nil},
		{"custom tool without engine", false, nil},
		{"migration source", false, &core.ToolMigration{From: "scripts", To: "echo"}},
		{"migration target", true, &core.ToolMigration{From: "old", To: "scripts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t, scripted(nil), &echoTool{}, &recordingSink{})
			if tc.engine {
				opts.Tools["bash"] = &bash.Tool{}
				opts.ToolOrder = append(opts.ToolOrder, "bash")
			}
			want := `the tool "scripts" is the core's own`
			if tc.migration != nil {
				opts.ToolMigrations = []core.ToolMigration{*tc.migration}
				want = `cannot register a migration for core tool "scripts"`
			} else {
				opts.Tools["scripts"] = &namedTool{name: "scripts"}
				opts.ToolOrder = append(opts.ToolOrder, "scripts")
			}
			s, err := core.New(opts)
			if err == nil {
				s.Close()
				t.Fatal("accepted a consumer claim on scripts")
			}
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}
		})
	}
}
