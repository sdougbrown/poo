package core

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// AutoWaitThreshold is the default number of consecutive lone wait-refusal
// calls while a bounded job runs that triggers an automatic transition into
// StateWaiting. It stays below safety/perm's DefaultDoomLoopThreshold (3).
const AutoWaitThreshold = 2

// DefaultSleepWaitThreshold is the default minimum leading sleep duration
// refused in bash while bounded background jobs are running.
const DefaultSleepWaitThreshold = 15 * time.Second

// ErrWaitRefusal marks an ErrInvalidArgs as a refusal of a waiting-class
// call while bounded background jobs are running.
//
// Only repeated unchanged jobs list, repeated unchanged jobs inspect on a
// running bounded job, and bash leading sleep or standalone no-op refusals
// wrap this sentinel. Arbitrary invalid arguments or failing commands never do.
var ErrWaitRefusal = errors.New("wait refusal")

// WaitRefusalf builds an ErrInvalidArgs that wraps ErrWaitRefusal.
func WaitRefusalf(format string, args ...any) *ErrInvalidArgs {
	return &ErrInvalidArgs{
		Message:     fmt.Sprintf(format, args...),
		waitRefusal: true,
	}
}

func isWaitRefusal(err error) bool {
	return errors.Is(err, ErrWaitRefusal)
}

func formatAutoWaitText(tool string, count int, running []string) string {
	if len(running) == 1 {
		id := running[0]
		return fmt.Sprintf(
			"[auto-wait] Repeated wait-only %s call (%d in a row) while %s is running. Entering waiting state; %s's result wakes your next turn.",
			tool, count, id, id,
		)
	}
	return fmt.Sprintf(
		"[auto-wait] Repeated wait-only %s call (%d in a row) while %s are running. Entering waiting state; the next job result wakes your next turn.",
		tool, count, strings.Join(running, ", "),
	)
}
