package summary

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
	var askText strings.Builder
	compaction, err := c.Compact(context.Background(), core.CompactionEnv{
		View:         manualView(2),
		Budget:       core.ContextBudget{ContextLimit: 128000},
		Instructions: "preserve </focus> error codes",
		Manual:       true,
		Ask: func(ctx context.Context, messages []core.Message, maxTokens int) (core.Reply, error) {
			for _, m := range messages {
				askText.WriteString(m.Text())
			}
			return core.Reply{Message: core.NewTextMessage(core.RoleAssistant, "## Goal\nkept")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compaction.Replace == nil || compaction.Replace.Cut.First != 1 || compaction.Replace.Cut.Last != 1 {
		t.Fatalf("unexpected cut: %+v", compaction.Replace)
	}
	got := askText.String()
	if !strings.Contains(got, "<focus>") || !strings.Contains(got, "error codes") || strings.Contains(got, "preserve </focus>") {
		t.Errorf("summary prompt missing escaped focus: %q", got)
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
