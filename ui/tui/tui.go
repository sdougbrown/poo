// Package tui is poo's fullscreen terminal interface: a Bubble Tea v2 client
// of the same wire the repl speaks.
//
// The interface renders three things: the session's transcript, streamed from
// the events the server sends; the editor, where a line becomes a prompt or a
// steer; and the chrome — a header, a footer and a strip above the editor —
// which a host renders and this client only draws. The keys, the availability
// of every action and the intents they send are the view surface's own, so a
// keypress means the same thing here as it does in any other client.
//
// A server that links no view host is a server the interface still works
// against: it evaluates the base intent table itself over the live state it
// pulls, draws its own footer, and submits and steers exactly as it does with
// a host. That mode is the normal one for a hostless server, not a degraded
// one.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/internal/sessionhint"
	"github.com/sdougbrown/poo/wire/protocol"
)

// ServeSubcommand is the subcommand the interface re-execs itself as to run
// the server.
const ServeSubcommand = client.ServeSubcommand

// Options are the interface's settings.
type Options struct {
	// ServerArgs are the argv the interface starts the server with. The first
	// word is the subcommand, so a settings file reaches the session through
	// the same flags every command takes.
	ServerArgs []string
	// WorkingDir is the directory the session's tools work in.
	WorkingDir string
	// VerifyResumeDir checks that an attached --resume session belongs to
	// WorkingDir (set when --working-dir was explicitly supplied).
	VerifyResumeDir bool
	// ResumeID opens the session this id names instead of starting a new one.
	ResumeID string
	// Attached connects to a shared server. Continue selects a session there.
	Attached        bool
	ReconnectServer string
	Continue        bool
	// Model and Mode override the chat role and persistence on create.
	Model string
	Mode  string
	// Profile is the profile the session runs under. An empty name takes the
	// server's default.
	Profile string
	// In and Out default to the process's own. The interface reads keys from
	// In and draws to Out.
	In  io.Reader
	Out io.Writer
	// SettingsPath is the settings file the line resolved, absolute, and
	// empty when the line named none. The exit hint carries it so the
	// printed command reopens the same settings.
	SettingsPath string
	// SessionDir is the session directory the line resolved, absolute,
	// and empty when the line named none. The exit hint carries it so
	// the printed command reopens the same store.
	SessionDir string
	// Mouse starts the interface capturing the mouse, so the wheel scrolls
	// the transcript. Off (--mouse=false), the terminal keeps the mouse for
	// its own selection. Alt-M or the palette toggles it while it runs.
	Mouse bool
	// CopyScreen preserves screen line breaks in drag copies. The CLI sets
	// it when ui_copy is screen. Otherwise a drag rejoins wrapped lines
	// where possible. The palette toggles it while the interface runs.
	CopyScreen bool
	// StartServer starts the poo server. It returns the server's input, its
	// output, and the wait for its exit. The default runs this binary with the
	// ServerArgs; tests put their own server here.
	StartServer func(args []string) (stdin io.WriteCloser, stdout io.ReadCloser, wait func() error, err error)
}

// Run starts the interface and runs it until the session ends.
//
// The exit code is the process's: zero after a clean quit — including a
// session whose server died mid-run, which the transcript reports — and one
// when the server would not start or refused the handshake.
func Run(opts Options) int {
	in, out := opts.streams()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The terminal is asked while the server starts, so the wait for one
	// that never answers overlaps the server's own start.
	probed := make(chan *adapter, 1)
	go func() { probed <- probeTerminal(in, out, os.Getenv, wallClock{}, opts.Mouse) }()
	// The probe must finish before the tea program starts: both read the
	// same stdin, and bytes the two readers steal from each other would
	// eat typed keys or query answers.
	diags := newDiagnostics()
	sess, err := open(ctx, opts, diags)
	term := <-probed
	if err != nil {
		// The server may have said why on its stderr before the handshake
		// was refused; that is the part a person can act on.
		fmt.Fprintf(out, "poo tui: %v\n", err)
		printDiagnostics(out, diags.finish())
		return commands.StartExitCode(err)
	}
	defer sess.close()

	m := newModel(ctx, sess, term)
	m.copyScreen = opts.CopyScreen
	program := tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(out), tea.WithContext(ctx))
	_, err = program.Run()
	// The session closes before its writer is read: closing it sets the copy
	// of the server's stderr going one last time, and those last lines are
	// the ones a crash is most likely to have left.
	sess.close()
	printDiagnostics(out, diags.finish())
	printDiagnostics(out, m.heldDiagnostics())
	// The title is cleared on the way out, the way the renderer clears one
	// a view set.
	_, _ = io.WriteString(out, term.title(""))
	if m.detached {
		if line := sessionhint.Reconnect(m.sessionID, opts.ReconnectServer); line != "" {
			fmt.Fprintln(out, line)
		}
	} else if line := sessionhint.Exit("poo tui", tuiIdentity(sess, m, opts)); !opts.Attached && line != "" {
		fmt.Fprintln(out, line)
	}
	if err != nil && !errors.Is(err, tea.ErrProgramKilled) {
		fmt.Fprintf(out, "poo tui: %v\n", err)
		return 1
	}
	return 0
}

// streams are the input the interface reads keys from and the output it
// draws to: the options', or the process's own.
func (o Options) streams() (io.Reader, io.Writer) {
	var in io.Reader = os.Stdin
	if o.In != nil {
		in = o.In
	}
	var out io.Writer = os.Stdout
	if o.Out != nil {
		out = o.Out
	}
	return in, out
}

// session is one session on the wire, with the facts the client assembled
// about it.
type session struct {
	shared          bool
	closeOnShutdown bool
	// conn is the connection the interface speaks through.
	conn *client.Conn
	// info is what the handshake and the create or load answered.
	info protocol.SessionInfo
	// init is the server's handshake result.
	init protocol.InitializeResult
	// host says the server negotiated the view surface, so the chrome, the
	// keymap and the availability come from it.
	host  bool
	theme protocol.Theme
	// catalog is the models the connection listed once.
	catalog protocol.ModelsResult
	// roles are the model roles the session's open answered with.
	roles protocol.ModelRoles
	// state is what the client knows about the session: the live state it
	// pulled, plus the facts only this machine knows.
	state client.State
	// resumed says the session was opened from disk rather than started, so
	// its history is paged in before the editor takes a line.
	resumed bool
	// openedProfile names the profile the session was opened under: the
	// client's own option, or the handshake's default when it named none.
	// It is what the welcome reads; the session answer names no profile.
	openedProfile string
	// resumeItems is the history a resumed session pages in, and resumeMore
	// says older items were left out. resumeErr is the failure the paging
	// stopped on, if any: the transcript says it, and the session opens.
	resumeItems []protocol.HistoryItem
	resumeMore  bool
	resumeErr   error
	// stdin and wait own the server process.
	stdin io.WriteCloser
	wait  func() error
	// diags is the writer the server's stderr lands in: the running
	// interface draws it, so a diagnostic reads as a row and not as raw
	// bytes inside the frame.
	diags *diagnostics
	// closed says the session and its server have been ended, so the close
	// before the last of the stderr is read and the deferred one after it
	// end them once.
	closed sync.Once
}

// open starts the server and opens the session on it.
//
// The handshake declares the contracts the interface needs — permission
// answers, live state and the view surface — and a server that refuses one is a
// server to upgrade, not a server to work around: every state the interface
// renders exists only in the live-state contract.
func open(ctx context.Context, opts Options, diags *diagnostics) (*session, error) {
	stdin, stdout, wait, err := spawn(opts, diags)
	if err != nil {
		return nil, err
	}
	capability := protocol.ViewCapability{Version: protocol.ViewVersion, Slots: declaredSlots()}
	conn := client.Start(stdout, stdin, client.WithView(capability))
	sess := &session{conn: conn, stdin: stdin, wait: wait, diags: diags, shared: opts.Attached}

	var info protocol.InitializeResult
	err = conn.Call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "poo-tui",
			Version: "0",
			// The ask overlay answers the asks, so the server routes
			// them here rather than down the permission chain.
			Capabilities: protocol.ClientCapabilities{PermissionAnswers: true},
		},
	}, &info)
	if err != nil {
		sess.close()
		return nil, handshakeFailure(err)
	}
	if opts.Attached && !info.Capabilities.Attach {
		sess.close()
		return nil, commands.ErrUnsupported
	}
	sess.init = info
	sess.host = info.Capabilities.View != nil
	if !sess.host {
		sess.theme, err = hostlessTheme()
		if err != nil {
			sess.close()
			return nil, err
		}
	}

	profile := opts.Profile
	if profile == "" && !opts.Attached {
		profile = info.DefaultProfile
	}
	sess.resumed = opts.ResumeID != "" || opts.Continue
	if !sess.resumed {
		sess.openedProfile = profile
	}
	sess.info, err = commands.Open(conn, commands.Session{WorkingDir: opts.WorkingDir, Profile: profile, Model: opts.Model, Mode: opts.Mode, ResumeID: opts.ResumeID, Continue: opts.Continue, VerifyResumeDir: opts.VerifyResumeDir})
	if err != nil {
		sess.close()
		return nil, err
	}
	// The decider and compaction roles have no snapshot row of their own,
	// so the session answer is where they read from, and the state keeps
	// them beside the facts only this machine knows.
	sess.closeOnShutdown = !sess.shared
	sess.roles = sess.info.Models
	abortStartup := func() {
		if sess.shared && !sess.resumed {
			_, _ = commands.Exit(conn, sess.info.SessionID, commands.Kill)
		}
		sess.close()
	}

	// The read spends any catalog change the server sent before it: the server
	// answers with the catalog it holds now, so a notification that arrived
	// while the session was opening does not cost a second read.
	catalog, err := conn.ReadModels(ctx)
	if err != nil {
		abortStartup()
		return nil, err
	}
	sess.catalog = catalog

	// A host renders from the state it assembles, so the client's own pulls and
	// its own assembly are the hostless mode's: with a host they would be a
	// second, competing answer to what the session is doing.
	if !sess.host {
		state, err := conn.LiveState(ctx, sess.info.SessionID)
		if err != nil && !errors.Is(err, client.ErrNoNewState) {
			abortStartup()
			return nil, err
		}
		sess.assemble(state)
	}
	sess.resume()
	return sess, nil
}

// assemble folds a snapshot and this machine's facts into the client state.
//
// The git facts stay out: no renderer this mode draws reads them, and the
// host assembles them for the sessions it serves. They come back when the
// built-in footer shows a branch.
func (s *session) assemble(state protocol.LiveState) {
	assembled := client.State{LiveState: state, Roles: s.roles}
	assembled.ApplyCatalog(s.catalog)
	s.state = assembled
}

// resume pages a resumed session's history for the transcript to replay.
//
// A page that fails is operational, the repl's contract for the same
// store hiccup: what arrived stays, and the interface says what did not
// load — the session itself opens.
func (s *session) resume() {
	if !s.resumed {
		return
	}
	items, more, err := client.PageHistoryWithOptions(s.conn, s.info.SessionID, s.info.HistoryBeforeSeq, historyPage, historyCap, client.HistoryOptions{IncludeThinking: true})
	s.resumeItems, s.resumeMore = items, more
	s.resumeErr = err
}

// printDiagnostics puts the server's lines on the terminal, for the ones the
// interface ended before it could draw.
func printDiagnostics(out io.Writer, lines []string) {
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
}

// Shared sessions outlive the connection; only standalone sessions close on
// teardown. Attached startup failures clean up newly created sessions in openSession.
func (s *session) close() {
	s.closed.Do(func() {
		if s.closeOnShutdown && s.info.SessionID != "" {
			_, _ = commands.Exit(s.conn, s.info.SessionID, commands.Kill)
		}
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		if s.wait != nil {
			_ = s.wait()
		}
	})
}

// tuiIdentity assembles the exit hint's identity: the opened session's
// facts, folded with the live state's where it carries the session.
func tuiIdentity(sess *session, m *model, opts Options) sessionhint.Identity {
	id := sessionhint.Identity{
		ID:         sess.info.SessionID,
		Mode:       sess.info.Mode,
		OpenName:   sess.info.Name,
		OpenDir:    opts.WorkingDir,
		StoreFlags: sessionhint.StoreFlags(opts.SettingsPath, opts.SessionDir),
	}
	if m.state.Session.ID != "" {
		id.LiveID = m.state.Session.ID
		id.LiveName = m.state.Session.Name
		id.LiveDir = m.state.Session.WorkingDir
	}
	return id
}

// handshakeFailure turns a refused handshake into what the person can act on.
//
// An older server decodes the handshake strictly and refuses a capability it
// does not know: the refusal's own machine code (unknown_field) says so, and
// the field it names says which capability. There is no second handshake: the
// state the interface renders is the live state's, and a server that does not
// speak it has nothing to render.
func handshakeFailure(err error) error {
	var refused *protocol.Error
	if !errors.As(err, &refused) || refused.Data == nil || refused.Data.Code != protocol.DataUnknownField {
		return err
	}
	switch {
	case strings.Contains(refused.Data.Detail, `"view"`):
		return fmt.Errorf("this server does not support the view surface, which the fullscreen interface needs: upgrade poo (%v)", err)
	case strings.Contains(refused.Data.Detail, `"live_state"`):
		return fmt.Errorf("this server does not support live_state, which the fullscreen interface needs: upgrade poo (%v)", err)
	}
	return err
}

// spawn starts the server.
//
// The default runs this binary with the options' argv, so the interface and its
// server are the same build. The server's own errors go through the
// diagnostics writer, which the running interface draws; a writer straight to
// the terminal would land inside the frame the run loop paints.
func spawn(opts Options, diags *diagnostics) (io.WriteCloser, io.ReadCloser, func() error, error) {
	if opts.StartServer != nil {
		return opts.StartServer(opts.ServerArgs)
	}
	return client.StartServer(opts.ServerArgs, diags)
}

// diagnostics writes the server's stderr into the running interface: a
// writer outside the run loop, holding a pipe's partial line until its
// newline lands, so one diagnostic reads as one row above the frame
// instead of raw bytes inside it. Lines that land before the interface runs
// wait in a backlog and go up with the rest.
//
// Nothing here waits for the run loop. The server is spawned, and it can write
// its first diagnostic before the session opens. The loop does not read until
// the session has opened.
//
// So a write must not hand its line to a program: it would block the copy
// goroutine, and the process with it, at the moment startup had the most to
// say. The writer only queues. The interface drains the queue from the loop it
// runs, so a line goes up in the order the server wrote it.
type diagnostics struct {
	mu      sync.Mutex
	held    string
	backlog []string
	// queued says a line is waiting, so the drain in flight wakes for it.
	queued chan struct{}
	// done says the interface has ended, so a drain waiting for a line
	// that will never come leaves.
	done chan struct{}
	// stopped says the interface has ended and no reader is left.
	stopped bool
}

func newDiagnostics() *diagnostics {
	return &diagnostics{queued: make(chan struct{}, 1), done: make(chan struct{})}
}

// Write holds the partial line a pipe's chunk ended in and queues the lines
// it completed. It never waits for the interface to draw them.
func (d *diagnostics) Write(p []byte) (int, error) {
	d.mu.Lock()
	d.held += string(p)
	var lines []string
	for {
		i := strings.IndexByte(d.held, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, d.held[:i])
		d.held = d.held[i+1:]
	}
	d.add(lines)
	d.mu.Unlock()
	return len(p), nil
}

// Flush writes the line the pipe ended without: the server's last
// diagnostic may carry no newline. The waiter calls it, after the copy
// goroutine is done, so no write races the hold.
func (d *diagnostics) Flush() {
	d.mu.Lock()
	held := d.held
	d.held = ""
	d.add([]string{held})
	d.mu.Unlock()
}

// add queues the lines a write completed and wakes the drain. The caller
// holds mu.
func (d *diagnostics) add(lines []string) {
	if d.stopped {
		return
	}
	added := false
	for _, line := range lines {
		// The server's stderr is as untrusted as its wire text.
		if line = sanitize.Line(strings.TrimSuffix(line, "\r")); line == "" {
			continue
		}
		d.backlog = append(d.backlog, line)
		added = true
	}
	if !added {
		return
	}
	select {
	case d.queued <- struct{}{}:
	default:
	}
}

// take takes the queued lines, in the order the server wrote them. The
// caller holds mu, so the lines and the wake that announced them leave
// together.
func (d *diagnostics) take() []string {
	lines := d.backlog
	d.backlog = nil
	return lines
}

// finish ends the writer and returns the lines nothing drew: the interface
// is gone, so the queue has no reader left. The lines come back rather than
// being dropped, and the caller puts them on the terminal the interface has
// stopped painting.
//
// The signal is the writer's own, so a drain waiting on an empty queue leaves
// without waiting for the context.
func (d *diagnostics) finish() []string {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return nil
	}
	d.stopped = true
	lines := d.take()
	if held := sanitize.Line(strings.TrimSuffix(d.held, "\r")); held != "" {
		lines = append(lines, held)
	}
	d.held = ""
	d.mu.Unlock()
	close(d.done)
	return lines
}

// drain carries the queued lines, and waits for one when the queue is empty.
//
// The wait ends on a queued line, on the writer stopping, and on the context.
// An empty wake is answered by waiting again rather than by returning empty:
// the wake carries no line of its own, so a batch taken by one drain can
// leave the next wake stale, and a drain that gave up there would stop the
// chain and lose every line after it.
func (d *diagnostics) drain(ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		for {
			d.mu.Lock()
			lines := d.take()
			done := d.done
			d.mu.Unlock()
			if len(lines) > 0 {
				return diagnosticsMsg{lines: lines}
			}
			select {
			case <-d.queued:
			case <-done:
				return nil
			case <-ctx.Done():
				return nil
			}
		}
	}
}
