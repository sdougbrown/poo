package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

type classifiedJob struct{ class core.ToolKind }

func (t classifiedJob) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "job", Description: "mixed actions", Class: t.class, Background: core.BackgroundAllowed,
		Schema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"additionalProperties":false}`)}
}
func (classifiedJob) Prepare(raw json.RawMessage, _ core.PrepareEnv) (core.Prepared, error) {
	var p classifiedJobInput
	err := json.Unmarshal(raw, &p)
	return p, err
}
func (classifiedJob) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "done"}, nil
}

type classifiedJobInput struct {
	Text string `json:"text"`
}

func (p classifiedJobInput) Summary() string    { return p.Text }
func (p classifiedJobInput) CallAction() string { return p.Text }
func (p classifiedJobInput) CallClass() core.ToolKind {
	if p.Text == "list" {
		return core.ClassReadOnly
	}
	return core.ClassSideEffecting
}

func TestCallClassInLogAndCompletionHook(t *testing.T) {
	for _, tc := range []struct {
		name         string
		job          bool
		static, want core.ToolKind
		starts       int
	}{
		{"list", false, core.ClassSideEffecting, core.ClassReadOnly, 0},
		{"remove", false, core.ClassReadOnly, core.ClassSideEffecting, 1},
		{"list", true, core.ClassSideEffecting, core.ClassReadOnly, 0},
		{"remove", true, core.ClassReadOnly, core.ClassSideEffecting, 1},
		{"unknown", false, core.ClassReadOnly, "", 0},
	} {
		name := tc.name
		if tc.job {
			name += " job"
		}
		t.Run(name, func(t *testing.T) {
			call := jobCall(tc.name, tc.job)
			if tc.name == "unknown" {
				call.Name = tc.name
			}
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{call}}, {text: "done"}, {text: "done"}})
			sink := &recordingSink{}
			opts := jobOptions(t, tr, classifiedJob{tc.static}, sink)
			infos := make(chan core.ToolCallInfo, 2)
			opts.AfterTool = []core.AfterToolHook{afterToolFunc(func(_ core.HookContext, info core.ToolCallInfo, _ core.ToolResult) (core.ResultDecision, error) {
				infos <- info
				return core.Keep(), nil
			})}
			s := newTestSession(t, opts)
			runSession(t, s, "run")
			if tc.name != "unknown" {
				select {
				case info := <-infos:
					if (info.JobID != "") != tc.job || info.Spec.Class != tc.want || info.ToolAction != tc.name || !strings.Contains(string(info.Spec.Schema), `"background"`) {
						t.Errorf("completion: %+v", info)
					}
				default:
					t.Fatal("no completion hook")
				}
			}
			if sink.count("tool.started") != tc.starts || sink.count("tool.call") != 1 || sink.count("tool.result") != 1 {
				t.Fatalf("unexpected log: %s", sinkJSON(sink, "tool."))
			}
			for _, rec := range sink.allRecords() {
				switch r := rec.(type) {
				case *core.ToolCallRecord:
					if r.Class != tc.want {
						t.Errorf("call class = %q", r.Class)
					}
				case *core.ToolResultRecord:
					if r.Class != tc.want || (tc.name == "unknown" && r.Outcome != core.OutcomeError) {
						t.Errorf("result: %+v", r)
					}
				}
			}
		})
	}
}
