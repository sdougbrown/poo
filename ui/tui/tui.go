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
	// ResumeID opens the session this id names instead of starting a new one.
	ResumeID string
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
	sess, err := open(ctx, opts)
	term := <-probed
	if err != nil {
		fmt.Fprintf(out, "poo tui: %v\n", err)
		return 1
	}
	defer sess.close()

	m := newModel(ctx, sess, term)
	m.copyScreen = opts.CopyScreen
	program := tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(out), tea.WithContext(ctx))
	_, err = program.Run()
	// The server outlives the interface for a moment while the session
	// closes; nothing is left to draw its last words.
	sess.diags.stop()
	// The title is cleared on the way out, the way the renderer clears one
	// a view set.
	_, _ = io.WriteString(out, term.title(""))
	if line := sessionhint.Exit("poo tui", tuiIdentity(sess, m, opts)); line != "" {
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
}

// open starts the server and opens the session on it.
//
// The handshake declares the contracts the interface needs — permission
// answers, live state and the view surface — and a server that refuses one is a
// server to upgrade, not a server to work around: every state the interface
// renders exists only in the live-state contract.
func open(ctx context.Context, opts Options) (*session, error) {
	diags := newDiagnostics()
	stdin, stdout, wait, err := spawn(opts, diags)
	if err != nil {
		return nil, err
	}
	capability := protocol.ViewCapability{Version: protocol.ViewVersion, Slots: declaredSlots()}
	conn := client.Start(stdout, stdin, client.WithView(capability))
	sess := &session{conn: conn, stdin: stdin, wait: wait, diags: diags}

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
	if profile == "" {
		profile = info.DefaultProfile
	}
	sess.resumed = opts.ResumeID != ""
	if opts.ResumeID != "" {
		// The session is on disk, and the server resolves the store the way
		// this process did: the id alone opens it, and its own header says
		// where it works.
		err = conn.Call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: opts.ResumeID}, &sess.info)
	} else {
		// The welcome reads the profile the session was opened under, and
		// only a create names one: session/load takes no profile, and the
		// session a restore builds runs the one its records hold.
		sess.openedProfile = profile
		err = conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: opts.WorkingDir,
			Profile:    profile,
		}, &sess.info)
	}
	if err != nil {
		sess.close()
		return nil, err
	}
	// The decider and compaction roles have no snapshot row of their own,
	// so the session answer is where they read from, and the state keeps
	// them beside the facts only this machine knows.
	sess.roles = sess.info.Models

	// The read spends any catalog change the server sent before it: the server
	// answers with the catalog it holds now, so a notification that arrived
	// while the session was opening does not cost a second read.
	catalog, err := conn.ReadModels(ctx)
	if err != nil {
		sess.close()
		return nil, err
	}
	sess.catalog = catalog

	// A host renders from the state it assembles, so the client's own pulls and
	// its own assembly are the hostless mode's: with a host they would be a
	// second, competing answer to what the session is doing.
	if !sess.host {
		state, err := conn.LiveState(ctx, sess.info.SessionID)
		if err != nil && !errors.Is(err, client.ErrNoNewState) {
			sess.close()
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

// close ends the session and the server it runs on.
func (s *session) close() {
	if s.conn != nil && s.info.SessionID != "" {
		_ = s.conn.Call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: s.info.SessionID}, nil)
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if s.wait != nil {
		_ = s.wait()
	}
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
// Nothing here waits for the run loop. The server is spawned and can write
// its first diagnostic before the session opens, and the loop does not read
// until it does: a write that handed the line to a program would block the
// copy goroutine, and with it the process, at the moment startup had the most
// to say. The writer only queues, and the interface drains the queue from the
// loop it runs, so a line goes up in the order the server wrote it.
type diagnostics struct {
	mu      sync.Mutex
	held    string
	backlog []string
	// queued says a line is waiting, so the drain in flight wakes for it.
	queued chan struct{}
	// stopped says the interface has ended and no reader is left.
	stopped bool
}

func newDiagnostics() *diagnostics {
	return &diagnostics{queued: make(chan struct{}, 1)}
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

// read takes the queued lines, in the order the server wrote them.
func (d *diagnostics) read() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	lines := d.backlog
	d.backlog = nil
	return lines
}

// stop ends the writer: the interface is gone, so a line has nothing left
// to draw it and the queue is dropped.
func (d *diagnostics) stop() {
	d.mu.Lock()
	d.stopped = true
	d.held = ""
	d.backlog = nil
	d.mu.Unlock()
	// The drain in flight is waiting for a line that will never come.
	select {
	case d.queued <- struct{}{}:
	default:
	}
}

// drain waits for a diagnostic and carries the queued lines, or nothing once
// the interface ends. One drain is in flight at a time: the model issues the
// next as it handles what this one returned, so the lines keep their order.
func (d *diagnostics) drain(ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		d.mu.Lock()
		stopped := d.stopped
		d.mu.Unlock()
		if stopped {
			return nil
		}
		select {
		case <-d.queued:
		case <-ctx.Done():
			return nil
		}
		if lines := d.read(); len(lines) > 0 {
			return diagnosticsMsg{lines: lines}
		}
		return nil
	}
}
