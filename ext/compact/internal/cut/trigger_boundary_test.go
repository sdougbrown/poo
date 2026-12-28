package cut_test

// The trigger boundary tests run through the two block strategies: the
// strategies wire the same knobs (ratio, keep-recent, pointer limit)
// into the same Trigger, so the fit rule's arithmetic is asserted once,
// through a table of constructors, and a change to the shared logic
// lands in one place. The strategies' own defaults and their fallback
// wiring stay in the strategies' own test files.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	cut "github.com/sdougbrown/poo/ext/compact/internal/cut"
	"github.com/sdougbrown/poo/ext/compact/mine"
	"github.com/sdougbrown/poo/ext/compact/pointer"
	"github.com/sdougbrown/poo/ext/compact/summary"
)

// subject is the surface the boundary tests read on a strategy.
type subject interface {
	Ratio() float64
	PointerMaxTokens() int
	ShouldCompact(view core.View, budget core.ContextBudget) bool
}

// factory builds one strategy under the configurations the tests use.
// A strategy with a fork sets hasFork and builds under a pointer limit;
// the summary makes no fork, so its need is the run's output limit.
type factory struct {
	name        string
	hasFork     bool
	defaulted   func() subject
	withRatio   func(ratio float64) subject
	pointerNeed func(limit int) subject
}

var factories = []factory{
	{
		name:        "mine",
		hasFork:     true,
		defaulted:   func() subject { return mine.New(mine.Options{KeepRecentTokens: 1}) },
		withRatio:   func(ratio float64) subject { return mine.New(mine.Options{Ratio: ratio, KeepRecentTokens: 1}) },
		pointerNeed: func(limit int) subject { return mine.New(mine.Options{KeepRecentTokens: 1, PointerMaxTokens: limit}) },
	},
	{
		name:      "pointer",
		hasFork:   true,
		defaulted: func() subject { return pointer.New(pointer.Options{KeepRecentTokens: 1}) },
		withRatio: func(ratio float64) subject { return pointer.New(pointer.Options{Ratio: ratio, KeepRecentTokens: 1}) },
		pointerNeed: func(limit int) subject {
			return pointer.New(pointer.Options{KeepRecentTokens: 1, PointerMaxTokens: limit})
		},
	},
	{
		name:      "summary",
		defaulted: func() subject { return summary.New(summary.Options{KeepRecentTokens: 1}) },
		withRatio: func(ratio float64) subject { return summary.New(summary.Options{Ratio: ratio, KeepRecentTokens: 1}) },
	},
}

// triggerView builds the two-turn view the trigger tests read: a large
// covered turn and a small newest one, so a reconstruction has room to
// give back.
func triggerView() core.View {
	return core.NewHistoryView([]core.Message{
		core.NewTextMessage(core.RoleSystem, "the system prompt"),
		core.NewTextMessage(core.RoleAssistant, strings.Repeat("x", 400000)),
		core.NewTextMessage(core.RoleAssistant, "the second answer"),
	}, nil, []core.TurnSummary{
		{TurnIndex: 1, Start: 1, End: 2},
		{TurnIndex: 2, Start: 2, End: 3},
	})
}

// TestTheStrategyCompactsWhenTheNextAnswerDoesNotFit covers the
// computed rule: with no ratio configured, the strategy acts one token
// after the prompt is at the line the window, the larger of the run's
// output limit and the scaled pointer pass, and the reserve draw.
func TestTheStrategyCompactsWhenTheNextAnswerDoesNotFit(t *testing.T) {
	view := triggerView()
	const limit = 8192
	for _, f := range factories {
		t.Run(f.name, func(t *testing.T) {
			s := f.defaulted()
			if got := s.Ratio(); got != 0 {
				t.Fatalf("the ratio is %v, want zero for no ratio trigger", got)
			}
			for _, test := range []struct {
				name   string
				window int
			}{
				{"a 64k window", 65536},
				{"a 128k window", 131072},
				{"a 1M window", 1048576},
			} {
				t.Run(test.name, func(t *testing.T) {
					need := limit
					if f.hasFork {
						need = max(limit, core.DefaultMaxOutputFor(test.window))
					}
					line := test.window - need - core.OutputReserve
					below := core.ContextBudget{
						ContextLimit:   test.window,
						EstimatedInput: line,
						OutputLimit:    limit,
						CharsPerToken:  4,
						Turns:          2,
					}
					if s.ShouldCompact(view, below) {
						t.Errorf("the strategy compacted one token under the line at %d input tokens", line)
					}
					on := below
					on.EstimatedInput = line + 1
					if !s.ShouldCompact(view, on) {
						t.Errorf("the strategy declined on the line at %d input tokens", line+1)
					}
				})
			}
		})
	}
}

// TestTheStrategyDoesNotCompactAOneMillionWindowAt86Percent covers the
// regression the ratio brought back: a 1M window at 86% fill still has
// room for the answer, so the computed rule leaves it alone.
func TestTheStrategyDoesNotCompactAOneMillionWindowAt86Percent(t *testing.T) {
	const window = 1048576
	budget := core.ContextBudget{
		ContextLimit:   window,
		EstimatedInput: window * 86 / 100,
		OutputLimit:    8192,
		CharsPerToken:  4,
		Turns:          2,
	}
	for _, f := range factories {
		if f.defaulted().ShouldCompact(triggerView(), budget) {
			t.Errorf("the %s strategy compacted at 86%% of a 1M window", f.name)
		}
	}
}

func TestModelThresholdCompactsWithoutBlocking(t *testing.T) {
	for _, f := range factories {
		s := f.withRatio(0)
		b := core.ContextBudget{ContextLimit: 400000, CompactAt: 180000, Turns: 1, EstimatedInput: 179999, OutputLimit: 8192, CharsPerToken: 4}
		if s.ShouldCompact(triggerView(), b) {
			t.Errorf("%s compacted below the threshold", f.name)
		}
		b.EstimatedInput++
		b.Turns = 0
		if s.ShouldCompact(triggerView(), b) {
			t.Errorf("%s compacted before the first request", f.name)
		}
		b.Turns = 1
		if !s.ShouldCompact(triggerView(), b) {
			t.Errorf("%s skipped the model threshold", f.name)
		}
		if blocked, _, why := b.RequestBlocked(); blocked {
			t.Fatal(why)
		}
		b.CompactedInput = b.EstimatedInput
		if s.ShouldCompact(triggerView(), b) {
			t.Errorf("%s repeated a compaction that left input at the threshold", f.name)
		}
	}
}

// TestAnExplicitRatioCompactsEarly covers the override: a configured
// ratio fires at that share of the prompt limit even when the next
// answer still fits.
func TestAnExplicitRatioCompactsEarly(t *testing.T) {
	for _, f := range factories {
		s := f.withRatio(0.5)
		below := core.ContextBudget{
			ContextLimit:   400000,
			EstimatedInput: 199999,
			OutputLimit:    8192,
			CharsPerToken:  4,
			Turns:          2,
		}
		if s.ShouldCompact(triggerView(), below) {
			t.Errorf("the %s strategy compacted under half of the prompt limit", f.name)
		}
		on := below
		on.EstimatedInput = 200000
		if !s.ShouldCompact(triggerView(), on) {
			t.Errorf("the %s strategy declined at half of the prompt limit", f.name)
		}
	}
}

// TestALargerForkNeedMovesTheTriggerEarlier covers the fork's need: a
// pointer pass larger than the run's output limit moves the line the
// fit rule draws earlier by the difference.
func TestALargerForkNeedMovesTheTriggerEarlier(t *testing.T) {
	view := triggerView()
	const window = 131072
	const limit = 8192
	for _, f := range factories {
		if !f.hasFork {
			continue
		}
		t.Run(f.name, func(t *testing.T) {
			small := f.pointerNeed(16384)
			large := f.pointerNeed(32768)
			smallLine := window - max(limit, small.PointerMaxTokens()) - core.OutputReserve
			largeLine := window - max(limit, large.PointerMaxTokens()) - core.OutputReserve
			if got := smallLine - largeLine; got != 16384 {
				t.Fatalf("the larger fork need moved the line by %d tokens, want 16384", got)
			}
			budget := core.ContextBudget{
				ContextLimit:   window,
				EstimatedInput: largeLine,
				OutputLimit:    limit,
				CharsPerToken:  4,
				Turns:          2,
			}
			if large.ShouldCompact(view, budget) {
				t.Errorf("the strategy compacted one token under its line at %d input tokens", largeLine)
			}
			if small.ShouldCompact(view, budget) {
				t.Errorf("the strategy with the smaller fork need compacted at %d input tokens", largeLine)
			}
			budget.EstimatedInput++
			if !large.ShouldCompact(view, budget) {
				t.Errorf("the strategy declined on its line at %d input tokens", largeLine+1)
			}
		})
	}
}

// TestTheNeedTakesTheRunLimit covers the other side of the need: a run
// output limit larger than the fork's need draws the line at the run's
// own limit.
func TestTheNeedTakesTheRunLimit(t *testing.T) {
	view := triggerView()
	const window = 131072
	const runLimit = 32768
	// The run limit dominates the fork's configured 16384 need, so the
	// line is the run limit's own: 131072 - 32768 - 256 = 98048.
	line := window - runLimit - core.OutputReserve
	for _, f := range factories {
		if !f.hasFork {
			continue
		}
		t.Run(f.name, func(t *testing.T) {
			s := f.pointerNeed(16384)
			below := core.ContextBudget{
				ContextLimit:   window,
				EstimatedInput: line,
				OutputLimit:    runLimit,
				CharsPerToken:  4,
				Turns:          2,
			}
			if s.ShouldCompact(view, below) {
				t.Errorf("the strategy compacted one token under the run limit's line at %d input tokens", line)
			}
			on := below
			on.EstimatedInput = line + 1
			if !s.ShouldCompact(view, on) {
				t.Errorf("the strategy declined on the run limit's line at %d input tokens", line+1)
			}
		})
	}
}

// TestTheForkNeedScalesWithTheWindow covers the scaled default: an
// unset pointer limit asks for the run output limit's own scale, so a
// 128k window's fork asks for 32768 and the line sits at 98048. A
// default frozen at 16384 would draw the line 16384 tokens later.
func TestTheForkNeedScalesWithTheWindow(t *testing.T) {
	view := triggerView()
	const window = 131072
	// The fork's scaled need dominates the 8192 run limit: 131072 -
	// 32768 - 256 = 98048.
	const line = 98048
	below := core.ContextBudget{
		ContextLimit:   window,
		EstimatedInput: line,
		OutputLimit:    8192,
		CharsPerToken:  4,
		Turns:          2,
	}
	for _, f := range factories {
		if !f.hasFork {
			continue
		}
		s := f.defaulted()
		if s.ShouldCompact(view, below) {
			t.Errorf("the %s strategy compacted one token under the scaled fork's line at %d input tokens", f.name, line)
		}
		on := below
		on.EstimatedInput = line + 1
		if !s.ShouldCompact(view, on) {
			t.Errorf("the %s strategy declined on the scaled fork's line at %d input tokens", f.name, line+1)
		}
	}
}

// TestTheStrategyDeclinesAReconstructionThatCannotPayForItself covers
// the non-convergence guard: on a window too small for the verbatim
// tail, the replacement and the need, a reconstruction gains nothing,
// so the strategy leaves the run alone.
func TestTheStrategyDeclinesAReconstructionThatCannotPayForItself(t *testing.T) {
	view := core.NewHistoryView([]core.Message{
		core.NewTextMessage(core.RoleSystem, "the system prompt"),
		core.NewTextMessage(core.RoleAssistant, strings.Repeat("x", 4000)),
		core.NewTextMessage(core.RoleAssistant, "the second answer"),
	}, nil, []core.TurnSummary{
		{TurnIndex: 1, Start: 1, End: 2},
		{TurnIndex: 2, Start: 2, End: 3},
	})
	// The scaled need at this window is 8192, so the input sits where
	// the room is short but the request is not over the window.
	budget := core.ContextBudget{
		ContextLimit:   40000,
		EstimatedInput: 33000,
		OutputLimit:    8192,
		CharsPerToken:  4,
		Turns:          2,
	}
	for _, f := range factories {
		if f.defaulted().ShouldCompact(view, budget) {
			t.Errorf("the %s strategy compacted a window no reconstruction can pay for", f.name)
		}
	}
}

// TestDefaultFileOpReadsThePatchsFirstFile covers the patch tool's
// compaction file-op: the first file the document names is the one the
// cut keys on, and a patch with no sections names none.
func TestDefaultFileOpReadsThePatchsFirstFile(t *testing.T) {
	doc := `*** Begin Patch
*** Update File: shop/billing/config.py
@@
-REQUEST_TIMEOUT = 30
+REQUEST_TIMEOUT = 45
*** Update File: shop/shipping/config.py
@@
-REQUEST_TIMEOUT = 30
+REQUEST_TIMEOUT = 45
*** End Patch`
	raw, _ := json.Marshal(map[string]any{"patch": doc})
	path, changed := cut.DefaultFileOp("patch", raw)
	if path != "shop/billing/config.py" || !changed {
		t.Errorf("the patch's file op is (%q, %t), want the first file and a change", path, changed)
	}

	raw, _ = json.Marshal(map[string]any{"patch": "*** End Patch\n"})
	if path, changed := cut.DefaultFileOp("patch", raw); path != "" || changed {
		t.Errorf("the empty patch's file op is (%q, %t), want none", path, changed)
	}
}
