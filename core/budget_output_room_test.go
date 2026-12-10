package core_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestTheRoomIsShortWhenTheNextAnswerDoesNotFit covers the rule a
// compaction strategy reads: the prompt plus the output need and the reserve
// is over the window, or the prompt plus the reserve is over the input cap.
func TestTheRoomIsShortWhenTheNextAnswerDoesNotFit(t *testing.T) {
	const limit = 32768
	window := 131072
	// The window's line is exactly at this input.
	edge := window - core.OutputReserve - limit
	cap := 12000

	cases := []struct {
		name   string
		budget core.ContextBudget
		need   int
		want   bool
	}{
		{
			name:   "the window has exactly the need and the reserve",
			budget: core.ContextBudget{ContextLimit: window, EstimatedInput: edge, OutputLimit: limit, Turns: 1},
			need:   limit,
			want:   false,
		},
		{
			name:   "the window is one token short",
			budget: core.ContextBudget{ContextLimit: window, EstimatedInput: edge + 1, OutputLimit: limit, Turns: 1},
			need:   limit,
			want:   true,
		},
		{
			name:   "no request has been made",
			budget: core.ContextBudget{ContextLimit: window, EstimatedInput: window, OutputLimit: limit},
			need:   limit,
			want:   false,
		},
		{
			name:   "no window and no cap",
			budget: core.ContextBudget{EstimatedInput: 1 << 20, OutputLimit: limit, Turns: 1},
			need:   limit,
			want:   false,
		},
		{
			name:   "the input cap has exactly the reserve",
			budget: core.ContextBudget{ContextLimit: window, InputLimit: cap, EstimatedInput: cap - core.OutputReserve, OutputLimit: limit, Turns: 1},
			need:   limit,
			want:   false,
		},
		{
			name:   "the input cap is one token short",
			budget: core.ContextBudget{ContextLimit: window, InputLimit: cap, EstimatedInput: cap - core.OutputReserve + 1, OutputLimit: limit, Turns: 1},
			need:   limit,
			want:   true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.budget.RoomShort(c.need); got != c.want {
				t.Errorf("RoomShort is %v, want %v", got, c.want)
			}
		})
	}
}

// TestTheSessionsBudgetCarriesTheOutputLimitBeforeTheRoomClamp covers the
// field the strategies read: the model's own limit, or the default for its
// window, and never the clamped value.
func TestTheSessionsBudgetCarriesTheOutputLimitBeforeTheRoomClamp(t *testing.T) {
	cases := []struct {
		name  string
		model core.ModelInfo
		want  int
	}{
		{"a declared limit", core.ModelInfo{ContextLimit: 131072, MaxOutput: 4096}, 4096},
		{"a declared limit above the default", core.ModelInfo{ContextLimit: 200000, MaxOutput: 64000}, 32768},
		{"the default for a large window", core.ModelInfo{ContextLimit: 131072}, 32768},
		{"the default for a small window", core.ModelInfo{ContextLimit: 16384}, 8192},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probe := &budgetProbe{}
			opts := testOptions(t, scripted([]fakeResponse{{text: "hi"}}), &echoTool{}, &recordingSink{})
			opts.Model = c.model
			opts.Model.ModelID = "m"
			opts.Compactor = probe
			s := newTestSession(t, opts)
			runSession(t, s, "hello")
			if probe.last.OutputLimit != c.want {
				t.Errorf("the budget's output limit is %d, want %d", probe.last.OutputLimit, c.want)
			}
		})
	}
}

// budgetProbe is a compactor that never compacts and keeps the last budget
// it was asked about.
type budgetProbe struct {
	last core.ContextBudget
}

func (p *budgetProbe) ShouldCompact(view core.View, budget core.ContextBudget) bool {
	p.last = budget
	return false
}

func (p *budgetProbe) Compact(ctx context.Context, in core.CompactionEnv) (core.Compaction, error) {
	return core.Compaction{}, nil
}

// TestTheRequestIsBlockedOnlyWhenNoRoomIsLeft covers the gate's block
// decision on both lines it draws: the window's room under the smallest
// max_tokens, and the prompt over the endpoint's input cap.
func TestTheRequestIsBlockedOnlyWhenNoRoomIsLeft(t *testing.T) {
	const window, cap = 100000, 8000
	cases := []struct {
		name   string
		budget core.ContextBudget
		want   bool
		source string
		room   int
	}{
		{
			name:   "the window leaves exactly the minimum",
			budget: core.ContextBudget{ContextLimit: window, EstimatedInput: window - core.OutputReserve - core.MinOutputTokens, OutputLimit: 4096},
			room:   core.MinOutputTokens,
		},
		{
			name:   "the window leaves one token less",
			budget: core.ContextBudget{ContextLimit: window, EstimatedInput: window - core.OutputReserve - core.MinOutputTokens + 1, OutputLimit: 4096},
			want:   true,
			source: "no_output_room",
			room:   core.MinOutputTokens - 1,
		},
		{
			// The output limit is the default for the window, and the
			// room the window leaves is wider than it.
			name:   "an output limit of zero",
			budget: core.ContextBudget{ContextLimit: window, EstimatedInput: 80000},
			room:   core.DefaultMaxOutputFor(window),
		},
		{
			name:   "no window",
			budget: core.ContextBudget{EstimatedInput: 1 << 20, OutputLimit: 4096},
			room:   4096,
		},
		{
			name:   "no window and no output limit",
			budget: core.ContextBudget{EstimatedInput: 1 << 20},
			room:   core.DefaultMaxOutputFor(0),
		},
		{
			name:   "the cap is exactly the reserve away",
			budget: core.ContextBudget{ContextLimit: window, InputLimit: cap, EstimatedInput: cap - core.OutputReserve, OutputLimit: 4096},
		},
		{
			name:   "the cap is one token over",
			budget: core.ContextBudget{ContextLimit: window, InputLimit: cap, EstimatedInput: cap - core.OutputReserve + 1, OutputLimit: 4096},
			want:   true,
			source: "prompt_limit",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blocked, source, text := c.budget.RequestBlocked()
			if blocked != c.want {
				t.Errorf("RequestBlocked is %v, want %v", blocked, c.want)
			}
			if source != c.source {
				t.Errorf("the source is %q, want %q", source, c.source)
			}
			if c.want && text == "" {
				t.Error("the blocked request has no text")
			}
			if c.room != 0 {
				if got := c.budget.OutputRoom(); got != c.room {
					t.Errorf("the output room is %d, want %d", got, c.room)
				}
			}
		})
	}
}
