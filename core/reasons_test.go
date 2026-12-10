package core_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// The settle reasons are a closed enum, and each one has a way the run
// reaches it. The table below drives the run into each reason and checks
// what the settle record says.

// TestEverySettleReasonHasAWayToReachIt covers the enum: every reason
// the core can produce is produced by a run, and the settle record says
// which one it was.
func TestEverySettleReasonHasAWayToReachIt(t *testing.T) {
	cases := []struct {
		// name is the case's name.
		name string
		// want is the reason the run settles with.
		want core.Reason
		// source is the settle detail's source.
		source string
		// build sets up the session.
		build func(t *testing.T, opts *core.Options) *core.Session
		// act drives the run into the reason.
		act func(t *testing.T, s *core.Session)
	}{
		{
			name:   "end_turn",
			want:   core.ReasonEndTurn,
			source: "end_turn",
			build:  plainSession,
			act:    func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "output_truncated",
			want:   core.ReasonOutputTruncated,
			source: "output_truncated:default",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					text:   "half an ans",
					finish: core.FinishLength,
				}})
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "max_turns",
			want:   core.ReasonMaxTurns,
			source: "max_turns",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					calls: []core.ToolCall{{
						CallID:    "call_1",
						Name:      "echo",
						Arguments: []byte(`{"text":"hello"}`),
					}},
				}})
				opts.MaxTurns = 1
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "budget_exhausted",
			want:   core.ReasonBudgetExhausted,
			source: "max_run_tokens",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					usage: &core.UsageReport{InputTokens: 100, OutputTokens: 20},
					calls: []core.ToolCall{{
						CallID:    "call_1",
						Name:      "echo",
						Arguments: []byte(`{"text":"hello"}`),
					}},
				}})
				opts.MaxRunTokens = 50
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "stop_requested",
			want:   core.ReasonStopRequested,
			source: "stop_condition",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					calls: []core.ToolCall{{
						CallID:    "call_1",
						Name:      "echo",
						Arguments: []byte(`{"text":"hello"}`),
					}},
				}})
				opts.StopConditions = []core.StopCondition{core.HasToolCall("echo")}
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "hook_error",
			want:   core.ReasonHookError,
			source: "after_turn:failingAfterTurn",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.AfterTurn = []core.AfterTurnHook{&failingAfterTurn{}}
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "hook_continue_limit",
			want:   core.ReasonHookContinueLimit,
			source: "before_settle",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.BeforeSettle = []core.BeforeSettleHook{&continuingBeforeSettle{}}
				opts.MaxContinuations = 1
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "invalid_turns",
			want:   core.ReasonInvalidTurns,
			source: "empty_turns",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{finish: core.FinishToolCalls}})
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "refusal",
			want:   core.ReasonRefusal,
			source: "refusal",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{finish: core.FinishRefusal}})
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "tool_fatal",
			want:   core.ReasonToolFatal,
			source: "tool:echo",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					calls: []core.ToolCall{{
						CallID:    "call_1",
						Name:      "echo",
						Arguments: []byte(`{"text":"hello"}`),
					}},
				}})
				opts.Tools["echo"] = &fatalTool{}
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "context_exhausted",
			want:   core.ReasonContextExhausted,
			source: "no_output_room",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Model.ContextLimit = 300
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "provider_error",
			want:   core.ReasonProviderError,
			source: "provider:server",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					err: &core.ProviderError{Kind: core.ProviderKindServer, Message: "the endpoint is down"},
				}})
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "provider_limit",
			want:   core.ReasonProviderLimit,
			source: "provider:usage_limit",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					err: &core.ProviderError{Kind: core.ProviderKindUsageLimit, Message: "you are out of credits"},
				}})
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "cancelled",
			want:   core.ReasonCancelled,
			source: "cancel:test",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = newStallingTransport()
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {
				s.Cancel("cancel:test")
			},
		},
		{
			name:   "store_error",
			want:   core.ReasonStoreError,
			source: "store",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				// The sink refuses the run's settle record, so the
				// outcome cannot be stored: the reason changes to
				// store_error.
				opts.Sink = &failingSink{failRecord: "run.settled"}
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
		{
			name:   "finished",
			want:   core.ReasonFinished,
			source: "finish",
			build: func(t *testing.T, opts *core.Options) *core.Session {
				opts.Transport = scripted([]fakeResponse{{
					calls: []core.ToolCall{{
						CallID:    "call_1",
						Name:      "finish",
						Arguments: []byte(`{"result":{"answer":"42"}}`),
					}},
				}})
				opts.Tools["finish"] = newFinishTool(t, `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
				opts.ToolOrder = []string{"echo", "finish"}
				return newTestSession(t, *opts)
			},
			act: func(t *testing.T, s *core.Session) {},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := scripted([]fakeResponse{{text: "the answer"}})
			sink := &recordingSink{}
			tool := &echoTool{result: "echoed"}
			opts := testOptions(t, tr, tool, sink)
			s := c.build(t, &opts)

			if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
				t.Fatalf("starting the run: %v", err)
			}
			c.act(t, s)
			res, err := s.Wait(context.Background())
			if err != nil {
				t.Fatalf("waiting for the run: %v", err)
			}
			if res.Reason != c.want {
				t.Fatalf("the run settled %q, want %q", res.Reason, c.want)
			}
			if res.Detail.Source != c.source {
				t.Errorf("the settle source is %q, want %q", res.Detail.Source, c.source)
			}
			// The settle record says the same thing, unless the
			// store refused it.
			if settle := sink.Settled(); settle != nil {
				if settle.Reason != c.want && c.want != core.ReasonStoreError {
					t.Errorf("the settle record says %q, want %q", settle.Reason, c.want)
				}
			} else if c.want != core.ReasonStoreError {
				t.Fatal("the log holds no settle record")
			}
			// The exit code follows the table.
			if got := core.ExitCode(res.Reason); got < 0 {
				t.Errorf("the exit code is %d, want a plan code", got)
			}
		})
	}
}

// plainSession builds a session that answers with one text response.
func plainSession(t *testing.T, opts *core.Options) *core.Session {
	t.Helper()
	opts.Transport = scripted([]fakeResponse{{text: "the answer"}})
	return newTestSession(t, *opts)
}

// fatalTool is a tool that fails with a fatal error.
type fatalTool struct {
	echoTool
}

// Call fails fatally.
func (t *fatalTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{}, core.Fatalf("the working directory is gone")
}

// TestTheInputEventsAreEmitted covers the event list: the input
// records have their events.
func TestTheInputEventsAreEmitted(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: []byte(`{"text":"hello"}`),
			}},
		},
		{text: "the answer"},
	})
	tool := &echoTool{result: "echoed"}
	hold := newNoteHold(tool)

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	hold.wait(t)
	if _, err := s.Send("and this", core.Steer); err != nil {
		t.Fatalf("sending the steer: %v", err)
	}
	hold.finish()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	queued := 0
	delivered := 0
	for _, ev := range s.Events() {
		switch ev.Name {
		case core.EventInputQueued:
			queued++
		case core.EventInputDelivered:
			delivered++
		}
	}
	if queued != 1 {
		t.Errorf("the run emitted %d input.queued events, want 1", queued)
	}
	if delivered != 1 {
		t.Errorf("the run emitted %d input.delivered events, want 1", delivered)
	}
}

// TestTheRunAndTurnEventsAreEmitted covers the event list for
// the run and the turn.
func TestTheRunAndTurnEventsAreEmitted(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: []byte(`{"text":"hello"}`),
			}},
		},
		{text: "the answer"},
	})
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	runSession(t, s, "do the thing")

	want := map[core.EventName]int{
		core.EventRunStarted:  1,
		core.EventRunSettling: 1,
		core.EventRunSettled:  1,
		core.EventTurnStarted: 2,
		core.EventTurnEnded:   2,
		core.EventToolCall:    1,
		core.EventToolResult:  1,
	}
	got := map[core.EventName]int{}
	for _, ev := range s.Events() {
		got[ev.Name]++
	}
	for name, n := range want {
		if got[name] != n {
			t.Errorf("the run emitted %d %s events, want %d", got[name], name, n)
		}
	}
}

// TestTheUsageEventIsEmitted covers the event list for the
// accounting.
func TestTheUsageEventIsEmitted(t *testing.T) {
	tr := scripted([]fakeResponse{{
		text:  "the answer",
		usage: &core.UsageReport{InputTokens: 10, OutputTokens: 5},
	}})
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	runSession(t, s, "do the thing")

	found := false
	for _, ev := range s.Events() {
		if ev.Name == core.EventUsage {
			found = true
		}
	}
	if !found {
		t.Error("the run emitted no usage event")
	}
}

// TestTheMessageDeltasReachTheClient covers the streaming event:
// every text and thinking delta is emitted with the message id assigned
// at the first delta, so a client can name a reply that is still
// streaming.
func TestTheMessageDeltasReachTheClient(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "visible", thinking: "reasoning"}})
	s := newTestSession(t, core.Options{
		Transport: tr,
		Model:     core.ModelInfo{ContextLimit: 32768},
	})
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	kinds := map[string]bool{}
	id := ""
	ids := map[string]bool{}
	for _, ev := range s.Events() {
		if ev.Name != core.EventMessageDelta {
			continue
		}
		kind, _ := ev.Payload["kind"].(string)
		kinds[kind] = true
		if got, _ := ev.Payload["message_id"].(string); got != "" {
			ids[got] = true
		}
	}
	if !kinds["text"] || !kinds["thinking"] {
		t.Errorf("the message.delta kinds are %v, want text and thinking", kinds)
	}
	if len(ids) != 1 {
		t.Errorf("the deltas carry %d message ids, want one", len(ids))
	}
	for got := range ids {
		id = got
	}
	if id != "m1" {
		t.Errorf("the delta's message id is %q, want m1", id)
	}
}
