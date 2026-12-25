package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AutoWaitThreshold is the number of consecutive lone wait-refusal calls
// while a bounded job runs that triggers an automatic transition into
// StateWaiting. It stays below safety/perm's DefaultDoomLoopThreshold (3).
const AutoWaitThreshold = 2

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

func parseYieldTimeout(raw json.RawMessage, tool string) (time.Duration, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, InvalidArgsf("%s: the timeout must be a Go duration string", tool)
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return 0, InvalidArgsf("%s: the timeout must be a Go duration string", tool)
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return 0, InvalidArgsf("%s: the timeout %q is not a Go duration", tool, text)
	}
	if d <= 0 {
		return 0, InvalidArgsf("%s: the timeout %q must be positive", tool, text)
	}
	return d, nil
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
