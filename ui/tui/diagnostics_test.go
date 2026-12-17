package tui

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestTheServersStartupDiagnosticsDrawInOrder covers the writer the server's
// stderr lands in. A session that opens slowly writes its diagnostics before
// the interface has a loop to draw them in: the write must not wait for that
// loop, and the lines must still reach the interface as rows, in the order the
// server wrote them, with the text sanitized the same as its wire text.
func TestTheServersStartupDiagnosticsDrawInOrder(t *testing.T) {
	m, sess := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)

	// The server writes its first diagnostics, and the line its pipe ended
	// without, before the interface runs.
	sess.diags.Write([]byte("provider failed: \x1b]52;c;x\x07pasted\nretrying\n"))
	sess.diags.Write([]byte("half a line"))
	sess.diags.Flush()

	// The interface drains from its own loop. A writer that handed the line
	// to the program here would wait for a loop that was not reading yet.
	deliverDiagnostics(t, m)

	frame := screenText(m)
	if strings.Contains(frame, "\x1b]") {
		t.Errorf("the frame kept an escape sequence the server wrote:\n%q", frame)
	}
	last := -1
	for _, line := range []string{"provider failed", "retrying", "half a line"} {
		i := strings.Index(frame, line)
		if i < 0 {
			t.Fatalf("the frame never drew %q:\n%s", line, frame)
		}
		if i < last {
			t.Fatalf("the frame drew %q out of the order the server wrote it:\n%s", line, frame)
		}
		last = i
	}
}

// TestALineQueuedBehindABatchIsNotLost covers the wake the drain leaves
// behind. The wake carries no line of its own, so a batch taken whole can
// leave the next wake with nothing under it: a drain that gave up on an empty
// wake would end the chain, and every line after it would stay in the queue
// with no reader.
func TestALineQueuedBehindABatchIsNotLost(t *testing.T) {
	diags := newDiagnostics()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	diags.Write([]byte("first\n"))

	// The token is taken and the batch it announced is claimed, and then a
	// line lands: the write leaves its own token behind it.
	<-diags.queued
	taken := func() []string {
		diags.mu.Lock()
		defer diags.mu.Unlock()
		return diags.take()
	}()
	if len(taken) != 1 {
		t.Fatalf("the claimed batch is %q, want the one line", taken)
	}
	diags.Write([]byte("second\n"))

	// The drain in flight finds an empty queue under a live token. It must
	// wait for the line that token stands for rather than ending the chain.
	drain := diags.drain(ctx)
	msg, ok := collect(t, drain)
	if !ok {
		t.Fatal("the line queued behind the batch was never delivered")
	}
	if got := strings.Join(msg.lines, "|"); got != "second" {
		t.Errorf("the drain delivered %q, want the second line", got)
	}
}

// TestADiagnosticHoldsItsPlaceWhileAReplyStreams covers a line that lands
// mid-reply. A notice ends the stream the transcript is writing, and the
// deltas after it open a new reply, so a line drawn in the middle would cut
// the reply in two and render each half on its own.
func TestADiagnosticHoldsItsPlaceWhileAReplyStreams(t *testing.T) {
	m, sess := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)

	m.Update(eventMsg{event: protocolEvent("message.delta", map[string]any{"kind": "text", "message_id": "m1", "run_id": "r1", "text": "the first para"})})

	before := len(m.transcript.blocks)
	sess.diags.Write([]byte("the server logged something\n"))
	deliverDiagnostics(t, m)
	if len(m.transcript.blocks) != before {
		t.Fatal("a diagnostic was drawn into the reply, splitting it")
	}

	// The reply's next delta still extends the reply it started.
	m.Update(eventMsg{event: protocolEvent("message.delta", map[string]any{"kind": "text", "message_id": "m1", "run_id": "r1", "text": " and the second"})})
	if got := len(m.transcript.blocks); got != before {
		t.Errorf("the reply after the diagnostic opened %d more blocks, want none", got-before)
	}
	if frame := screenText(m); !strings.Contains(ansi.Strip(frame), "the first para and the second") {
		t.Errorf("the reply did not stream as one block:\n%s", frame)
	}

	// Once the run settles, the held lines go up.
	m.Update(eventMsg{event: protocolEvent("run.settled", map[string]any{"reason": "stop"})})
	if frame := screenText(m); !strings.Contains(frame, "the server logged something") {
		t.Errorf("the held diagnostic never drew after the reply settled:\n%s", frame)
	}
}

// TestALineHeldByAStreamAtExitIsStillPrinted covers a reply that is still
// streaming when the interface ends: its held lines have no moment to be
// drawn in, so they go to the terminal the interface has just left.
func TestALineHeldByAStreamAtExitIsStillPrinted(t *testing.T) {
	m, sess := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)

	m.Update(eventMsg{event: protocolEvent("message.delta", map[string]any{"kind": "text", "message_id": "m1", "run_id": "r1", "text": "a reply still arriving"})})
	sess.diags.Write([]byte("a line that landed mid-reply\n"))
	deliverDiagnostics(t, m)
	if held := m.heldDiagnostics(); strings.Join(held, "|") != "a line that landed mid-reply" {
		t.Errorf("the exit held %q, want the line the reply kept out", held)
	}
}

// TestWhatTheInterfaceNeverDrewIsPrintedOnExit covers the lines still queued
// when the interface ends: the server outlives it for a moment while its
// stderr is copied, and the terminal it has just left is where those go.
func TestWhatTheInterfaceNeverDrewIsPrintedOnExit(t *testing.T) {
	diags := newDiagnostics()
	diags.Write([]byte("the last thing the server said\nand a line without its newline"))

	left := diags.finish()
	if got := strings.Join(left, "|"); got != "the last thing the server said|and a line without its newline" {
		t.Errorf("the exit carried %q, want both lines", got)
	}
	if left := diags.finish(); left != nil {
		t.Errorf("a second finish carried %q, want nothing", left)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if msg, ok := collect(t, diags.drain(ctx)); ok {
		t.Errorf("the finished writer handed the interface %#v", msg)
	}
}

// TestAWriteAfterTheInterfaceEndsDoesNotWait covers the session closing: the
// server can still write while its stderr is copied, and nothing is left to
// draw it.
func TestAWriteAfterTheInterfaceEndsDoesNotWait(t *testing.T) {
	diags := newDiagnostics()
	diags.finish()

	done := make(chan struct{})
	go func() {
		diags.Write([]byte("shutting down\n"))
		diags.Flush()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a write after the interface ended waited for it")
	}
}

// TestADrainWaitingOnAnEmptyQueueLeavesWhenTheWriterEnds covers the drain that
// is in flight when the interface ends: it waits for a line that will never
// come, and must not wait for the context, which is cancelled after the
// session closes.
func TestADrainWaitingOnAnEmptyQueueLeavesWhenTheWriterEnds(t *testing.T) {
	diags := newDiagnostics()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	drain := diags.drain(ctx)
	waiting := make(chan tea.Msg, 1)
	go func() { waiting <- drain() }()
	time.Sleep(50 * time.Millisecond)
	diags.finish()

	select {
	case msg := <-waiting:
		if msg != nil {
			t.Errorf("the ended drain carried %#v", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain waited for a line after the writer ended")
	}
}

// deliverDiagnostics hands the model what a drain returns, waiting for a line
// the writer queued rather than the wake it stands on.
func deliverDiagnostics(t *testing.T, m *model) {
	t.Helper()
	msg, ok := collect(t, m.diags.drain(m.ctx))
	if !ok {
		t.Fatal("the drain delivered nothing")
	}
	m.Update(msg)
}

// collect runs a drain off the test's goroutine and hands back what it
// returned, so a drain that waits for a line cannot hold the test.
func collect(t *testing.T, cmd tea.Cmd) (diagnosticsMsg, bool) {
	t.Helper()
	msgs := make(chan tea.Msg, 1)
	go func() { msgs <- cmd() }()
	select {
	case msg := <-msgs:
		got, ok := msg.(diagnosticsMsg)
		return got, ok
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never delivered the queued diagnostics")
		return diagnosticsMsg{}, false
	}
}

// protocolEvent builds an event the handler accepts, with no session named so
// it belongs to the test's own.
func protocolEvent(kind string, payload map[string]any) protocol.Event {
	return protocol.Event{Type: kind, Payload: payload}
}

// TestTheStartupDiagnosticsDrawThroughTheProgram covers the whole wiring: a
// real tea.Program over a session's model, with the server writing its stderr
// while the session is still opening. The program runs to its own end — where
// a hand-off that waited for the loop stopped the process before Run ever
// started — and the line is not lost on the way.
func TestTheStartupDiagnosticsDrawThroughTheProgram(t *testing.T) {
	m, sess := openTestModel(t, &fakeServer{t: t}, nil)

	// The server writes before the program exists, the moment the process
	// used to stop at.
	sess.diags.Write([]byte("a startup diagnostic from the server\n"))
	sess.diags.Flush()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	program := tea.NewProgram(m, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithContext(ctx))

	ran := make(chan error, 1)
	go func() {
		_, err := program.Run()
		ran <- err
	}()
	// Quitting is a send, and a send is what the old hand-off blocked on:
	// a program that takes one is a program whose loop is reading.
	quitting := make(chan struct{})
	go func() {
		program.Send(tea.Quit())
		close(quitting)
	}()
	select {
	case <-quitting:
	case <-time.After(10 * time.Second):
		t.Fatal("the program never read a message: it is not running")
	}
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the program never left")
	}

	// The loop has stopped, so the model is the test's alone to read. The
	// line is either drawn or still waiting to be, and never gone.
	drawn := strings.Contains(screenText(m), "a startup diagnostic from the server")
	queued := strings.Join(sess.diags.finish(), "|")
	if !drawn && !strings.Contains(queued, "a startup diagnostic from the server") {
		t.Fatalf("the startup diagnostic was lost: drawn=%v and the writer left %q", drawn, queued)
	}
}

// TestAServersWordsSurviveARefusedHandshake covers the open that fails: the
// server wrote why before the handshake came back, and that is the part a
// person can act on.
func TestAServersWordsSurviveARefusedHandshake(t *testing.T) {
	server := &fakeServer{t: t, refuse: `json: unknown field "live_state"`}
	stdin, stdout := server.pipeUp()
	diags := newDiagnostics()
	_, err := open(context.Background(), Options{StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
		return stdin, stdout, func() error { return nil }, nil
	}}, diags)
	if err == nil {
		t.Fatal("the refusal was accepted")
	}
	diags.Write([]byte("the server could not reach its model\n"))
	diags.Flush()

	if got := strings.Join(diags.finish(), "|"); got != "the server could not reach its model" {
		t.Errorf("the refused open left %q, want the server's own words", got)
	}
}

// TestTheLastLinesAreReadBeforeTheWriterIsEnded covers the order Run closes
// in: the session ends first, so the copy of the server's stderr has finished
// writing before the interface stops reading. Ending the writer first would
// drop the lines a crash is most likely to have left.
func TestTheLastLinesAreReadBeforeTheWriterIsEnded(t *testing.T) {
	server := &fakeServer{t: t}
	stdin, stdout := server.pipeUp()
	diags := newDiagnostics()
	ended := make(chan struct{})
	var once sync.Once
	sess, err := open(context.Background(), Options{WorkingDir: t.TempDir(),
		StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return stdin, stdout, func() error {
				once.Do(func() { close(ended) })
				return nil
			}, nil
		}}, diags)
	if err != nil {
		t.Fatalf("opening the session: %v", err)
	}

	diags.Write([]byte("the last thing before the close\n"))
	sess.close()
	// A line the server's waiter flushed on its way out lands after the
	// close, which is the order Run reads them in.
	diags.Write([]byte("what the waiter flushed\n"))

	select {
	case <-ended:
	default:
		t.Error("the close returned before the server it owns ended")
	}
	got := strings.Join(diags.finish(), "|")
	if !strings.Contains(got, "the last thing before the close") || !strings.Contains(got, "what the waiter flushed") {
		t.Errorf("the close left %q, want both lines", got)
	}
}
