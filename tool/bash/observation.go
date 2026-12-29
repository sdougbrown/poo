package bash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/envelope"
)

// Observation is one command's outcome, as a tool reports it.
//
// A tool that captures stdout and stderr together puts everything in
// Output. A tool that captures them apart fills Stderr as well.
type Observation struct {
	// ExitCode is the command's exit status, nil when the process was
	// killed and has none.
	ExitCode *int
	// TimedOut reports that the command hit its timeout.
	TimedOut bool
	// Timeout is the command's deadline relative to its start.
	Timeout time.Duration
	// Elapsed is the wall time spent running the command.
	Elapsed time.Duration
	// Signal names the signal that terminated the process (for example
	// "SIGKILL"), empty when the process exited normally, timed out, or
	// was cancelled.
	Signal string
	// Output is what the command wrote to stdout.
	Output string
	// Stderr is what the command wrote to stderr. It is empty when the
	// streams were captured together.
	Stderr string
	// Cap is the cap on the observation, in characters. Zero means
	// ObservationCapMax.
	Cap int
	// Truncated reports that the capture dropped the middle of the output,
	// so Output is not all the command wrote; the end may ride in
	// OutputTail.
	Truncated bool
	// OutputTail is a rolling suffix from the command's actual end,
	// present only when Truncated is true and the capture kept one. It
	// is disjoint from Output: never concatenate the two as continuous
	// output.
	OutputTail string
	// TotalChars is the character count of the whole stdout stream before
	// carriage-return progress collapse, when the caller knows it. Zero
	// leaves the count to the captured prefix.
	TotalChars int
	// StderrTail is the rolling suffix of a separately captured stderr
	// stream, disjoint from Stderr.
	StderrTail string
	// StderrTotalChars is the character count of the whole stderr stream
	// when the caller knows it.
	StderrTotalChars int
	// StdinIncomplete reports that the command exited before reading all
	// of its input.
	StdinIncomplete bool
	// NoBackground omits background-job advice from timeout hints.
	NoBackground bool
}

// StopTimeout returns the timeout duration to report in an observation
// envelope. Pass localTimeout <= 0 when only ctx bounds the call (for
// example, a background job with no per-call timeout).
func StopTimeout(ctx context.Context, localTimeout time.Duration, started time.Time, elapsed time.Duration, timedOut bool) time.Duration {
	if deadline, ok := ctx.Deadline(); ok && (localTimeout <= 0 || deadline.Sub(started) < localTimeout) {
		if d := deadline.Sub(started).Round(time.Millisecond); d > 0 {
			return d
		}
		return elapsed.Round(time.Millisecond)
	}
	if localTimeout <= 0 || (timedOut && errors.Is(context.Cause(ctx), context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return elapsed.Round(time.Millisecond)
	}
	return localTimeout
}

// Envelope renders a command's outcome as the observation the model
// reads, and as the structured payload beside it.
//
// The output that fits under the cap is one field:
//
//	{"returncode": int|null, "timed_out": false, "output": "..."}
//
// The output that does not fit is elided, and the middle is dropped:
//
//	{"returncode": int|null, "timed_out": false, "output_head": "...",
//	 "output_tail": "...", "elided_chars": 1234, "hint": "..."}
//
// Output past the capture buffer is dropped before the cap applies, and
// the observation says so with "truncated": true and its own hint. When
// the capture supplies a rolling OutputTail from the command's actual
// end, output_head is the captured prefix and output_tail is that
// disjoint suffix.
//
// A command whose stderr is captured apart from its stdout carries it in
// a field of its own, and the two streams share the cap: both stay whole
// when they fit together, and when they do not, the shorter one keeps
// what it needs and the longer one is elided to its head and tail.
//
// The cap and elided_chars are counted in characters, not bytes, and a
// cut never splits a rune.
func Envelope(o Observation) (string, json.RawMessage) {
	text, structured, _ := renderObservation(o, nil, nil)
	return text, structured
}

func renderObservation(o Observation, stdout, stderr *commandCapture) (string, json.RawMessage, []string) {
	cap := o.Cap
	if cap <= 0 {
		cap = ObservationCapMax
	}
	// A killed process has no exit code, so the field is null.
	var code any
	if o.ExitCode != nil {
		code = *o.ExitCode
	}
	fields := []field{
		{Key: EnvelopeReturncode, Value: code},
		{Key: EnvelopeTimedOut, Value: o.TimedOut},
	}
	if o.Signal != "" {
		fields = append(fields, field{Key: EnvelopeSignal, Value: o.Signal})
	}

	if !o.TimedOut && o.Elapsed >= 30*time.Second {
		fields = append(fields, field{Key: EnvelopeElapsedSeconds, Value: o.Elapsed.Round(100 * time.Millisecond).Seconds()})
	}
	out := newStream(o.Output, o.OutputTail, o.TotalChars, stdout, o.Truncated)
	errOut := newStream(o.Stderr, o.StderrTail, o.StderrTotalChars, stderr, o.Truncated)
	outCap, errCap := streamCaps(out.size, errOut.size, cap)
	fields = out.addStreamFields(fields, EnvelopeOutput, EnvelopeOutputHead, EnvelopeOutputTail, outCap)
	if errOut.size > 0 {
		fields = errOut.addStreamFields(fields, EnvelopeStderr, EnvelopeStderrHead, EnvelopeStderrTail, errCap)
	}
	if n := out.dropped + errOut.dropped; n > 0 {
		fields = append(fields, field{Key: EnvelopeElidedChars, Value: n})
	}
	if o.StdinIncomplete {
		fields = append(fields, field{Key: EnvelopeStdinIncomplete, Value: true})
	}
	truncated := o.Truncated
	if stdout == nil && stderr == nil && truncated && (out.recovered || errOut.recovered) {
		truncated = out.stillTruncated() || errOut.stillTruncated()
	}
	if truncated {
		fields = append(fields, field{Key: EnvelopeTruncated, Value: true})
	}
	outOmitted := out.dropped > 0 || stdout != nil && stdout.Truncated()
	errOmitted := errOut.dropped > 0 || stderr != nil && stderr.Truncated()
	outFile := stdout.finish(outOmitted)
	errFile := stderr.finish(errOmitted)
	var saved []string
	var savedFiles []string
	if outFile != "" {
		saved = append(saved, EnvelopeOutputFile)
		fields = append(fields, field{Key: EnvelopeOutputFile, Value: outFile})
		savedFiles = append(savedFiles, outFile)
	}
	if errFile != "" {
		saved = append(saved, EnvelopeStderrFile)
		fields = append(fields, field{Key: EnvelopeStderrFile, Value: errFile})
		savedFiles = append(savedFiles, errFile)
	}
	var hints []string
	if o.TimedOut && (!truncated || o.Timeout > 0) {
		hints = append(hints, timeoutHintFor(o.Timeout, o.NoBackground))
	} else if o.StdinIncomplete && !truncated {
		hints = append(hints, StdinIncompleteHint)
	}
	var hint string
	switch {
	case truncated && out.rolling() && errOut.rolling():
		hint = BothRollingTailHint(out.tailBound, errOut.tailBound)
	case truncated && out.rolling():
		hint = RollingTailHint(out.tailBound)
	case truncated && errOut.rolling():
		hint = StderrRollingTailHint(errOut.tailBound)
	case truncated:
		hint = TruncationHint
	case out.dropped+errOut.dropped > 0:
		hint = ElisionHint
	}
	if hint != "" {
		hints = append(hints, strings.TrimSuffix(hint, " "+redirectHint))
		for _, lines := range []string{out.lines, errOut.lines} {
			if lines != "" {
				hints = append(hints, lines)
			}
		}
		if len(saved) > 0 {
			hints = append(hints, "Use grep/read/sed on "+strings.Join(saved, " and ")+" without re-running the command.")
		}
		if len(saved) == 0 || outOmitted && outFile == "" || errOmitted && errFile == "" {
			hints = append(hints, redirectHint)
		}
	}
	if len(hints) > 0 {
		fields = append(fields, field{Key: EnvelopeHint, Value: strings.Join(hints, " ")})
	}
	return render(fields), mustJSON(fields), savedFiles
}

type stream struct {
	prefix, tail          string
	size, total, newlines int
	rawSize, rawTotal     int
	dropped, tailBound    int
	recovered             bool
	lines                 string
}

func newStream(prefix, tail string, total int, capture *commandCapture, truncated bool) stream {
	rawTotal := total
	rawSize := caps.RuneCount(prefix) + caps.RuneCount(tail)
	recovered := false
	if capture != nil {
		truncated = truncated || capture.Truncated()
	} else {
		rawPrefix, rawTail := prefix, tail
		// When a caller's non-CR-folding capture overflowed its prefix
		// buffer but its rolling tail still meets the prefix with no gap
		// (rawTotal <= rawSize), collapse the joined stream once so a CR
		// straddling the split is folded cleanly and nothing is lost.
		if truncated && rawTotal > 0 && rawTotal <= rawSize {
			joined := CollapseCarriageReturns(rawPrefix + rawTail)
			if rawSize-caps.RuneCount(joined) > 0 {
				prefix = joined
				tail = ""
				truncated = false
				recovered = true
			}
		}
		if !recovered {
			prefix, tail = CollapseCarriageReturns(prefix), CollapseCarriageReturns(tail)
			// The caller's total counts characters before CR progress
			// collapsed. Drop what collapse removed from the captured ends
			// so elided_chars does not report those runes as dropped.
			collapsed := (caps.RuneCount(rawPrefix) - caps.RuneCount(prefix)) + (caps.RuneCount(rawTail) - caps.RuneCount(tail))
			total -= collapsed
		}
	}
	size := caps.RuneCount(prefix) + caps.RuneCount(tail)
	newlines := -1
	if capture != nil {
		newlines = capture.newlines
	}
	if !truncated {
		total = size
		newlines = strings.Count(prefix, "\n")
	}
	return stream{
		prefix:    prefix,
		tail:      tail,
		size:      size,
		total:     max(total, size),
		rawSize:   rawSize,
		rawTotal:  rawTotal,
		newlines:  newlines,
		recovered: recovered,
	}
}

func (s stream) stillTruncated() bool {
	if s.recovered {
		return false
	}
	if s.tail == "" && ((s.rawSize == 0 && s.rawTotal == 0) || (s.rawTotal > 0 && s.rawTotal <= s.rawSize)) {
		return false
	}
	return true
}

func (s stream) rolling() bool { return s.tail != "" }

func (s *stream) addStreamFields(fields []field, wholeKey, headKey, tailKey string, cap int) []field {
	if !s.rolling() && s.size <= cap {
		return append(fields, field{Key: wholeKey, Value: s.prefix})
	}
	end := s.prefix
	headBudget := cap / 3
	if s.rolling() {
		// Lend unused space to the other end when either side is short.
		end = s.tail
		headBudget = min(caps.RuneCount(s.prefix), max(headBudget, cap-caps.RuneCount(end)))
	}
	tailBudget := cap - headBudget
	head := caps.RunePrefix(s.prefix, headBudget)
	if len(head) < len(s.prefix) {
		if i := strings.LastIndexByte(head, '\n'); i >= 0 && caps.RuneCount(head[:i]) >= headBudget/2 {
			head = head[:i+1]
		}
	}
	tail := ""
	if tailBudget > 0 {
		tail = caps.RuneSuffix(end, tailBudget)
		if len(tail) < len(end) && end[len(end)-len(tail)-1] != '\n' {
			if i := strings.IndexByte(tail, '\n'); i >= 0 && caps.RuneCount(tail[:i]) < tailBudget/2 {
				tail = tail[i+1:]
			}
		}
	}
	s.tailBound = caps.RuneCount(tail)
	s.dropped = s.total - caps.RuneCount(head) - s.tailBound
	if s.newlines >= 0 && s.dropped > 0 {
		first := 1 + strings.Count(head, "\n")
		last := s.newlines - strings.Count(tail, "\n")
		if len(tail) < len(end) && end[len(end)-len(tail)-1] != '\n' {
			last++
		}
		total := s.newlines
		if !strings.HasSuffix(end, "\n") {
			total++
		}
		s.lines = fmt.Sprintf("%s omitted lines %d–%d of %d.", wholeKey, first, max(first, last), total)
	}
	return append(fields, field{Key: headKey, Value: head}, field{Key: tailKey, Value: tail})
}

// streamCaps divides the cap between the two streams.
//
// A single stream may use the whole cap. Two streams stay whole when
// they fit together; when they do not, the short one keeps what it
// needs, up to half the cap, and the long one takes the rest.
func streamCaps(outChars, errChars, cap int) (int, int) {
	if outChars+errChars <= cap {
		return cap, cap
	}
	shortCap := outChars
	if errChars < outChars {
		shortCap = errChars
	}
	if half := cap / 2; shortCap > half {
		shortCap = half
	}
	if outChars <= errChars {
		return shortCap, cap - shortCap
	}
	return cap - shortCap, shortCap
}

// field is one entry of the observation envelope.
type field = envelope.Field

// render formats the observation the model reads.
//
// The fields keep the order the plan names them in, and the result is
// valid JSON, so the model can read it either way.
var render = envelope.Render

// mustJSON encodes a value, falling back to an empty object.
var mustJSON = envelope.Structured
