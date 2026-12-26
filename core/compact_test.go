package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

type manualTestCompactor struct {
	mu      sync.Mutex
	compact func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error)
	lastEnv core.CompactionEnv
	calls   int
}

func (c *manualTestCompactor) ShouldCompact(core.View, core.ContextBudget) bool { return false }

func (c *manualTestCompactor) Compact(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
	c.mu.Lock()
	c.calls++
	c.lastEnv = env
	fn := c.compact
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, env)
	}
	return core.Compaction{
		Strategy: "test-manual",
		Replace: &core.RangeReplacement{
			Cut:      core.TurnRange{First: 1, Last: 1},
			Messages: []core.Message{core.NewTextMessage(core.RoleUser, "[Context compacted: turns 1-1 reconstructed below]\n\nkept")},
		},
	}, nil
}

type blockingTransport struct {
	*pootest.Transport
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, core.Rendered{}, ctx.Err()
	}
	return b.Transport.Stream(ctx, req)
}

func runSimpleTurn(t *testing.T, s *core.Session, prompt string) {
	t.Helper()
	if _, err := s.Prompt(context.Background(), prompt); err != nil {
		t.Fatalf("Prompt(%q): %v", prompt, err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait(%q): %v", prompt, err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
}

func TestSessionCompactIdleSuccessEventsLiveStateAndRestore(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Text: "first reply with lots of detail " + strings.Repeat("alpha ", 60)},
		pootest.Turn{Text: "second reply"},
	)
	tr.SetForkTurns(pootest.Turn{Text: "forked pointer"})
	sink := &pootest.Sink{}
	var forkCalled bool
	compactor := &manualTestCompactor{
		compact: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
			if !env.Manual {
				t.Error("expected Manual=true on idle Compact")
			}
			if env.Instructions != "keep errors" {
				t.Errorf("Instructions = %q, want %q", env.Instructions, "keep errors")
			}
			if env.Fork == nil {
				t.Fatal("expected non-nil Fork on idle Compact")
			}
			reply, err := env.Fork(ctx, []core.Message{core.NewTextMessage(core.RoleUser, "hint")}, 256, core.ForkOptions{})
			if err != nil {
				t.Fatalf("idle Fork failed: %v", err)
			}
			if reply.Message.Text() != "forked pointer" {
				t.Errorf("fork reply = %q, want forked pointer", reply.Message.Text())
			}
			forkCalled = true
			return core.Compaction{
				Strategy: "test-manual",
				Replace: &core.RangeReplacement{
					Cut:      core.TurnRange{First: 1, Last: 1},
					Messages: []core.Message{core.NewTextMessage(core.RoleUser, "[Context compacted: turns 1-1 reconstructed below]\n\nkept errors")},
				},
			}, nil
		},
	}

	model := core.ModelInfo{Name: "test", ModelID: "test", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 8192}
	if err := sink.Append(context.Background(), &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    "s-compact",
			Mode:         "logged",
			Roles:        core.ModelRoles{Chat: &model},
			Model:        core.SessionModel{ModelID: model.ModelID},
			ContextLimit: model.ContextLimit,
		},
	}); err != nil {
		t.Fatal(err)
	}
	s, err := core.New(core.Options{
		Transport: tr,
		Sink:      sink,
		SessionID: "s-compact",
		Model:     model,
		Compactor: compactor,
	})
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	runSimpleTurn(t, s, "turn one")
	runSimpleTurn(t, s, "turn two")

	rec, err := s.Compact(context.Background(), core.CompactOptions{Instructions: "keep errors"})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !forkCalled {
		t.Fatal("expected idle compaction to exercise Fork")
	}
	if rec == nil || rec.RunID != "" || rec.Strategy != "test-manual" || rec.Form != "replace" {
		t.Fatalf("unexpected CompactionRecord: %+v", rec)
	}
	if rec.Cut == nil || rec.Cut.First != 1 || rec.Cut.Last != 1 {
		t.Fatalf("unexpected cut: %+v", rec.Cut)
	}
	if rec.TokensAfter >= rec.TokensBefore {
		t.Errorf("expected TokensAfter (%d) < TokensBefore (%d)", rec.TokensAfter, rec.TokensBefore)
	}

	live := s.LiveState()
	if live.Compaction == nil || live.Compaction.Strategy != "test-manual" || live.Compaction.TokensAfter != rec.TokensAfter {
		t.Fatalf("LiveState.Compaction = %+v, want test-manual/%d", live.Compaction, rec.TokensAfter)
	}
	if live.Context.InputTokens == nil || *live.Context.InputTokens != rec.TokensAfter || !live.Context.Estimated {
		t.Fatalf("LiveState.Context = %+v, want estimated %d", live.Context, rec.TokensAfter)
	}

	var started, ended int
	for _, evt := range s.Events() {
		switch evt.Name {
		case core.EventCompactionStarted:
			started++
			if evt.Payload["run_id"] != "" {
				t.Errorf("compaction.started run_id = %v, want empty", evt.Payload["run_id"])
			}
		case core.EventCompactionEnded:
			ended++
			if evt.Payload["run_id"] != "" || evt.Payload["strategy"] != "test-manual" {
				t.Errorf("compaction.ended payload = %+v, want run_id='' strategy=test-manual", evt.Payload)
			}
		}
	}
	if started != 1 || ended != 1 {
		t.Fatalf("compaction events started=%d ended=%d, want 1/1", started, ended)
	}

	restored, info, err := core.Restore(core.Options{
		Transport: pootest.NewTransport(),
		Sink:      &pootest.Sink{},
		Model:     model,
	}, sink.Records())
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	if info.Compactions != 1 {
		t.Errorf("restored Compactions = %d, want 1", info.Compactions)
	}
	rlive := restored.LiveState()
	if rlive.Compaction == nil || rlive.Compaction.Strategy != "test-manual" || rlive.Compaction.TokensAfter != rec.TokensAfter {
		t.Errorf("restored LiveState.Compaction = %+v, want test-manual/%d", rlive.Compaction, rec.TokensAfter)
	}
}

func TestSessionCompactRefusalsAndConcurrency(t *testing.T) {
	model := core.ModelInfo{Name: "test", ModelID: "test", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 8192}

	t.Run("no compactor configured", func(t *testing.T) {
		s, err := core.New(core.Options{
			Transport: pootest.NewTransport(),
			Sink:      &pootest.Sink{},
			SessionID: "s-none",
			Model:     model,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.Compact(context.Background(), core.CompactOptions{}); !errors.Is(err, core.ErrCompactionUnavailable) {
			t.Fatalf("Compact err = %v, want ErrCompactionUnavailable", err)
		}
	})

	t.Run("strategy none and override", func(t *testing.T) {
		override := &manualTestCompactor{}
		s, err := core.New(core.Options{
			Transport: pootest.NewTransport(pootest.Turn{Text: "one"}, pootest.Turn{Text: "two"}),
			Sink:      &pootest.Sink{},
			SessionID: "s-override",
			Model:     model,
			CompactorFor: func(strategy string) (core.Compactor, error) {
				if strategy == "custom" {
					return override, nil
				}
				return nil, &core.ErrInvalidInput{Message: "unknown strategy"}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		runSimpleTurn(t, s, "one")
		if _, err := s.Compact(context.Background(), core.CompactOptions{Strategy: "none"}); !errors.Is(err, core.ErrCompactionUnavailable) {
			t.Fatalf("strategy=none err = %v, want ErrCompactionUnavailable", err)
		}
		var invalid *core.ErrInvalidInput
		if _, err := s.Compact(context.Background(), core.CompactOptions{Strategy: "bogus"}); !errors.As(err, &invalid) {
			t.Fatalf("strategy=bogus err = %v, want ErrInvalidInput", err)
		}
		if _, err := s.Compact(context.Background(), core.CompactOptions{Strategy: "custom"}); err != nil {
			t.Fatalf("strategy=custom err = %v", err)
		}
		if override.calls != 1 {
			t.Errorf("override calls = %d, want 1", override.calls)
		}
	})

	t.Run("busy while run is active", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		tr := &blockingTransport{
			Transport: pootest.NewTransport(pootest.Turn{Text: "slow"}),
			entered:   entered,
			release:   release,
		}
		s, err := core.New(core.Options{
			Transport: tr,
			Sink:      &pootest.Sink{},
			SessionID: "s-busy",
			Model:     model,
			Compactor: &manualTestCompactor{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			close(release)
			_ = s.Close()
		})
		if _, err := s.Prompt(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		<-entered
		if _, err := s.Compact(context.Background(), core.CompactOptions{}); !errors.Is(err, core.ErrBusy) {
			t.Fatalf("Compact during run err = %v, want ErrBusy", err)
		}
	})

	t.Run("blocks concurrent prompt and compact", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		compactor := &manualTestCompactor{
			compact: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
				close(entered)
				<-release
				return core.Compaction{
					Strategy: "test-manual",
					Replace: &core.RangeReplacement{
						Cut:      core.TurnRange{First: 1, Last: 1},
						Messages: []core.Message{core.NewTextMessage(core.RoleUser, "[Context compacted: turns 1-1 reconstructed below]\n\nok")},
					},
				}, nil
			},
		}
		s, err := core.New(core.Options{
			Transport: pootest.NewTransport(pootest.Turn{Text: "one"}),
			Sink:      &pootest.Sink{},
			SessionID: "s-concurrent",
			Model:     model,
			Compactor: compactor,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		runSimpleTurn(t, s, "one")

		done := make(chan error, 1)
		go func() {
			_, err := s.Compact(context.Background(), core.CompactOptions{})
			done <- err
		}()
		<-entered
		if _, err := s.Prompt(context.Background(), "concurrent"); !errors.Is(err, core.ErrBusy) {
			t.Errorf("Prompt during Compact err = %v, want ErrBusy", err)
		}
		if _, err := s.Compact(context.Background(), core.CompactOptions{}); !errors.Is(err, core.ErrBusy) {
			t.Errorf("second Compact during Compact err = %v, want ErrBusy", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first Compact err = %v", err)
		}
	})

	t.Run("closed session and close during compact", func(t *testing.T) {
		entered := make(chan struct{})
		compactor := &manualTestCompactor{
			compact: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
				close(entered)
				<-ctx.Done()
				return core.Compaction{}, ctx.Err()
			},
		}
		s, err := core.New(core.Options{
			Transport: pootest.NewTransport(pootest.Turn{Text: "one"}),
			Sink:      &pootest.Sink{},
			SessionID: "s-close",
			Model:     model,
			Compactor: compactor,
		})
		if err != nil {
			t.Fatal(err)
		}
		runSimpleTurn(t, s, "one")

		done := make(chan error, 1)
		go func() {
			_, err := s.Compact(context.Background(), core.CompactOptions{})
			done <- err
		}()
		<-entered
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := <-done; !errors.Is(err, core.ErrSessionClosed) {
			t.Errorf("Compact interrupted by Close err = %v, want ErrSessionClosed", err)
		}
		if _, err := s.Compact(context.Background(), core.CompactOptions{}); !errors.Is(err, core.ErrSessionClosed) {
			t.Errorf("Compact after Close err = %v, want ErrSessionClosed", err)
		}
	})

	t.Run("caller context cancellation emits ended event", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		compactor := &manualTestCompactor{
			compact: func(actCtx context.Context, env core.CompactionEnv) (core.Compaction, error) {
				cancel()
				<-actCtx.Done()
				return core.Compaction{}, actCtx.Err()
			},
		}
		s, err := core.New(core.Options{
			Transport: pootest.NewTransport(),
			Sink:      &pootest.Sink{},
			SessionID: "s-cancel",
			Model:     model,
			Compactor: compactor,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.Compact(ctx, core.CompactOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Compact err = %v, want context.Canceled", err)
		}
		var endedErr string
		for _, evt := range s.Events() {
			if evt.Name == core.EventCompactionEnded {
				endedErr, _ = evt.Payload["error"].(string)
			}
		}
		if endedErr == "" {
			t.Error("expected compaction.ended event with error")
		}
	})

	t.Run("sink error maps to ErrSessionBroken", func(t *testing.T) {
		sink := pootest.NewSink()
		sink.SetError(errors.New("disk full"))
		sink.FailAt(1)
		s, err := core.New(core.Options{
			Transport: pootest.NewTransport(),
			Sink:      sink,
			SessionID: "s-broken",
			Model:     model,
			Compactor: &manualTestCompactor{
				compact: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
					return core.Compaction{
						Strategy: "handoff",
						End:      &core.EndRun{Handoff: "note"},
					}, nil
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.Compact(context.Background(), core.CompactOptions{}); !errors.Is(err, core.ErrSessionBroken) {
			t.Fatalf("Compact on failing sink err = %v, want ErrSessionBroken", err)
		}
	})
}

func TestSessionCompactNothingToCompact(t *testing.T) {
	sink := &pootest.Sink{}
	compactor := &manualTestCompactor{
		compact: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
			return core.Compaction{}, core.ErrNothingToCompact
		},
	}
	model := core.ModelInfo{Name: "test", ModelID: "test", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 8192}
	s, err := core.New(core.Options{
		Transport: pootest.NewTransport(),
		Sink:      sink,
		SessionID: "s-empty",
		Model:     model,
		Compactor: compactor,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	rec, err := s.Compact(context.Background(), core.CompactOptions{})
	if rec != nil || !errors.Is(err, core.ErrNothingToCompact) {
		t.Fatalf("Compact = (%v, %v), want (nil, ErrNothingToCompact)", rec, err)
	}
	for _, r := range sink.Records() {
		if _, ok := r.(*core.CompactionRecord); ok {
			t.Fatalf("unexpected CompactionRecord persisted: %+v", r)
		}
	}
	var started, ended int
	for _, evt := range s.Events() {
		if evt.Name == core.EventCompactionStarted {
			started++
		}
		if evt.Name == core.EventCompactionEnded {
			ended++
		}
	}
	if started != 1 || ended != 1 {
		t.Errorf("compaction events started=%d ended=%d, want 1/1", started, ended)
	}
}

func TestSessionCompactTokensAfterStripsForeignBlocks(t *testing.T) {
	keptMsg := core.NewTextMessage(core.RoleUser, "kept")
	withForeign := core.Message{
		Role: core.RoleUser,
		Content: []core.ContentBlock{
			{Kind: core.ContentText, Text: "kept"},
			{
				Kind: core.ContentProvider,
				Provider: &core.ProviderBlock{
					API:  core.API("anthropic"),
					Type: "reasoning",
					Data: json.RawMessage(`"` + strings.Repeat("x", 1000) + `"`),
				},
			},
		},
	}
	model := core.ModelInfo{
		Name:         "test",
		ModelID:      "test",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		Inputs:       []core.Modality{core.ModalityText},
		ContextLimit: 8192,
	}
	s, err := core.New(core.Options{
		Transport: pootest.NewTransport(pootest.Turn{Text: "hello"}),
		Sink:      pootest.NewSink(),
		SessionID: "s-foreign",
		Model:     model,
		Compactor: &manualTestCompactor{
			compact: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
				return core.Compaction{
					Strategy: "test-manual",
					Replace: &core.RangeReplacement{
						Cut:      core.TurnRange{First: 1, Last: 1},
						Messages: []core.Message{withForeign},
					},
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	runSimpleTurn(t, s, "hi")

	rec, err := s.Compact(context.Background(), core.CompactOptions{})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	want := int(float64(core.EstimateHistoryChars([]core.Message{
		core.NewTextMessage(core.RoleUser, "hi"),
		keptMsg,
	})) / core.CharsPerToken)
	if rec.TokensAfter != want {
		t.Fatalf("TokensAfter = %d, want %d (foreign block must be stripped)", rec.TokensAfter, want)
	}
	if got := s.LiveState().Context.InputTokens; got == nil || *got != want {
		t.Fatalf("LiveState.Context.InputTokens = %v, want %d", got, want)
	}
}
