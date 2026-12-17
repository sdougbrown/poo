package tui

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sdougbrown/poo/wire/protocol"
)

// fakeTerminal is a terminal that answers the startup queries from a script:
// the bytes it sends back once the queries arrive. One with no script never
// answers, the way a tmux that swallows the queries does not.
type fakeTerminal struct {
	answers string
	r       *io.PipeReader
	w       *io.PipeWriter
	mu      sync.Mutex
	asked   strings.Builder
}

func newFakeTerminal(answers string) *fakeTerminal {
	r, w := io.Pipe()
	return &fakeTerminal{answers: answers, r: r, w: w}
}

func (f *fakeTerminal) Read(p []byte) (int, error) { return f.r.Read(p) }

func (f *fakeTerminal) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.asked.Write(p)
	f.mu.Unlock()
	if f.answers != "" {
		go func() { _, _ = f.w.Write([]byte(f.answers)) }()
	}
	return len(p), nil
}

// Cancel ends the read the way a cancel reader does.
func (f *fakeTerminal) Cancel() bool {
	_ = f.w.Close()
	return true
}

func (f *fakeTerminal) written() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked.String()
}

// fakeClock is a clock that moves only when a test advances it. armed says a
// wait has started on it.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
	armed   chan time.Duration
}

type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), armed: make(chan time.Duration, 8)}
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, clockWaiter{at: c.now.Add(d), ch: ch})
	c.armed <- d
	return ch
}

// advance moves the clock and fires the waiters it passes.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.now) {
			w.ch <- c.now
			continue
		}
		kept = append(kept, w)
	}
	c.waiters = kept
}

// env is an environment a test spells.
type env map[string]string

func (e env) get(key string) string { return e[key] }

// probe runs the startup queries against a fake terminal, and fails the test
// if they outlive a bound no healthy run comes near.
func probe(t *testing.T, a *adapter, term *fakeTerminal, clk clock) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		a.ask(term, term, clk)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the queries never finished")
	}
}

// TestTmuxPassthroughWrapsTheTitleAndTheClipboard pins the bytes tmux's
// passthrough takes: ESC P tmux;, the sequence with every ESC doubled, ESC \.
// Outside tmux the sequences go as they are.
func TestTmuxPassthroughWrapsTheTitleAndTheClipboard(t *testing.T) {
	plain, tmux := &adapter{}, &adapter{tmux: true}
	for _, tc := range []struct {
		name, got, want string
	}{
		{"title", plain.title("poo"), "\x1b]2;poo\x07"},
		{"title in tmux", tmux.title("poo"), "\x1bPtmux;\x1b\x1b]2;poo\x07\x1b\\"},
		{"clipboard", plain.clipboard("hi"), "\x1b]52;c;aGk=\x07"},
		{"clipboard in tmux", tmux.clipboard("hi"), "\x1bPtmux;\x1b\x1b]52;c;aGk=\x07\x1b\\"},
		{"every ESC in tmux", tmux.passthrough("\x1b]2;x\x1b\\"), "\x1bPtmux;\x1b\x1b]2;x\x1b\x1b\\\x1b\\"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: wrote %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestCopyingTheLastReplyGoesThroughTmux covers the palette's copy: the newest
// reply reaches the clipboard through the passthrough, not as a bare OSC 52
// tmux would keep for itself.
func TestCopyingTheLastReplyGoesThroughTmux(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.term = &adapter{tmux: true}
	m.transcript.delta("", "m1", "an older reply")
	m.transcript.user("again")
	m.transcript.delta("", "m2", "hi")

	press(t, m, "ctrl+p")
	typeText(t, m, "copy")
	cmd := press(t, m, "enter")
	if cmd == nil {
		t.Fatal("copying wrote nothing")
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("copying returned %T, want the raw sequence", cmd())
	}
	if want := "\x1bPtmux;\x1b\x1b]52;c;aGk=\x07\x1b\\"; raw.Msg != want {
		t.Errorf("copying wrote %q, want %q", raw.Msg, want)
	}
}

// TestCopyingWithNoReplyWritesNothing covers the copy's empty side: a
// transcript with no assistant block writes no clipboard sequence — an empty
// OSC 52 would overwrite the person's clipboard with nothing — and says so
// instead.
func TestCopyingWithNoReplyWritesNothing(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.term = &adapter{tmux: true}
	m.transcript.user("a prompt with no answer yet")

	press(t, m, "ctrl+p")
	typeText(t, m, "copy")
	if cmd := press(t, m, "enter"); cmd != nil {
		t.Fatalf("copying with no reply returned %v, want nothing written", cmd)
	}
	if frame := screenText(m); !strings.Contains(frame, "no reply to copy") {
		t.Errorf("the screen does not say why nothing was copied:\n%s", frame)
	}
}

// TestASilentTerminalFallsBackAtTheTimeout covers a terminal that never
// answers: the queries wait out the timeout on the clock and not a moment
// less, then every feature falls back.
func TestASilentTerminalFallsBackAtTheTimeout(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkSilentTerminal(t, env{"TERM": "xterm-256color"}, 50*time.Millisecond)
		})
	})
	t.Run("ssh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checkSilentTerminal(t, env{"TERM": "xterm-256color", "SSH_CONNECTION": "remote"}, 150*time.Millisecond)
		})
	})
}

func checkSilentTerminal(t *testing.T, environment env, timeout time.Duration) {
	t.Helper()
	a := newAdapter(environment.get, false)
	term, clk := newFakeTerminal(""), newFakeClock()
	done := make(chan struct{})
	go func() {
		a.ask(term, term, clk)
		close(done)
	}()

	wait := <-clk.armed
	if wait != timeout {
		t.Errorf("terminal query deadline = %s, want %s", wait, timeout)
	}
	clk.advance(wait - time.Millisecond)
	synctest.Wait()
	select {
	case <-done:
		t.Fatal("the queries gave up before the timeout")
	default:
	}
	clk.advance(time.Millisecond)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the queries outlived the timeout")
	}

	var want strings.Builder
	for _, q := range a.queries {
		want.WriteString(q.seq)
		if q.answer != "" || q.confirmed || q.relay != nil {
			t.Errorf("%s: answered %q confirmed=%v with nothing said", q.name, q.answer, q.confirmed)
		}
		if q.name != deviceAttributes && !strings.HasPrefix(q.effect, "fallback: ") {
			t.Errorf("%s: %q, want its fallback", q.name, q.effect)
		}
	}
	if got := term.written(); got != want.String() || !strings.HasSuffix(got, ansi.RequestPrimaryDeviceAttributes) {
		t.Errorf("the terminal was asked %q, want %q ending in the device attributes request", got, want.String())
	}
}

// TestTheTerminalThatConfirmsEverything covers the answers that turn features
// on: a terminal that answers every query confirms all three, the report says
// so for each, and the run loop is told what the renderer reads — the mode
// report and the truecolor capability beside the title.
func TestTheTerminalThatConfirmsEverything(t *testing.T) {
	a := newAdapter(env{"TERM": "xterm-256color"}.get, false)
	// Kitty grants flag 1, synchronized output is recognized and off, the
	// termcap names RGB, and the device attributes end the wait.
	term := newFakeTerminal("\x1b[?1u\x1b[?2026;2$y\x1bP1+r524742=31\x1b\\\x1b[?1;2;4c")
	probe(t, a, term, newFakeClock())

	var out bytes.Buffer
	a.report(&out)
	for _, want := range []string{
		"on: kitty keyboard protocol",
		"on: synchronized output",
		"on: 24-bit color",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not say %q:\n%s", want, out.String())
		}
	}

	batch, ok := a.startup("poo")().(tea.BatchMsg)
	if !ok {
		t.Fatal("startup is not a batch")
	}
	var told []tea.Msg
	for _, cmd := range batch {
		told = append(told, cmd())
	}
	wantTold := []tea.Msg{
		tea.RawMsg{Msg: "\x1b]2;poo\x07"},
		tea.ModeReportMsg{Mode: ansi.ModeSynchronizedOutput, Value: ansi.ModeReset},
		tea.CapabilityMsg{Content: "RGB"},
	}
	if len(told) != len(wantTold) {
		t.Fatalf("the run loop was told %#v, want %#v", told, wantTold)
	}
	for i := range told {
		if told[i] != wantTold[i] {
			t.Errorf("the run loop was told %#v, want %#v", told[i], wantTold[i])
		}
	}
}

// TestTheDoctorUnderTmux covers the report a person reads inside tmux over
// ssh, and the run loop it describes: the device attributes answer ends the
// wait with the clock never moving, the queries it overtook fall back, and the
// one answer that confirmed a feature is the one the run loop is told.
func TestTheDoctorUnderTmux(t *testing.T) {
	a := newAdapter(env{"TERM": "tmux-256color", "TMUX": "/tmp/tmux-1000/default,1234,0", "SSH_CONNECTION": "192.0.2.1 50000 192.0.2.2 22"}.get, false)
	// tmux reports synchronized output recognized and off, then its device
	// attributes; it answers neither the keyboard nor the truecolor query.
	term := newFakeTerminal("\x1b[?2026;2$y\x1b[?1;2;4c")
	probe(t, a, term, newFakeClock())

	var out bytes.Buffer
	a.report(&out)
	want := `terminal: TERM=tmux-256color
tmux: TMUX is set: the title and the clipboard go through tmux passthrough
  tmux drops them unless allow-passthrough is on
mouse: not captured (--mouse=false)
attachments: a pasted path to a file on this machine attaches it; one outside the working directory is copied into attachments/
  SSH_CONNECTION is set: a file dragged in from the machine you ssh from is not here, so its path pastes as text
queries: shared timeout 150ms
  query                asked                  answer  result
  keyboard protocol    "\x1b[?u"              none    fallback: legacy key encoding
  synchronized output  "\x1b[?2026$p"         reset   on: synchronized output
  truecolor            "\x1bP+q524742\x1b\\"  none    fallback: the colors $TERM and $COLORTERM name
  device attributes    "\x1b[c"               1;2;4   the terminal answers queries
`
	if out.String() != want {
		t.Errorf("the report is\n%s\nwant\n%s", out.String(), want)
	}

	batch, ok := a.startup("poo")().(tea.BatchMsg)
	if !ok {
		t.Fatal("startup is not a batch")
	}
	var told []tea.Msg
	for _, cmd := range batch {
		told = append(told, cmd())
	}
	wantTold := []tea.Msg{
		tea.RawMsg{Msg: "\x1bPtmux;\x1b\x1b]2;poo\x07\x1b\\"},
		tea.ModeReportMsg{Mode: ansi.ModeSynchronizedOutput, Value: ansi.ModeReset},
	}
	if len(told) != len(wantTold) {
		t.Fatalf("the run loop was told %#v, want %#v", told, wantTold)
	}
	for i := range told {
		if told[i] != wantTold[i] {
			t.Errorf("the run loop was told %#v, want %#v", told[i], wantTold[i])
		}
	}
}

// TestCopySlashCopiesTheLastReplysMarkdown covers /copy: the clipboard gets
// the reply's markdown source, not the rows it drew as, and a session with no
// reply writes nothing and says so.
func TestCopySlashCopiesTheLastReplysMarkdown(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	delta := func(run, kind, text string) {
		m.event(protocol.Event{Type: "message.delta", Payload: map[string]any{
			"run_id": run, "message_id": "m1", "kind": kind, "text": text,
		}})
	}
	settle := func(run string) {
		m.event(protocol.Event{Type: "run.settled", Payload: map[string]any{"run_id": run, "reason": "end_turn"}})
	}
	assertCopy := func(want string) {
		t.Helper()
		typeText(t, m, "/copy")
		cmd := press(t, m, "enter")
		if cmd == nil {
			t.Fatal("copying wrote nothing")
		}
		msg := cmd()
		raw, ok := msg.(tea.RawMsg)
		if !ok || raw.Msg != m.term.clipboard(want) {
			t.Errorf("/copy returned %#v, want clipboard for %q (%q)", msg, want, m.term.clipboard(want))
		}
	}
	delta("first", "text", "# Plan\n\n")
	m.event(protocol.Event{Type: "tool.call", Payload: map[string]any{
		"run_id": "first", "handle": "call-1", "tool": "lookup", "summary": "finding details",
	}})
	delta("first", "text", "run `go test` now\n")
	settle("first")
	assertCopy("# Plan\n\nrun `go test` now")

	delta("second", "thinking", "working")
	settle("second")
	assertCopy("# Plan\n\nrun `go test` now")

	delta("third", "text", "**New** reply")
	assertCopy("**New** reply")

	delta("fourth", "text", "Reply without a preceding settle")
	assertCopy("Reply without a preceding settle")

	if prompts := server.promptsSent(); len(prompts) != 0 {
		t.Errorf("the copy reached the session as %q", prompts)
	}
}

// TestCopySlashWithNoReplyWritesNothing covers the copy's empty side: a
// transcript with no assistant block writes no clipboard sequence, and says
// so instead.
func TestCopySlashWithNoReplyWritesNothing(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)
	m.transcript.user("a prompt with no answer yet")

	typeText(t, m, "/copy")
	if cmd := press(t, m, "enter"); cmd != nil {
		t.Fatalf("copying with no reply returned %v, want nothing written", cmd)
	}
	if frame := screenText(m); !strings.Contains(frame, "no reply to copy") {
		t.Errorf("the screen does not say why nothing was copied:\n%s", frame)
	}
}
