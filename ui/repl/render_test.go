package repl

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/chubin/vt10x"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAMessageRendersItsMarkdown covers the replies: a code fence
// reads back as a highlighted block, and the text keeps its shape.
// TestExpandTabsPutsTheTerminalStopsIn covers the tab expansion the
// sanitizer runs: each tab lands on the next multiple of eight,
// counted from the start of its own line.
func TestExpandTabsPutsTheTerminalStopsIn(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"no tabs", "plain words", "plain words"},
		{"at line start", "\tx", "        x"},
		{"mid line", "ab\tx", "ab      x"},
		{"past the first stop", "a\tb\tc", "a       b       c"},
		{"the count restarts at a newline", "ab\ncd\tx", "ab\ncd      x"},
	}
	for _, c := range cases {
		if got := sanitize.ExpandTabs(c.in); got != c.want {
			t.Errorf("%s: sanitize.ExpandTabs(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestAMessageRendersItsMarkdown(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out)
	r.write(r.markdown("# Heading\n\nA paragraph with `code`.\n\n```go\nfunc main() {}\n```\n"))

	rendered := out.String()
	for _, want := range []string{"Heading", "paragraph", "func main()"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the render lacks %q:\n%s", want, rendered)
		}
	}
}

// TestAMessageRendersPlainWithoutATerminal covers the notty path: a
// pipe reads the same words without the ANSI escapes the terminal
// gets.
func TestAMessageRendersPlainWithoutATerminal(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out)
	r.write(r.markdown("# Heading\n\nBody text.\n"))

	rendered := out.String()
	if strings.Contains(rendered, "\x1b[") {
		t.Errorf("the render carries escapes for a pipe:\n%q", rendered)
	}
	if !strings.Contains(rendered, "Heading") || !strings.Contains(rendered, "Body text.") {
		t.Errorf("the render lacks the words:\n%q", rendered)
	}
}

// TestTheToolDecorationTruncatesLongResults covers the tool blocks: a
// long result keeps its head and says how much it cut.
func TestTheToolDecorationTruncatesLongResults(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out)
	r.toolCall("bash", "ls -la\nmore of the summary")
	long := strings.Repeat("line\n", 20)
	r.toolResult("bash", "ok", long, 0)

	rendered := out.String()
	if !strings.Contains(rendered, "⚙ bash") || !strings.Contains(rendered, "ls -la") {
		t.Errorf("the tool call lacks its decoration:\n%s", rendered)
	}
	if strings.Contains(rendered, "more of the summary") {
		t.Errorf("the tool call kept the summary's tail:\n%s", rendered)
	}
	if !strings.Contains(rendered, "+12 more lines") {
		t.Errorf("the tool result does not say what it cut:\n%s", rendered)
	}
	// A short body with the server's own elision count reads the same
	// way: the wire counts characters, so the count says characters.
	r.toolResult("bash", "ok", "one line\n", 4)
	if !strings.Contains(out.String(), "4 characters elided") {
		t.Errorf("the elided count does not read:\n%s", out.String())
	}
}

// TestAFailedResultReadsAsAFailure covers a result that is not ok: it
// names the tool and the outcome.
func TestAFailedResultReadsAsAFailure(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out)
	r.toolResult("bash", "error", "permission denied\n", 0)

	if !strings.Contains(out.String(), "bash: error") {
		t.Errorf("the failure does not name the outcome:\n%s", out.String())
	}
}

// TestTheSettleNamesTheAccounting covers the settle line: the reason,
// the turns and the tokens.
func TestTheSettleNamesTheAccounting(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out)
	r.settle("end_turn", 3, 12300, 1100, "")

	rendered := out.String()
	for _, want := range []string{"end_turn", "3 turn(s)", "12k in", "1.1k out"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the settle lacks %q:\n%s", want, rendered)
		}
	}
}

// TestATruncatedSettleCarriesItsExplanationAsANotice covers the settle
// of a run that hit the output limit: the settle line stands as it is,
// and the explanation is a warning under it. A settle that ended any
// other way writes no warning, whatever its detail says.
func TestATruncatedSettleCarriesItsExplanationAsANotice(t *testing.T) {
	const why = "the response stopped at max_tokens 8192"
	var out bytes.Buffer
	r := newRenderer(&out)
	r.settle(protocol.ReasonOutputTruncated, 1, 64300, 8200, why)

	lines := strings.Split(strings.TrimRight(ansi.Strip(out.String()), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("the settle wrote %d lines, want the settle and the notice:\n%s", len(lines), out.String())
	}
	if !strings.HasPrefix(lines[0], "✓ "+protocol.ReasonOutputTruncated+" · 1 turn(s)") {
		t.Errorf("the settle line is %q", lines[0])
	}
	if lines[1] != "⚠ "+why {
		t.Errorf("the notice is %q, want the warning with %q", lines[1], why)
	}

	out.Reset()
	r.settle(protocol.ReasonOutputTruncated, 1, 64300, 8200, "stopped at \x1b[31mmodel\x1b]0;title\x07 id")
	written := strings.NewReplacer(ansiDim, "", ansiYellow, "", ansiReset, "").Replace(out.String())
	if strings.ContainsAny(written, "\x1b\x07") || !strings.Contains(written, "⚠ stopped at model id") {
		t.Errorf("the notice let a model's escape sequence through:\n%q", out.String())
	}

	out.Reset()
	r.settle("end_turn", 1, 1000, 100, why)
	if strings.Contains(out.String(), why) {
		t.Errorf("a settle that is not truncated carries the notice:\n%s", out.String())
	}
}

func TestLocalFailureSettleCarriesItsCauseAsAWarning(t *testing.T) {
	const cause = "write /tmp/session.jsonl: no space left on device"
	for _, tc := range []struct {
		name   string
		reason string
		text   string
		want   string
	}{
		{"store_error with cause", "store_error", cause, "⚠ " + cause},
		{"store_error empty", "store_error", "", ""},
		{"store_error whitespace", "store_error", " \t\n", ""},
		{"store_error escape only", "store_error", "\x1b[31m\x1b[0m", ""},
		{"store_error sanitized", "store_error", "write \x1b[31mdisk\x1b]0;title\x07 full", "⚠ write disk full"},
		{"hook_error with cause", "hook_error", "hook exited 2", "⚠ hook exited 2"},
		{"tool_fatal with cause", "tool_fatal", "sandbox unavailable", "⚠ sandbox unavailable"},
		{"provider_error hides raw text", "provider_error", "sk-secret", ""},
		{"provider_limit hides raw text", "provider_limit", "sk-secret", ""},
		{"cancelled hides raw text", "cancelled", "sk-secret", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			r := newRenderer(&out)
			r.settle(tc.reason, 1, 100, 20, tc.text)

			lines := strings.Split(strings.TrimRight(ansi.Strip(out.String()), "\n"), "\n")
			if tc.want == "" {
				if len(lines) != 1 {
					t.Fatalf("got %d lines, want only settle line:\n%s", len(lines), out.String())
				}
				return
			}
			if len(lines) != 2 {
				t.Fatalf("got %d lines, want settle line and warning:\n%s", len(lines), out.String())
			}
			if lines[1] != tc.want {
				t.Errorf("warning line = %q, want %q", lines[1], tc.want)
			}
			written := strings.NewReplacer(ansiDim, "", ansiYellow, "", ansiReset, "").Replace(out.String())
			if strings.ContainsAny(written, "\x1b\x07") {
				t.Errorf("escape sequence leaked:\n%q", out.String())
			}
		})
	}
}

// TestTheTranscriptMirrorsWhatWasWritten covers the pager's source:
// everything the renderer wrote is in the transcript, ANSI included.
func TestTheTranscriptMirrorsWhatWasWritten(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out)
	r.notice("a notice")
	r.toolCall("read", "a file")

	if r.transcriptText() != out.String() {
		t.Error("the transcript does not mirror the output")
	}
}

// TestTheClientTokensFormatTheCounts covers the token counts the
// statusline reads.
func TestTheClientTokensFormatTheCounts(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1.0k"},
		// One decimal into the ten-thousands, whole thousands above:
		// the width the footer and the statusline have room for.
		{12300, "12k"},
		{999_949, "999k"},
		{999_950, "999k"},
		{1_000_000, "1.0M"},
		{1_234_567, "1.2M"},
		// The counters accumulate past ten million in long sessions.
		{12_345_678, "12M"},
		{-1, "?"},
	} {
		if got := client.Tokens(tc.n); got != tc.want {
			t.Errorf("client.Tokens(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

// TestAStreamedSequenceNeverReachesTheTerminal covers the sanitizing:
// a delta that carries an escape sequence — an OSC that would rewrite
// the clipboard, a cursor that draws where the repl draws — prints as
// data, and a sequence split across deltas is stripped when its tail
// lands.
func TestAStreamedSequenceNeverReachesTheTerminal(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	r.userPrompt("say hi")

	r.streamDelta("m1", "text", "\x1b]52;c;"+"QUJD"+"\x07clipboard"+"\x1b[2Jcleared")
	out.Reset()
	r.streamDelta("m1", "text", "safe"+"\x1b[2J"+"text")
	r.paintPending()
	if strings.Contains(out.String(), "\x1b[2J") {
		t.Errorf("the terminal was told to erase:\n%q", out.String())
	}
	if !strings.Contains(plain(out.String()), "safetext") {
		t.Errorf("the data did not print:\n%q", plain(out.String()))
	}

	// A sequence split across deltas: the head is held pending, and
	// the tail strips the whole sequence when it lands. Glamour paints
	// its own 256-colour escapes, so the check names the sequence the
	// model sent rather than any escape at all.
	out.Reset()
	r.finish()
	r.streamDelta("m1", "text", "half \x1b[3")
	if strings.Contains(out.String(), "\x1b[31") {
		t.Errorf("the pending head leaked:\n%q", out.String())
	}
	r.streamDelta("m1", "text", "1mrest")
	r.paintPending()
	if strings.Contains(out.String(), "\x1b[31m") {
		t.Errorf("the split sequence reached the terminal:\n%q", out.String())
	}
	if !strings.Contains(plain(out.String()), "half rest") {
		t.Errorf("the data did not print around the split:\n%q", plain(out.String()))
	}
}

// TestASplitOSCStaysData covers the OSC branch of the sequence check: a
// sequence cut before its terminator is held, and the delta that
// completes it strips the whole sequence whether it ends with BEL or ST.
func TestASplitOSCStaysData(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	r.userPrompt("say hi")

	// Cut before the BEL: the head is held, not printed.
	r.streamDelta("m1", "text", "keep \x1b]0;window title")
	if strings.Contains(out.String(), "window title") {
		t.Errorf("the unfinished sequence printed:\n%q", out.String())
	}
	r.streamDelta("m1", "text", "\x07tail")
	r.paintPending()
	if strings.Contains(out.String(), "window title") {
		t.Errorf("the completed sequence reached the terminal:\n%q", out.String())
	}
	if !strings.Contains(plain(out.String()), "keep tail") {
		t.Errorf("the data around the sequence did not print:\n%q", plain(out.String()))
	}

	// The same with the ST terminator, cut between the ESC and the
	// backslash.
	out.Reset()
	r.finish()
	r.streamDelta("m1", "text", "keep \x1b]0;title\x1b")
	if strings.Contains(out.String(), "title") {
		t.Errorf("the unfinished ST sequence printed:\n%q", out.String())
	}
	r.streamDelta("m1", "text", "\\tail")
	r.paintPending()
	if strings.Contains(out.String(), "title") {
		t.Errorf("the ST sequence reached the terminal:\n%q", out.String())
	}
	if !strings.Contains(plain(out.String()), "keep tail") {
		t.Errorf("the data around the ST sequence did not print:\n%q", plain(out.String()))
	}
}

// TestAnEndlessEscapeIsDropped covers the bound on the held tail: a
// delta stream is under the server's control, so an escape that never
// terminates must not grow the buffer for the life of the run.
func TestAnEndlessEscapeIsDropped(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	r.userPrompt("say hi")

	r.streamDelta("m1", "text", "before \x1b]"+strings.Repeat("x", maxPending*4))
	if n := len(r.pending); n > maxPending {
		t.Fatalf("the held tail is %d bytes, want at most %d", n, maxPending)
	}
	r.streamDelta("m1", "text", "after")
	r.paintPending()
	if !strings.Contains(plain(out.String()), "after") {
		t.Errorf("the stream stopped after the endless escape:\n%q", plain(out.String()))
	}
}

// TestATerminalWithoutALayoutStillReadsRows covers a terminal whose
// footer could not be built: the transcript still reads rows — bare
// line feeds gain their carriage return, and each row starts at
// column zero — instead of staircasing up the screen.
func TestATerminalWithoutALayoutStillReadsRows(t *testing.T) {
	var out bytes.Buffer
	newTR := func(wrap int) (*glamour.TermRenderer, error) {
		return glamour.NewTermRenderer(glamour.WithStandardStyle("dark"), glamour.WithWordWrap(wrap))
	}
	tr, err := newTR(78)
	if err != nil {
		t.Fatal(err)
	}
	r := &renderer{out: &out, wrap: 78, width: 80, term: true, newTR: newTR, tr: tr}

	r.userPrompt("look")

	drawn := out.String()
	for i := 0; i < len(drawn); i++ {
		if drawn[i] == '\n' && (i == 0 || drawn[i-1] != '\r') {
			t.Fatalf("a bare line feed staircased the transcript:\n%q", drawn)
		}
	}
	if !strings.HasPrefix(drawn, "\r") {
		t.Errorf("the row did not start at column zero:\n%q", drawn)
	}
	if !strings.Contains(drawn, "look") {
		t.Errorf("the prompt never read:\n%q", drawn)
	}
}

// nonStylingEscape returns the escape sequences in s that do not set a
// graphic rendition. Every one of them would tell the terminal to do
// something other than paint text.
func nonStylingEscape(s string) []string {
	var found []string
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			continue
		}
		if i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] >= '0' && s[j] <= ';' {
				j++
			}
			if j < len(s) && s[j] == 'm' {
				i = j
				continue
			}
			found = append(found, s[i:min(j+1, len(s))])
			i = j
			continue
		}
		found = append(found, s[i:min(i+2, len(s))])
		i++
	}
	return found
}

// controlBytes returns the C0 controls, DEL and C1 controls in s — as a
// byte or as the UTF-8 code point that names it. A terminal obeys these
// rather than printing them. Newline, tab and the escape byte are not
// controls here: nonStylingEscape reads what the escape opens.
func controlBytes(s string) []string {
	var found []string
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		// A byte that is no rune is the raw form of a C1 control.
		stray := size == 1 && s[i] >= 0x80
		if stray || (r != '\n' && r != '\t' && r != 0x1b && unicode.IsControl(r)) {
			found = append(found, fmt.Sprintf("%q", s[i:i+size]))
		}
		i += size
	}
	return found
}

// TestCharacterReferencesDecodeToNoEscape covers the decode the renderer
// does after the stream's strip: an entity that names ESC or BEL must
// not reach the terminal as the byte it names, and the words around it
// still render.
func TestCharacterReferencesDecodeToNoEscape(t *testing.T) {
	r := aTerminal(t, io.Discard, 40)
	for _, tc := range []struct{ name, source string }{
		{"a reset", "before &#27;c after"},
		{"a clipboard write", "before &#x1b;]52;c;aGk=&#7; after"},
		// A private marker makes `m` another command: CSI > 4;2 m sets
		// the terminal's keyboard mode, and CSI ? 4 m asks it to reply.
		{"a keyboard mode in a code span", "before `&#27;[>4;2m` after"},
		{"a mode query", "before &#27;&#91;?4m after"},
		// The remaining private markers, written as entities: < and =.
		{"a private marker less than", "before &#27;[&lt;5m after"},
		{"a private marker equals", "before &#27;[&#61;5m after"},
		// More parameters than a parser holds.
		{"an overlong styling sequence", "before `&#27;[" + strings.Repeat("1;", 33) + "1m` after"},
	} {
		out := r.markdown(tc.source)
		if got := nonStylingEscape(out); len(got) > 0 {
			t.Errorf("%s: the render hands the terminal %q:\n%q", tc.name, got, out)
		}
		if got := controlBytes(out); len(got) > 0 {
			t.Errorf("%s: the render carries the control byte(s) %v:\n%q", tc.name, got, out)
		}
		for _, want := range []string{"before", "after"} {
			if !strings.Contains(plain(out), want) {
				t.Errorf("%s: the words around the escape did not render:\n%q", tc.name, plain(out))
			}
		}
	}
}

// TestControlBytesStayOutOfTheRenderedText covers the controls the strip
// leaves behind: a carriage return, a backspace, a bell, a raw C1 byte
// and the UTF-8 code point that names the same C1 control. Neither the
// rendered text nor the plain one prints them. The tab is the one control
// the filter keeps: it lays the rows out, so it survives where the others
// go.
func TestControlBytesStayOutOfTheRenderedText(t *testing.T) {
	source := "one\t\r two\b three\a four\u009b5m five\x9b6m six\u007f seven"
	for _, branch := range []struct {
		name string
		r    *renderer
	}{
		{"rendered", aTerminal(t, io.Discard, 40)},
		{"plain", newRenderer(io.Discard)},
	} {
		out := branch.r.markdown(source)
		if got := nonStylingEscape(out); len(got) > 0 {
			t.Errorf("%s: the text hands the terminal %q:\n%q", branch.name, got, out)
		}
		if got := controlBytes(out); len(got) > 0 {
			t.Errorf("%s: the text carries the control byte(s) %v:\n%q", branch.name, got, out)
		}
		// A tab in the source renders expanded to its stop — the
		// markdown pre-pass takes the whole line, tab included — so the
		// gap the words straddle is spaces now, and the words survive it.
		if !strings.Contains(plain(out), "one      two") {
			t.Errorf("%s: the tab's gap did not survive the render:\n%q", branch.name, plain(out))
		}
		for _, want := range []string{"one", "seven"} {
			if !strings.Contains(plain(out), want) {
				t.Errorf("%s: the words around the controls did not render:\n%q", branch.name, plain(out))
			}
		}
	}
}

// TestTheStyledRenderKeepsItsStyling covers the other side of the filter:
// glamour paints with SGR sequences, and a render that carries nothing
// the filter drops comes back byte for byte — a heading, a fence and bold
// text keep the styling they were painted with.
func TestTheStyledRenderKeepsItsStyling(t *testing.T) {
	source := "# Heading\n\nA **bold** paragraph.\n\n```go\nfunc main() {}\n```\n"
	r := aTerminal(t, io.Discard, 40)
	out := r.markdown(source)

	painted, err := r.tr.Render(source)
	if err != nil {
		t.Fatal(err)
	}
	if out != painted {
		t.Errorf("the filter changed a render that carries only styling:\n got %q\nwant %q", out, painted)
	}
	if !strings.Contains(out, "\x1b[") {
		t.Errorf("the render lost its styling:\n%q", out)
	}
}

// TestAResizeKeepsThePaletteResolvedAtConstruction covers the style's
// one resolution. The terminal's own palette is the answer to a question
// asked of the terminal — an OSC 11 query and a cursor report — and the
// reply arrives on the input the line editor is reading. The renderer
// therefore resolves the style once, when it is built, and every width
// change afterwards rebuilds the markdown renderer in that same style.
func TestAResizeKeepsThePaletteResolvedAtConstruction(t *testing.T) {
	var out bytes.Buffer
	l := aLayout(t, &out, 40, 12)
	r := &renderer{out: &out, term: true, layout: l, width: 40, wrap: 38}
	asked := 0
	r.armPalette(func() string { asked++; return styles.DarkStyle })
	tr, err := r.newTR(r.wrap)
	if err != nil {
		t.Fatalf("building the markdown renderer: %v", err)
	}
	r.tr = tr
	live := 40
	r.liveWidth = func() int { return live }

	out.Reset()
	for _, width := range []int{20, 30, 41, 40} {
		r.rewrap(width)
		// The stream sees the width first and rebuilds the renderer
		// itself; the resize then finds nothing left to lay out.
		live = width + 1
		r.stalledNow()
		r.resize(width, 12, 1)
	}
	if asked != 1 {
		t.Errorf("the palette was asked for %d time(s) across the width changes, want once at construction", asked)
	}
	drawn := out.String()
	for _, query := range []string{"\x1b]11;", "\x1b[6n"} {
		if strings.Contains(drawn, query) {
			t.Fatalf("a width change asked the terminal %q again:\n%q", query, drawn)
		}
	}
	// The markdown still renders in the style the renderer was built
	// with: a style resolved against a writer that is no terminal comes
	// back plain, and the resized renderer would have lost its styling.
	if painted := r.markdown("a **bold** word"); !strings.Contains(painted, "\x1b[") {
		t.Errorf("the resized renderer lost its palette:\n%q", painted)
	}

	// A writer that is not a terminal has no palette to ask about: it
	// resolves none, and a width change keeps its text plain.
	var pipe bytes.Buffer
	pr := newRenderer(&pipe)
	pr.rewrap(40)
	pr.write(pr.markdown("# Heading\n\nBody text.\n"))
	if strings.Contains(pipe.String(), "\x1b[") {
		t.Errorf("the pipe's render carries escapes after a width change:\n%q", pipe.String())
	}
}

func TestHeightOnlyResizeStallsLivePaint(t *testing.T) {
	var out bytes.Buffer
	l := aLayout(t, &out, 40, 12)
	r := &renderer{out: &out, term: true, layout: l, width: 40, wrap: 38}
	l.getSize = func() (int, int, bool) { return 40, 8, true }

	if !r.stallIfResized() {
		t.Fatal("height-only resize did not stall live paint")
	}
	if !r.block.stalled {
		t.Fatal("height-only resize did not latch r.block.stalled")
	}
}

func TestClearStallResumesPaintingAndFlushesParkedSegments(t *testing.T) {
	var out bytes.Buffer
	l := aLayout(t, &out, 40, 12)
	r := &renderer{out: &out, term: true, layout: l, width: 40, wrap: 38}
	r.streamDelta("m1", "thinking", "first thought")
	r.stallForResize()
	r.streamDelta("m1", "text", "reply after stall")
	if !r.block.stalled {
		t.Fatal("expected renderer to be stalled")
	}
	if len(r.live.parked) != 1 {
		t.Fatalf("expected 1 parked segment while stalled, got %d", len(r.live.parked))
	}

	out.Reset()
	r.clearStall()
	if r.block.stalled {
		t.Fatal("clearStall left r.block.stalled set")
	}
	if len(r.live.parked) != 0 {
		t.Fatalf("clearStall left %d parked segment(s)", len(r.live.parked))
	}
	if got := l.transcriptText() + "\n" + strings.Join(l.previewRows, "\n"); !strings.Contains(got, "first thought") || !strings.Contains(got, "reply after stall") {
		t.Fatalf("clearStall lost buffered stream text:\n%s", got)
	}
}

func TestTheResizeBurstKeepsTheWholeStreamOnScreen(t *testing.T) {
	vt := vt10x.New(vt10x.WithSize(40, 12))
	l := aLayout(t, vt, 40, 12)
	l.getSize = func() (int, int, bool) {
		cols, rows := vt.Size()
		return cols, rows, true
	}
	r := &renderer{out: vt, term: true, layout: l, width: 40, wrap: 38}
	// The renderer here carries no glamour term renderer, so markdown
	// takes its plain fallback and the rows are word-wrapped by the
	// layout's own wrapRows (the two-pass ansi.Wordwrap/ansi.Hardwrap
	// wrap this PR changed): no word splits across a row.
	r.armPalette(func() string { return styles.DarkStyle })

	// The thought streams while a drag crosses the terminal: the deltas
	// paint, the winches stall the paint, the parked text waits for the
	// rebuild the debounce settles on — and the run settles first, so
	// the seal runs with the stall still latched and the pane already
	// large. The screen must still hold the whole stream at the size
	// the drag ended on.
	for i := 0; i < 24; i++ {
		r.streamDelta("m1", "thinking", "thought"+itoa(i)+"| ")
		if i%4 == 3 {
			r.paintPending()
		}
		if i == 11 {
			r.stallForResize()
		}
	}
	vt.Resize(60, 20)
	r.streamDelta("m1", "thinking", "and it settles.")
	r.finish()

	screen := vt.String()
	for i := 0; i < 24; i++ {
		marker := "thought" + itoa(i) + "|"
		if n := strings.Count(screen, marker); n != 1 {
			t.Fatalf("%q shows %d time(s) after the burst:\n%s", marker, n, screen)
		}
	}
}

// TestASealedStallLaysTheTailOutAtTheLiveWidth covers the seal-time
// width adoption: the stall is latched through stallForResize, which
// reads no width, so the renderer's width stays stale while the
// terminal moves; the run then settles before the debounced rebuild,
// and the seal's write is the block's last paint. The body must lay
// out at the live width, or the rows wrap at the stale one and the
// pane scrolls the head off the region.
func TestASealedStallLaysTheTailOutAtTheLiveWidth(t *testing.T) {
	vt := vt10x.New(vt10x.WithSize(40, 12))
	l := aLayout(t, vt, 40, 12)
	l.getSize = func() (int, int, bool) {
		cols, rows := vt.Size()
		return cols, rows, true
	}
	live := 40
	r := &renderer{out: vt, term: true, layout: l, width: 40, wrap: 38}
	r.liveWidth = func() int { return live }
	r.armPalette(func() string { return styles.DarkStyle })

	// The stream paints, the stall latches on the winch alone, and the
	// terminal grows while the paint is stopped: no width adoption has
	// run when the seal arrives.
	for i := 0; i < 12; i++ {
		r.streamDelta("m1", "thinking", "thought"+itoa(i)+"| ")
		if i%4 == 3 {
			r.paintPending()
		}
	}
	r.stallForResize()
	vt.Resize(60, 20)
	live = 60
	r.streamDelta("m1", "thinking", "and it settles.")
	r.finish()

	// Every word shows once, laid out at the live width: two words to
	// the row would mean the seal wrapped at the stale width.
	screen := vt.String()
	for i := 0; i < 12; i++ {
		marker := "thought" + itoa(i) + "|"
		if n := strings.Count(screen, marker); n != 1 {
			t.Fatalf("%q shows %d time(s) after the seal:\\n%s", marker, n, screen)
		}
	}
}
