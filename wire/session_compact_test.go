package wire_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/compact/pointer"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

type wireTestCompactor struct {
	fn func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error)
}

func (c wireTestCompactor) ShouldCompact(core.View, core.ContextBudget) bool { return false }
func (c wireTestCompactor) Compact(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
	return c.fn(ctx, env)
}

func TestSessionCompactRPC(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Text: "first reply " + strings.Repeat("word ", 50)},
		pootest.Turn{Text: "second reply"},
	)
	factory := newTestFactory(t, func() core.ChatTransport { return tr })
	factory.compactor = wireTestCompactor{
		fn: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
			if !env.Manual || env.Instructions != "keep decisions" {
				t.Errorf("unexpected env: manual=%v instructions=%q", env.Manual, env.Instructions)
			}
			return core.Compaction{
				Strategy: "pointer",
				Replace: &core.RangeReplacement{
					Cut:      core.TurnRange{First: 1, Last: 1},
					Messages: []core.Message{core.NewTextMessage(core.RoleUser, "[Context compacted: turns 1-1 reconstructed below]\n\nsummary text")},
				},
			}, nil
		},
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{PermissionAnswers: true, LiveState: true})
	sessionID := createSession(t, h)

	runPromptAndWait(t, h, sessionID, "one")
	runPromptAndWait(t, h, sessionID, "two")

	raw, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{
		SessionID:    sessionID,
		Instructions: "keep decisions",
	})
	if rerr != nil {
		t.Fatalf("session/compact: %v", rerr)
	}
	var res protocol.CompactResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decoding compact result: %v", err)
	}
	if !res.Compacted || res.Strategy != "pointer" || res.Form != "replace" || res.ReplacedTurns != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.AfterTokens >= res.BeforeTokens {
		t.Errorf("after_tokens (%d) >= before_tokens (%d)", res.AfterTokens, res.BeforeTokens)
	}
	if !strings.Contains(res.Replacement, "summary text") {
		t.Errorf("replacement = %q, want summary text", res.Replacement)
	}
	h.event(string(core.EventCompactionStarted))
	h.event(string(core.EventCompactionEnded))

	// Strict decoding rejects unknown fields.
	if _, rerr := h.call(protocol.MethodSessionCompact, map[string]any{"session_id": sessionID, "bogus": true}); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataUnknownField {
		t.Errorf("unknown field refusal = %+v, want unknown_field", rerr)
	}
	// Unknown session returns session_not_found.
	if _, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{SessionID: "missing"}); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataSessionNotFound {
		t.Errorf("unknown session refusal = %+v, want session_not_found", rerr)
	}
	// Strategy none returns compaction_unavailable.
	if _, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{SessionID: sessionID, Strategy: "none"}); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataCompactionUnavailable {
		t.Errorf("strategy=none refusal = %+v, want compaction_unavailable", rerr)
	}
}

func TestSessionCompactNothingToCompactAndNativeOmitsReplacement(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	var mu sync.Mutex
	var compactErr error = fmt.Errorf("%w: pointer: the newest history fills the tail", core.ErrNothingToCompact)
	factory.compactor = wireTestCompactor{
		fn: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
			mu.Lock()
			err := compactErr
			mu.Unlock()
			return core.Compaction{}, err
		},
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	sessionID := createSession(t, h)

	raw, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("nothing to compact should not error: %v", rerr)
	}
	var res protocol.CompactResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Compacted || res.Reason != "pointer: the newest history fills the tail" {
		t.Fatalf("got %+v, want compacted=false with stripped reason", res)
	}

	mu.Lock()
	compactErr = core.ErrNothingToCompact
	mu.Unlock()
	raw, rerr = h.call(protocol.MethodSessionCompact, protocol.CompactParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("bare ErrNothingToCompact should not error: %v", rerr)
	}
	res = protocol.CompactResult{}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Compacted || res.Reason != "" {
		t.Fatalf("got %+v, want compacted=false with empty reason for bare sentinel", res)
	}

	// Verify native window omits replacement field on wire.
	encoded, err := json.Marshal(protocol.CompactResult{
		Compacted: true, Strategy: "native", Form: "window", BeforeTokens: 100, AfterTokens: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(encoded, &m); err != nil {
		t.Fatal(err)
	}
	if _, exists := m["replacement"]; exists {
		t.Errorf("native CompactResult should omit replacement, got %s", encoded)
	}
}

type wireBlockingTransport struct {
	*pootest.Transport
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *wireBlockingTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, core.Rendered{}, ctx.Err()
	}
	return b.Transport.Stream(ctx, req)
}

func TestSessionCompactBusyRefusal(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	tr := &wireBlockingTransport{
		Transport: pootest.NewTransport(pootest.Turn{Text: "holding"}),
		entered:   entered,
		release:   release,
	}
	factory := newTestFactory(t, func() core.ChatTransport { return tr })
	factory.compactor = wireTestCompactor{
		fn: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
			return core.Compaction{}, errors.New("should not run")
		},
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	sessionID := createSession(t, h)

	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "go"}); rerr != nil {
		t.Fatal(rerr)
	}
	<-entered
	_, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{SessionID: sessionID})
	close(release)
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataBusy {
		t.Fatalf("busy refusal = %+v, want busy", rerr)
	}
}

func TestSessionCompactIfIdleCloseReturnsBusyImmediately(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	tr := pootest.NewTransport(
		pootest.Turn{Text: "turn one " + strings.Repeat("alpha ", 30)},
		pootest.Turn{Text: "turn two"},
	)
	factory := newTestFactory(t, func() core.ChatTransport { return tr })
	factory.compactor = wireTestCompactor{
		fn: func(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return core.Compaction{}, ctx.Err()
			}
			return core.Compaction{
				Strategy: "pointer",
				Replace: &core.RangeReplacement{
					Cut:      core.TurnRange{First: 1, Last: 1},
					Messages: []core.Message{core.NewTextMessage(core.RoleUser, "[Context compacted: turns 1-1 reconstructed below]\n\nok")},
				},
			}, nil
		},
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	sessionID := createSession(t, h)
	runPromptAndWait(t, h, sessionID, "first")
	runPromptAndWait(t, h, sessionID, "second")

	compactDone := make(chan *protocol.Error, 1)
	go func() {
		_, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{SessionID: sessionID})
		compactDone <- rerr
	}()
	<-entered

	// Must fail fast with session_busy (running=true) before release is closed.
	_, closeErr := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: sessionID, IfIdle: true})
	close(release)
	if closeErr == nil || closeErr.Data == nil || closeErr.Data.Code != protocol.DataSessionBusy {
		t.Fatalf("if_idle close during compact = %+v, want session_busy", closeErr)
	}
	if closeErr.Data.Running == nil || !*closeErr.Data.Running {
		t.Errorf("if_idle close running = %v, want true", closeErr.Data.Running)
	}
	if rerr := <-compactDone; rerr != nil {
		t.Fatalf("session/compact failed: %v", rerr)
	}
}

func TestSessionCompactPointerRefusedForkFallback(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Text: "turn one " + strings.Repeat("alpha ", 30)},
		pootest.Turn{Text: "turn two " + strings.Repeat("beta ", 30)},
		pootest.Turn{Text: "## Goal\ncomposed without fork"},
	)
	tr.SetForkTurns(
		pootest.Turn{Err: errors.New("the claude-agent transport cannot fork a request")},
		pootest.Turn{Err: errors.New("the claude-agent transport cannot fork a request")},
	)
	factory := newTestFactory(t, func() core.ChatTransport { return tr })
	factory.compactor = pointer.New(pointer.Options{})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	sessionID := createSession(t, h)

	runPromptAndWait(t, h, sessionID, "first")
	runPromptAndWait(t, h, sessionID, "second")

	raw, rerr := h.call(protocol.MethodSessionCompact, protocol.CompactParams{
		SessionID:    sessionID,
		Instructions: "keep alpha",
	})
	if rerr != nil {
		t.Fatalf("session/compact: %v", rerr)
	}
	var res protocol.CompactResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Compacted || res.Strategy != "pointer" || !strings.Contains(res.Replacement, "composed without fork") {
		t.Fatalf("unexpected fallback result: %+v", res)
	}
}

func runPromptAndWait(t *testing.T, h *harness, sessionID, text string) {
	t.Helper()
	raw, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: text})
	if rerr != nil {
		t.Fatalf("run/prompt(%q): %v", text, rerr)
	}
	var pr protocol.PromptResult
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatal(err)
	}
	if _, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{
		SessionID: sessionID,
		Wait:      &protocol.InspectWait{Until: "settled", RunID: pr.RunID},
	}); rerr != nil {
		t.Fatalf("run/inspect(%q): %v", text, rerr)
	}
}
