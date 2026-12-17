package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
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
	m.Update(drained(t, sess.diags.drain(m.ctx)))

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

	// A line the server writes while the interface runs wakes the drain.
	sess.diags.Write([]byte("reconnected\n"))
	m.Update(drained(t, sess.diags.drain(m.ctx)))
	if frame := screenText(m); !strings.Contains(frame, "reconnected") {
		t.Errorf("the frame never drew the line the server wrote while it ran:\n%s", frame)
	}
}

// TestAWriteAfterTheInterfaceEndsDoesNotWait covers the session closing: the
// server outlives the interface for a moment while its stderr is still copied,
// and nothing is left to draw it.
func TestAWriteAfterTheInterfaceEndsDoesNotWait(t *testing.T) {
	diags := newDiagnostics()
	diags.stop()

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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if msg := diags.drain(ctx)(); msg != nil {
		t.Errorf("the ended writer handed the interface %#v", msg)
	}
}

// drained runs one drain and returns its message, so a drain that waits for a
// diagnostic cannot hold the test.
func drained(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	msgs := make(chan tea.Msg, 1)
	go func() { msgs <- cmd() }()
	select {
	case msg := <-msgs:
		if msg == nil {
			t.Fatal("the drain carried nothing")
		}
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never delivered the queued diagnostics")
		return nil
	}
}
