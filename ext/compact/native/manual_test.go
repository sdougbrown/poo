package native

import (
	"context"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestManualCompactEmptyViewReturnsNothingToCompact(t *testing.T) {
	c := New(Options{})
	_, err := c.Compact(context.Background(), core.CompactionEnv{
		View:   core.NewHistoryView(nil, nil, nil),
		Budget: core.ContextBudget{ContextLimit: 128000},
		Manual: true,
	})
	if !errors.Is(err, core.ErrNothingToCompact) {
		t.Fatalf("err = %v, want ErrNothingToCompact", err)
	}
}

func TestManualCompactSingleMessageRequestsWindow(t *testing.T) {
	c := New(Options{})
	compaction, err := c.Compact(context.Background(), core.CompactionEnv{
		View:   core.NewHistoryView([]core.Message{core.NewTextMessage(core.RoleUser, "hello")}, nil, nil),
		Budget: core.ContextBudget{ContextLimit: 128000},
		Manual: true,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compaction.Strategy != Strategy || compaction.Window == nil {
		t.Fatalf("unexpected compaction: %+v", compaction)
	}
}
