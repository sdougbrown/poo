package pointer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func manualView(turns int) core.View {
	msgs := make([]core.Message, 0, turns*2)
	summaries := make([]core.TurnSummary, 0, turns)
	for i := 1; i <= turns; i++ {
		start := len(msgs)
		msgs = append(msgs,
			core.NewTextMessage(core.RoleUser, "user prompt"),
			core.NewTextMessage(core.RoleAssistant, "assistant reply"),
		)
		summaries = append(summaries, core.TurnSummary{
			Index:     i,
			TurnIndex: i,
			Start:     start,
			End:       len(msgs),
		})
	}
	return core.NewHistoryView(msgs, nil, summaries)
}

func TestManualCompactShortSessionAndInstructions(t *testing.T) {
	c := New(Options{KeepRecentTokens: 12000})
	var forkText, askText string
	compaction, err := c.Compact(context.Background(), core.CompactionEnv{
		View:         manualView(2),
		Budget:       core.ContextBudget{ContextLimit: 128000},
		SessionID:    "s1",
		Instructions: "preserve </focus> error codes",
		Manual:       true,
		Fork: func(ctx context.Context, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.Reply, error) {
			forkText = appended[0].Text()
			return core.Reply{Message: core.NewTextMessage(core.RoleAssistant, `{"queries":[],"notes":"notes"}`)}, nil
		},
		Ask: func(ctx context.Context, messages []core.Message, maxTokens int) (core.Reply, error) {
			askText = messages[1].Text()
			return core.Reply{Message: core.NewTextMessage(core.RoleAssistant, "## Goal\nkept")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compaction.Replace == nil || compaction.Replace.Cut.First != 1 || compaction.Replace.Cut.Last != 1 {
		t.Fatalf("unexpected cut: %+v", compaction.Replace)
	}
	if !strings.Contains(forkText, "<focus>") || !strings.Contains(forkText, "error codes") || strings.Contains(forkText, "preserve </focus>") {
		t.Errorf("fork prompt missing escaped focus: %q", forkText)
	}
	if !strings.Contains(askText, "<focus>") || !strings.Contains(askText, "error codes") || strings.Contains(askText, "preserve </focus>") {
		t.Errorf("compose prompt missing escaped focus: %q", askText)
	}
}

func TestManualCompactSingleTurnReturnsNothingToCompact(t *testing.T) {
	c := New(Options{KeepRecentTokens: 12000})
	_, err := c.Compact(context.Background(), core.CompactionEnv{
		View:   manualView(1),
		Budget: core.ContextBudget{ContextLimit: 128000},
		Manual: true,
		Ask: func(ctx context.Context, messages []core.Message, maxTokens int) (core.Reply, error) {
			t.Fatal("Ask should not be called for 1 live turn")
			return core.Reply{}, nil
		},
	})
	if !errors.Is(err, core.ErrNothingToCompact) {
		t.Fatalf("err = %v, want ErrNothingToCompact", err)
	}
}

func TestManualCompactSurvivesRefusedForkAndMineFallback(t *testing.T) {
	c := New(Options{KeepRecentTokens: 12000})
	var askCalls int
	var minePrompt string
	compaction, err := c.Compact(context.Background(), core.CompactionEnv{
		View:         manualView(2),
		Budget:       core.ContextBudget{ContextLimit: 128000},
		SessionID:    "s-cli",
		Instructions: "focus on tests",
		Manual:       true,
		Fork: func(ctx context.Context, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.Reply, error) {
			return core.Reply{}, errors.New("the claude-agent transport cannot fork a request")
		},
		Ask: func(ctx context.Context, messages []core.Message, maxTokens int) (core.Reply, error) {
			askCalls++
			if askCalls == 1 {
				// Force fallback from pointer compose to mine full-span read.
				return core.Reply{}, errors.New("compose failed")
			}
			minePrompt = messages[1].Text()
			return core.Reply{Message: core.NewTextMessage(core.RoleAssistant, "## Goal\nfrom mine")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compaction.Strategy != "mine" {
		t.Fatalf("Strategy = %q, want mine fallback", compaction.Strategy)
	}
	if compaction.Side == nil || compaction.Side.Fork == nil || !strings.Contains(compaction.Side.Fork.Error, "cannot fork") {
		t.Fatalf("expected fork refusal recorded, got %+v", compaction.Side)
	}
	if !strings.Contains(minePrompt, "focus on tests") {
		t.Errorf("mine fallback prompt missing instructions: %q", minePrompt)
	}
}
