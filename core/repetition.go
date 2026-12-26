package core

import (
	"context"
	"strings"
)

func (s *Session) recoverRepetition(run *runState, turn int) (string, *candidate, bool) {
	const phase = "recover_repetition"
	ctx, _ := s.startActivity(run)
	defer s.endActivity(run)
	if s.interruptPending(&run.callOwner) || ctx.Err() != nil {
		return "", nil, true
	}
	if !s.writeTurnHook(run, turn, phase, "started", 0, false, "") {
		return "", nil, true
	}
	out, err := s.callHook(ctx, repetitionHookName{}, func(ctx context.Context) (any, error) {
		return s.opts.RecoverRepetition(ctx, Repetition{RunID: run.id, Turn: turn}), nil
	})
	interrupted := out.interrupted || s.interruptPending(&run.callOwner)
	if !s.writeTurnHook(run, turn, phase, "ended", 0, interrupted, "") || interrupted {
		return "", nil, true
	}
	if err != nil {
		c := newCandidate(ReasonHookError, SettleDetail{Source: phase, Text: err.Error()})
		return "", &c, false
	}
	return strings.TrimSpace(out.value.(string)), nil, false
}

type repetitionHookName struct{}

func (repetitionHookName) HookName() string { return "recover_repetition" }

// Repetition identifies the turn whose reasoning stopped making progress.
type Repetition struct {
	RunID string
	Turn  int
}

// repeatingReasoning checks for at least four exact copies of a passage no
// longer than 1024 bytes, spanning at least 2 KiB. Delta boundaries do not matter.
func repeatingReasoning(text string) bool {
	const minSpan = 2048
	if len(text) < minSpan {
		return false
	}
	end := len(text)
	for period := 1; period <= 1024; period++ {
		copies := max(4, (minSpan+period-1)/period)
		if copies*period > end {
			continue
		}
		last := text[end-period:]
		for n := 2; n <= copies; n++ {
			if text[end-n*period:end-(n-1)*period] != last {
				break
			}
			if n == copies {
				return true
			}
		}
	}
	return false
}
