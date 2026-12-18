package bash_test

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/tool/bash"
)

// observation decodes the structured payload an envelope carries.
func observation(t *testing.T, structured json.RawMessage) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(structured, &out); err != nil {
		t.Fatalf("decoding the observation %q: %v", structured, err)
	}
	return out
}

// text returns a string field of an observation, and "" when it is not
// there.
func text(obs map[string]any, key string) string {
	value, _ := obs[key].(string)
	return value
}

// TestTheTwoStreamEnvelopeSharesTheCap covers the budget: the two
// streams share the cap, so the streams stay whole when they fit
// together, and when they do not, the short one keeps what it needs and
// the long one takes the rest.
func TestTheTwoStreamEnvelopeSharesTheCap(t *testing.T) {
	cases := []struct {
		name   string
		output string
		stderr string
		cap    int
		// check asserts the observation the case expects.
		check func(t *testing.T, obs map[string]any)
	}{
		{
			name:   "both fit together",
			output: strings.Repeat("x", 35),
			stderr: "y",
			cap:    40,
			check: func(t *testing.T, obs map[string]any) {
				if got := text(obs, bash.EnvelopeOutput); got != strings.Repeat("x", 35) {
					t.Errorf("the output is %q, want it whole", got)
				}
				if got := text(obs, bash.EnvelopeStderr); got != "y" {
					t.Errorf("the stderr is %q, want it whole", got)
				}
				if _, ok := obs[bash.EnvelopeElidedChars]; ok {
					t.Errorf("the observation elides output that fits: %v", obs)
				}
			},
		},
		{
			name:   "a short stderr keeps the long stdout's budget",
			output: strings.Repeat("x", 100),
			stderr: "y",
			cap:    40,
			check: func(t *testing.T, obs map[string]any) {
				if got := text(obs, bash.EnvelopeStderr); got != "y" {
					t.Errorf("the stderr is %q, want it whole", got)
				}
				if got := text(obs, bash.EnvelopeOutputHead) + text(obs, bash.EnvelopeOutputTail); len(got) != 39 {
					t.Errorf("the output keeps %d characters, want 39: %v", len(got), obs)
				}
				if got, _ := obs[bash.EnvelopeElidedChars].(float64); got != 61 {
					t.Errorf("the observation elides %v characters, want 61", got)
				}
			},
		},
		{
			name:   "a short stdout keeps the long stderr's budget",
			output: "y",
			stderr: strings.Repeat("z", 100),
			cap:    40,
			check: func(t *testing.T, obs map[string]any) {
				if got := text(obs, bash.EnvelopeOutput); got != "y" {
					t.Errorf("the output is %q, want it whole", got)
				}
				if got := text(obs, bash.EnvelopeStderrHead) + text(obs, bash.EnvelopeStderrTail); len(got) != 39 {
					t.Errorf("the stderr keeps %d characters, want 39: %v", len(got), obs)
				}
			},
		},
		{
			name:   "two long streams split the cap",
			output: strings.Repeat("x", 100),
			stderr: strings.Repeat("y", 100),
			cap:    40,
			check: func(t *testing.T, obs map[string]any) {
				for key, want := range map[string]int{"output_head": 6, "output_tail": 14, "stderr_head": 6, "stderr_tail": 14} {
					if got := text(obs, key); len(got) != want {
						t.Errorf("the %s holds %d characters, want %d: %v", key, len(got), want, obs)
					}
				}
			},
		},
		{
			name:   "exactly the cap",
			output: strings.Repeat("x", 39),
			stderr: "y",
			cap:    40,
			check: func(t *testing.T, obs map[string]any) {
				if _, ok := obs[bash.EnvelopeElidedChars]; ok {
					t.Errorf("the observation elides output that exactly fits: %v", obs)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, structured := bash.Envelope(bash.Observation{Output: c.output, Stderr: c.stderr, Cap: c.cap})
			c.check(t, observation(t, structured))
		})
	}
}

// TestTheTwoStreamEnvelopeNeverOutgrowsTheCap covers the budget over
// every combination of sizes: the characters the observation keeps are
// at most the cap, and a stream that fits in its share is whole.
func TestTheTwoStreamEnvelopeNeverOutgrowsTheCap(t *testing.T) {
	sizes := []int{0, 1, 5, 20, 39, 40, 41, 100}
	caps := []int{1, 2, 10, 20, 40, 41, 100}
	for _, cap := range caps {
		for _, outLen := range sizes {
			for _, errLen := range sizes {
				output := strings.Repeat("x", outLen)
				stderr := strings.Repeat("y", errLen)
				_, structured := bash.Envelope(bash.Observation{Output: output, Stderr: stderr, Cap: cap})
				obs := observation(t, structured)

				kept := len(text(obs, bash.EnvelopeOutput))
				kept += len(text(obs, bash.EnvelopeStderr))
				kept += len(text(obs, bash.EnvelopeOutputHead)) + len(text(obs, bash.EnvelopeOutputTail))
				kept += len(text(obs, bash.EnvelopeStderrHead)) + len(text(obs, bash.EnvelopeStderrTail))
				if kept > cap {
					t.Errorf("cap %d, %d output and %d stderr characters: the observation keeps %d characters: %v",
						cap, outLen, errLen, kept, obs)
				}

				fits := outLen+errLen <= cap
				_, elided := obs[bash.EnvelopeElidedChars]
				if fits && elided {
					t.Errorf("cap %d, %d output and %d stderr characters: the observation elides output that fits: %v",
						cap, outLen, errLen, obs)
				}
				if !fits && !elided {
					t.Errorf("cap %d, %d output and %d stderr characters: the observation claims to keep everything: %v",
						cap, outLen, errLen, obs)
				}
				if fits && (text(obs, bash.EnvelopeOutput) != output || text(obs, bash.EnvelopeStderr) != stderr) {
					t.Errorf("cap %d, %d output and %d stderr characters: the observation is not whole: %v",
						cap, outLen, errLen, obs)
				}
			}
		}
	}
}

// TestTheTwoStreamEnvelopeCutsBetweenCharacters covers the runes: a cut
// never splits a multi-byte character, in either stream.
func TestTheTwoStreamEnvelopeCutsBetweenCharacters(t *testing.T) {
	for _, cap := range []int{5, 10, 11, 17, 40} {
		_, structured := bash.Envelope(bash.Observation{
			Output: strings.Repeat("é", 50),
			Stderr: strings.Repeat("🙂", 50),
			Cap:    cap,
		})
		obs := observation(t, structured)
		for _, key := range []string{
			bash.EnvelopeOutput, bash.EnvelopeStderr,
			bash.EnvelopeOutputHead, bash.EnvelopeOutputTail,
			bash.EnvelopeStderrHead, bash.EnvelopeStderrTail,
		} {
			if got := text(obs, key); !utf8.ValidString(got) {
				t.Errorf("cap %d: the %s splits a character: %q", cap, key, got)
			}
		}
	}
}

// A complete stream without progress updates retains the original wire format.
func TestTheCombinedStreamEnvelopeIsUnchanged(t *testing.T) {
	zero, fail := 0, 3
	cases := []bash.Observation{
		{ExitCode: &zero, Output: "success\n", Cap: 40},
		{ExitCode: &fail, Output: "failure\n", Cap: 40},
		{TimedOut: true, Output: "partial\n", Cap: 40},
		{ExitCode: &zero, Output: strings.Repeat("aé🙂", 50), Cap: 11},
		{Output: "invalid\xff\xc3\xa9", Cap: 5},
		{ExitCode: &zero, Cap: 0},
	}
	rng := rand.New(rand.NewSource(10))
	for i := 0; i < 5000; i++ {
		b := make([]byte, rng.Intn(200))
		rng.Read(b)
		var code *int
		if i%3 != 0 {
			code = &fail
		}
		cases = append(cases, bash.Observation{
			ExitCode: code,
			TimedOut: i%2 == 0,
			Output:   string(b),
			Cap:      1 + rng.Intn(210),
		})
	}
	for i, o := range cases {
		if strings.Contains(o.Output, "\r") || (o.Cap > 0 && utf8.RuneCountInString(o.Output) > o.Cap) {
			continue
		}
		wantText, wantStructured := baselineEnvelope(o)
		text, structured := bash.Envelope(o)
		if text != wantText || string(structured) != string(wantStructured) {
			t.Fatalf("case %d: text=%q want=%q structured=%s want=%s",
				i, text, wantText, structured, wantStructured)
		}
	}
}

// TestATimeoutCarriesTheTimeoutHint covers the hint on a timed-out command:
// it points the model toward running long work in the background, while
// capture truncation keeps TruncationHint.
func TestATimeoutCarriesTheTimeoutHint(t *testing.T) {
	_, structured := bash.Envelope(bash.Observation{
		TimedOut: true,
		Output:   "partial\n",
		Cap:      100,
	})
	if got := text(observation(t, structured), bash.EnvelopeHint); got != bash.TimeoutHint {
		t.Errorf("short timeout hint is %q, want %q", got, bash.TimeoutHint)
	}

	_, structured = bash.Envelope(bash.Observation{
		TimedOut: true,
		Output:   strings.Repeat("x", 100),
		Cap:      40,
	})
	if got := text(observation(t, structured), bash.EnvelopeHint); !strings.Contains(got, bash.TimeoutHint) {
		t.Errorf("elided timeout hint is %q, want %q", got, bash.TimeoutHint)
	}

	_, structured = bash.Envelope(bash.Observation{
		TimedOut:  true,
		Truncated: true,
		Output:    "partial\n",
		Cap:       100,
	})
	obs := observation(t, structured)
	if got := text(obs, bash.EnvelopeHint); got != bash.TruncationHint {
		t.Errorf("truncated timeout hint is %q, want %q", got, bash.TruncationHint)
	}
	if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
		t.Errorf("truncated timeout lacks truncated=true: %v", obs)
	}
}

func TestSignalFieldInEnvelope(t *testing.T) {
	rendered, raw := bash.Envelope(bash.Observation{
		Signal: "SIGKILL",
		Output: "",
		Cap:    100,
	})
	obs := observation(t, raw)
	if got := text(obs, bash.EnvelopeSignal); got != "SIGKILL" {
		t.Errorf("signal is %q, want SIGKILL", got)
	}
	if !strings.Contains(rendered, `"signal": "SIGKILL"`) {
		t.Errorf("rendered envelope %q missing signal field", rendered)
	}

	code := 0
	_, rawNormal := bash.Envelope(bash.Observation{
		ExitCode: &code,
		Output:   "ok\n",
		Cap:      100,
	})
	if _, ok := observation(t, rawNormal)[bash.EnvelopeSignal]; ok {
		t.Errorf("normal exit observation should omit signal")
	}
}

// baselineEnvelope renders a single-stream observation the way bash's
// envelope always has.
func baselineEnvelope(o bash.Observation) (string, json.RawMessage) {
	// A killed process has no exit code, so the field is null.
	var code any
	if o.ExitCode != nil {
		code = *o.ExitCode
	}
	fields := []baselineField{
		{bash.EnvelopeReturncode, code},
		{bash.EnvelopeTimedOut, o.TimedOut},
	}
	fields = append(fields, baselineField{bash.EnvelopeOutput, o.Output})
	if o.TimedOut {
		fields = append(fields, baselineField{bash.EnvelopeHint, bash.TimeoutHint})
	}
	structured := map[string]any{}
	for _, f := range fields {
		structured[f.key] = f.value
	}
	return baselineRender(fields), baselineJSON(structured)
}

// baselineField is one entry of the baseline envelope.
type baselineField struct {
	key   string
	value any
}

// baselineRender formats the baseline envelope.
func baselineRender(fields []baselineField) string {
	var b strings.Builder
	b.WriteString("{")
	for i, f := range fields {
		if i > 0 {
			b.WriteString(", ")
		}
		key, _ := json.Marshal(f.key)
		value, _ := json.Marshal(f.value)
		b.Write(key)
		b.WriteString(": ")
		b.Write(value)
	}
	b.WriteString("}")
	return b.String()
}

func baselineJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// TestACutCaptureEnvelope covers the truncated flag beside the cap: a
// cut capture says so whether or not the cap also elided its middle,
// and its hint is the truncation hint.
func TestACutCaptureEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
		stderr string
		elided bool
	}{
		{name: "fits", output: "abc"},
		{name: "elided", output: strings.Repeat("x", 100), elided: true},
		{name: "with stderr", output: "abc", stderr: "err"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, structured := bash.Envelope(bash.Observation{
				Output:    tc.output,
				Stderr:    tc.stderr,
				Cap:       40,
				Truncated: true,
			})
			obs := observation(t, structured)
			if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
				t.Errorf("the envelope does not say the capture was cut: %v", obs)
			}
			if got := text(obs, bash.EnvelopeHint); !strings.Contains(got, "capture limit") || !strings.Contains(got, "Redirect") {
				t.Errorf("the hint is %q, want the truncation hint", got)
			}
			if _, ok := obs[bash.EnvelopeElidedChars]; ok != tc.elided {
				t.Errorf("elided_chars present = %v, want %v", ok, tc.elided)
			}
		})
	}
}

// TestACutCaptureKeepsADisjointRollingTail covers the envelope with a
// rolling suffix: head comes from the captured prefix, tail from the
// command's actual end, and the hint says the middle was dropped.
func TestACutCaptureKeepsADisjointRollingTail(t *testing.T) {
	_, structured := bash.Envelope(bash.Observation{
		Output:     "prefix-0123456789",
		Truncated:  true,
		OutputTail: "last-error-line\n",
		TotalChars: 100,
		Cap:        20,
	})
	obs := observation(t, structured)
	if got := text(obs, bash.EnvelopeOutputHead); got != "prefix" {
		t.Errorf("output_head is %q, want the prefix", got)
	}
	if got := text(obs, bash.EnvelopeOutputTail); got != "st-error-line\n" {
		t.Errorf("output_tail is %q, want the rolling suffix", got)
	}
	if got := text(obs, bash.EnvelopeHint); got != bash.RollingTailHint(14) {
		t.Errorf("hint is %q, want RollingTailHint(14)", got)
	}
	if got, _ := obs[bash.EnvelopeElidedChars].(float64); got != 80 {
		t.Errorf("elided_chars is %v, want the dropped middle count", got)
	}
	if _, ok := obs[bash.EnvelopeOutput]; ok {
		t.Errorf("the observation kept output whole beside a rolling tail: %v", obs)
	}
}

func TestCRProgressDoesNotCountAsElidedOutput(t *testing.T) {
	// A stream without truncation reports its collapsed length exactly,
	// even when the caller passes a pre-collapse character count.
	raw := "old\rkept"
	_, structured := bash.Envelope(bash.Observation{
		Output:     raw,
		TotalChars: utf8.RuneCountInString(raw),
		Cap:        20,
	})
	obs := observation(t, structured)
	if got := text(obs, bash.EnvelopeOutput); got != "kept" {
		t.Errorf("output is %q, want the collapsed stream", got)
	}
	if _, ok := obs[bash.EnvelopeElidedChars]; ok {
		t.Errorf("collapsed stream reports elision: %v", obs)
	}

	// A truncated stream with a rolling tail keeps the caller's total
	// minus the runes CR collapse removed from the captured ends, so
	// elided_chars counts only the dropped middle.
	_, structured = bash.Envelope(bash.Observation{
		Output:     "old\rkept",
		OutputTail: "progress\rlast",
		TotalChars: 100,
		Truncated:  true,
		Cap:        20,
	})
	obs = observation(t, structured)
	if got := text(obs, bash.EnvelopeOutputHead); got != "kept" {
		t.Errorf("output_head is %q, want the collapsed prefix", got)
	}
	if got := text(obs, bash.EnvelopeOutputTail); got != "last" {
		t.Errorf("output_tail is %q, want the collapsed tail", got)
	}
	if got, _ := obs[bash.EnvelopeElidedChars].(float64); got != 79 {
		t.Errorf("elided_chars is %v, want 79 after removing CR-collapsed runes", got)
	}

	// A truncated prefix with no rolling tail still reports elision from
	// the caller's whole-stream count.
	_, structured = bash.Envelope(bash.Observation{Output: "head", Truncated: true, TotalChars: 100, Cap: 3})
	obs = observation(t, structured)
	if got, _ := obs[bash.EnvelopeElidedChars].(float64); got != 97 {
		t.Errorf("elided_chars is %v, want 97 from TotalChars", got)
	}
}

// TestAShortRollingTailLendsItsShareToThePrefix covers the budget: both
// ends stay within the observation cap, and a short tail lets the prefix
// keep more of its text.
func TestAShortRollingTailLendsItsShareToThePrefix(t *testing.T) {
	_, structured := bash.Envelope(bash.Observation{
		Output:     "prefix-0123456789",
		Truncated:  true,
		OutputTail: "end",
		TotalChars: 50,
		Cap:        16,
	})
	obs := observation(t, structured)
	head := text(obs, bash.EnvelopeOutputHead)
	tail := text(obs, bash.EnvelopeOutputTail)
	if tail != "end" {
		t.Errorf("output_tail is %q, want end", tail)
	}
	if len(head)+len(tail) > 16 {
		t.Errorf("kept %d characters across head %q and tail %q, want at most 16", len(head)+len(tail), head, tail)
	}
	if len(head) != 13 {
		t.Errorf("output_head keeps %d characters, want 13 after the short tail", len(head))
	}
}

// TestACaptureWithTailNeverJoinsDiscontinuousOutput covers the safety
// rule: the envelope names the two ends separately and never fabricates
// a continuous output string.
func TestACaptureWithTailNeverJoinsDiscontinuousOutput(t *testing.T) {
	rendered, structured := bash.Envelope(bash.Observation{
		Output:     "HEAD-END",
		Truncated:  true,
		OutputTail: "TAIL-START",
		TotalChars: 1000,
		Cap:        8,
	})
	if strings.Contains(rendered, `"output":`) {
		t.Errorf("the rendered envelope has a continuous output field: %s", rendered)
	}
	if strings.Contains(rendered, "HEAD-ENDTAIL-START") {
		t.Errorf("the rendered envelope joined discontinuous bytes: %s", rendered)
	}
	obs := observation(t, structured)
	head := text(obs, bash.EnvelopeOutputHead)
	tail := text(obs, bash.EnvelopeOutputTail)
	if head == "" || !strings.HasPrefix("HEAD-END", head) {
		t.Errorf("output_head %q is not a non-empty prefix of HEAD-END", head)
	}
	if tail == "" || !strings.HasSuffix("TAIL-START", tail) {
		t.Errorf("output_tail %q is not a non-empty suffix of TAIL-START", tail)
	}
	if strings.Contains(head, "TAIL") || strings.Contains(tail, "HEAD") {
		t.Errorf("head and tail mixed disjoint bytes: %q / %q", head, tail)
	}
}

// TestAStderrRollingTailCoversTheSeparatelyCapturedStream covers the
// stderr branch: a long stderr with a rolling suffix reports its own
// head and tail, the stderr hint, and the elided middle from the stderr
// character count.
func TestAStderrRollingTailCoversTheSeparatelyCapturedStream(t *testing.T) {
	_, structured := bash.Envelope(bash.Observation{
		Stderr:           "err-prefix-0123456789",
		StderrTail:       "final-stderr-line\n",
		StderrTotalChars: 500,
		Truncated:        true,
		Cap:              20,
	})
	obs := observation(t, structured)
	if got := text(obs, bash.EnvelopeStderrHead); got != "err-pr" {
		t.Errorf("stderr_head is %q, want the captured stderr prefix", got)
	}
	if got := text(obs, bash.EnvelopeStderrTail); got != "l-stderr-line\n" {
		t.Errorf("stderr_tail is %q, want the stderr rolling suffix", got)
	}
	if got := text(obs, bash.EnvelopeHint); got != bash.StderrRollingTailHint(14) {
		t.Errorf("hint is %q, want StderrRollingTailHint(14)", got)
	}
	if got, _ := obs[bash.EnvelopeElidedChars].(float64); got != 480 {
		t.Errorf("elided_chars is %v, want 480 from StderrTotalChars", got)
	}
	if _, ok := obs[bash.EnvelopeStderr]; ok {
		t.Errorf("the observation kept stderr whole beside a rolling tail: %v", obs)
	}
}

// TestABothStreamRollingTailCoversBothPairs covers the both-tail case:
// the hint names output_head/output_tail and stderr_head/stderr_tail.
func TestABothStreamRollingTailCoversBothPairs(t *testing.T) {
	_, structured := bash.Envelope(bash.Observation{
		Output:           "out-prefix-0123456",
		OutputTail:       "out-final-line\n",
		TotalChars:       400,
		Stderr:           "err-prefix-0123456",
		StderrTail:       "err-final-line\n",
		StderrTotalChars: 400,
		Truncated:        true,
		Cap:              20,
	})
	obs := observation(t, structured)
	want := bash.BothRollingTailHint(7, 7)
	if got := text(obs, bash.EnvelopeHint); got != want {
		t.Errorf("hint is %q, want %q", got, want)
	}
	for _, key := range []string{bash.EnvelopeOutputHead, bash.EnvelopeOutputTail, bash.EnvelopeStderrHead, bash.EnvelopeStderrTail} {
		if text(obs, key) == "" {
			t.Errorf("%s is empty: %v", key, obs)
		}
	}
}

func TestElapsedOnlyForSlowCommandsThatDidNotTimeOut(t *testing.T) {
	for _, tc := range []struct {
		elapsed  time.Duration
		timedOut bool
		want     any
	}{
		{30*time.Second - time.Nanosecond, false, nil},
		{30 * time.Second, false, 30.0},
		{42270 * time.Millisecond, false, 42.3},
		{42 * time.Second, true, nil},
	} {
		_, raw := bash.Envelope(bash.Observation{Elapsed: tc.elapsed, TimedOut: tc.timedOut})
		if got := observation(t, raw)["elapsed_s"]; got != tc.want {
			t.Errorf("elapsed_s at %s (timeout %v) = %v; want %v", tc.elapsed, tc.timedOut, got, tc.want)
		}
	}
}

func TestTimeoutDurationSurvivesTruncation(t *testing.T) {
	for timeout, want := range map[time.Duration]string{5 * time.Second: "5s", 2 * time.Minute: "2m00s"} {
		_, raw := bash.Envelope(bash.Observation{TimedOut: true, Timeout: timeout, Output: "prefix", Truncated: true, OutputTail: "tail"})
		hint := text(observation(t, raw), "hint")
		if !strings.Contains(hint, "after "+want) || !strings.Contains(hint, "milliseconds") || !strings.Contains(hint, "output_tail") {
			t.Errorf("timeout %v: %q", timeout, hint)
		}
	}
}

func TestProgressUpdatesCollapseBeforeSharingTheBudget(t *testing.T) {
	_, raw := bash.Envelope(bash.Observation{Output: "first\r\rlast\r\n\r\r\n", Stderr: "10%\r50%\r100%\r", Cap: 10})
	obs := observation(t, raw)
	if obs["output"] != "last\n\n" || obs["stderr"] != "100%" || obs["elided_chars"] != nil {
		t.Errorf("progress updates consumed the budget: %s", raw)
	}
}

func TestOmittedLinesIncludePartialLinesAndUnterminatedEnds(t *testing.T) {
	_, raw := bash.Envelope(bash.Observation{Output: "🦄🦄🦄\n123456789\nabc\ndef\nghi", Cap: 15})
	obs := observation(t, raw)
	if obs["output_head"] != "🦄🦄🦄\n" || obs["output_tail"] != "def\nghi" || obs["elided_chars"] != float64(14) || !strings.Contains(text(obs, "hint"), "lines 2–3 of 5") {
		t.Errorf("wrong line cuts: %s", raw)
	}
	_, raw = bash.Envelope(bash.Observation{Stderr: "x\n" + strings.Repeat("界", 50) + "\ny", Cap: 18})
	obs = observation(t, raw)
	if obs["stderr_head"] != "x\n界界界界" || obs["stderr_tail"] != strings.Repeat("界", 10)+"\ny" || !strings.Contains(text(obs, "hint"), "lines 2–2 of 3") {
		t.Errorf("wrong partial line cuts: %s", raw)
	}
}

func TestCRCollapseAcrossSplitClearsTruncationWhenStreamIsComplete(t *testing.T) {
	_, raw := bash.Envelope(bash.Observation{
		Output:           "AAA\r",
		OutputTail:       "BBB\rCCC\n",
		TotalChars:       12,
		Stderr:           "warn\n",
		StderrTotalChars: 5,
		Truncated:        true,
	})
	obs := observation(t, raw)
	if obs[bash.EnvelopeOutput] != "CCC\n" || obs[bash.EnvelopeStderr] != "warn\n" {
		t.Errorf("unexpected streams: %s", raw)
	}
	if obs[bash.EnvelopeTruncated] != nil || obs[bash.EnvelopeHint] != nil {
		t.Errorf("want no truncation or hint when both streams are complete: %s", raw)
	}

	_, raw = bash.Envelope(bash.Observation{
		Output:           "AAA\r",
		OutputTail:       "BBB\rCCC\n",
		TotalChars:       12,
		Stderr:           "err-head",
		StderrTail:       "err-tail",
		StderrTotalChars: 100,
		Truncated:        true,
	})
	obs = observation(t, raw)
	if obs[bash.EnvelopeOutput] != "CCC\n" {
		t.Errorf("stdout did not collapse across the split: %s", raw)
	}
	if obs[bash.EnvelopeTruncated] != true {
		t.Errorf("want truncated=true while stderr still dropped bytes: %s", raw)
	}
	if !strings.Contains(text(obs, bash.EnvelopeHint), "stderr_tail") {
		t.Errorf("want stderr rolling-tail hint: %s", raw)
	}
}
