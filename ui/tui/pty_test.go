//go:build linux

package tui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/sdougbrown/poo/wire/protocol"
)

// The pty ioctls a terminal pair needs. Linux's syscall package names neither,
// so they are here.
const (
	ioctlPtyUnlock = 0x40045431 // TIOCSPTLCK: 0 unlocks the slave
	ioctlWinsize   = 0x5414     // TIOCSWINSZ: 0 sets the pty's size
	ioctlPtyNumber = 0x80045430 // TIOCGPTN: the slave's number
)

// terminal is a real pty the interface runs on: the interface holds the slave
// the way a program holds its terminal, and the test holds the master.
type terminal struct {
	// master is the test's end: it types the keys and reads what is drawn.
	master *os.File
	// slave is the interface's end.
	slave *os.File
	// mu guards drawn.
	mu sync.Mutex
	// drawn is everything the interface wrote.
	drawn strings.Builder
}

// openTerminal opens a terminal pair at a size the frames fit in.
func openTerminal(t *testing.T) *terminal {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening a pty: %v", err)
	}
	unlock := int32(0)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlPtyUnlock, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		master.Close()
		t.Fatalf("unlocking the pty: %v", errno)
	}
	var number uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlPtyNumber, uintptr(unsafe.Pointer(&number))); errno != 0 {
		master.Close()
		t.Fatalf("naming the pty: %v", errno)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatalf("opening the pty's slave: %v", err)
	}
	term := &terminal{master: master, slave: slave}
	ws := struct {
		Row, Col, Xpixel, Ypixel uint16
	}{Row: 30, Col: 100}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlWinsize, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		t.Fatalf("sizing the pty: %v", errno)
	}
	t.Cleanup(func() {
		master.Close()
		slave.Close()
	})
	go term.drain()
	return term
}

// drain holds what the interface drew, so a frame that fills the terminal's
// buffer never blocks the interface.
func (term *terminal) drain() {
	buf := make([]byte, 4096)
	for {
		n, err := term.master.Read(buf)
		if n > 0 {
			term.mu.Lock()
			term.drawn.Write(buf[:n])
			term.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// waitSettled waits until the interface has written nothing new for a
// moment, so a read of what was drawn sees the whole output: a negative
// check over a still-draining stream would pass on a snapshot that has
// not yet received the bytes it exists to refuse.
func (term *terminal) waitSettled(t *testing.T) {
	t.Helper()
	term.mu.Lock()
	last := term.drawn.Len()
	term.mu.Unlock()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("the interface's output never settled")
		case <-time.After(100 * time.Millisecond):
		}
		term.mu.Lock()
		now := term.drawn.Len()
		term.mu.Unlock()
		if now == last {
			return
		}
		last = now
	}
}

// drawn returns everything the interface has written.
func (term *terminal) drawnText() string {
	term.mu.Lock()
	defer term.mu.Unlock()
	return term.drawn.String()
}

// press types keys the way a keyboard sends them.
func (term *terminal) press(t *testing.T, keys string) {
	t.Helper()
	if _, err := term.master.WriteString(keys); err != nil {
		t.Fatalf("typing %q: %v", keys, err)
	}
}

// waitDrawn waits until the interface has drawn a text, so a key is typed at a
// program that is reading: the terminal answers keys that arrive before it is
// in raw mode by echoing them into a buffer the raw mode discards.
func (term *terminal) waitDrawn(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(term.drawnText(), want) {
		select {
		case <-deadline:
			t.Fatalf("the interface never drew %q:\n%q", want, term.drawnText())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// TestAPromptCycleOnATerminal covers the interface on a real terminal: it draws
// a frame, takes a line typed at the editor, sends it as a prompt, and leaves on
// Ctrl-C.
// shutdown ends the interface on the terminal: ctrl-c until the exit code
// arrives, with the grace window a run's own shutdown takes. The tests share
// it, so the protocol is one thing to change.
func shutdown(t *testing.T, term *terminal, codes chan int) {
	t.Helper()
	for i := 0; i < 5; i++ {
		term.press(t, "\x03")
		select {
		case code := <-codes:
			if code != 0 {
				t.Errorf("the interface exited %d, want 0", code)
			}
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Fatal("the interface did not leave on Ctrl-C")
}

func TestAPromptCycleOnATerminal(t *testing.T) {
	server := &fakeServer{t: t}
	term, codes := runOnTerminal(t, server)

	term.press(t, "hello from the terminal\r")
	server.waitFor("the prompt", func() bool { return len(server.promptsSent()) == 1 })
	if got := server.promptsSent()[0]; got != "hello from the terminal" {
		t.Errorf("the prompt is %q, want the typed line", got)
	}

	// The frame shows the line that was sent, not only the request that
	// carried it.
	term.waitDrawn(t, "hello from the terminal")

	for i := 0; i < 5; i++ {
		term.press(t, "\x03")
		select {
		case code := <-codes:
			if code != 0 {
				t.Errorf("the interface exited %d, want 0", code)
			}
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Fatal("the interface did not leave on Ctrl-C")
}

// TestTheJobsKeyAndTheLineBreakOnATerminal covers the two keys as a terminal
// sends them: ESC j is alt+j, which opens the jobs panel, and a bare line feed
// is ctrl+j, which breaks the draft's line rather than sending it.
func TestTheJobsKeyAndTheLineBreakOnATerminal(t *testing.T) {
	server := &fakeServer{t: t}
	term, codes := runOnTerminal(t, server)

	term.press(t, "first\nsecond\r")
	server.waitFor("the prompt", func() bool { return len(server.promptsSent()) == 1 })
	if got := server.promptsSent()[0]; got != "first\nsecond" {
		t.Errorf("the prompt is %q, want two lines", got)
	}

	term.press(t, "\x1bj")
	term.waitDrawn(t, "jobs and feeds")

	// The program is down before the test returns: a live interface whose
	// terminal the cleanup closes races its own renderer and reader into
	// whatever test runs next.
	shutdown(t, term, codes)
}

// runOnTerminal runs the interface on a real terminal against a fake server,
// and returns once the editor is reading keys, with the channel its exit code
// arrives on.
func runOnTerminal(t *testing.T, server *fakeServer) (*terminal, chan int) {
	t.Helper()
	return runOnTerminalWith(t, server, nil)
}

// runOnTerminalWith is runOnTerminal with a hook to adjust the options.
func runOnTerminalWith(t *testing.T, server *fakeServer, adjust func(*Options)) (*terminal, chan int) {
	t.Helper()
	stdin, stdout := server.pipeUp()
	term := openTerminal(t)

	codes := make(chan int, 1)
	go func() {
		opts := Options{
			WorkingDir: t.TempDir(),
			In:         term.slave,
			Out:        term.slave,
			StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
				return stdin, stdout, func() error { return nil }, nil
			},
		}
		if adjust != nil {
			adjust(&opts)
		}
		codes <- Run(opts)
	}()

	server.waitFor("the session", func() bool {
		for _, method := range server.methodsSent() {
			if method == protocol.MethodSessionCreate {
				return true
			}
		}
		return false
	})

	// The editor's mark is the interface reading keys: before it is drawn the
	// program has not entered raw mode, and a key typed now is the terminal's
	// to echo and the mode change's to discard.
	term.waitDrawn(t, promptMark)
	return term, codes
}

// TestTheExitHintNamesTheSessionAndResumeCommand covers the line printed
// on exit: the session's name and the command that opens it again.
func TestTheExitHintNamesTheSessionAndResumeCommand(t *testing.T) {
	state := baseState("s1")
	state.Session.Name = "fix tests"
	state.Session.WorkingDir = "/notes/repo"
	server := &fakeServer{t: t, sessionID: "s1", state: state}
	term, codes := runOnTerminal(t, server)
	shutdown(t, term, codes)
	term.waitDrawn(t, "session s1 (fix tests): resume with poo tui --resume s1 --working-dir /notes/repo")
}

// TestTheExitHintCarriesTheStoreFlags covers a session opened with a
// custom store: the resume command carries the flags that reach it.
func TestTheExitHintCarriesTheStoreFlags(t *testing.T) {
	server := &fakeServer{t: t, sessionID: "s1"}
	term, codes := runOnTerminalWith(t, server, func(opts *Options) {
		opts.SettingsPath = "/custom/settings.yaml"
		opts.SessionDir = "/custom/sessions"
	})
	shutdown(t, term, codes)
	term.waitDrawn(t, "session s1: resume with poo tui --resume s1 --settings /custom/settings.yaml --session-dir /custom/sessions")
}

// TestNoExitHintForAnEphemeralSession covers the mode with no record to
// resume: the exit line would name a session no --resume can open.
func TestNoExitHintForAnEphemeralSession(t *testing.T) {
	server := &fakeServer{t: t, sessionID: "s1", sessionMode: "ephemeral"}
	term, codes := runOnTerminal(t, server)
	shutdown(t, term, codes)
	term.waitDrawn(t, "\x1b]2;\x07")
	term.waitSettled(t)
	if drawn := term.drawnText(); strings.Contains(drawn, "resume with poo tui") {
		t.Errorf("the ephemeral session printed a resume hint:\n%s", drawn)
	}
}
