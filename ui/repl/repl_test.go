package repl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/chubin/vt10x"
	"github.com/reeflective/readline"
	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/footer"
	"github.com/sdougbrown/poo/wire/protocol"
)

// startRepl starts the repl against a fresh fake server. The script
// reads the input the person types and returns what the repl printed.
func startRepl(t *testing.T, input string) (string, *fakeServer) {
	return startReplAs(t, input, nil)
}

// startReplServer starts the repl against a fake server the test
// prepared: its fields — refusals, warnings, levels — are the script.
func startReplServer(t *testing.T, input string, server *fakeServer) (string, *fakeServer) {
	t.Helper()
	return startReplAs(t, input, server)
}

// startReplAs starts the repl against a fake server: the test's, when
// one was prepared, or a fresh one. The session's model, and the
// reasoning level it starts at, come from the server's answers.
func startReplAs(t *testing.T, input string, server *fakeServer) (string, *fakeServer) {
	t.Helper()
	if server == nil {
		server = &fakeServer{t: t}
	}
	stdin, stdout := pipeUp(t, server)

	var out bytes.Buffer
	opts := Options{
		WorkingDir: t.TempDir(),
		In:         strings.NewReader(input),
		Out:        &out,
		StartServer: func(args []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return stdin, stdout, func() error { return nil }, nil
		},
	}
	code := Run(opts)
	if code != 0 {
		t.Fatalf("the repl exited %d, want 0", code)
	}
	return out.String(), server
}

// startTypedRepl starts the repl with input the test types a line at a
// time, so a decision is typed after the ask that wants it.
func startTypedRepl(t *testing.T, server *fakeServer) (out *syncBuffer, typeLine func(string), code <-chan int) {
	t.Helper()
	stdin, stdout := pipeUp(t, server)
	in, typed := io.Pipe()
	t.Cleanup(func() { typed.Close() })

	out = &syncBuffer{}
	done := make(chan int, 1)
	opts := Options{
		WorkingDir: t.TempDir(),
		In:         in,
		Out:        out,
		StartServer: func(args []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return stdin, stdout, func() error { return nil }, nil
		},
	}
	go func() { done <- Run(opts) }()
	return out, func(line string) {
		t.Helper()
		if _, err := typed.Write([]byte(line)); err != nil {
			t.Errorf("typing %q: %v", line, err)
		}
	}, done
}

// syncBuffer is a transcript a test reads while the repl writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// sig is the write signal: the next write closes it, so a wait
	// ends on the write that landed the text instead of a poll.
	sig changedSignal
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	b.sig.signal()
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// changed hands out the buffer's write signal.
func (b *syncBuffer) changed() chan struct{} { return b.sig.changed() }

// changedSignal is the wait-on-signal the fakes share: a channel a
// change closes, so a wait ends on the change instead of a poll. The
// owner writes its state under its own mutex, then calls signal, which
// takes only the signal's own mutex. A wait takes the channel, then
// checks, then blocks: any change after the check closes the channel
// the wait holds, so no change is missed.
type changedSignal struct {
	mu sync.Mutex
	ch chan struct{}
}

func (c *changedSignal) changed() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch == nil {
		c.ch = make(chan struct{})
	}
	return c.ch
}

func (c *changedSignal) signal() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch != nil {
		close(c.ch)
		c.ch = nil
	}
}

// drawnBuffer is what the drawn-output waits block on: the buffer's
// own signal closes on each write. Both the repl's in-memory
// transcript and the pty terminal's drawn stream speak it.
type drawnBuffer interface {
	String() string
	changed() chan struct{}
}

// waitFor waits for what the repl drew to say want. The wait blocks
// on the buffer's own signal, so the wait ends on the draw that landed
// the text instead of a poll.
func waitFor(t *testing.T, drawn drawnBuffer, want string) {
	t.Helper()
	waitTimes(t, drawn, want, 1)
}

// waitTimes waits for what the repl drew to say want count times.
func waitTimes(t *testing.T, drawn drawnBuffer, want string, count int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		changed := drawn.changed()
		if got := strings.Count(drawn.String(), want); got >= count {
			return
		}
		select {
		case <-changed:
		case <-time.After(time.Until(deadline)):
			t.Fatalf("the repl drew %q %d times, want %d:\n%s", want,
				strings.Count(drawn.String(), want), count, drawn.String())
		}
	}
}

// serverConn is a connection over pipes a test drives as the server: feed
// writes a line into the connection's reader and close ends the server's
// output.
type serverConn struct {
	conn  *client.Conn
	feed  func(string)
	close func()
}

// newServerConn wires a connection to pipes the test holds. Requests go to
// stdin, which a test that reads them passes; the rest are dropped.
func newServerConn(t *testing.T, stdin io.Writer) *serverConn {
	t.Helper()
	stdoutRead, stdoutWrite := io.Pipe()
	t.Cleanup(func() { stdoutWrite.Close() })
	return &serverConn{
		conn:  client.Start(stdoutRead, stdin),
		feed:  func(line string) { stdoutWrite.Write([]byte(line + "\n")) },
		close: func() { stdoutWrite.Close() },
	}
}

// feedEvent writes an event as the server's notification line.
func (s *serverConn) feedEvent(t *testing.T, evt protocol.Event) {
	t.Helper()
	params, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("the event did not encode: %v", err)
	}
	s.feed(fmt.Sprintf(`{"jsonrpc":"2.0","method":"event","params":%s}`, params))
}

// waitEvents waits until the demux has queued the events the test fed: it
// writes one trailing notification the connection drops, and the pipe write
// returns only when the reader came back to read it — after every earlier
// line was demuxed and queued. A test that wants deltas in the channel before
// the next call waits here, because the reader fills the channel on its own
// goroutine.
func (s *serverConn) waitEvents(t *testing.T, n int) {
	t.Helper()
	s.feed(`{"jsonrpc":"2.0","method":"client/idle"}`)
	if got := len(s.conn.Events()); got < n {
		t.Fatalf("the connection queued %d events, want %d", got, n)
	}
}

// promptsSoFar returns the prompts the session has received so far.
func (s *fakeServer) promptsSoFar() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prompts...)
}

// waitPrompts waits until the server has want prompts from the
// session, and returns them. The wait blocks on the server's own
// signal, so the wait ends on the prompt's arrival instead of a poll.
func (s *fakeServer) waitPrompts(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		changed := s.changed()
		s.mu.Lock()
		prompts := append([]string(nil), s.prompts...)
		s.mu.Unlock()
		if len(prompts) >= want {
			return prompts
		}
		select {
		case <-changed:
		case <-deadline:
			s.mu.Lock()
			defer s.mu.Unlock()
			t.Fatalf("the server got %d prompts, want %d: %v", len(s.prompts), want, s.prompts)
		}
	}
}

// waitMessages waits until the server has want run/message texts from
// the session, and returns them. The wait blocks on the server's own
// signal, so the wait ends on the message's arrival instead of a poll.
//
// The transcript's steer echo is written before the request goes out,
// so a test that waits for the echo has not yet waited for the send.
func (s *fakeServer) waitMessages(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		changed := s.changed()
		s.mu.Lock()
		messages := append([]string(nil), s.messages...)
		s.mu.Unlock()
		if len(messages) >= want {
			return messages
		}
		select {
		case <-changed:
		case <-deadline:
			s.mu.Lock()
			defer s.mu.Unlock()
			t.Fatalf("the server got %d messages, want %d: %v", len(s.messages), want, s.messages)
		}
	}
}

// waitCancels waits until the session's cancels number want, and
// returns them. The wait blocks on the server's own signal, so the
// wait ends on the cancel's arrival instead of a poll.
func (s *fakeServer) waitCancels(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		changed := s.changed()
		s.mu.Lock()
		cancels := append([]string(nil), s.cancels...)
		s.mu.Unlock()
		if len(cancels) >= want {
			return cancels
		}
		select {
		case <-changed:
		case <-deadline:
			s.mu.Lock()
			defer s.mu.Unlock()
			t.Fatalf("the server got %d cancels, want %d: %v", len(s.cancels), want, s.cancels)
		}
	}
}

// statusOf builds a machine whose live state names the fill the
// footer renders.
func statusOf(limit int, input int) *machine {
	tokens := input
	state := protocol.LiveState{}
	state.Model.ContextLimit = limit
	state.Context.Limit = limit
	state.Context.InputTokens = &tokens
	l := &live{state: client.State{LiveState: state}}
	return &machine{live: l}
}

func TestUsageUpdatesTheStatus(t *testing.T) {
	// The usage event carries no count — the pull folds the snapshot's —
	// and its work is the repaint: the row the footer draws after the
	// event reads the fill the state holds.
	m, _, _ := steering(t, make(chan string, 1))
	vt := vt10x.New(vt10x.WithSize(80, 18))
	m.r.layout = aLayout(t, vt, 80, 18)
	tokens := 12300
	state := protocol.LiveState{}
	state.Model.ContextLimit = 262144
	state.Context.Limit = 262144
	state.Context.InputTokens = &tokens
	m.live.state = client.State{LiveState: state}

	m.event(protocol.Event{Type: "usage"}, "r1", &runState{})
	if line := strings.Join(screenRows(vt), "\n"); !strings.Contains(line, "ctx 12k/262k") {
		t.Fatalf("the usage event left the row without the context fill:\n%s", line)
	}
}

// TestTheGitReadFoldsTheRealRepository covers the repository read
// against real git: the shared reader's one status call produces the
// facts the statusline renders, the unborn branch reads as its name,
// and a detached head reads exactly the short hash git itself answers
// — the contract a fake runner cannot pin, since the argv and the
// porcelain it feeds the parser are the drift a real git exposes.
func TestTheGitReadFoldsTheRealRepository(t *testing.T) {
	dir := t.TempDir()
	git := func(argv ...string) {
		out, err := exec.Command("git", append([]string{"-C", dir}, argv...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}
	git("init", "-b", "main")
	l := &live{}
	l.applyGit(context.Background(), repoRead{dir: dir})
	if l.state.Git == nil || l.state.Git.Branch != "main" {
		t.Errorf("an unborn repository read as %+v, want the main branch", l.state.Git)
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "one")
	git("checkout", "--detach", "HEAD")
	want, err := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	l2 := &live{}
	l2.applyGit(context.Background(), repoRead{dir: dir})
	if l2.state.Git == nil || l2.state.Git.Branch != strings.TrimSpace(string(want)) {
		t.Errorf("a detached head read as %+v, want the commit's short hash %q", l2.state.Git, strings.TrimSpace(string(want)))
	}
	l2.state.Model.Chat = "gemma4"
	if line := l2.line(); !strings.Contains(line, l2.state.Git.Branch) || !strings.Contains(line, "gemma4") {
		t.Errorf("the statusline does not name the branch and the model: %s", line)
	}
}

// TestThePullKeepsTheStateOnANothingNewerAnswer covers the pull's
// nothing-newer answer: the zero snapshot it carries must not fold over
// the held state, or the row loses the model, the level and the fill
// until the next real change — the fullscreen client skips the fold on
// this answer, and the repl may not deviate.
func TestThePullKeepsTheStateOnANothingNewerAnswer(t *testing.T) {
	server := &fakeServer{t: t}
	stdin, stdout := pipeUp(t, server)
	conn := client.Start(stdout, stdin, client.WithLiveState())
	var session protocol.SessionInfo
	if err := conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{}, &session); err != nil {
		t.Fatalf("the session did not open: %v", err)
	}
	server.mu.Lock()
	server.noNewState = true
	server.mu.Unlock()

	l := &live{state: client.State{LiveState: protocol.LiveState{}}}
	l.state.Model.Chat = "gemma4"
	l.state.Model.Reasoning = "high"
	tokens := 12300
	l.state.Context.Limit = 262144
	l.state.Context.InputTokens = &tokens

	l.pull(context.Background(), conn, session.SessionID)
	if line := l.line(); !strings.Contains(line, "gemma4") || !strings.Contains(line, "🧠 high") || !strings.Contains(line, "ctx 12k/262k") {
		t.Errorf("the nothing-newer pull left the row without the held state: %s", line)
	}
}

// TestTheSnapshotFoldsWithoutLosingThePlace covers apply's contract with
// the facts a snapshot does not carry: the working directory and the
// repository survive the fold, and the rest of the state comes from the
// snapshot. Every user working in a repository reads this row after the
// first live update.
func TestTheSnapshotFoldsWithoutLosingThePlace(t *testing.T) {
	l := &live{state: client.State{LiveState: protocol.LiveState{}}}
	l.state.Session.WorkingDir = "/home/me/repo"
	l.state.ApplyGit(client.Git{Branch: "main", Ahead: 2})
	next := protocol.LiveState{}
	next.Model.Chat = "qwen"
	l.apply(next)
	if l.state.Session.WorkingDir != "/home/me/repo" {
		t.Errorf("the fold lost the working directory: %+v", l.state.Session)
	}
	if l.state.Git == nil || l.state.Git.Branch != "main" || l.state.Git.Ahead != 2 {
		t.Errorf("the fold lost the repository: %+v", l.state.Git)
	}
	if l.state.Model.Chat != "qwen" {
		t.Errorf("the fold kept the old model %q, want the snapshot's", l.state.Model.Chat)
	}
}

// TestTheConfigureTakesTheNewModelLimit covers the configure's row: the
// answered model and its catalog limit land on the state together, so
// the fill reads the new model's window from the answer instead of the
// old model's until the confirming pull.
func TestTheConfigureTakesTheNewModelLimit(t *testing.T) {
	server := &fakeServer{t: t}
	stdin, stdout := pipeUp(t, server)
	conn := client.Start(stdout, stdin)
	m := &machine{r: newRenderer(&bytes.Buffer{}), conn: conn, live: &live{}, sessionID: "s1"}
	m.catalog = map[string]protocol.ModelInfo{
		"gemma4": {Name: "gemma4", ContextLimit: 131072},
	}
	tokens := 12300
	m.live.state.Model.Chat = "gpt6"
	m.live.state.Context.Limit = 262144
	m.live.state.Context.InputTokens = &tokens

	m.configureModel("gemma4")
	if line := m.live.line(); !strings.Contains(line, "gemma4") || !strings.Contains(line, "ctx 12k/131k") {
		t.Errorf("the configure left the row reading %q, want gemma4 on its own window", line)
	}
}

// TestTheFooterRendersTheSharedSpend covers the state's spend: the
// shared footer's right line — the one the other doors draw — names the
// usage and the context fill from the state the repl holds.
func TestTheFooterRendersTheSharedSpend(t *testing.T) {
	m := statusOf(262144, 12300)
	m.live.state.Usage = protocol.LiveUsage{Input: 40000, Output: 2000}
	var texts []string
	for _, line := range footer.FooterRight(m.live.state) {
		for _, seg := range line.Segments {
			texts = append(texts, seg.Text)
		}
	}
	joined := strings.Join(texts, " ")
	for _, want := range []string{"↑40k ↓2.0k", "ctx 12k/262k 5%"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the shared footer's spend lacks %q:\n%s", want, joined)
		}
	}
}

// TestTheSettleDoesNotStealTheStatusline covers the run.settled feed:
// the settle's usage is the run's total, the sum of every request, and
// a footer that read it for the snapshot would show a context fuller
// than the window. The fill comes from the context row; the settle
// leaves it alone.
func TestTheSettleDoesNotStealTheStatusline(t *testing.T) {
	var out bytes.Buffer
	m := statusOf(262144, 12300)
	m.r = newRenderer(&out)
	m.event(protocol.Event{
		Type: "run.settled",
		Payload: map[string]any{"run_id": "r1", "reason": "end_turn", "turns": 2,
			"detail": map[string]any{
				"usage": map[string]any{"input_tokens": 20300, "output_tokens": 1100},
			}},
	}, "r1", &runState{})
	if line := m.live.line(); !strings.Contains(line, "ctx 12k/262k") {
		t.Errorf("the statusline does not hold the last request's fill: %s", line)
	}
}

func TestCtrlCClearsWhitespace(t *testing.T) {
	m := &machine{r: newRenderer(&bytes.Buffer{})}
	if code, done := m.line(lineResult{line: " ", err: readline.ErrInterrupt}, nil); done {
		t.Fatalf("Ctrl-C exited %d instead of clearing the typed space", code)
	}
}

// TestARunRendersTheReplyTheToolsAndTheSettle covers one prompt's
// whole ride: the deltas render as markdown, the tool call and its
// result decorate the transcript, and the settle names the outcome
// and the accounting.
func TestARunRendersTheReplyTheToolsAndTheSettle(t *testing.T) {
	out, server := startRepl(t, "say hello\n/quit\n")

	for _, want := range []string{
		"❯ say hello",
		"· thinking ·",
		"hmm",
		"Hello,",
		"world.",
		"⚙ bash",
		"file one",
		"file two",
		"end_turn",
		"2 turn(s)",
		// The settle's input side, from the fake's 20300-token run
		// total: feeding it the last request's 12300 instead would
		// print "12k in".
		"20k in",
		// The settle's output side, from the fake's 1100 output tokens:
		// a regression in decoding them would print "0 out".
		"1.1k out",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the transcript lacks %q:\n%s", want, out)
		}
	}
	// The three deltas read in the order they arrived: the reply's two
	// halves keep their place around the thinking between them.
	hello := strings.Index(out, "Hello,")
	hmm := strings.Index(out, "hmm")
	world := strings.Index(out, "world.")
	if hello < 0 || hmm < 0 || world < 0 || !(hello < hmm && hmm < world) {
		t.Errorf("the deltas read out of arrival order:\n%s", out)
	}

	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.prompts) != 1 || server.prompts[0] != "say hello" {
		t.Errorf("the server got the prompts %v, want one \"say hello\"", server.prompts)
	}
	if !server.closed {
		t.Error("the repl left the session open")
	}
}

func TestCopyToRedirectedOutputDoesNotWriteClipboard(t *testing.T) {
	out, typeLine, code := startTypedRepl(t, &fakeServer{t: t})
	typeLine("say hello\n")
	waitFor(t, out, "allow bash?")
	typeLine("y\n")
	waitFor(t, out, "✓ end_turn")
	typeLine("/copy\n")
	waitFor(t, out, "/copy requires terminal output")
	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}

	if strings.Contains(out.String(), "\x1b]52;") {
		t.Errorf("redirected output contains a clipboard write:\n%q", out.String())
	}
}

// TestCopyWithNoReplyWritesNothing covers /copy's empty side: a session with
// no reply yet writes no clipboard sequence, since an empty one would erase
// what the person had, and says so instead.
func TestCopyWithNoReplyWritesNothing(t *testing.T) {
	out, _ := startRepl(t, "/copy\n/quit\n")

	if strings.Contains(out, "\x1b]52;") {
		t.Errorf("an empty transcript wrote the clipboard:\n%q", out)
	}
	if !strings.Contains(out, "no reply to copy") {
		t.Errorf("the transcript does not say why nothing was copied:\n%s", out)
	}
}

// TestALearnedOutputLimitIsShownAsAWarning covers the event the session
// emits when an endpoint rejects its max_tokens: the repl prints the
// session's own message, the way it prints the warnings a session
// reports at creation.
func TestALearnedOutputLimitIsShownAsAWarning(t *testing.T) {
	const message = "the endpoint rejected max_tokens 32768 and asks for 16384 from now on; set models.big.max_output to keep it."
	server := &fakeServer{t: t, script: func(s *fakeServer) {
		s.event("turn.started", map[string]any{"run_id": "r1", "turn": 1})
		s.event("model.output_limit", map[string]any{
			"run_id": "r1", "turn": 1, "request": 1,
			"previous": 32768, "limit": 16384,
			"setting": "models.big.max_output", "message": message,
		})
		s.event("message.delta", map[string]any{
			"run_id": "r1", "message_id": "m1", "kind": "text", "text": "Hello.",
		})
		s.event("run.settled", map[string]any{"run_id": "r1", "reason": "end_turn", "turns": 1})
	}}
	out, _ := startReplServer(t, "say hello\n/quit\n", server)
	if !strings.Contains(out, "⚠ "+message) {
		t.Errorf("the transcript does not warn about the learned limit:\n%s", out)
	}
}

// TestAnAskWaitsForTheDecisionItWasGiven covers the permission ask:
// the client answers it on the wire, and the answer is what the person
// typed.
func TestAnAskWaitsForTheDecisionItWasGiven(t *testing.T) {
	// The server answers the switch with a name its catalog does not
	// carry, the way a normalising server would.
	out, typeLine, code := startTypedRepl(t, &fakeServer{t: t})
	typeLine("rm the lot\n")
	waitFor(t, out, "allow bash?")
	typeLine("y\n")
	waitFor(t, out, "→ allow")
	waitFor(t, out, "✓ end_turn")
	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}
	if !strings.Contains(out.String(), "→ allow") {
		t.Errorf("the transcript shows no decision:\n%s", out.String())
	}
}

// TestALineTypedDuringARunReachesTheServerAsASteer covers the whole
// ride: the line typed while the run works goes out as run/message, the
// server records it, and once the run delivers it the transcript echoes
// it as a steer — the mark that says the line rode the run instead of
// opening one.
func TestALineTypedDuringARunReachesTheServerAsASteer(t *testing.T) {
	hold := make(chan struct{})
	server := &fakeServer{t: t, script: quietRun(hold)}
	out, typeLine, code := startTypedRepl(t, server)

	typeLine("work on it\n")
	// The tool result is the first thing the run renders whole: it is
	// the anchor that says the run is working.
	waitFor(t, out, "a find")
	typeLine("also check the tests\n")

	sent := server.waitMessages(t, 1)
	if len(sent) != 1 || sent[0] != "also check the tests" {
		t.Fatalf("the server got %v, want one steer", sent)
	}

	// The echo waits for the run to deliver the steer.
	close(hold)
	waitFor(t, out, "» also check the tests")
	waitFor(t, out, "✓ end_turn")
	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}
	if !strings.Contains(out.String(), "» also check the tests") {
		t.Errorf("the steer is not in the transcript:\n%s", out.String())
	}
}

// TestARefusedSteerFailsTheLineNotTheSession covers a run/message the
// server refused — a run that cannot take the message: the refusal is
// a failure line, the line never enters the transcript as a steer, and
// the session goes on.
func TestARefusedSteerFailsTheLineNotTheSession(t *testing.T) {
	hold := make(chan struct{})
	server := &fakeServer{t: t, refuseMessage: true, script: quietRun(hold)}
	out, typeLine, code := startTypedRepl(t, server)

	typeLine("work on it\n")
	waitFor(t, out, "a find")
	typeLine("a line too late\n")
	waitFor(t, out, "✗ \"a line too late\" did not go")

	close(hold)
	waitFor(t, out, "✓ end_turn")
	if strings.Contains(out.String(), "» a line too late") {
		t.Errorf("the refused steer entered the transcript:\n%s", out.String())
	}
	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if !server.closed {
		t.Error("the repl left the session open")
	}
}

func TestAnAskShowsEveryLineOfItsSummary(t *testing.T) {
	server := &fakeServer{t: t, askSummary: "echo first\necho second"}
	out, typeLine, code := startTypedRepl(t, server)
	typeLine("run this\n")
	// Both lines of the summary reach the transcript, not just the last.
	waitFor(t, out, "echo first")
	waitFor(t, out, "echo second")
	typeLine("y\n")
	waitFor(t, out, "→ allow")
	waitFor(t, out, "✓ end_turn")
	typeLine("/quit\n")
	<-code
}

func TestAnAskPromptSanitizesTheTool(t *testing.T) {
	got := askPrompt(protocol.AskParams{Tool: "bash\x1b]52;c;bm90\x07\r\x00"})
	for _, bad := range []string{"\x1b]", "\r", "\x00"} {
		if strings.Contains(got, bad) {
			t.Errorf("the prompt shows a control %q:\n%q", bad, got)
		}
	}
	if !strings.Contains(got, "bash") {
		t.Errorf("the prompt lost the tool:\n%q", got)
	}
}

func TestAnAskSanitizesTheToolAndSummaryItShows(t *testing.T) {
	out := &bytes.Buffer{}
	var prompt string
	m := &machine{r: newRenderer(out), live: &live{}}
	in := &plainInput{write: func(s string) { prompt = s }}

	m.openAsk(client.Ask{Params: protocol.AskParams{
		Tool:    "bash\x1b]52;c;bm90\x07\r\x00",
		Summary: "echo first\r\x00\necho second",
	}}, in)

	for name, got := range map[string]string{"body": out.String(), "prompt": prompt} {
		for _, bad := range []string{"\x1b]", "\r", "\x00"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s shows a control %q:\n%q", name, bad, got)
			}
		}
	}
	if !strings.Contains(out.String(), "bash") {
		t.Errorf("the body lost the tool:\n%q", out.String())
	}
	if !strings.Contains(out.String(), "echo first") || !strings.Contains(out.String(), "echo second") {
		t.Errorf("the body lost the summary lines:\n%q", out.String())
	}
	if !strings.Contains(prompt, "bash") {
		t.Errorf("the prompt lost the tool:\n%q", prompt)
	}
}

func TestAnEmptyAnswerDeniesTheAsk(t *testing.T) {
	server := &fakeServer{t: t}
	out, typeLine, done := startTypedRepl(t, server)
	typeLine("run this\n")
	waitFor(t, out, "allow bash?")
	typeLine("\n")
	waitFor(t, out, "→ deny")
	waitFor(t, out, "end_turn")
	typeLine("/quit\n")
	if code := <-done; code != 0 {
		t.Fatalf("the repl exited %d, want 0", code)
	}
}

// TestAnUnknownAnswerDeniesTheAsk covers the safe side of the ask:
// anything that is not a yes refuses the call.
func TestAnUnknownAnswerDeniesTheAsk(t *testing.T) {
	// The server answers the switch with a name its catalog does not
	// carry, the way a normalising server would.
	out, typeLine, code := startTypedRepl(t, &fakeServer{t: t})
	typeLine("rm the lot\n")
	waitFor(t, out, "allow bash?")
	typeLine("no idea\n")
	waitFor(t, out, "→ deny")
	waitFor(t, out, "✓ end_turn")
	typeLine("/quit\n")
	<-code
}

// TestTheCommandsDoWhatTheirHelpSays covers the slash commands the
// session answers without the server: the help lists them, and an
// unknown one is a prompt, not a failure.
func TestTheCommandsDoWhatTheirHelpSays(t *testing.T) {
	out, _ := startRepl(t, "/help\n/quit\n")

	for _, want := range []string{"/quit", "/less", "/model", "/thinking", "Esc", "/help"} {
		if !strings.Contains(out, want) {
			t.Errorf("the help lacks %q:\n%s", want, out)
		}
	}
}

// TestTheREPLRefusesAttachWithoutSendingAPrompt covers the repl's
// refusal of a TUI-only command: the notice draws, and no prompt
// reaches the session.
func TestTheREPLRefusesAttachWithoutSendingAPrompt(t *testing.T) {
	out, server := startRepl(t, "/help\n/attach a note\n/quit\n")
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.prompts) != 0 {
		t.Errorf("the server got prompts %q", server.prompts)
	}
	for _, want := range []string{"/attach is available only in the TUI", "upload files through tssh (TUI only)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
}

// TestAnUnknownCommandIsAPromptNotAFailure covers a line the repl does
// not answer to: it goes to the session like any other prompt, and the
// failure the server makes of it reads without ending the session.
func TestAnUnknownCommandIsAPromptNotAFailure(t *testing.T) {
	out, server := startRepl(t, "/frobnicate\n/quit\n")

	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.prompts) != 1 || server.prompts[0] != "/frobnicate" {
		t.Errorf("the server got the prompts %v, want one \"/frobnicate\"", server.prompts)
	}
	if strings.Contains(out, "✗") {
		t.Errorf("the unknown command failed the session:\n%s", out)
	}
}

// TestACancelWithNothingRunningSendsNothing covers /cancel at an idle
// prompt: there is no run to stop, so no call goes out, and the
// session stays open.
func TestACancelWithNothingRunningSendsNothing(t *testing.T) {
	out, server := startRepl(t, "/cancel\n/quit\n")

	if strings.Contains(out, "✗") {
		t.Errorf("the cancel failed the session:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.cancels) != 0 {
		t.Errorf("the server got the cancels %v, want none", server.cancels)
	}
	if !server.closed {
		t.Error("the repl left the session open")
	}
}

// TestACancelNamesTheRunItStops covers the wire shape the cancel rides
// on: run/cancel names the run, because the server refuses a cancel
// that does not say what to stop.
func TestACancelNamesTheRunItStops(t *testing.T) {
	server := &fakeServer{t: t}
	stdin, stdout := pipeUp(t, server)
	conn := client.Start(stdout, stdin)
	m := &machine{conn: conn, sessionID: "s1", runID: "r1", r: newRenderer(&bytes.Buffer{})}

	m.cancelRun("r1")

	deadline := time.After(5 * time.Second)
	for {
		server.mu.Lock()
		n := len(server.cancels)
		server.mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the cancel never reached the server")
		case <-time.After(10 * time.Millisecond):
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.cancels[0] != "r1" {
		t.Errorf("the cancel named %q, want r1", server.cancels[0])
	}
}

// TestAnInputThatEndsWithoutAQuitStillExitsCleanly covers the EOF path:
// a session whose input ends ends cleanly, with no failure read.
func TestAnInputThatEndsWithoutAQuitStillExitsCleanly(t *testing.T) {
	out, _ := startRepl(t, "say hello\n")

	if strings.Contains(out, "✗") {
		t.Errorf("the end of input read as a failure:\n%s", out)
	}
}

// TestARefusedPromptFailsTheLineNotTheSession covers a prompt the
// server refused: the refusal is a failure line in the transcript, and
// the repl keeps going.
func TestARefusedPromptFailsTheLineNotTheSession(t *testing.T) {
	out, server := startReplServer(t, "say hello\n/quit\n", &fakeServer{t: t, refusePrompt: true})

	if !strings.Contains(out, "✗") || !strings.Contains(out, "busy") {
		t.Errorf("the refusal did not read in the transcript:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if !server.closed {
		t.Error("the repl left the session open")
	}
}

// TestALessWithoutAPagerFailsTheLineNotTheSession covers /less with no
// less on the path: the failure is a line in the transcript, and the
// session goes on.
func TestALessWithoutAPagerFailsTheLineNotTheSession(t *testing.T) {
	t.Setenv("PATH", "")
	out, _ := startRepl(t, "/less\n/quit\n")

	if !strings.Contains(out, "✗") {
		t.Errorf("the missing pager read no failure:\n%s", out)
	}
}

// lineWriter records the lines the client writes, one per call: the
// test reads them back and answers over the conn's demux, the way the
// server would.
type lineWriter struct {
	lines chan string
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.lines <- string(p)
	return len(p), nil
}

// TestALineTypedDuringARunSteersTheRun covers the Enter pressed while
// a turn works: the line goes to the run as a steer — run/message, mode
// steer — and reaches the model at the run's next turn end. A settle
// that dropped it names the text the person wrote, not the input's id.
func TestALineTypedDuringARunSteersTheRun(t *testing.T) {
	var out bytes.Buffer
	lw := &lineWriter{lines: make(chan string, 8)}
	m := &machine{r: newRenderer(&out), live: &live{}, sessionID: "s1"}
	server := newServerConn(t, lw)
	m.conn = server.conn
	m.runIDMu.Lock()
	m.runID = "r1"
	m.runIDMu.Unlock()
	in := &plainInput{write: func(string) {}}

	// The server's answer to the steer: an input id, the way the wire
	// names an accepted input.
	go func() {
		raw := <-lw.lines
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Errorf("the steer was not one request line: %v", err)
			return
		}
		if req.Method != protocol.MethodRunMessage {
			t.Errorf("the line went out as %q, want run/message", req.Method)
			return
		}
		var params protocol.MessageParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			t.Errorf("the steer's params did not decode: %v", err)
			return
		}
		if params.Text != "a second thought" || params.Mode != "steer" || params.SessionID != "s1" {
			t.Errorf("the steer's params were %+v", params)
		}
		server.feed(fmt.Sprintf(`{"id":%d,"result":{"input_id":"i1"}}`, req.ID))
	}()

	if code, done := m.line(lineResult{line: "a second thought"}, in); done {
		t.Fatalf("the line ended the session (code %d)", code)
	}
	if drawn := m.r.transcriptText(); strings.Contains(drawn, "a second thought") {
		t.Errorf("the undelivered steer entered the transcript:\n%s", drawn)
	}

	// A settle that reports the input undelivered says what it was.
	m.event(protocol.Event{
		Type: "run.settled",
		Payload: map[string]any{"run_id": "r1", "reason": "cancelled", "turns": 1,
			"detail": map[string]any{
				"undelivered_input": []any{map[string]any{"input_id": "i1", "mode": "steer"}},
			}},
	}, "r1", &runState{})
	if !strings.Contains(out.String(), `"a second thought" was delivered`) {
		t.Errorf("the undelivered steer did not read back as its text:\n%s", out.String())
	}
}

// TestASlashCommandTypedDuringARunWaitsForTheNextPrompt covers a
// command typed while the run works: it does not steer, and the
// transcript says the line was not sent and which key stops the turn.
func TestASlashCommandTypedDuringARunWaitsForTheNextPrompt(t *testing.T) {
	sent := make(chan string, 1)
	m, out, in := steering(t, sent)

	if code, done := m.line(lineResult{line: "/model qwen"}, in); done {
		t.Fatalf("the line ended the session (code %d)", code)
	}
	if drawn := out.String(); !strings.Contains(drawn, "was not sent") {
		t.Errorf("the command went out instead of waiting:\n%s", drawn)
	}
	select {
	case raw := <-sent:
		t.Errorf("the command went out as a request: %s", raw)
	default:
	}
}

// TestALineTheDispatcherWouldRunAsAPromptSteers covers the shared
// reading of a command: a slash line the dispatcher would send as a
// prompt steers the working run, rather than being refused here and
// prompted there.
func TestALineTheDispatcherWouldRunAsAPromptSteers(t *testing.T) {
	sent := make(chan string, 1)
	m, out, in := steering(t, sent)

	if code, done := m.line(lineResult{line: "/remind me tomorrow"}, in); done {
		t.Fatalf("the line ended the session (code %d)", code)
	}
	if drawn := out.String(); strings.Contains(drawn, "was not sent") {
		t.Errorf("an unknown slash line was refused instead of steered:\n%s", drawn)
	}
	select {
	case raw := <-sent:
		if !strings.Contains(raw, `"/remind me tomorrow"`) {
			t.Errorf("the steer carried something else: %s", raw)
		}
	default:
		t.Error("the line did not reach the run")
	}
}

// TestAnUndeliveredInputTheReplNeverSentNamesItsId covers the settle's
// fallback: an input the client did not accept here has no text to read
// back, so the notice names the id the server reported.
func TestAnUndeliveredInputTheReplNeverSentNamesItsId(t *testing.T) {
	out := &bytes.Buffer{}
	m := &machine{r: newRenderer(out), live: &live{}, sessionID: "s1"}
	m.event(protocol.Event{
		Type: "run.settled",
		Payload: map[string]any{"run_id": "r1", "reason": "cancelled", "turns": 1,
			"detail": map[string]any{
				"undelivered_input": []any{map[string]any{"input_id": "elsewhere-7", "mode": "steer"}},
			}},
	}, "r1", &runState{})
	if !strings.Contains(out.String(), "elsewhere-7") {
		t.Errorf("the notice does not name the input:\n%s", out.String())
	}
}

// steering returns a machine with a run active, its transcript, and the
// input the tests submit. Every line the client writes is answered the
// way the server would, and the raw line is handed to sent: a test that
// expects no request gets nothing, and one that expects a request reads
// it there.
func steering(t *testing.T, sent chan string) (*machine, *bytes.Buffer, input) {
	t.Helper()
	out := &bytes.Buffer{}
	lw := &lineWriter{lines: make(chan string, 8)}
	m := &machine{r: newRenderer(out), live: &live{}, sessionID: "s1"}
	server := newServerConn(t, lw)
	m.conn = server.conn
	m.runIDMu.Lock()
	m.runID = "r1"
	m.runIDMu.Unlock()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	// The line is recorded before the answer goes back: the test reads
	// sent once m.line returns, and the call returns as soon as the
	// answer lands.
	go func() {
		for {
			select {
			case raw := <-lw.lines:
				var req struct {
					ID int `json:"id"`
				}
				if err := json.Unmarshal([]byte(raw), &req); err != nil {
					t.Errorf("the line was not one request: %v", err)
					return
				}
				sent <- raw
				server.feed(fmt.Sprintf(`{"id":%d,"result":{"input_id":"i1"}}`, req.ID))
			case <-stop:
				return
			}
		}
	}()
	return m, out, &plainInput{write: func(string) {}}
}

// TestAModelSwitchTakesTheNewModelAndItsWindow covers `/model <name>`:
// the session's chat role moves on the wire, and the statusline names
// the new model and its window.
func TestAModelSwitchTakesTheNewModelAndItsWindow(t *testing.T) {
	// The run after the switch gives the statusline a token count to
	// fill the new window against. The typed harness waits for the fill
	// before /quit, so teardown cannot race the live-state pull.
	server := &fakeServer{t: t, holdSettle: true}
	out, typeLine, code := startTypedRepl(t, server)
	typeLine("/model qwen\n")
	waitFor(t, out, "model → qwen")
	typeLine("say hi\n")
	waitFor(t, out, "allow bash?")
	typeLine("y\n")
	// The held settle fires only after the fill's snapshot reply is on
	// the wire, so wait for the settle and the frame it drew.
	waitFor(t, out, "end_turn")
	waitFor(t, out, "ctx 12k/131k")
	typeLine("/quit\n")
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("the repl exited %d, want 0", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the repl did not exit after /quit")
	}

	transcript := ansi.Strip(out.String())
	if !strings.Contains(transcript, "model → qwen") {
		t.Errorf("the transcript shows no switch:\n%s", transcript)
	}
	// A footerless host rides the statusline in the prompt: the switch
	// names qwen beside the window the run filled, and a switch that
	// kept the old model's name or window would read them here.
	found := false
	for _, line := range strings.Split(transcript, "\n") {
		if strings.Contains(line, "ctx 12k/131k") && strings.Contains(line, "qwen") {
			found = true
		}
	}
	if !found {
		t.Errorf("no prompt names qwen beside its window:\n%s", transcript)
	}

	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 1 || server.switches[0] != "qwen" {
		t.Errorf("the server got the switches %v, want one to qwen", server.switches)
	}
}

// TestTheStatuslineBoundsTheFillByTheInputCap covers an endpoint that takes a
// smaller prompt than its window: the request gate and the compaction measure
// against the prompt the endpoint accepts, so the line shows that bound, not
// the window's whole 400k.
func TestTheStatuslineBoundsTheFillByTheInputCap(t *testing.T) {
	server := &fakeServer{t: t, models: []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 400000, input: 272000, levels: []string{"off", "low"}},
	}, holdSettle: true}
	out, typeLine, code := startTypedRepl(t, server)
	typeLine("say hi\n")
	// The tool call the server's script makes asks for permission; the
	// old piped script's /quit doubled as its denial. Answer it, then
	// wait for the fill the reply's usage drew and the settle that
	// made it final, so /quit cannot land on a run that still reads.
	waitFor(t, out, "allow bash?")
	typeLine("y\n")
	// The held settle fires only after the fill's snapshot reply is on
	// the wire, so the settle's repaint draws the pulled fill: wait for
	// the settle first, then the frame it drew.
	waitFor(t, out, "end_turn")
	waitFor(t, out, "ctx 12k/272k")
	typeLine("/quit\n")
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("the repl exited %d, want 0", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the repl did not exit after /quit")
	}

	if line := ansi.Strip(out.String()); !strings.Contains(line, "ctx 12k/272k") {
		t.Errorf("the statusline does not bound the fill by the 272000-token input cap:\n%s", out)
	}
}

// TestAModelSwitchTheCatalogCannotDescribe covers a switch the server
// accepts for a model the client's catalog does not hold: the session
// moves, and the transcript says the name the wire answered with. The
// window it kept is the pty variant's to pin:
// TestAModelSwitchTheCatalogCannotDescribeKeepsTheWindow.
func TestAModelSwitchTheCatalogCannotDescribe(t *testing.T) {
	// The server answers the switch with a name its catalog does not
	// carry, the way a normalising server would.
	out, typeLine, code := startTypedRepl(t, &fakeServer{t: t, replyAs: "hidden"})
	typeLine("say hi\n")
	waitFor(t, out, "allow bash?")
	typeLine("y\n")
	waitFor(t, out, "end_turn")
	typeLine("/model qwen\n")
	waitFor(t, out, "model → hidden")
	typeLine("/quit\n")
	<-code

}

// TestAModelSwitchToAnUnknownNameIsRefused covers a switch the catalog
// cannot resolve: the refusal reads in the transcript, and the session
// keeps the model it had.
func TestAModelSwitchToAnUnknownNameIsRefused(t *testing.T) {
	out, server := startRepl(t, "/model nope\n/quit\n")

	if !strings.Contains(out, "✗") {
		t.Errorf("the transcript shows no refusal:\n%s", out)
	}
	// The refusal is the matcher's to word: no catalog entry matches
	// the fragment. A failure line that renders anything else — or
	// nothing — is the failure this test watches for.
	if !strings.Contains(out, "no model matches \"nope\"") {
		t.Errorf("the refusal does not name the catalog miss:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 0 {
		t.Errorf("the server took the switch %v", server.switches)
	}
}

// TestAFragmentThatMatchesOneModelSwitchesToIt covers the short form:
// a name nobody types in full is a fragment, and the one model it matches
// is the switch.
func TestAFragmentThatMatchesOneModelSwitchesToIt(t *testing.T) {
	// The run after the switch gives the statusline a token count to
	// fill the new model's window against.
	out, server := startRepl(t, "/model qwe\nsay hi\n/quit\n")

	if !strings.Contains(out, "model → qwen") {
		t.Errorf("the fragment did not switch:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 1 || server.switches[0] != "qwen" {
		t.Errorf("the server got the switches %v, want one to qwen", server.switches)
	}
}

// gemmaFleet is a catalog whose names share the fragment "gemma": the
// session's own model and one it does not run.
func gemmaFleet(t *testing.T) *fakeServer {
	return &fakeServer{
		t: t,
		models: []fakeModel{
			{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
			{name: "gemma-3-27b", modelID: "google/gemma-3-27b", window: 131072, levels: []string{"off"}},
		},
	}
}

// TestAFragmentThatMatchesSeveralListsThemRanked covers the other side:
// the matches read as a numbered list, best first, the session's own model
// marked, and the session does not switch until a number picks one.
func TestAFragmentThatMatchesSeveralListsThemRanked(t *testing.T) {
	out, server := startReplServer(t, "/model gemma\n/quit\n", gemmaFleet(t))

	for _, want := range []string{
		"1. gemma-3-27b · google/gemma-3-27b",
		"2. gemma4 ← · gemma4",
		"/model <number> picks one of these",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the transcript lacks %q:\n%s", want, out)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 0 {
		t.Errorf("a listing switched the model: %v", server.switches)
	}
}

// TestANumberPicksFromTheRankedList covers the pick: the number names a
// model off the list, and the session takes that model and its window.
func TestANumberPicksFromTheRankedList(t *testing.T) {
	out, server := startReplServer(t, "/model gemma\n/model 1\nsay hi\n/quit\n", gemmaFleet(t))

	if !strings.Contains(out, "model → gemma-3-27b") {
		t.Errorf("the numbered pick switched nothing:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 1 || server.switches[0] != "gemma-3-27b" {
		t.Errorf("the server got the switches %v, want one to gemma-3-27b", server.switches)
	}
}

// TestTheModelsCommandAsksTheEndpointsAgain covers `/models`: it reprobes the
// endpoints and lists what they say, so a model a provider just added is one a
// session can switch to without leaving the repl for `poo models`. `/model`
// keeps listing the catalog the session already holds, and switching from it
// asks nothing.
func TestTheModelsCommandAsksTheEndpointsAgain(t *testing.T) {
	out, server := startRepl(t, "/model\n/models\n/quit\n")

	for _, want := range []string{
		"1. gemma4 \u2190 \u00b7 gemma4",
		"/models lists what the endpoints say now",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the transcript lacks %q:\n%s", want, out)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.refreshes != 1 {
		t.Errorf("the client asked for %d reprobes, want one", server.refreshes)
	}
}

// TestAModelsCommandThatCannotReprobeListsWhatItHolds covers a failed refresh:
// the session keeps the catalog it had, says the refresh failed, and lists it, so
// a model switch still works while the endpoints are unreachable.
func TestAModelsCommandThatCannotReprobeListsWhatItHolds(t *testing.T) {
	out, server := startReplServer(t, "/models\n/quit\n", &fakeServer{t: t, refuseRefresh: true})

	if !strings.Contains(out, "the endpoints could not be asked what they serve") {
		t.Errorf("the transcript does not say the refresh failed:\n%s", out)
	}
	if !strings.Contains(out, "1. gemma4") {
		t.Errorf("the transcript does not list the catalog it holds:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.refreshes != 1 {
		t.Errorf("the client asked for %d reprobes, want one", server.refreshes)
	}
}

// TestTheCatalogListIsNumberedAndPickable covers `/model` bare: the
// catalog reads numbered in name order, and a number takes the model off
// that list.
func TestTheCatalogListIsNumberedAndPickable(t *testing.T) {
	out, server := startRepl(t, "/model\n/model 3\n/quit\n")

	for _, want := range []string{
		"1. gemma4 ← · gemma4",
		"2. mystery · mystery",
		"3. qwen · qwen",
		"model → qwen",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the transcript lacks %q:\n%s", want, out)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 1 || server.switches[0] != "qwen" {
		t.Errorf("the server got the switches %v, want one to qwen", server.switches)
	}
}

// TestARolesListingNamesEveryRoleAndItsModel covers `/roles` bare: each
// role the session holds reads with the model it answers to now, and the
// line says how to move one.
func TestARolesListingNamesEveryRoleAndItsModel(t *testing.T) {
	server := &fakeServer{t: t, decider: "decider-model"}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low"}},
		{name: "decider-model", modelID: "decider-model", window: 8192, levels: []string{"off"}, ops: []string{"chat", "systemone"}},
	}
	out, _ := startReplServer(t, "/roles\n/quit\n", server)

	for _, want := range []string{
		"chat → gemma4",
		"decider → decider-model",
		"/roles <role> <model> moves one",
	} {
		if !strings.Contains(ansi.Strip(out), want) {
			t.Errorf("the transcript lacks %q:\n%s", want, ansi.Strip(out))
		}
	}
}

// TestARestoredSessionReadsTheRecordedDecider covers the load path: the
// session's header answers with the decider it recorded, and the listing
// reads it — the same truth the create path carries.
func TestARestoredSessionReadsTheRecordedDecider(t *testing.T) {
	server := &fakeServer{t: t, decider: "recorded-decider"}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low"}},
	}
	stdin, stdout := pipeUp(t, server)
	var out bytes.Buffer
	opts := Options{
		WorkingDir: t.TempDir(),
		ResumeID:   "s1",
		In:         strings.NewReader("/roles\n/quit\n"),
		Out:        &out,
		StartServer: func(args []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return stdin, stdout, func() error { return nil }, nil
		},
	}
	if code := Run(opts); code != 0 {
		t.Fatalf("the repl exited %d, want 0", code)
	}

	if !strings.Contains(ansi.Strip(out.String()), "decider → recorded-decider") {
		t.Errorf("the restored session's listing does not read the recorded decider:\n%s", ansi.Strip(out.String()))
	}
}

// TestTheRolesListingReadsTheSessionOverTheOverlay covers the listing's
// freshness: the decider row reads the session's own answer, not the
// overlay's last write — a configure another connection made shows here.
func TestTheRolesListingReadsTheSessionOverTheOverlay(t *testing.T) {
	server := &fakeServer{t: t, decider: "open-decider", liveDecider: "moved-decider"}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low"}},
	}
	out, _ := startReplServer(t, "/roles\n/quit\n", server)

	// The session's open seeded the overlay with its own decider; the
	// listing's fresh ask answers with the one another connection moved,
	// so a listing that read only the overlay would print open-decider.
	if !strings.Contains(ansi.Strip(out), "decider → moved-decider") {
		t.Errorf("the listing does not read the session's decider:\n%s", ansi.Strip(out))
	}
	if strings.Contains(ansi.Strip(out), "decider → open-decider") {
		t.Errorf("the listing read the overlay's stale decider:\n%s", ansi.Strip(out))
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if got := server.deciderSwitches; len(got) != 0 {
		t.Errorf("a listing moved the decider: %v", got)
	}
}

// TestARolesMoveMovesOneRoleOnTheWire covers `/roles decider <model>`: the
// role moves on the wire alone — the chat model stays — and the listing
// that follows reads the new assignment.
func TestARolesMoveMovesOneRoleOnTheWire(t *testing.T) {
	server := &fakeServer{t: t, decider: "decider-model"}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low"}},
		{name: "other-decider", modelID: "other-decider", window: 8192, levels: []string{"off"}, ops: []string{"chat", "decisions"}},
	}
	out, server := startReplServer(t, "/roles decider other-decider\n/roles\n/quit\n", server)

	if !strings.Contains(ansi.Strip(out), "decider → other-decider") {
		t.Errorf("the transcript shows no decider move:\n%s", ansi.Strip(out))
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.deciderSwitches) != 1 || server.deciderSwitches[0] != "other-decider" {
		t.Errorf("the server got the decider switches %v, want one to other-decider", server.deciderSwitches)
	}
	// A role move is not a chat switch: the wire takes the one change.
	if len(server.switches) != 0 {
		t.Errorf("the server got chat switches %v, want none", server.switches)
	}
}

// TestARolesMoveToAModelThatServesNoDecisionIsRefused covers a decider
// move the catalog cannot serve: the refusal names the model, and the
// role keeps what it answered to.
func TestARolesMoveToAModelThatServesNoDecisionIsRefused(t *testing.T) {
	server := &fakeServer{t: t, decider: "decider-model"}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low"}},
		{name: "chat-only", modelID: "chat-only", window: 8192, levels: []string{"off"}},
		{name: "decider-model", modelID: "decider-model", window: 8192, levels: []string{"off"}, ops: []string{"chat", "systemone"}},
	}
	out, server := startReplServer(t, "/roles decider chat-only\n/roles\n/quit\n", server)

	if !strings.Contains(ansi.Strip(out), "chat-only") || !strings.Contains(ansi.Strip(out), "✗") {
		t.Errorf("the transcript does not refuse the move:\n%s", ansi.Strip(out))
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.deciderSwitches) != 0 {
		t.Errorf("the server took the decider switches %v", server.deciderSwitches)
	}
	if !strings.Contains(ansi.Strip(out), "decider → decider-model") {
		t.Errorf("the follow-up listing does not read the kept role:\n%s", ansi.Strip(out))
	}
}

// TestARolesMoveToAnUnknownModelIsRefused covers a role move the catalog
// cannot resolve: the refusal says so, and nothing goes to the wire.
func TestARolesMoveToAnUnknownModelIsRefused(t *testing.T) {
	server := &fakeServer{t: t, decider: "decider-model"}
	out, server := startReplServer(t, "/roles decider nope\n/quit\n", server)

	if !strings.Contains(ansi.Strip(out), "nope") || !strings.Contains(ansi.Strip(out), "✗") {
		t.Errorf("the transcript does not refuse the unknown model:\n%s", ansi.Strip(out))
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.deciderSwitches) != 0 {
		t.Errorf("the server took the decider switches %v", server.deciderSwitches)
	}
}

// TestARolesUnknownRoleIsRefused covers a role the session does not hold:
// the refusal names the role the line asked for.
func TestARolesUnknownRoleIsRefused(t *testing.T) {
	out, _ := startRepl(t, "/roles manager qwen\n/quit\n")

	if !strings.Contains(ansi.Strip(out), "manager") || !strings.Contains(ansi.Strip(out), "✗") {
		t.Errorf("the transcript does not refuse the unknown role:\n%s", ansi.Strip(out))
	}
}

// TestANumberWithNoListSaysWhereTheListIs covers a pick before anything
// was listed: the repl says so and switches nothing.
func TestANumberWithNoListSaysWhereTheListIs(t *testing.T) {
	out, server := startRepl(t, "/model 2\n/quit\n")

	if !strings.Contains(out, "✗") || !strings.Contains(out, "there is no /model list to pick 2 from") {
		t.Errorf("the transcript does not say there is no list:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 0 {
		t.Errorf("the server took the switch %v", server.switches)
	}
}

// TestANumberTheListCannotHoldSaysSo covers the marks that name no
// model: a number past the end of the list, and the digit that no list
// numbers from.
func TestANumberTheListCannotHoldSaysSo(t *testing.T) {
	out, server := startRepl(t, "/model\n/model 9\n/model 0\n/quit\n")

	// Both marks name no model of the three the list holds: 9 is past
	// its end, and 0 is no mark at all.
	const refusal = "✗ the last /model list has 3 model(s) — /model <number> takes 1-3"
	if n := strings.Count(out, refusal); n != 2 {
		t.Errorf("the transcript says %q %d time(s), want 2:\n%s", refusal, n, out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 0 {
		t.Errorf("the server took the switch %v", server.switches)
	}
}

// TestAFailedSearchDropsTheListItReplaced covers the stale list: a
// search that matches nothing clears the listing it was going to
// replace, so a number after it has nothing to pick from.
func TestAFailedSearchDropsTheListItReplaced(t *testing.T) {
	out, server := startRepl(t, "/model\n/model zzzz\n/model 1\n/quit\n")

	if !strings.Contains(out, "no model matches") {
		t.Fatalf("the search did not fail:\n%s", out)
	}
	if !strings.Contains(out, "there is no /model list to pick 1 from") {
		t.Errorf("the stale list still answered the pick:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 0 {
		t.Errorf("the server took the switch %v", server.switches)
	}
}

// TestAFragmentNoNameHoldsListsNothing covers the empty answer: the repl
// says nothing matches rather than offering the whole catalog.
func TestAFragmentNoNameHoldsListsNothing(t *testing.T) {
	out, _ := startRepl(t, "/model zzz\n/quit\n")

	if !strings.Contains(out, "✗") || !strings.Contains(out, "no model matches") {
		t.Errorf("the transcript does not say nothing matched:\n%s", out)
	}
	if strings.Contains(out, "qwen") {
		t.Errorf("a fragment that matched nothing listed the catalog:\n%s", out)
	}
}

// TestAnExactNameSwitchesWithoutAList covers the names scripts and muscle
// memory use: a fragment that names a catalog entry is the switch, even
// when other entries hold it as a fragment too.
func TestAnExactNameSwitchesWithoutAList(t *testing.T) {
	out, server := startReplServer(t, "/model qwen\n/quit\n", &fakeServer{
		t: t,
		models: []fakeModel{
			{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
			{name: "qwen", modelID: "qwen", window: 131072, levels: []string{"off", "medium"}},
			{name: "qwen-coder", modelID: "qwen-coder", window: 131072, levels: []string{"off"}},
		},
	})

	if !strings.Contains(out, "model → qwen") {
		t.Errorf("the exact name did not switch:\n%s", out)
	}
	if strings.Contains(out, "picks one of these") {
		t.Errorf("the exact name listed candidates instead of switching:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 1 || server.switches[0] != "qwen" {
		t.Errorf("the server got the switches %v, want one to qwen", server.switches)
	}
}

// TestTheThinkingCommandCyclesTheModelSLevels covers `/thinking` with no
// level: it climbs the chat model's own levels in their order, the first
// one when the session runs at none, and the statusline names the level it
// reached.
func TestTheThinkingCommandCyclesTheModelSLevels(t *testing.T) {
	out, server := startRepl(t, "/thinking\n/thinking\n/thinking\n/quit\n")

	for _, want := range []string{"thinking → off", "thinking → low", "thinking → high"} {
		if !strings.Contains(out, want) {
			t.Errorf("the transcript lacks %q:\n%s", want, out)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if got := strings.Join(server.levels, ","); got != "off,low,high" {
		t.Errorf("the server got the levels %q, want off,low,high", got)
	}
}

// TestTheThinkingCycleWrapsAtTheEndOfTheList covers the last level: the
// next one is the first again.
func TestTheThinkingCycleWrapsAtTheEndOfTheList(t *testing.T) {
	out, _ := startRepl(t, "/thinking high\n/thinking\n/quit\n")

	if !strings.Contains(out, "thinking → high") {
		t.Errorf("the named level did not take:\n%s", out)
	}
	if !strings.Contains(out, "thinking → off") {
		t.Errorf("the cycle did not wrap:\n%s", out)
	}
}

// TestANamedThinkingLevelIsSet covers `/thinking <level>`: the level goes
// to the server as it was named, and the statusline shows what the session
// runs at.
func TestANamedThinkingLevelIsSet(t *testing.T) {
	out, server := startRepl(t, "/thinking High\n/quit\n")

	if !strings.Contains(out, "thinking → high") {
		t.Errorf("the transcript shows no level:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.levels) != 1 || server.levels[0] != "high" {
		t.Errorf("the server got the levels %v, want one \"high\"", server.levels)
	}
}

// TestAThinkingLevelTheModelDoesNotTakeIsRefused covers the server's
// refusal: the level stays where it was, and the message names the levels
// the model does take.
func TestAThinkingLevelTheModelDoesNotTakeIsRefused(t *testing.T) {
	out, server := startRepl(t, "/thinking medium\n/quit\n")

	if !strings.Contains(out, "✗") {
		t.Errorf("the transcript shows no refusal:\n%s", out)
	}
	if !strings.Contains(out, "off, low, high") {
		t.Errorf("the refusal does not name the model's levels:\n%s", out)
	}
	if strings.Contains(out, "🧠") {
		t.Errorf("the statusline names a level the session does not run at:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.levels) != 0 {
		t.Errorf("the server took the level %v", server.levels)
	}
}

// TestAModelSwitchTakesTheLevelTheWireReports covers the level across a
// switch: a level the new model does not take is gone, and the transcript
// says where the session runs now.
func TestAModelSwitchTakesTheLevelTheWireReports(t *testing.T) {
	out, _ := startRepl(t, "/thinking high\n/model qwen\n/quit\n")

	if !strings.Contains(out, "model → qwen") {
		t.Errorf("the transcript shows no switch:\n%s", out)
	}
	if !strings.Contains(out, "thinking → off") {
		t.Errorf("the switch did not report the level it left the session at:\n%s", out)
	}
}

// TestAModelSwitchFallsBackToOff covers a move to a model whose levels
// the session's level is not on: the level the session ran at is one
// the new model does not take, and the session falls back to off. The
// pre-switch level is one the target refuses and not off itself, so the
// fallback is an observable transition — the notice renders only when
// the switch itself moves the level.
func TestAModelSwitchFallsBackToOff(t *testing.T) {
	server := &fakeServer{t: t, models: []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
		{name: "narrow", modelID: "narrow", window: 131072, levels: []string{"medium", "high"}},
	}}
	out, _ := startReplServer(t, "/thinking low\n/model narrow\n/quit\n", server)

	stripped := ansi.Strip(out)
	if !strings.Contains(stripped, "model → narrow") {
		t.Errorf("the transcript shows no switch:\n%s", out)
	}
	if !strings.Contains(stripped, "thinking → off") {
		t.Errorf("the switch did not move the level back to off:\n%s", out)
	}
	if got := strings.Count(stripped, "thinking → off"); got != 1 {
		t.Errorf("the transcript shows %d fallback notices, want exactly the switch's one:\n%s", got, out)
	}
}

// TestTheFooterNamesTheLevelTheSessionOpenedAt covers the level's own
// place: the footer's model line names the reasoning the session runs
// at, the way the other doors read the state's model row.
func TestTheFooterNamesTheLevelTheSessionOpenedAt(t *testing.T) {
	l := &live{}
	l.state.Model.Chat = "gemma4"
	l.state.Model.Reasoning = "high"
	var lines []string
	for _, line := range footer.FooterLeft(l.state) {
		var texts []string
		for _, seg := range line.Segments {
			texts = append(texts, seg.Text)
		}
		lines = append(lines, strings.Join(texts, " "))
	}
	joined := strings.Join(lines, " | ")
	for _, want := range []string{"gemma4", "high"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the footer's model line lacks %q:\n%s", want, joined)
		}
	}
}

// TestTheLevellessModelClimbsTheProtocolLevels covers a model that
// declares no levels: the cycle falls back to the protocol's canonical
// order, and wraps from off back to default.
func TestTheLevellessModelClimbsTheProtocolLevels(t *testing.T) {
	m := &machine{
		r:    newRenderer(io.Discard),
		live: &live{},
		catalog: map[string]protocol.ModelInfo{
			"plain": {Name: "plain"},
		},
	}
	m.live.state.Model.Chat = "plain"

	if got, ok, _ := m.nextThinkingLevel(); !ok || got != "default" {
		t.Errorf("the first level is %q (ok %v), want default", got, ok)
	}
	m.live.state.Model.Reasoning = "default"
	if got, ok, _ := m.nextThinkingLevel(); !ok || got != "minimal" {
		t.Errorf("the level after default is %q (ok %v), want minimal", got, ok)
	}
	m.live.state.Model.Reasoning = "xhigh"
	if got, ok, _ := m.nextThinkingLevel(); !ok || got != "max" {
		t.Errorf("the level after xhigh is %q (ok %v), want max", got, ok)
	}
	m.live.state.Model.Reasoning = "max"
	if got, ok, _ := m.nextThinkingLevel(); !ok || got != "off" {
		t.Errorf("the level after max is %q (ok %v), want off", got, ok)
	}
	m.live.state.Model.Reasoning = "off"
	if got, ok, _ := m.nextThinkingLevel(); !ok || got != "default" {
		t.Errorf("the level after off is %q (ok %v), want default", got, ok)
	}
}

// TestAModelWithoutALevelCycleSaysWhatToType covers the models a level
// cycle cannot climb: one whose reasoning is a token budget, and one
// whose reasoning cannot be moved. The repl says what to type instead of
// proposing a level the server refuses on every press, and sends no
// configure at all.
func TestAModelWithoutALevelCycleSaysWhatToType(t *testing.T) {
	for _, tc := range []struct {
		model string
		mode  string
		want  string
	}{
		{"budgeter", "budget", "/thinking <tokens>"},
		{"nothing", "none", "does not control its reasoning"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			server := &fakeServer{t: t, models: []fakeModel{{
				name: tc.model, modelID: tc.model, window: 8192, mode: tc.mode,
			}}}
			out, server := startReplServer(t, "/model "+tc.model+"\n/thinking\n/quit\n", server)
			if !strings.Contains(out, tc.want) {
				t.Errorf("the transcript lacks %q:\n%s", tc.want, out)
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if len(server.levels) != 0 {
				t.Errorf("the repl sent the levels %v, want none", server.levels)
			}
		})
	}
}

// TestANumberThatNamesAModelSwitchesToIt covers the fallthrough: a bare
// number with no list to read is still a catalog name when the catalog
// holds one by that name, so a model called "2" stays reachable.
func TestANumberThatNamesAModelSwitchesToIt(t *testing.T) {
	server := &fakeServer{t: t, chat: "gemma4", models: []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off"}},
		{name: "2", modelID: "2", window: 8192, levels: []string{"off"}},
	}}
	out, server := startReplServer(t, "/model 2\n/quit\n", server)
	if !strings.Contains(out, "model → 2") {
		t.Errorf("the numeric name did not switch:\n%s", out)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.switches) != 1 || server.switches[0] != "2" {
		t.Errorf("the server got the switches %v, want one to \"2\"", server.switches)
	}
}

// TestAnOutOfRangeNumberThatNamesAModelSwitches covers the number that
// is past a listing the session is holding and is also a catalog name:
// the list cannot hold it, so the name wins and the switch happens.
func TestAnOutOfRangeNumberThatNamesAModelSwitches(t *testing.T) {
	server := &fakeServer{t: t, chat: "gemma4", models: []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off"}},
		{name: "gemma-mini", modelID: "gemma-mini", window: 131072, levels: []string{"off"}},
		{name: "3", modelID: "3", window: 8192, levels: []string{"off"}},
	}}
	// "gemma" matches two models, so it lists them; the number 3 is past
	// that two-model list and is read as the catalog name it is.
	out, server := startReplServer(t, "/model gemma\n/model 3\n/quit\n", server)
	for _, want := range []string{". gemma-mini", ". gemma4", "picks one of these", "model → 3"} {
		if !strings.Contains(out, want) {
			t.Errorf("the transcript lacks %q:\n%s", want, out)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if got := server.switches; len(got) == 0 || got[len(got)-1] != "3" {
		t.Errorf("the server got the switches %v, want the last to be \"3\"", got)
	}
}

// TestTheReplHandshakeDeclaresLiveState covers the repl's traffic: its
// connection declares permission_answers and live_state, so the session
// sends the events and asks the repl has always read, and the hints the
// footer's pulls follow.
func TestTheReplHandshakeDeclaresLiveState(t *testing.T) {
	_, server := startRepl(t, "/quit\n")

	server.mu.Lock()
	defer server.mu.Unlock()
	if !server.handshake.Client.Capabilities.LiveState {
		t.Error("the handshake did not declare live_state")
	}
	if !server.handshake.Client.Capabilities.PermissionAnswers {
		t.Error("the handshake lost permission_answers")
	}
	pulled := false
	for _, method := range server.methods {
		if method == protocol.MethodSessionLiveState {
			pulled = true
		}
	}
	if !pulled {
		t.Error("the repl never pulled a live state")
	}
}

// TestAReadCarriesTheChoiceItWasChosenWith covers the captured request: a
// focus cleared between choosing the read and running it must not pair the
// former focus root's path with the full status read, which runs that
// repository's content filters. The request is taken as one value and the
// stale check compares the same value.
func TestAReadCarriesTheChoiceItWasChosenWith(t *testing.T) {
	own := t.TempDir()
	focused := t.TempDir()
	l := &live{}
	l.state.Session.WorkingDir = own
	l.state.Focus = &protocol.LiveFocus{Root: focused, Linked: true}

	req := l.readRequestLocked()
	if req.dir != focused || !req.metadata {
		t.Fatalf("the focus's read is %+v, want the focus root read for its metadata", req)
	}

	// The focus clears before the read runs. The captured request is still the
	// one the read makes, and the stale check no longer matches it.
	l.state.Focus = nil
	if got := l.readRequestLocked(); got != (repoRead{dir: own}) {
		t.Errorf("with the focus cleared the read is %+v, want the session's own directory", got)
	}
	if l.readRequestLocked() == req {
		t.Error("a cleared focus still matches the request the read was chosen with")
	}
}

func TestCompactCommandInREPL(t *testing.T) {
	server := &fakeServer{
		t: t,
		compactResult: protocol.CompactResult{
			Compacted:     true,
			Strategy:      "pointer",
			Form:          "replace",
			ReplacedTurns: 3,
			BeforeTokens:  9000,
			AfterTokens:   1500,
		},
	}
	out, _ := startReplServer(t, "/compact preserve errors\n/quit\n", server)
	if !strings.Contains(out, "compacting context…") {
		t.Errorf("REPL output missing progress notice:\n%s", out)
	}
	if !strings.Contains(out, "compacted 3 turns with pointer (9000 → 1500 tokens)") {
		t.Errorf("REPL output missing compact result:\n%s", out)
	}
	server.mu.Lock()
	reqs := append([]protocol.CompactParams(nil), server.compacts...)
	server.mu.Unlock()
	if len(reqs) != 1 || reqs[0].Instructions != "preserve errors" {
		t.Fatalf("compact requests = %+v, want instructions 'preserve errors'", reqs)
	}

	refused := &fakeServer{t: t, compactErr: "poo: compaction is unavailable"}
	outRefused, _ := startReplServer(t, "/compact\n/quit\n", refused)
	if !strings.Contains(outRefused, "compaction is unavailable") {
		t.Errorf("REPL output missing refusal:\n%s", outRefused)
	}
}
