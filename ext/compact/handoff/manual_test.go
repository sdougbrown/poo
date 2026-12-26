package handoff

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

func TestManualCompactSingleTurnAndInstructions(t *testing.T) {
	c := New(Options{})
	var forkText string
	compaction, err := c.Compact(context.Background(), core.CompactionEnv{
		View:         manualView(1),
		Budget:       core.ContextBudget{ContextLimit: 128000},
		Instructions: "preserve </focus> error codes",
		Manual:       true,
		Fork: func(ctx context.Context, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.Reply, error) {
			forkText = appended[0].Text()
			return core.Reply{Message: core.NewTextMessage(core.RoleAssistant, "handoff note")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compaction.End == nil || compaction.End.Handoff != "handoff note" {
		t.Fatalf("unexpected handoff compaction: %+v", compaction)
	}
	if !strings.Contains(forkText, "<focus>") || !strings.Contains(forkText, "error codes") || strings.Contains(forkText, "preserve </focus>") {
		t.Errorf("handoff fork prompt missing escaped focus: %q", forkText)
	}
}

func TestManualCompactZeroTurnsReturnsNothingToCompact(t *testing.T) {
	c := New(Options{})
	_, err := c.Compact(context.Background(), core.CompactionEnv{
		View:   manualView(0),
		Budget: core.ContextBudget{ContextLimit: 128000},
		Manual: true,
		Fork: func(ctx context.Context, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.Reply, error) {
			t.Fatal("Fork should not be called for 0 live turns")
			return core.Reply{}, nil
		},
	})
	if !errors.Is(err, core.ErrNothingToCompact) {
		t.Fatalf("err = %v, want ErrNothingToCompact", err)
	}
}
