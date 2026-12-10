package pootest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// TestAStoppedJobCallNamesTheSentinelAndTheCause pins the stop error's
// shape: a cancelled job call names ErrJobStopped and still recognizes
// the cancellation underneath it.
func TestAStoppedJobCallNamesTheSentinelAndTheCause(t *testing.T) {
	tool := pootest.NewJobTool("jobs", core.BackgroundAllowed)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var prepared core.Prepared
	_, err := tool.Call(ctx, prepared, core.ToolEnv{})
	if !errors.Is(err, pootest.ErrJobStopped) {
		t.Errorf("the stop error does not name ErrJobStopped: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the stop error does not name the cancellation: %v", err)
	}
}
