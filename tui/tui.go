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
	"os/exec"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// ServeSubcommand is the subcommand the interface re-execs itself as to run
// the server.
const ServeSubcommand = "serve"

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
	// StartServer starts the poo server. It returns the server's input, its
	// output, and the wait for its exit. The default runs this binary with the
	// ServerArgs; tests put their own server here.
	StartServer func(args []string) (stdin io.WriteCloser, stdout io.ReadCloser, wait func() error, err error)
}

// Run starts the interface and runs it until the session ends.
//
// The exit code is the process's: zero after a clean quit, one when the server
// would not start, refused the handshake, or died.
func Run(opts Options) int {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sess, err := open(ctx, opts)
	if err != nil {
		fmt.Fprintf(out, "poo tui: %v\n", err)
		return 1
	}
	defer sess.close()

	m := newModel(ctx, sess)
	program := tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(out), tea.WithContext(ctx))
	if _, err := program.Run(); err != nil && !errors.Is(err, tea.ErrProgramKilled) {
		fmt.Fprintf(out, "poo tui: %v\n", err)
		return 1
	}
	return 0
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
	host bool
	// catalog is the models the connection listed once.
	catalog protocol.ModelsResult
	// state is what the client knows about the session: the live state it
	// pulled, plus the facts only this machine knows.
	state client.State
	// resumed says the session was opened from disk rather than started, so
	// its history is paged in before the editor takes a line.
	resumed bool
	// resumeItems is the history a resumed session pages in, and resumeMore
	// says older items were left out.
	resumeItems []protocol.HistoryItem
	resumeMore  bool
	// stdin and wait own the server process.
	stdin io.WriteCloser
	wait  func() error
}

// open starts the server and opens the session on it.
//
// The handshake declares the contracts the interface needs — permission
// answers, live state and the view surface — and a server that refuses one is a
// server to upgrade, not a server to work around: every state the interface
// renders exists only in the live-state contract.
func open(ctx context.Context, opts Options) (*session, error) {
	stdin, stdout, wait, err := spawn(opts)
	if err != nil {
		return nil, err
	}
	capability := protocol.ViewCapability{Version: protocol.ViewVersion, Slots: declaredSlots()}
	conn := client.Start(stdout, stdin, client.WithView(capability))
	sess := &session{conn: conn, stdin: stdin, wait: wait}

	var info protocol.InitializeResult
	err = conn.Call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "poo-tui",
			Version: "0",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: true,
			},
		},
	}, &info)
	if err != nil {
		sess.close()
		return nil, handshakeFailure(err)
	}
	sess.init = info
	sess.host = info.Capabilities.View != nil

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
		err = conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: opts.WorkingDir,
			Profile:    profile,
		}, &sess.info)
	}
	if err != nil {
		sess.close()
		return nil, err
	}

	if err := conn.Call(protocol.MethodModelsList, protocol.ModelsParams{}, &sess.catalog); err != nil {
		sess.close()
		return nil, err
	}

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
	if err := sess.resume(); err != nil {
		sess.close()
		return nil, err
	}
	return sess, nil
}

// assemble folds a snapshot and this machine's facts into the client state.
func (s *session) assemble(state protocol.LiveState) {
	assembled := client.State{LiveState: state}
	assembled.ApplyCatalog(s.catalog)
	if git, ok := readGit(state.Session.WorkingDir); ok {
		assembled.ApplyGit(git)
	}
	s.state = assembled
}

// resume pages a resumed session's history before the editor takes a line.
func (s *session) resume() error {
	if !s.resumed {
		return nil
	}
	items, more, err := pageHistory(s.conn, s.info.SessionID, s.info.HistoryBeforeSeq)
	if err != nil {
		return err
	}
	s.resumeItems, s.resumeMore = items, more
	return nil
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

// handshakeFailure turns a refused handshake into what the person can act on.
//
// An older server decodes the handshake strictly and refuses a capability it
// does not know. There is no second handshake: the state the interface renders
// is the live state's, and a server that does not speak it has nothing to
// render.
func handshakeFailure(err error) error {
	text := err.Error()
	switch {
	case strings.Contains(text, "live_state"), strings.Contains(text, "unknown_field"):
		return fmt.Errorf("this server does not support live_state, which the fullscreen interface needs: upgrade poo (%v)", err)
	case strings.Contains(text, "view"):
		return fmt.Errorf("this server does not support the view surface, which the fullscreen interface needs: upgrade poo (%v)", err)
	}
	return err
}

// spawn starts the server.
//
// The default runs this binary with the options' argv, so the interface and its
// server are the same build. The server's own errors reach the terminal as they
// happen, because they are the operator's to read.
func spawn(opts Options) (io.WriteCloser, io.ReadCloser, func() error, error) {
	if opts.StartServer != nil {
		return opts.StartServer(opts.ServerArgs)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("tui: finding the server: %w", err)
	}
	args := opts.ServerArgs
	if len(args) == 0 {
		args = []string{ServeSubcommand}
	}
	cmd := exec.Command(exe, args...)
	ownProcessGroup(cmd)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("tui: starting %s: %w", exe, err)
	}
	return stdin, stdout, cmd.Wait, nil
}
