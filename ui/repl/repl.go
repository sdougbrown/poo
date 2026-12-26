// Package repl is poo's line-oriented front door: a wire client that
// runs a session against the poo binary's own serve command and
// renders the conversation in the terminal.
//
// The repl is deliberately small. It holds no run loop of its own and
// no session state beyond what the wire tells it: the server runs the
// session, streams the events, and asks about permissions; the repl
// renders what arrives and sends what is typed. A richer interface
// replaces it without taking anything from it.
package repl

import (
	"context"
	"golang.org/x/term"

	termpkg "github.com/sdougbrown/poo/internal/term"

	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/reeflective/readline"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/internal/sessionhint"
	"github.com/sdougbrown/poo/internal/toolview"
	"github.com/sdougbrown/poo/wire/protocol"
)

// promptMark is the mark the repl reads its lines behind.
const promptMark = "💩❯ "

// ServeSubcommand is the subcommand the repl re-execs itself as to
// run the server.
const ServeSubcommand = client.ServeSubcommand

// Options are the repl's settings.
type Options struct {
	// ServerArgs are the argv the repl starts the server with. The
	// first word is the subcommand, so a settings file reaches the
	// session through the same flags every command takes.
	ServerArgs []string
	// WorkingDir is the directory the session's tools work in. It is
	// also the folder the statusline names.
	WorkingDir string
	// VerifyResumeDir checks that an attached --resume session belongs to
	// WorkingDir (set when --working-dir was explicitly supplied).
	VerifyResumeDir bool
	// ResumeID opens the session this id names instead of starting a
	// new one. A resumed session keeps the working directory and the
	// model it recorded.
	ResumeID string
	// Attached connects to a shared server. Continue selects a session there.
	Attached        bool
	ReconnectServer string
	Continue        bool
	// Model and Mode override the chat role and persistence on create.
	Model string
	Mode  string
	// Profile is the profile the session runs under. An empty name
	// takes the server's default.
	Profile string
	// HistoryFile holds the input history between sessions. An empty
	// name keeps no history.
	HistoryFile string
	// SettingsPath is the settings file the line resolved, absolute, and
	// empty when the line named none. The exit hint carries it so the
	// printed command reopens the same settings.
	SettingsPath string
	// SessionDir is the session directory the line resolved, absolute,
	// and empty when the line named none. The exit hint carries it so
	// the printed command reopens the same store.
	SessionDir string
	// In and Out default to the process's own. Everything the person
	// reads goes to Out; failures render there too, like the rest of
	// the transcript.
	In  io.Reader
	Out io.Writer
	// StartServer starts the poo server. It returns the server's
	// input, its output, and the wait for its exit. The default runs
	// this binary with the ServerArgs; tests put their own server
	// here.
	StartServer func(args []string) (stdin io.WriteCloser, stdout io.ReadCloser, wait func() error, err error)
}

// Run starts the repl and runs it until the session ends.
//
// The exit code is the process's: zero after a clean quit, one when
// the server would not start or died.
func Run(opts Options) int {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}

	r := newRenderer(out)
	// A terminal on both ends pins the input to the bottom. The
	// transcript scrolls in a region above it, so the prompt and the
	// draft hold still while output arrives. A pipe on either end keeps
	// the plain stream, where a redirect or a test reads the words.
	if termIsTerminal(in) && termIsTerminal(out) {
		r.layout = newLayout(out)
	}
	m := &machine{
		opts: opts,
		out:  out,
		in:   in,
		r:    r,
		ctx:  context.Background(),
	}
	code := m.run()
	if opts.Attached {
		if m.detached {
			if line := sessionhint.Reconnect(m.sessionID, opts.ReconnectServer); line != "" {
				fmt.Fprintln(out, line)
			}
		}
		return code
	}
	identity := sessionhint.Identity{
		ID:         m.sessionID,
		Mode:       m.sessionMode,
		OpenName:   m.sessionName,
		OpenDir:    opts.WorkingDir,
		StoreFlags: sessionhint.StoreFlags(opts.SettingsPath, opts.SessionDir),
	}
	if line := sessionhint.Exit("poo repl", withLive(m.live, identity)); line != "" {
		if m.r != nil && m.r.layout == nil && len(m.r.transcript.Bytes()) > 0 && m.r.transcript.Bytes()[len(m.r.transcript.Bytes())-1] != '\n' {
			fmt.Fprintln(out)
		}
		fmt.Fprintln(out, line)
	}
	return code
}

// machine is one repl session: the connection, the session on it, the
// renderer and the status.
type machine struct {
	opts Options
	// ctx bounds the live-state pulls.
	ctx context.Context
	out io.Writer
	in  io.Reader
	r   *renderer
	// live is the state the shared footer renders.
	live *live

	conn            *client.Conn
	sessionID       string
	sessionName     string
	sessionMode     string
	wait            func() error
	serverStdin     io.WriteCloser
	closeOnShutdown bool
	confirmExit     bool
	detached        bool
	// catalog holds the models models/list reported, by name: the
	// listing and the statusline read it instead of calling again.
	catalog map[string]protocol.ModelInfo

	// gate asks the reader for the next line, and lines carries what
	// it read. One goroutine owns the input for the whole session,
	// and the gate keeps it to one read in flight — which is what
	// lets the editor's close wait that one read out. The Escape
	// that stops a run has to arrive while the run streams.
	gate  chan struct{}
	lines chan lineResult
	// reading says a read is in flight. Only the main loop sets it.
	reading bool
	// ask is the permission ask that waits for an answer, nil when
	// none does. askMu guards it: the main loop writes it, and the
	// editor's key dispatch reads it through prompt().
	ask   *client.Ask
	askMu sync.Mutex
	// eof says the input ended: the session ends once the run that
	// was streaming settles.
	eof bool
	// state renders the run the session is on, nil when idle.
	state *runState
	// frame ticks the preview a delta left dirty, while a run streams.
	// The main goroutine owns it; nil when idle.
	frame *time.Ticker
	// esc carries the run an Escape asked to stop.
	esc           chan string
	inspect       chan struct{}
	inspectScroll chan int
	toolInputs    chan toolInputResult
	// runID is the run the session is working on, empty when idle.
	// The cancel names it: the wire refuses a run/cancel that does
	// not say what to stop.
	runIDMu sync.Mutex
	runID   string
	// limitWaitShown is the run whose wait for a limit reset was already
	// announced.
	limitWaitShown string
	// steers holds accepted lines in submission order until delivery or settle.
	steers []pendingSteer
	// lastMatches holds the models the last listing offered, in the
	// order it numbered them: a bare number picks out of it. It is the
	// only state a pick keeps, and a listing replaces it whole.
	lastMatches []string
}

// lineResult is one read from the input.
type lineResult struct {
	line string
	err  error
}

// streamFrame is how often the run loop paints the preview a delta left
// dirty: a long block coalesces its frames instead of rendering every
// token.
const streamFrame = 33 * time.Millisecond

// resizeDebounce is how long a size change settles before the screen is
// rebuilt. Dragging a window's edge emits a burst of signals milliseconds
// apart, and only the size the drag stopped at is worth painting at.
const resizeDebounce = 35 * time.Millisecond

// input reads the lines a person types. A terminal gets the readline
// editor with its vi mode; anything else gets plain lines, so a pipe
// or a test drives the repl too.
//
// Only read runs on the reader's goroutine. The main loop calls close,
// and prompt is called from the main loop and from the editor's key
// dispatch: it only publishes the text and wakes the editor, so the
// key goroutine may republish a changed prompt mid-read.
type input interface {
	// prompt shows the prompt, here and for the next read.
	prompt(p string)
	// read reads one line. An end of input is io.EOF.
	read() (string, error)
	// close releases the input. It runs with a read possibly still
	// blocked. An input that can abort the read must not return
	// until it has left, for Run returns behind the close. One that
	// cannot leaves its reader parked on its stream until the
	// process leaves.
	close()
}

// termIsTerminal reports whether the file behind f is a terminal.
//
// The question and its answer are internal/term's, so a command that asks it and the repl
// that asks it agree on every input.
func termIsTerminal(f any) bool {
	return termpkg.IsTerminal(f)
}

// run starts the server, opens the session and loops until the person
// quits or the server goes away.
func (m *machine) run() int {
	// The shutdown runs even when the start failed part way: a
	// handshake that failed with the server still alive leaves the
	// session and the pipes for it to close.
	defer m.shutdown()
	if err := m.start(); err != nil {
		m.r.failure(err.Error())
		return commands.StartExitCode(err)
	}

	quit := make(chan struct{})
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	// Restore the terminal before another interrupt can kill the process
	// during server shutdown. Close the editor before releasing its rows.
	if m.r.layout != nil {
		defer m.r.layout.leave()
	}
	input := m.newInput()
	defer input.close()
	m.gate = make(chan struct{})
	m.lines = make(chan lineResult)
	m.esc = make(chan string, 1)
	m.inspect = make(chan struct{}, 1)
	m.inspectScroll = make(chan int, 1)
	m.toolInputs = make(chan toolInputResult, 1)
	defer m.disarmFrame()

	resizes := make(chan os.Signal, 1)
	var settle *time.Timer
	var settled <-chan time.Time
	if m.r.layout != nil && hasResizeSignals {
		resizeSignals(resizes)
		defer signal.Stop(resizes)
		settle = time.NewTimer(resizeDebounce)
		settle.Stop()
		defer settle.Stop()
		settled = settle.C
	}
	// The handshake is done and Ctrl-C has a handler: the terminal can
	// give up its bottom rows now, and every way out restores them.
	if m.r.layout != nil {
		m.r.layout.enter()
	}
	go func() {
		for range interrupts {
			if runID := m.activeRun(); runID != "" && !m.opts.Attached {
				m.cancelRun(runID)
			} else {
				// An idle Ctrl-C ends the session, the way every
				// interactive tool quits: the exit code is the
				// one a signal termination carries.
				close(quit)
				return
			}
		}
	}()

	m.greet()
	stop := make(chan struct{})
	defer close(stop)
	go m.readLines(input, stop)
	defer m.flushPending()

	for {
		// The read stays live while a run streams: Escape and Ctrl-C
		// are keys, and a key needs a reader.
		var open chan struct{}
		if !m.reading && !m.eof {
			input.prompt(m.prompt())
			open = m.gate
		}
		select {
		case open <- struct{}{}:
			m.reading = true
		case session := <-m.conn.LiveReady():
			if session == m.sessionID {
				m.live.pull(m.ctx, m.conn, m.sessionID)
				m.announceLimitWait()
				m.repaintFooter()
			}
		case _, ok := <-m.conn.ModelsReady():
			if !ok {
				return m.gone()
			}
			if err := m.readCatalog(); err != nil {
				m.r.failure(fmt.Sprintf("the models could not be read: %v", err))
			}
		case evt, ok := <-m.conn.Events():
			if !ok {
				return m.gone()
			}
			if code, done := m.handleEvent(evt, input); done {
				return code
			}
		case req, ok := <-m.conn.Asks():
			if !ok {
				return m.gone()
			}
			if code, done := m.handleAsk(req, input); done {
				return code
			}
		case <-m.frameTick():
			m.r.paintPending()
			m.r.paintHintFrame()
			m.r.paintSpinner()
		case <-resizes:
			// Intermediate drag sizes are not worth painting. Standing rows
			// used the old width, so pause painting until the drag settles.
			m.r.stallForResize()
			settle.Reset(resizeDebounce)
		case <-settled:
			if width, height, ok := m.r.layout.size(); ok {
				footer := 0
				if editor, ok := input.(*editorInput); ok {
					footer = editor.resizeRows(width)
				}
				m.r.resize(width, height, footer)
				input.prompt(m.prompt())
			} else {
				m.r.clearStall()
			}
		case runID := <-m.esc:
			m.cancelRun(runID)
		case <-m.inspect:
			m.r.toggleInspection()
			m.loadToolInput(m.r.inspected, stop)
		case direction := <-m.inspectScroll:
			if m.r.layout != nil {
				m.r.layout.scrollInspection(direction)
			}
		case result := <-m.toolInputs:
			result.call.FinishInput(result.arguments, result.err)
			m.r.paintInspection()
		case res := <-m.lines:
			m.reading = false
			if code, done := m.line(res, input); done {
				return code
			}
		case <-quit:
			if m.opts.Attached {
				if _, err := commands.Exit(m.conn, m.sessionID, commands.Detach); err != nil {
					if !commands.ExitAlreadyEnded(err) {
						m.r.failure(err.Error())
					}
				} else {
					m.detached = true
				}
			}
			return 130
		}
	}
}

// readLines owns the input: one read at a time, behind the prompt the
// main loop set. It ends when the session does.
func (m *machine) readLines(input input, stop <-chan struct{}) {
	for {
		select {
		case <-m.gate:
			line, err := input.read()
			select {
			case m.lines <- lineResult{line: line, err: err}:
			case <-stop:
				return
			}
			if err != nil && !errors.Is(err, readline.ErrInterrupt) && !(m.opts.Attached && errors.Is(err, io.EOF)) {
				return
			}
		case <-stop:
			return
		}
	}
}

// line handles one read: an interrupt, the end of the input, the
// answer to an ask, a line submitted while a run works, or a command.
func (m *machine) line(res lineResult, input input) (int, bool) {
	switch {
	case errors.Is(res.err, readline.ErrInterrupt):
		// The editor has already cleared the line it held, so the
		// interrupt cleared what was typed. It erases its own line on a
		// submit, so the ^C the prompt used to draw belongs to the
		// transcript. An interrupt with nothing to clear is the person
		// leaving.
		m.r.write("^C\n")
		if res.line == "" {
			if m.opts.Attached {
				if m.confirmExit {
					return m.exit(commands.Detach)
				}
				return m.exit(commands.Quit)
			}
			return 130, true
		}
		return 0, false
	case res.err != nil:
		if !errors.Is(res.err, io.EOF) {
			m.r.failure(res.err.Error())
			return 0, true
		}
		if m.opts.Attached {
			// Ctrl-D at a terminal can be followed by a confirmation. A
			// closed pipe cannot answer: detach cleanly and print the reconnect hint.
			if m.confirmExit {
				return m.exit(commands.Detach)
			}
			return m.exit(commands.Quit)
		}
		// An input that ended is the session's end, but a run that
		// streams still has events worth reading: the end waits for
		// the settle.
		m.eof = true
		if m.ask != nil {
			m.answer("", input)
		}
		if m.activeRun() != "" {
			return 0, false
		}
		return 0, true
	}
	text := strings.TrimSpace(res.line)
	// An accepted line leaves the editor's frame standing on the footer
	// rows: the editor clears only below the line it held. The echo the
	// transcript is about to write would read twice — once from the
	// frame, once from the region — so the rows go first. A line with
	// nothing on it writes no echo, and the standing frame is the next
	// prompt's own, so the erase would open the blank window a frame's
	// preparation never does. The next prompt repaints the rows through
	// prepare.
	if res.err == nil && text != "" && m.r.layout != nil {
		m.r.layout.takeEditor()
	}
	command, arg := commands.Resolve(text)
	switch {
	case m.confirmExit:
		if action, ok := commands.ParseExitChoice(text); ok {
			m.confirmExit = false
			if action == "" {
				return 0, false
			}
			return m.exit(action)
		}
		if m.ask != nil {
			m.confirmExit = false
			m.answer(text, input)
			return 0, false
		}
		m.r.notice(commands.Choices)
		return 0, false
	case m.opts.Attached && (command.Name == commands.Quit || command.Name == commands.Kill || command.Name == commands.Detach):
		return m.exit(command.Name)
	case m.ask != nil:
		m.answer(text, input)
		return 0, false
	case text == "":
		return 0, false
	case command.Name == commands.BG:
		m.backgroundCall()
		return 0, false
	case m.activeRun() != "":
		// A run takes one prompt at a time, so a line submitted while
		// it works is not the next one. A line that is not a command
		// is a steer: it rides the active run and reaches the model at
		// the run's next turn end. A command still waits — the run is
		// working, and the transcript says so, the way it always has.
		if command.Available(commands.REPL) {
			m.r.notice("the run is working — Esc stops it; %q was not sent", text)
			return 0, false
		}
		m.steer(text)
		return 0, false
	default:
		return m.command(text, command, arg)
	}
}

// prompt is the prompt the next read sits behind: the ask's when a
// decision waits, the mark otherwise. A host with no pinned footer
// rides the statusline in the prompt instead — the bottom row is the
// layout's to paint, and there is none.
func (m *machine) prompt() string {
	m.askMu.Lock()
	ask := m.ask
	m.askMu.Unlock()
	if ask != nil {
		return askPrompt(ask.Params)
	}
	if m.r == nil || m.r.layout == nil {
		if line := m.live.line(); line != "" {
			return line + " " + promptMark
		}
	}
	return promptMark
}

// repaintFooter sends the state's footer row down. The state's
// changes funnel through the pull, and the paint follows it, so a
// change and its paint cannot separate.
func (m *machine) repaintFooter() {
	m.paintStatusline()
}

// paintStatusline sends the statusline to the footer's bottom row. A
// host without the pinned footer reads nothing here — its prompt
// carries the statusline instead.
func (m *machine) paintStatusline() {
	if m.r == nil || m.r.layout == nil {
		return
	}
	m.r.layout.setStatus(m.live.line())
}

// askPrompt is the line a permission decision is typed behind.
func askPrompt(ask protocol.AskParams) string {
	return ansiYellow + "  allow " + sanitize.Line(ask.Tool) + "? [y/N] " + ansiReset
}

// gone is the exit code a lost server carries.
func (m *machine) gone() int {
	if m.opts.Attached && m.sessionID != "" {
		m.detached = true
	}
	if m.conn != nil && m.conn.Err() != nil {
		m.r.failure(m.conn.Err().Error())
	} else {
		m.r.failure(client.ErrServerClosed.Error())
	}
	return 1
}

// start starts the server, does the handshake, opens the session and
// reads the model's prompt limit for the statusline.
func (m *machine) start() error {
	stdin, stdout, wait, err := m.server()
	if err != nil {
		return err
	}
	m.conn = client.Start(stdout, stdin, client.WithLiveState())
	m.wait = wait
	m.serverStdin = stdin

	var info protocol.InitializeResult
	err = m.conn.Call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "poo-repl",
			Version: "0",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: true,
			},
		},
	}, &info)
	if err != nil {
		return err
	}

	if m.opts.Attached && !info.Capabilities.Attach {
		return commands.ErrUnsupported
	}
	profile := m.opts.Profile
	if profile == "" && !m.opts.Attached {
		profile = info.DefaultProfile
	}
	session, err := commands.Open(m.conn, commands.Session{WorkingDir: m.opts.WorkingDir, Profile: profile, Model: m.opts.Model, Mode: m.opts.Mode, ResumeID: m.opts.ResumeID, Continue: m.opts.Continue, VerifyResumeDir: m.opts.VerifyResumeDir})
	if err != nil {
		return err
	}
	m.closeOnShutdown = !m.opts.Attached
	m.sessionID = session.SessionID
	m.sessionName = session.Name
	m.sessionMode = session.Mode
	abortStartup := func() {
		if m.opts.Attached && m.opts.ResumeID == "" && !m.opts.Continue {
			_, _ = commands.Exit(m.conn, m.sessionID, commands.Kill)
		}
	}
	// The shared footer renders the live state: the model row, the
	// reasoning and the context's fill are the snapshot's to answer,
	// where the repl's own status fields stood. A server that does not
	// serve live state — a documented configuration — rides the session
	// answer's model row instead, and pulls stop for it.
	l, err := newLive(m.ctx, m.conn, m.sessionID, m.opts.WorkingDir, info.Capabilities.LiveState, m.opts.Attached, session.Models.Chat)
	if err != nil {
		abortStartup()
		return err
	}
	// The decider role has no snapshot row of its own, so the session
	// answer is where the role reads from, and the live keeps it beside
	// the repository facts.
	l.applyDecider(session.Models.Decider)
	l.onChange = m.repaintFooter
	m.live = l
	m.repaintFooter()
	for _, warning := range session.Warnings {
		m.r.warning(warning)
	}
	if notice := recoveryNotice(session); notice != "" {
		m.r.warning(notice)
	}

	// The catalog names every model the session may switch to, and
	// the chat model's entry carries the window and the input cap the
	// statusline bounds the fill by, and the reasoning levels /thinking
	// cycles.
	if err := m.readCatalog(); err != nil {
		abortStartup()
		return err
	}

	if m.opts.ResumeID != "" || m.opts.Continue {
		m.replay()
	}
	return nil
}

// recoveryNotice says what a load recovered, in one line: the torn tail
// it cut and the runs it marked interrupted. A load that recovered
// nothing has no notice.
func recoveryNotice(info protocol.SessionInfo) string {
	var recovered []string
	if info.RecoveredTail {
		recovered = append(recovered, "a torn tail was cut")
	}
	if runs := len(info.InterruptedRuns); runs > 0 {
		recovered = append(recovered, fmt.Sprintf("%d interrupted run(s) marked", runs))
	}
	if len(recovered) == 0 {
		return ""
	}
	return "the session was recovered: " + strings.Join(recovered, ", ")
}

// The scrollback a resumed session shows: the size of the page the repl
// asks for, and the most items it renders of them. The two are the
// server's history limits, the page a session/history call answers
// with and the largest one it may ask for.
const (
	historyPage  = protocol.DefaultHistoryLimit
	historyItems = protocol.MaxHistoryLimit
)

// replay renders the scrollback of the session the repl resumed, oldest
// first, so the person reads the conversation the session already had.
//
// The history stays the server's: nothing here goes back to the model.
// The pages are read backwards from the newest item, and a session with
// more items than the cap says that older history is not shown instead
// of paging through all of it. A page that fails keeps what arrived and
// warns, and the session still opens.
func (m *machine) replay() {
	items, truncated, err := client.PageHistoryWithOptions(m.conn, m.sessionID, 0, historyPage, historyItems, client.HistoryOptions{IncludeThinking: true})
	if err != nil {
		m.r.warning("the session's history could not be read: " + err.Error())
	}
	if truncated {
		m.r.notice("older history is not shown")
	}
	for _, item := range items {
		m.replayItem(item)
	}
	m.r.finishTools()
}

// replayItem renders one item of a resumed session's history.
//
// An item the transcript has no place for — a run's boundary, a
// permission decision, a job's — is skipped: the transcript shows the
// conversation, and a compaction is the one structural change worth a
// line.
//
// Strip terminal escapes before rendering. Sanitize reasoning before
// checking whether it has enough text to warrant a heading.
func (m *machine) replayItem(item protocol.HistoryItem) {
	switch item.Type {
	case "message":
		switch item.Role {
		case "user":
			m.replayUser(item)
		case "assistant":
			m.r.reply(ansi.Strip(item.Text), sanitize.Text(item.Thinking))
		}
	case "tool_call", "tool_result":
		m.r.toolItem(item, false)
	case "compaction":
		m.r.notice("the view was compacted: %s", sanitize.Text(item.Text))
	}
}

// replayUser renders a user-role message the way the live transcript
// drew it.
//
// A line the person typed is the prompt the session ran; a line that
// rode a run — a steer, an interrupt or a follow-up — is the steer's
// echo, which is how the live path draws the one of them it sends. Any
// other origin is a line nobody typed — a job's result, a feed's
// message, a hook's step, the session's own notice — and the live
// transcript draws none of them, so the replay draws none either. An
// item with no origin at all is a record older than the origin or a
// binary that does not report it, and it reads as the prompt it always
// did.
func (m *machine) replayUser(item protocol.HistoryItem) {
	// The origin says how the line reads; the classifier owns the
	// vocabulary, so a new person-typed origin edits one place.
	switch client.LineKindOf(item.Origin) {
	case client.LineSteer:
		m.r.steerPrompt(sanitize.Text(item.Text))
	case client.LinePrompt:
		m.r.userPrompt(sanitize.Text(item.Text))
	}
}

// server starts the poo server.
//
// The default runs this binary with the options' argv, so a repl and
// its server are the same build. The server's own errors reach the
// terminal as they happen, because they are the operator's to read: a
// layout receives them through a writer that holds partial lines, and
// the plain path keeps the process's stderr.
func (m *machine) server() (io.WriteCloser, io.ReadCloser, func() error, error) {
	if m.opts.StartServer != nil {
		return m.opts.StartServer(m.opts.ServerArgs)
	}
	var stderr io.Writer = os.Stderr
	if m.r != nil && m.r.layout != nil {
		stderr = &layoutStderr{l: m.r.layout}
	}
	return client.StartServer(m.opts.ServerArgs, stderr)
}

// layoutStderr writes through a layout, so a writer outside the run
// loop lands above the footer without touching the renderer's state. A
// pipe's write is not a row: a line split across chunks is held until
// its newline lands, so one diagnostic reads as one row.
type layoutStderr struct {
	l *layout
	// held is the partial line the pipe has not finished.
	held string
}

func (w *layoutStderr) Write(p []byte) (int, error) {
	w.held += string(p)
	for {
		i := strings.IndexByte(w.held, '\n')
		if i < 0 {
			break
		}
		w.l.write(sanitize.Rendered(w.held[:i+1]))
		w.held = w.held[i+1:]
	}
	return len(p), nil
}

// Flush writes the line the pipe ended without: a server's last
// diagnostic may carry no newline. The waiter calls it, after the copy
// goroutine is done, so no write races the hold.
func (w *layoutStderr) Flush() {
	if w.held == "" {
		return
	}
	w.l.write(sanitize.Rendered(w.held) + "\n")
	w.held = ""
}

// newInput builds the line reader for the session. The editor is
// hardwired to the process's own stdio, so it only runs when the repl's
// input is exactly that terminal and the output is a terminal too —
// frames would land in a redirect otherwise; anything else reads plain
// lines.
func (m *machine) newInput() input {
	if f, ok := m.in.(interface{ Fd() uintptr }); ok &&
		term.IsTerminal(int(f.Fd())) && f.Fd() == os.Stdin.Fd() &&
		termIsTerminal(m.out) {
		if e := newEditor(m); e != nil {
			return e
		}
		if m.r.layout != nil {
			// The pinned layout belongs to the editor. Without it the
			// transcript goes back to the plain stream, where a
			// terminal without an editor reads from.
			m.r.layout.leave()
			m.r.transcript.WriteString(m.r.layout.transcriptText())
			m.r.layout = nil
		}
	}
	return &plainInput{scanner: bufio.NewScanner(m.in), write: m.r.write}
}

// greet says the session is open.
func (m *machine) greet() {
	if m.opts.Attached {
		m.r.notice("poo repl · attached — /help for the commands, /detach to leave running")
		return
	}
	m.r.notice("poo repl — /help for the commands, /quit to leave")
}

// command runs one input line. The bool says the repl is done, and
// the code is the exit code it takes.
func (m *machine) command(line string, command commands.Command, arg string) (int, bool) {
	if command.Name != "" && !command.Available(commands.REPL) {
		m.r.notice("%s is available only in the TUI", command.Name)
		return 0, false
	}
	switch command.Name {
	case commands.Quit, commands.Kill, commands.Detach:
		return m.exit(command.Name)
	case commands.HelpList:
		m.r.notice("%s\nanything else     a prompt for the session", commands.Help(commands.REPL))
		return 0, false
	case commands.Less:
		if err := m.r.page(m.in); err != nil {
			m.r.failure(err.Error())
		}
		return 0, false
	case commands.Model:
		if arg == "" {
			m.listModels(m.catalogNames(), "/model <text> filters this list, /model <number> picks from it")
			return 0, false
		}
		m.switchModel(arg)
		return 0, false
	case commands.Models:
		// The command's own name is the ask: the endpoints are probed, and the
		// list is what they say now, so a model a provider added since the
		// session opened is one it can switch to.
		m.refreshCatalog()
		if arg != "" {
			m.switchModel(arg)
			return 0, false
		}
		m.listModels(m.catalogNames(), "/models lists what the endpoints say now — /models <text> filters it, /models <number> picks from it")
		return 0, false
	case commands.Roles:
		m.roles(arg)
		return 0, false
	case commands.Cancel:
		if wait := m.live.limitWait(); wait != nil && m.activeRun() == "" {
			m.r.notice("the session will not continue by itself")
			_ = m.conn.Call(protocol.MethodRunCancel, protocol.CancelParams{SessionID: m.sessionID, RunID: wait.RunID}, nil)
			return 0, false
		}
		m.cancelRun(m.activeRun())
		return 0, false
	case commands.Thinking:
		m.thinking(arg)
		return 0, false
	case commands.CD:
		m.cd(arg)
		return 0, false
	case commands.Copy:
		m.r.copyLastReply()
		return 0, false
	case commands.Compact:
		m.compact(arg)
		return 0, false
	}
	if err := m.startRun(line); err != nil {
		if isShutdown(err) {
			return m.gone(), true
		}
		m.r.failure(err.Error())
	}
	return 0, false
}

// switchModel moves the session's chat role to the model a person named.
//
// The name is what they remember, not what the catalog says: an exact
// name switches as it always has, and anything else is a fragment that
// matches the catalog. One match is the switch, several are a list to
// pick from, and a bare number takes a number off the last list.
func (m *machine) switchModel(fragment string) {
	if fragment == "" {
		m.r.failure("which model? /model lists them")
		return
	}
	// A bare number picks from the last listing. A catalog that holds a
	// model by that number keeps it reachable by name.
	if n, ok := pickIndex(fragment); ok {
		if n >= 1 && n <= len(m.lastMatches) {
			m.configureModel(m.lastMatches[n-1])
			return
		}
		if _, named := m.catalog[fragment]; !named {
			m.failureNoPick(n)
			return
		}
	}
	if _, ok := m.catalog[fragment]; ok {
		m.configureModel(fragment)
		return
	}
	matches := rankModels(m.catalogNames(), fragment, m.live.chatModel())
	switch len(matches) {
	case 0:
		m.lastMatches = nil
		m.r.failure(fmt.Sprintf("no model matches %q — /model lists them", fragment))
	case 1:
		m.configureModel(matches[0])
	default:
		m.listModels(matches, "/model <number> picks one of these")
	}
}

// pickIndex reads a listing's mark: all its digits, or no number at all.
func pickIndex(s string) (int, bool) {
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// failureNoPick says why a bare number picked nothing.
func (m *machine) failureNoPick(n int) {
	if len(m.lastMatches) == 0 {
		m.r.failure(fmt.Sprintf("there is no /model list to pick %d from — /model <text> searches the catalog", n))
		return
	}
	m.r.failure(fmt.Sprintf("the last /model list has %d model(s) — /model <number> takes 1-%d",
		len(m.lastMatches), len(m.lastMatches)))
}

// cd shows where the session is working, or points it at a directory.
//
// The bare command lists the repository roots the session has written to
// and marks the one the footer draws; a directory pins the focus there,
// and "-" clears the pin so the derivation follows the session's calls
// again.
func (m *machine) compact(focus string) {
	m.r.notice("compacting context…")
	var result protocol.CompactResult
	if err := m.conn.Call(protocol.MethodSessionCompact, protocol.CompactParams{
		SessionID:    m.sessionID,
		Instructions: focus,
	}, &result); err != nil {
		m.r.failure(err.Error())
		return
	}
	if result.Compacted {
		m.live.pull(m.ctx, m.conn, m.sessionID)
		m.announceLimitWait()
		m.repaintFooter()
	}
	m.r.notice("%s", commands.FormatCompactResult(result))
}

func (m *machine) cd(arg string) {
	params := protocol.FocusParams{SessionID: m.sessionID}
	switch arg {
	case "":
	case "-":
		params.Clear = true
	default:
		params.Dir = arg
	}
	var result protocol.FocusResult
	if err := m.conn.Call(protocol.MethodSessionFocus, params, &result); err != nil {
		m.r.failure(err.Error())
		return
	}
	var current string
	if result.Focus != nil {
		current = result.Focus.Root
	}
	if params.Clear || params.Dir != "" {
		m.live.pull(m.ctx, m.conn, m.sessionID)
		m.announceLimitWait()
		m.repaintFooter()
	}
	if len(result.Roots) == 0 {
		m.r.notice("no work outside %s yet — /cd <dir> points the footer elsewhere", m.opts.WorkingDir)
		return
	}
	for _, root := range result.Roots {
		mark := "  "
		if root == current {
			mark = "← "
		}
		m.r.notice("%s%s", mark, root)
	}
}

// listModels writes models as a numbered list, marks the one the session
// runs at, says how to pick out of it, and keeps it for the number.
func (m *machine) listModels(names []string, hint string) {
	m.lastMatches = names
	for i, name := range names {
		shown := name
		if name == m.live.chatModel() {
			shown += " ←"
		}
		m.r.notice("%d. %s · %s", i+1, shown, m.catalog[name].ModelID)
	}
	if hint != "" {
		m.r.notice("%s", hint)
	}
}

// configureModel points the session's chat role at a model the catalog
// holds, and takes the new model's prompt limit for the statusline.
//
// The switch is the wire's own: session/configure changes the models
// between runs, and the answer names what the session talks to now.
// A name the catalog does not hold is the server's to refuse.
func (m *machine) configureModel(name string) {
	var res protocol.ConfigureResult
	err := m.conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
		SessionID: m.sessionID,
		Models:    &protocol.ModelRoles{Chat: name},
	}, &res)
	if err != nil {
		m.r.failure(err.Error())
		return
	}
	// The level is the new model's to take, so the wire says where the
	// session runs now: a model that cannot take the level it had takes
	// the session to another one, and the repl says so.
	fallback := res.Reasoning != m.live.reasoning()
	m.live.applyModel(res.Models.Chat, res.Reasoning)
	// The fill reads the new model's window now: the catalog names the
	// limit, and waiting for the confirming pull would leave the old
	// model's limit beside the new name on the row.
	if info, ok := m.catalog[res.Models.Chat]; ok {
		m.live.applyLimit(core.PromptLimitOf(info.ContextLimit, info.InputLimit))
	}
	m.repaintFooter()
	m.r.notice("model → %s", res.Models.Chat)
	if fallback {
		m.r.notice("thinking → %s", levelName(res.Reasoning))
	}
}

// rolesRole is one role a session answers with: what a person calls it,
// and the field the wire's model roles take for it.
type rolesRole struct {
	name  string
	field func(*protocol.ModelRoles) *string
}

// rolesRoles are the roles /roles moves, in listing order: the ones
// session/configure actually applies between runs. The compaction role
// is fixed at the build — no configure step touches it — so it reads
// nowhere and moves nowhere here.
var rolesRoles = []rolesRole{
	{name: "chat", field: func(r *protocol.ModelRoles) *string { return &r.Chat }},
	{name: "decider", field: func(r *protocol.ModelRoles) *string { return &r.Decider }},
}

// roles answers /roles: bare, it lists every role and the model it
// answers to now; `role model` moves that one role to that model.
//
// The move is the wire's own session/configure with just the role's
// field set, so the roles the line does not name keep their models,
// and the server's answer — which reads every role back — is what the
// next listing shows.
func (m *machine) roles(arg string) {
	role, model, _ := strings.Cut(arg, " ")
	model = strings.TrimSpace(model)
	if role == "" {
		m.listRoles()
		return
	}
	var move *rolesRole
	for i, r := range rolesRoles {
		if r.name == role {
			move = &rolesRoles[i]
			break
		}
	}
	if move == nil {
		m.r.failure(fmt.Sprintf("/roles moves %s — %q is none of them", roleList(), role))
		return
	}
	if model == "" {
		m.r.failure("which model? /roles lists the roles and the models the catalog holds")
		return
	}
	if _, ok := m.catalog[model]; !ok {
		m.r.failure(fmt.Sprintf("no model named %q — /model lists the catalog", model))
		return
	}
	// The chat move is a model switch in every way the wire and the
	// statusline read, so it goes the way /model goes.
	if move.name == "chat" {
		m.configureModel(model)
		return
	}
	// The empty fields say "leave it alone" on the wire, so a move of
	// one role carries that role alone.
	changes := &protocol.ModelRoles{}
	*move.field(changes) = model
	var res protocol.ConfigureResult
	if err := m.conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
		SessionID: m.sessionID,
		Models:    changes,
	}, &res); err != nil {
		m.r.failure(err.Error())
		return
	}
	if move.name == "decider" {
		m.live.applyDecider(res.Models.Decider)
	}
	m.r.notice("%s → %s", move.name, *move.field(&res.Models))
}

// listRoles writes the roles and the model each answers to now. The
// chat role reads the snapshot's model row; the decider role reads the
// session's own answer, asked fresh: an empty configure changes nothing
// and returns the roles the session runs with, so another connection's
// moves show here instead of this client's last one.
func (m *machine) listRoles() {
	roles := m.live.models()
	var res protocol.ConfigureResult
	if err := m.conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
		SessionID: m.sessionID,
	}, &res); err == nil {
		roles = res.Models
	}
	for _, role := range rolesRoles {
		name := *role.field(&roles)
		if name == "" {
			name = "—"
		}
		m.r.notice("%s → %s", role.name, name)
	}
	m.r.notice("/roles <role> <model> moves one")
}

// roleList reads the role names for a refusal.
func roleList() string {
	names := make([]string, len(rolesRoles))
	for i, role := range rolesRoles {
		names[i] = role.name
	}
	return strings.Join(names, ", ")
}

// thinking sets the session's reasoning level, or takes the next one when
// no level is named.
//
// The level is the wire's to check: the server refuses one the chat model
// does not take, and the refusal names the levels it does.
func (m *machine) thinking(level string) {
	if level == "" {
		next, ok, notice := m.nextThinkingLevel()
		if !ok {
			m.r.notice("%s", notice)
			return
		}
		level = next
	}
	if err := m.setThinking(level); err != nil {
		m.r.failure(err.Error())
		return
	}
	m.r.notice("thinking → %s", levelName(m.live.reasoning()))
}

// nextThinkingLevel returns the level after the session's, wrapping at the
// end of the list, and whether the model has a list at all.
//
// The order and the climb are the client's one rule (client.NextReasoningLevel):
// the model's declared levels when it names any, otherwise the named levels
// poo knows. A model controlled by a token budget, or by nothing, has no
// list to climb, and the second result is false with a notice saying what
// to type, rather than a level the server refuses on every press.
func (m *machine) nextThinkingLevel() (level string, ok bool, notice string) {
	var declared []string
	mode := ""
	if info, ok := m.catalog[m.live.chatModel()]; ok {
		declared, mode = info.ReasoningLevels, info.ReasoningMode
	}
	level, ok = client.NextReasoningLevel(declared, m.live.reasoning(), mode)
	switch {
	case ok:
		return level, true, ""
	case mode == protocol.ReasoningModeBudget:
		return "", false, "the model takes a token budget: /thinking <tokens>"
	default:
		return "", false, "the model does not control its reasoning"
	}
}

// setThinking sets the session's reasoning level on the wire and takes the
// level the session says it runs at.
func (m *machine) setThinking(level string) error {
	var res protocol.ConfigureResult
	if err := m.conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
		SessionID: m.sessionID,
		Reasoning: level,
	}, &res); err != nil {
		return err
	}
	m.live.applyModel("", res.Reasoning)
	m.repaintFooter()
	return nil
}

// levelName names a reasoning level the way the transcript says it, where
// an empty level is a session that sends no reasoning setting: the
// endpoint's own default applies.
func levelName(level string) string {
	if level == "" {
		return "default"
	}
	return level
}

// armFrame starts the ticker that paints the preview a delta left
// dirty, at the stream's frame rate.
func (m *machine) armFrame() {
	m.frame = time.NewTicker(streamFrame)
}

// disarmFrame stops the frame ticker. The run loop reads its channel
// through frameTick, which is nil while no run streams, so an idle
// prompt wakes for nothing.
func (m *machine) disarmFrame() {
	if m.frame != nil {
		m.frame.Stop()
		m.frame = nil
	}
}

// frameTick is the channel the frame ticker ticks, nil while idle.
func (m *machine) frameTick() <-chan time.Time {
	if m.frame == nil {
		return nil
	}
	return m.frame.C
}

// startRun sends one prompt and reports the run it started. The events
// come to the main loop, which renders them until the settle.
func (m *machine) startRun(text string) error {
	m.r.userPrompt(text)
	// The hint stands from the echo until the first delta lands: a run
	// whose model is slow to speak still says it is working.
	m.r.hint()
	var res protocol.PromptResult
	if err := m.conn.Call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: m.sessionID,
		Text:      text,
	}, &res); err != nil {
		m.r.takeHint()
		return err
	}
	m.trackRun(res.RunID)
	return nil
}

func (m *machine) trackRun(runID string) {
	m.runIDMu.Lock()
	m.runID = runID
	m.runIDMu.Unlock()
	m.state = &runState{}
	m.r.replyInRun = false
	m.steers = nil
	m.armFrame()
}

// endRun closes the settled run and restores the prompt.
func (m *machine) endRun(input input) (int, bool) {
	m.disarmFrame()
	m.runIDMu.Lock()
	m.runID = ""
	m.runIDMu.Unlock()
	m.state = nil
	if len(m.steers) > 0 {
		m.steers = nil
		m.paintSteers()
	}
	if m.ask != nil {
		m.askMu.Lock()
		m.ask = nil
		m.askMu.Unlock()
	}
	input.prompt(m.prompt())
	if m.eof {
		return 0, true
	}
	return 0, false
}

// refreshCatalog asks the server what the endpoints serve now, and holds the
// answer.
//
// The catalog a session opens with is what the endpoints last reported, and a
// provider that has added a model since is invisible to it. The ask is the wire's
// reprobe: the endpoints are probed and the cache is written, so the session's
// next turn and the next session's catalog both see it.
//
// A refresh that fails keeps the catalog the session holds: the models it may
// switch to are the ones it already knew, which is a better answer than none.
func (m *machine) refreshCatalog() {
	var catalog protocol.ModelsResult
	if err := m.conn.Call(protocol.MethodModelsList, protocol.ModelsParams{Refresh: true}, &catalog); err != nil {
		m.r.failure(fmt.Sprintf("the endpoints could not be asked what they serve: %v", err))
		return
	}
	m.installCatalog(catalog.Models, m.live.chatModel())
}

func (m *machine) readCatalog() error {
	catalog, err := m.conn.ReadModels(m.ctx)
	if err != nil {
		return err
	}
	m.installCatalog(catalog.Models, m.live.chatModel())
	return nil
}

// installCatalog holds the models a session may switch to. The
// window the footer bounds the fill by rides the live state's model
// row, so a catalog answer has no field of the repl's to maintain.
func (m *machine) installCatalog(models []protocol.ModelInfo, chat string) {
	m.catalog = make(map[string]protocol.ModelInfo, len(models))
	for _, model := range models {
		m.catalog[model.Name] = model
	}
}

// catalogNames returns the catalog's model names, in name order.
func (m *machine) catalogNames() []string {
	names := make([]string, 0, len(m.catalog))
	for name := range m.catalog {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// activeRun is the run the session is on, empty when idle.
func (m *machine) activeRun() string {
	m.runIDMu.Lock()
	defer m.runIDMu.Unlock()
	return m.runID
}

// cancelRun asks the named run to stop. A run that is gone is no
// failure: the cancel raced with the settle, and the name keeps it from
// stopping the run that replaced it.
func (m *machine) cancelRun(runID string) {
	if runID == "" || m.activeRun() != runID {
		return
	}
	_ = m.conn.Call(protocol.MethodRunCancel, protocol.CancelParams{
		SessionID: m.sessionID,
		RunID:     runID,
	}, nil)
}

func (m *machine) backgroundCall() {
	if m.state == nil || len(m.state.liveCalls) == 0 {
		m.r.notice("no running call to background")
		return
	}
	if len(m.state.liveCalls) != 1 {
		m.r.notice("more than one call is pending; none moved")
		return
	}
	var handle string
	for handle = range m.state.liveCalls {
	}
	var result protocol.BackgroundResult
	if err := m.conn.Call(protocol.MethodRunBackground, protocol.BackgroundParams{
		SessionID: m.sessionID, RunID: m.activeRun(), Handle: handle,
	}, &result); err != nil {
		m.r.failure(err.Error())
		return
	}
	delete(m.state.liveCalls, handle)
}

// event renders one event. The bool says the run settled.
func (m *machine) event(evt protocol.Event, runID string, state *runState) bool {
	switch evt.Type {
	case "message.delta":
		id, _ := evt.Payload["message_id"].(string)
		kind, _ := evt.Payload["kind"].(string)
		text, _ := evt.Payload["text"].(string)
		// The renderer owns the streamed block and its boundaries: a
		// message that leaves, or a write that interrupts, ends the
		// block there.
		m.r.streamDelta(id, kind, text)
	case "tool.call":
		item := toolview.FromEvent(evt)
		if item.RunID == runID && item.Handle != "" && evt.Payload["backgroundable"] == true {
			if state.liveCalls == nil {
				state.liveCalls = make(map[string]struct{})
			}
			state.liveCalls[item.Handle] = struct{}{}
		}
		m.r.toolItem(item, true)
	case "tool.result":
		item := toolview.FromEvent(evt)
		if item.RunID == runID {
			delete(state.liveCalls, item.Handle)
		}
		m.r.toolItem(item, true)
	case "usage":
		// The live state's context row is the fill the footer renders:
		// the pull that follows the wake takes the snapshot's answer,
		// and the repl reads no count of its own here.
		m.repaintFooter()
	case "model.output_limit":
		if message, _ := evt.Payload["message"].(string); message != "" {
			m.r.warning(message)
		}
	case "turn.ended":
		state.turns++
	case "input.delivered":
		if id, _ := evt.Payload["input_id"].(string); evt.Payload["mode"] == "steer" && evt.Payload["run_id"] == runID {
			if text, ok := m.takeSteer(id); ok {
				m.r.steerPrompt(text)
			}
		}
	case "run.settled":
		if id, _ := evt.Payload["run_id"].(string); id != "" && id == runID {
			reason, _ := evt.Payload["reason"].(string)
			detail := client.SettleDetail(evt.Payload)
			// The settle's usage is the run's total, the sum of every
			// request's count, and the settle line is where the run's own
			// accounting belongs. The statusline is not: the live state's
			// context row already carries the last request's fill, and
			// feeding the sum in would show a context fuller than the
			// window.
			//
			// A run whose endpoint reported no usage emits no usage
			// event either, so the statusline keeps the last fill it
			// measured: that is the closest estimate of the window the
			// next request asks for, and the settle's total is not.
			input, output := 0, 0
			if detail.Usage != nil {
				input, output = detail.Usage.InputTokens, detail.Usage.OutputTokens
			}
			m.r.finishTools()
			m.r.settle(reason, state.turns, input, output, detail.Text)
			m.reportUndelivered(detail.UndeliveredInput)
			return true
		}
	}
	return false
}

// flushPending renders what the deltas had buffered when the session
// ends, so a run cut off mid-message still leaves its reply: the loop's
// ways out — a quit, a lost server, a failed read — all pass here.
func (m *machine) flushPending() {
	if m.state != nil {
		m.r.finishTools()
		m.r.finish()
	}
}

// handleEvent renders one event of the session's run, and reports when
// the run it belongs to ends the session. The main loop and the ask's
// drain both step through events here, so a change to dispatch or to
// endRun's contract lands in one place.
func (m *machine) handleEvent(evt protocol.Event, input input) (int, bool) {
	if m.state == nil {
		if evt.Type == "run.started" && evt.SessionID == m.sessionID {
			if evt.Payload["trigger"] == "limit_reset" {
				m.r.notice("the provider limit reset; continuing")
			}
			if runID, _ := evt.Payload["run_id"].(string); runID != "" {
				m.trackRun(runID)
				m.r.hint()
			}
		}
		return 0, false
	}
	if m.event(evt, m.activeRun(), m.state) {
		return m.endRun(input)
	}
	return 0, false
}

// handleAsk takes one permission ask. The reader hands events and
// asks to separate channels, so the main loop's select takes them in
// whatever order it finds ready: an ask can come up while the deltas
// that reached the connection before it are still queued. Those drain
// here first — the reply so far renders whole, above the question,
// never split by it, and a settle among them ends the run the usual
// way.
func (m *machine) handleAsk(req client.Ask, input input) (int, bool) {
	for {
		select {
		case session := <-m.conn.LiveReady():
			if session == m.sessionID {
				m.live.pull(m.ctx, m.conn, m.sessionID)
				m.announceLimitWait()
				m.repaintFooter()
			}
		case evt, ok := <-m.conn.Events():
			if !ok {
				return m.gone(), true
			}
			if code, done := m.handleEvent(evt, input); done {
				return code, true
			}
		default:
			m.openAsk(req, input)
			return 0, false
		}
	}
}

// openAsk shows a permission ask. The prompt it shows is the line the
// answer is typed behind, so the y or n reaches the session the same
// way every other line does.
func (m *machine) openAsk(req client.Ask, input input) {
	m.askMu.Lock()
	m.ask = &req
	m.askMu.Unlock()
	m.r.write(ansiYellow + "⚙ permission · " + sanitize.Line(req.Params.Tool) + ansiReset + "\n")
	if summary := sanitize.Text(req.Params.Summary); summary != "" {
		m.r.write(ansiDim + summary + ansiReset + "\n")
	}
	if m.eof {
		// No input is left to answer with, and the refused call is
		// the safe side.
		m.answer("", input)
		return
	}
	input.prompt(m.prompt())
}

// answer sends the decision for the open ask.
//
// An unknown answer denies the call: the safe side of a mistake is the
// refused one.
func (m *machine) answer(text string, input input) {
	req := m.ask
	m.askMu.Lock()
	m.ask = nil
	m.askMu.Unlock()
	decision := protocol.AskResult{Decision: protocol.DecisionDeny}
	switch strings.ToLower(text) {
	case "y", "yes":
		decision.Decision = protocol.DecisionAllow
	}
	m.r.write(ansiDim + "→ " + decision.Decision + ansiReset + "\n")
	if err := m.conn.Answer(req.ID, decision); err != nil {
		m.r.failure(err.Error())
	}
	input.prompt(m.prompt())
}

func (m *machine) exit(action commands.Name) (int, bool) {
	if !m.opts.Attached {
		if action == commands.Detach {
			m.r.notice(commands.NotAttached)
			return 0, false
		}
		return 0, true
	}
	busy, err := commands.Exit(m.conn, m.sessionID, action)
	if err != nil {
		if commands.ExitAlreadyEnded(err) {
			return 0, true
		}
		m.r.failure(err.Error())
		return 1, true
	}
	if busy != "" {
		m.confirmExit = true
		m.r.notice("%s — %s", busy, commands.Choices)
		return 0, false
	}
	m.detached = action == commands.Detach
	return 0, true
}

// Shared sessions outlive the stream; only standalone sessions close on
// shutdown. Attached startup failures clean up newly created sessions in start().
func (m *machine) shutdown() {
	if m.closeOnShutdown && m.sessionID != "" {
		_, _ = commands.Exit(m.conn, m.sessionID, commands.Kill)
	}
	if m.serverStdin != nil {
		m.serverStdin.Close()
	}
	if m.wait != nil {
		_ = m.wait()
	}
}

// runState is the run's accounting: the turns it took. The messages
// themselves stream through the renderer as the deltas arrive, so
// there is nothing here to render at the end.
type runState struct {
	// turns is how many turns the run took: the wire's settle event
	// does not carry the count, the turn events do.
	turns int
	// liveCalls are the handles of the run's calls the core called
	// backgroundable: a tool whose running call may move to a job,
	// whatever tool it is. /bg moves one of them.
	liveCalls map[string]struct{}
}

// isShutdown says whether a failure means the connection is gone.
func isShutdown(err error) bool {
	return errors.Is(err, client.ErrServerClosed) || errors.Is(err, client.ErrEventBacklog)
}

// plainInput reads lines without an editor.
//
// The prompts go through the renderer, so they land in the transcript
// the pager shows again.
type plainInput struct {
	scanner *bufio.Scanner
	write   func(string)
	shown   string
}

func (i *plainInput) prompt(p string) {
	if p == i.shown || p == "" {
		return
	}
	i.shown = p
	i.write(p)
}

func (i *plainInput) read() (string, error) {
	if !i.scanner.Scan() {
		return "", io.EOF
	}
	return i.scanner.Text(), nil
}

func (i *plainInput) close() {}

// announceLimitWait says once that the session will continue by itself.
func (m *machine) announceLimitWait() {
	wait := m.live.limitWait()
	if wait == nil || wait.RunID == m.limitWaitShown {
		return
	}
	if at, err := time.Parse(time.RFC3339, wait.Until); err == nil {
		m.limitWaitShown = wait.RunID
		m.r.notice("the session continues by itself at %s, /cancel to stop it", at.Local().Format("Jan 2 15:04"))
	}
}
