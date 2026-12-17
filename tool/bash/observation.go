package bash

import (
	"encoding/json"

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
	// TotalChars is the character count of the whole stdout stream when
	// the caller knows it. Zero leaves the count to the captured prefix.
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
// disjoint suffix. A timed-out command that was not truncated carries
// TimeoutHint instead.
//
// A command whose stderr is captured apart from its stdout carries it in
// a field of its own, and the two streams share the cap: both stay whole
// when they fit together, and when they do not, the shorter one keeps
// what it needs and the longer one is elided to its head and tail.
//
// The cap and elided_chars are counted in characters, not bytes, and a
// cut never splits a rune.
func Envelope(o Observation) (string, json.RawMessage) {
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

	// The two streams share the cap, so one command's observation keeps
	// its size whatever the command wrote.
	outCap, errCap := streamCaps(o.Output, o.Stderr, cap)

	elided := 0
	var outTailBound, errTailBound int
	var streamElided int
	fields, streamElided, outTailBound = addStreamFields(fields,
		EnvelopeOutput, EnvelopeOutputHead, EnvelopeOutputTail,
		o.Output, o.OutputTail, o.TotalChars, outCap, o.Truncated)
	elided += streamElided
	if o.Stderr != "" {
		fields, streamElided, errTailBound = addStreamFields(fields,
			EnvelopeStderr, EnvelopeStderrHead, EnvelopeStderrTail,
			o.Stderr, o.StderrTail, o.StderrTotalChars, errCap, o.Truncated)
		elided += streamElided
	}
	if elided > 0 {
		fields = append(fields, field{Key: EnvelopeElidedChars, Value: elided})
	}
	if o.StdinIncomplete {
		fields = append(fields, field{Key: EnvelopeStdinIncomplete, Value: true})
	}
	switch {
	case o.Truncated && o.OutputTail != "" && o.StderrTail != "":
		fields = append(fields,
			field{Key: EnvelopeTruncated, Value: true},
			field{Key: EnvelopeHint, Value: BothRollingTailHint(outTailBound, errTailBound)},
		)
	case o.Truncated && o.OutputTail != "":
		fields = append(fields,
			field{Key: EnvelopeTruncated, Value: true},
			field{Key: EnvelopeHint, Value: RollingTailHint(outTailBound)},
		)
	case o.Truncated && o.StderrTail != "":
		fields = append(fields,
			field{Key: EnvelopeTruncated, Value: true},
			field{Key: EnvelopeHint, Value: StderrRollingTailHint(errTailBound)},
		)
	case o.Truncated:
		fields = append(fields,
			field{Key: EnvelopeTruncated, Value: true},
			field{Key: EnvelopeHint, Value: TruncationHint},
		)
	case o.TimedOut:
		fields = append(fields, field{Key: EnvelopeHint, Value: TimeoutHint})
	case o.StdinIncomplete:
		fields = append(fields, field{Key: EnvelopeHint, Value: StdinIncompleteHint})
	case elided > 0:
		fields = append(fields, field{Key: EnvelopeHint, Value: ElisionHint})
	}

	return render(fields), mustJSON(fields)
}

// addStreamFields renders one stream's whole text, or its elided head and
// tail, or its captured prefix and disjoint rolling suffix. It returns the
// fields, the characters dropped from the middle, and the character budget
// applied to the rolling suffix.
func addStreamFields(fields []field, wholeKey, headKey, tailKey, prefix, tail string, totalChars, cap int, truncated bool) ([]field, int, int) {
	prefixRunes := caps.RuneCount(prefix)
	switch {
	case truncated && tail != "":
		// The prefix and rolling suffix are disjoint. Keep both ends
		// without presenting the suffix as a continuation of the
		// prefix. A small end keeps all it needs and lends the rest of
		// its share to the other.
		tailRunes := caps.RuneCount(tail)
		headBudget := cap / 2
		tailBudget := cap - headBudget
		if prefixRunes < headBudget {
			tailBudget += headBudget - prefixRunes
			headBudget = prefixRunes
		}
		if tailRunes < tailBudget {
			headBudget += tailBudget - tailRunes
			tailBudget = tailRunes
		}
		if headBudget > prefixRunes {
			headBudget = prefixRunes
		}
		head := caps.RunePrefix(prefix, headBudget)
		tailOut := caps.RuneSuffix(tail, tailBudget)
		fields = append(fields,
			field{Key: headKey, Value: head},
			field{Key: tailKey, Value: tailOut},
		)
		total := totalChars
		if total <= 0 {
			total = prefixRunes + tailRunes
		}
		dropped := total - caps.RuneCount(head) - caps.RuneCount(tailOut)
		if dropped < 0 {
			dropped = 0
		}
		return fields, dropped, tailBudget
	case prefixRunes <= cap:
		fields = append(fields, field{Key: wholeKey, Value: prefix})
		return fields, 0, 0
	default:
		head, tailOut := caps.SplitRunes(prefix, cap/2)
		fields = append(fields,
			field{Key: headKey, Value: head},
			field{Key: tailKey, Value: tailOut},
		)
		return fields, prefixRunes - 2*(cap/2), 0
	}
}

// streamCaps divides the cap between the two streams.
//
// A single stream may use the whole cap. Two streams stay whole when
// they fit together; when they do not, the short one keeps what it
// needs, up to half the cap, and the long one takes the rest.
func streamCaps(output, stderr string, cap int) (int, int) {
	outChars := caps.RuneCount(output)
	errChars := caps.RuneCount(stderr)
	if output == "" || stderr == "" || outChars+errChars <= cap {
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
