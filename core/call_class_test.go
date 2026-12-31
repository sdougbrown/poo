package core

import (
	"context"
	"encoding/json"
	"testing"
)

type actionTool struct {
	class ToolKind
	calls int
}

func (t *actionTool) Spec() ToolSpec { return ToolSpec{Name: "read", Class: t.class} }
func (t *actionTool) Prepare(raw json.RawMessage, _ PrepareEnv) (Prepared, error) {
	var p actionInput
	err := json.Unmarshal(raw, &p)
	return p, err
}
func (t *actionTool) Call(context.Context, Prepared, ToolEnv) (ToolResult, error) {
	t.calls++
	return ToolResult{Text: "ran"}, nil
}

type actionInput struct {
	Action string `json:"action"`
}

func (p actionInput) Summary() string    { return p.Action }
func (p actionInput) CallAction() string { return p.Action }
func (p actionInput) CallClass() ToolKind {
	switch p.Action {
	case "list":
		return ClassReadOnly
	case "remove":
		return ClassSideEffecting
	default:
		return ToolKind(p.Action)
	}
}

func TestProbeRejectsUnknownWorkspace(t *testing.T) {
	s, _ := askTestSession(nil)
	t.Cleanup(s.events.stop)
	tool := &actionTool{class: ClassReadOnly}
	s.opts.Tools = map[string]Tool{"read": tool}
	s.opts.Workspaces = &WorkspaceOptions{Enabled: true}
	probe := &readOnlyToolCaller{session: s, parentCtx: t.Context()}
	if _, err := probe.CallReadOnly(t.Context(), "read", json.RawMessage(`{"workspace":"missing","path":"file"}`)); err == nil || tool.calls != 0 {
		t.Fatalf("probe did not reject missing workspace: %v", err)
	}
}

func TestPreparedClassControlsBatchAndProbe(t *testing.T) {
	tool := &actionTool{class: ClassReadOnly}
	s, _ := askTestSession(nil)
	t.Cleanup(s.events.stop)
	s.opts.Tools = map[string]Tool{"read": tool}
	probe := &readOnlyToolCaller{session: s, parentCtx: t.Context()}
	for _, tc := range []struct {
		action          string
		static          ToolKind
		parallel, probe bool
	}{
		{"list", ClassSideEffecting, true, false},
		{"list", ClassReadOnly, true, true},
		{"remove", ClassReadOnly, false, false},
		{"unexpected", ClassReadOnly, false, false},
		{"", ClassSideEffecting, false, false},
		{"", ClassReadOnly, true, true},
	} {
		tool.class = tc.static
		args, _ := json.Marshal(actionInput{tc.action})
		plan := s.planOneCall(t.Context(), "r1", 0, ToolCall{Name: "read", Arguments: args}, false, false, nil)
		if got := s.batchIsParallel([]callPlan{plan, plan}); got != tc.parallel {
			t.Errorf("%+v: parallel = %v", tc, got)
		}
		before := tool.calls
		_, err := probe.CallReadOnly(t.Context(), "read", args)
		if (err == nil) != tc.probe || (tool.calls != before) != tc.probe {
			t.Errorf("%+v: probe calls = %d, err = %v", tc, tool.calls-before, err)
		}
	}
}

type classSink struct {
	calls   []*ToolCallRecord
	results []*ToolResultRecord
}

func (s *classSink) Append(_ context.Context, rec Record) error {
	switch r := rec.(type) {
	case *ToolCallRecord:
		s.calls = append(s.calls, r)
	case *ToolResultRecord:
		s.results = append(s.results, r)
	}
	return nil
}
func (*classSink) Flush(context.Context) error { return nil }

func TestSyntheticReplayDoesNotReplaceOriginalCall(t *testing.T) {
	for _, path := range []string{"interrupt", "finalize"} {
		t.Run(path, func(t *testing.T) {
			sink := &classSink{}
			s, run := askTestSession(sink)
			s.results = map[string]ToolResult{}
			t.Cleanup(s.events.stop)
			s.opts.Tools = map[string]Tool{"read": &actionTool{class: ClassSideEffecting}}
			s.opts.ToolMigrations = []ToolMigration{{From: "old", To: "read"}}
			if err := s.indexToolMigrations(); err != nil {
				t.Fatal(err)
			}
			plans := s.replayPlans(t.Context(), "run", []PlannedCall{{Handle: "r1", CallID: "c1", Tool: "old", Arguments: json.RawMessage(`{"action":"list"}`)}}, nil)
			s.claimBatch(&run.callOwner, 1, plans)
			if path == "interrupt" {
				s.skipPlans(&run.callOwner, 1, plans, "skipped")
			} else {
				s.settleIssuedCalls(run, []*issuedCall{run.pendingCalls["r1"]})
			}
			if len(sink.calls) != 0 || len(sink.results) != 1 || sink.results[0].Class != ClassReadOnly {
				t.Fatal("replay must append only the migrated result")
			}
		})
	}
}

func TestSyntheticRecordsKeepPreparedClass(t *testing.T) {
	for _, path := range []string{"interrupt", "finalize", "unprepared"} {
		t.Run(path, func(t *testing.T) {
			sink := &classSink{}
			s, run := askTestSession(sink)
			s.results = map[string]ToolResult{}
			t.Cleanup(s.events.stop)
			s.opts.Tools = map[string]Tool{"read": &actionTool{class: ClassSideEffecting}}
			call := ToolCall{Name: "read", CallID: "c1", Arguments: json.RawMessage(`{"action":"list"}`)}
			plan := s.planOneCall(t.Context(), "r1", 0, call, false, false, nil)
			want := ClassReadOnly
			if path == "unprepared" {
				want = ClassSideEffecting
				s.skipCalls(run, 1, []ToolCall{call}, "skipped")
			} else {
				s.claimBatch(&run.callOwner, 1, []callPlan{plan})
				if path == "interrupt" {
					s.skipPlans(&run.callOwner, 1, []callPlan{plan}, "skipped")
				} else {
					s.settleIssuedCalls(run, []*issuedCall{run.pendingCalls["r1"]})
				}
			}
			if len(sink.calls) != 1 || len(sink.results) != 1 || sink.calls[0].Class != want || sink.results[0].Class != want {
				t.Fatalf("want a %s call/result pair, got %+v / %+v", want, sink.calls, sink.results)
			}
		})
	}
}
