package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

func TestRepetitionRecovery(t *testing.T) {
	const passage = "Check the source, then compare it with the evidence listed above. "
	const instruction = "Use the evidence already gathered and give a verdict."
	delta := func(kind, text string) core.StreamItem {
		return core.StreamItem{Kind: "delta", Delta: &core.Delta{Kind: kind, Text: text}}
	}
	loop := strings.Repeat(passage, 400)
	var repeating, varied []core.StreamItem
	for i := 0; i < len(loop); i += 23 {
		repeating = append(repeating, delta("thinking", loop[i:min(i+23, len(loop))]))
	}
	for i := range 400 {
		varied = append(varied, delta("thinking", fmt.Sprintf("Evidence item %d: %s", i, passage)))
	}
	answer := []core.StreamItem{delta("text", "verdict")}
	call := []core.StreamItem{{Kind: "tool_call", ToolCall: &core.ToolCallDelta{
		ID: "gather", Name: "echo", Arguments: []byte(`{"text":"evidence"}`), Complete: true,
	}}}
	for _, tc := range []struct {
		name            string
		streams         [][]core.StreamItem
		hook            bool
		instruction     string
		want            core.Reason
		requests, hooks int
	}{
		{"recover", [][]core.StreamItem{call, repeating, call, answer}, true, instruction, core.ReasonEndTurn, 4, 1},
		{"repeat again", [][]core.StreamItem{repeating, repeating}, true, instruction, core.ReasonInvalidTurns, 2, 1},
		{"decline", [][]core.StreamItem{repeating}, true, "", core.ReasonInvalidTurns, 1, 1},
		{"disabled", [][]core.StreamItem{append(append([]core.StreamItem{}, repeating...), answer...)}, false, "", core.ReasonEndTurn, 1, 0},
		{"varied", [][]core.StreamItem{append(varied, answer...)}, true, instruction, core.ReasonEndTurn, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &itemScriptTransport{scripts: tc.streams}
			opts := testOptions(t, tr, &echoTool{result: "gathered evidence"}, &recordingSink{})
			var detected []core.Repetition
			if tc.hook {
				opts.RecoverRepetition = func(_ context.Context, event core.Repetition) string {
					detected = append(detected, event)
					return tc.instruction
				}
			}
			res := runSession(t, newTestSession(t, opts), "verify the finding")
			if res.Reason != tc.want || tr.Requests() != tc.requests || len(detected) != tc.hooks {
				t.Fatalf("settled %s, %d requests, %d hook calls; want %s, %d, %d", res.Reason, tr.Requests(), len(detected), tc.want, tc.requests, tc.hooks)
			}
			if tc.want == core.ReasonInvalidTurns && res.Detail.Source != "repetitive_output" {
				t.Errorf("settle source: %q", res.Detail.Source)
			}
			if tc.instruction != "" && len(detected) > 0 {
				retry := detected[0].Turn
				if retry <= 0 || retry >= len(tr.requests) || detected[0].RunID == "" {
					t.Fatalf("bad hook event: %+v", detected[0])
				}
				found := false
				evidence := false
				for _, msg := range tr.requests[retry].Messages {
					if msg.Role == core.RoleSystem && msg.Text() == instruction {
						found = true
					}
					for _, block := range msg.Content {
						if block.Kind == core.ContentToolResult && !block.IsError && strings.Contains(block.Text, "gathered evidence") {
							evidence = true
						}
						if block.Kind == core.ContentThinking {
							t.Error("retry replayed the looping reasoning")
						}
					}
				}
				if !found {
					t.Error("retry lacked the system instruction")
				}
				if tc.name == "recover" {
					if !evidence {
						t.Fatalf("retry lost the prior tool result: %+v", tr.requests[retry].Messages)
					}
					if strings.Contains(tr.RequestText(retry+1), instruction) {
						t.Error("instruction leaked into the turn after recovery")
					}
				}
			}
		})
	}
}

func TestInterruptDoesNotReplayRepetitiveReasoning(t *testing.T) {
	tr := &repetitionInterruptTransport{
		itemScriptTransport: &itemScriptTransport{scripts: [][]core.StreamItem{
			{{Kind: "delta", Delta: &core.Delta{Kind: "thinking", Text: strings.Repeat("repeat this passage. ", 200)}}},
			{{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "done"}}},
		}},
		ready: make(chan struct{}),
	}
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.RecoverRepetition = func(context.Context, core.Repetition) string { return "retry" }
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	<-tr.ready
	if _, err := s.Send("change direction", core.Interrupt); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(context.Background())
	if err != nil || res.Reason != core.ReasonEndTurn || tr.Requests() != 2 {
		t.Fatalf("settled %v, err %v, requests %d", res.Reason, err, tr.Requests())
	}
	for _, msg := range tr.requests[1].Messages {
		for _, block := range msg.Content {
			if block.Kind == core.ContentThinking {
				t.Fatal("interrupt replayed repetitive reasoning")
			}
		}
	}
}

type repetitionInterruptTransport struct {
	*itemScriptTransport
	ready chan struct{}
}

func (tr *repetitionInterruptTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	r, rendered, err := tr.itemScriptTransport.Stream(ctx, req)
	if err == nil && tr.Requests() == 1 {
		r = &lateRepetitionReader{StreamReader: r, ctx: ctx, ready: tr.ready}
	}
	return r, rendered, err
}

type lateRepetitionReader struct {
	core.StreamReader
	ctx   context.Context
	ready chan struct{}
}

func (r *lateRepetitionReader) Next() (core.StreamItem, error) {
	close(r.ready)
	<-r.ctx.Done()
	return r.StreamReader.Next()
}

func TestRepetitionRecoveryHookDeadline(t *testing.T) {
	tr := &itemScriptTransport{scripts: [][]core.StreamItem{{{Kind: "delta", Delta: &core.Delta{Kind: "thinking", Text: strings.Repeat("repeat this passage. ", 200)}}}}}
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.HookTimeout = 20 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	opts.RecoverRepetition = func(context.Context, core.Repetition) string {
		<-release
		return "too late"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := newTestSession(t, opts)
	if _, err := s.Prompt(ctx, "start"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(ctx)
	if err != nil || res.Reason != core.ReasonHookError || res.Detail.Source != "recover_repetition" || tr.Requests() != 1 {
		t.Fatalf("settled %+v, err %v, requests %d", res, err, tr.Requests())
	}
	records := turnHookRecords(sink)
	if len(records) != 2 || records[0].Phase != "recover_repetition" || records[1].Phase != "recover_repetition" || records[0].Status != "started" || records[1].Status != "ended" {
		t.Fatalf("unexpected recovery hook records: %+v", records)
	}
}
