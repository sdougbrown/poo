package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/internal/footer"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/internal/toolview"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The messages the connection's goroutines hand the model.
type (
	// eventMsg carries one session event.
	eventMsg struct{ event protocol.Event }
	// askMsg carries one permission ask, for the ask overlay to answer.
	askMsg struct{ ask client.Ask }
	// liveWakeMsg says a session's live state changed.
	liveWakeMsg struct{}
	// modelsWakeMsg says the server replaced the catalog, so the listing the
	// interface holds is stale.
	modelsWakeMsg struct{}
	// viewWakeMsg says a session's view accumulator has something to take.
	viewWakeMsg struct{}
	// catalogReadMsg carries a catalog the connection reread, or the failure
	// that stopped it.
	catalogReadMsg struct {
		catalog protocol.ModelsResult
		err     error
	}
	// stateMsg carries a pulled live state, or the failure that stopped it.
	stateMsg struct {
		state protocol.LiveState
		err   error
	}
	// viewOpenMsg carries the answer to view/open.
	viewOpenMsg struct {
		snapshot protocol.ViewSnapshot
		err      error
	}
	// callDoneMsg carries the answer to a routed call.
	callDoneMsg struct {
		method string
		result json.RawMessage
		err    error
	}
	// formMsg carries a form's snapshot, or the refusal to open it.
	formMsg struct {
		snapshot protocol.FormSnapshot
		err      error
	}
	// formSubmitMsg carries the host's answer to a form's submit.
	formSubmitMsg struct {
		form *formOverlay
		err  error
	}
	// closedMsg says the connection ended.
	closedMsg struct{}
	// diagnosticsMsg carries the server's stderr lines the writer queued.
	diagnosticsMsg struct{ lines []string }
)

// model is the interface: the session's state, what the person typed, and the
// chrome a host rendered.
type model struct {
	// limitWaitShown is the run whose wait for a limit reset the transcript
	// already announced.
	limitWaitShown string
	// ctx ends the goroutines the model started.
	ctx context.Context
	// conn is the connection the session is on.
	conn *client.Conn
	// sessionID identifies the session the interface drives.
	sessionID  string
	shared     bool
	exiting    bool
	detached   bool
	busyPrompt string
	// host says a view host renders the chrome, so the slots, the keymap and
	// the availability are the host's.
	host bool
	// state is the client state the interface renders from: the live state
	// the client pulled, or the state the host assembled.
	state client.State
	// view is what the host sent: slots, availability, keymap and the state
	// its render came from.
	view viewState
	// keys are the bindings a key resolves through.
	keys keymap
	// askKeys are the bindings the ask overlay resolves through: the base
	// keymap's, never a host's, so consent keys are the client's own.
	askKeys keymap
	// engine judges the base intent table's availability in hostless mode.
	engine *client.IntentEvaluator
	// availability is the base intent table's answer, keyed by intent.
	availability map[string]protocol.Availability
	// transcript is the conversation.
	transcript transcript
	steers     steerQueue
	// editor is where the person writes.
	editor *editor
	// spinner turns in the editor's mark while a run works.
	spinner spinner.Model
	// spinning says a spinner tick is in flight, so a state change starts
	// no second one.
	spinning bool
	// viewport scrolls the transcript.
	viewport *viewport.Model
	// follow says the viewport keeps the transcript's newest line in view:
	// true until the person scrolls up, and true again once they scroll back
	// to the bottom.
	follow bool
	// renderer draws slots.
	renderer *slotRenderer
	// welcome is what the frame draws where the header goes while the
	// conversation has not begun.
	welcome welcome
	// jobs is the jobs panel's state.
	jobs jobsPanel
	// rows are the jobs panel's rows, rebuilt when the state changes.
	rows []jobRow
	// asks are the permission asks the server sent and the ask overlay has
	// not answered, oldest first: the overlay shows the first.
	asks []client.Ask
	// palette is the command palette's state.
	palette paletteOverlay
	panel   *panelOverlay
	// skills are the session's skills a "/" line invokes by name: the slash
	// popup completes against them beside the commands.
	skills []protocol.SkillInfo
	// form is the open form, nil when none is.
	form *formOverlay
	// width and height are the terminal's size.
	width, height int
	// viewWidth and viewHeight are the size the host was last told.
	viewWidth, viewHeight int
	// opened says view/open has been sent.
	opened bool
	// diags is the writer the server's stderr lands in, whose queue the
	// interface drains from its own loop.
	diags *diagnostics
	// pendingDiagnostics are the server's lines drawn once no reply is
	// streaming: a notice in the middle of one would split it in two.
	pendingDiagnostics []string
	// term is the terminal adapter: what the terminal confirmed, and the
	// writer of the title and the clipboard.
	term *adapter
	// mouse says the interface captures the mouse, so the wheel scrolls and
	// a click expands a tool call: the terminal adapter's startup choice
	// until the person toggles it.
	mouse bool
	// copyScreen says a drag copies the screen's rows as they read, not the
	// source they were laid out from.
	copyScreen bool
	drag       dragRouter
	selection  *selection
}

// newModel returns the interface over a session.
func newModel(ctx context.Context, sess *session, term *adapter) *model {
	vp := viewport.New()
	m := &model{
		ctx:          ctx,
		conn:         sess.conn,
		sessionID:    sess.info.SessionID,
		shared:       sess.shared,
		host:         sess.host,
		state:        sess.state,
		keys:         baseKeymap(),
		askKeys:      baseKeymap(),
		engine:       intentEngine(),
		transcript:   transcript{},
		editor:       newEditor(),
		skills:       sess.info.Skills,
		spinner:      spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		viewport:     &vp,
		follow:       true,
		renderer:     newSlotRenderer(),
		availability: map[string]protocol.Availability{},
		width:        80,
		height:       24,
		diags:        sess.diags,
		term:         term,
		mouse:        term.mouse,
	}
	m.transcript.replay(sess.resumeItems)
	if sess.resumeErr != nil {
		m.transcript.notice("the session's history could not be read: %s", sess.resumeErr)
	}
	if sess.resumeMore {
		m.transcript.notice("older history is not shown")
	}
	m.editor.setWidth(m.width)
	m.setTheme(sess.theme)
	m.welcome = welcomeOf(sess)
	m.welcome.setTheme(sess.theme)
	m.fitDraftRoom()
	m.refresh()
	return m
}

// intentEngine builds the base intent table's evaluator.
func intentEngine() *client.IntentEvaluator {
	engine, err := client.NewIntentEvaluator()
	if err != nil {
		panic(fmt.Sprintf("tui: %v", err))
	}
	return engine
}

// Init starts the connection read.
func (m *model) Init() tea.Cmd {
	return tea.Batch(m.waitCmd(), m.term.startup("poo"), m.animate(), m.diags.drain(m.ctx))
}

// Update handles one message.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.selection = nil
		return m, m.resize(msg.Width, msg.Height)
	case exitMsg:
		if msg.err != nil {
			m.exiting = false
			if commands.ExitAlreadyEnded(msg.err) {
				return m, tea.Quit
			}
			m.fail(msg.err.Error())
			return m, nil
		}
		if msg.busy != "" {
			m.exiting = false
			m.busyPrompt = msg.busy
			return m, nil
		}
		m.detached = msg.action == commands.Detach
		return m, tea.Quit
	case tea.KeyPressMsg, tea.PasteMsg:
		if m.exiting {
			return m, nil
		}
		if m.busyPrompt != "" {
			if k, ok := msg.(tea.KeyPressMsg); ok {
				if interruptKey(k) {
					return m, m.exit(commands.Detach)
				}
				if name := keyName(k); name != "" {
					if action, ok := commands.ParseExitChoice(name); ok {
						if action == "" {
							m.busyPrompt = ""
							return m, nil
						}
						return m, m.exit(action)
					}
				}
			}
			return m, nil
		}
		m.selection = nil
		return m, m.routeDrag(msg)
	case dragDeadline:
		return m, m.routeDrag(msg)
	case receiveResult:
		if msg.err != nil {
			m.fail(fmt.Sprintf("receive files: %v", msg.err))
			return m, nil
		}
		var cmds []tea.Cmd
		for _, file := range msg.files {
			id, cmd := m.editor.attach(sanitize.Line(filepath.Base(file.path)), file.path)
			file.id = id
			m.attached(file)
			cmds = append(cmds, cmd)
		}
		return m, tea.Batch(cmds...)
	case attachmentMsg:
		m.attached(msg)
		return m, nil
	case tea.MouseClickMsg:
		m.selectStart(msg)
		return m, nil
	case tea.MouseMotionMsg:
		if m.selection != nil && msg.Button == tea.MouseLeft {
			m.selectMove(msg.X, msg.Y)
		}
		return m, nil
	case tea.MouseReleaseMsg:
		return m, m.selectEnd(msg)
	case tea.BlurMsg:
		m.selection = nil
		return m, nil
	case tea.MouseWheelMsg:
		m.selection = nil
		if m.focus() == scopeOverlayPanel {
			switch msg.Button {
			case tea.MouseWheelDown:
				m.panelKey(tea.KeyPressMsg{Code: tea.KeyDown})
			case tea.MouseWheelUp:
				m.panelKey(tea.KeyPressMsg{Code: tea.KeyUp})
			}
			return m, nil
		}
		// The wheel scrolls what the body draws: with the jobs panel open
		// that is the panel, the same surface the j/k keys move. A wheel
		// tick is one row of movement: msg.Y is the pointer's row, not a
		// distance, so the panel steps a fixed row per tick and ignores the
		// horizontal wheel.
		if m.jobs.open {
			switch msg.Button {
			case tea.MouseWheelDown:
				m.jobs.move(1, len(m.rows))
			case tea.MouseWheelUp:
				m.jobs.move(-1, len(m.rows))
			}
			return m, nil
		}
		*m.viewport, _ = m.viewport.Update(msg)
		m.scrolled()
		return m, nil
	case diagnosticsMsg:
		// The server's stderr reads as a transcript row, so the lines go up
		// in the order it wrote them: the next drain is issued only after
		// these are held or drawn.
		m.pendingDiagnostics = append(m.pendingDiagnostics, msg.lines...)
		m.drawDiagnostics()
		return m, m.diags.drain(m.ctx)
	case eventMsg:
		m.event(msg.event)
		m.drawDiagnostics()
		return m, m.waitCmd()
	case askMsg:
		m.asks = append(m.asks, msg.ask)
		return m, m.waitCmd()
	case liveWakeMsg:
		// With a host, the state the frame draws arrives through the
		// view's updates — the hinted revision pulls would be a second,
		// competing answer to what the session is doing.
		if m.host {
			return m, m.waitCmd()
		}
		return m, tea.Batch(m.waitCmd(), m.pullCmd())
	case modelsWakeMsg:
		// The view host already applies the new catalog to its projection.
		if m.host {
			return m, m.waitCmd()
		}
		return m, tea.Batch(m.waitCmd(), m.readModelsCmd())
	case catalogReadMsg:
		if msg.err != nil {
			m.fail("the models could not be read: " + msg.err.Error())
			return m, nil
		}
		m.state.ApplyCatalog(msg.catalog)
		m.refresh()
		return m, nil
	case viewWakeMsg:
		m.takeView()
		return m, tea.Batch(m.waitCmd(), m.animate())
	case stateMsg:
		if msg.err != nil {
			// A pull that found nothing newer is the wake that covered a
			// revision already applied, not a failure.
			if !errors.Is(msg.err, client.ErrNoNewState) {
				m.fail(msg.err.Error())
			}
			return m, nil
		}
		m.applyState(msg.state)
		return m, m.animate()
	case viewOpenMsg:
		if msg.err != nil {
			m.fail("the view could not be opened: " + msg.err.Error())
			return m, nil
		}
		m.applySnapshot(msg.snapshot)
		return m, m.animate()
	case spinner.TickMsg:
		// A tick that finds the run over ends the chain; the next run
		// starts its own.
		if !client.RunActive(m.state) {
			m.spinning = false
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case toolInputMsg:
		msg.call.FinishInput(msg.arguments, msg.err)
		m.refreshViewport()
		return m, nil
	case callDoneMsg:
		if msg.err != nil {
			m.fail(msg.err.Error())
			return m, nil
		}
		var result protocol.CommandResult
		if json.Unmarshal(msg.result, &result) != nil {
			return m, nil
		}
		if msg.method == protocol.MethodViewIntent && result.Panel != nil {
			m.panel = &panelOverlay{Panel: *result.Panel}
		} else if result.Notice != "" {
			m.transcript.notice("%s", result.Notice)
			m.refreshViewport()
		}
		return m, nil
	case steerResult:
		return m, m.finishSteer(msg)
	case focusMsg:
		if msg.err != nil {
			m.fail(msg.err.Error())
			return m, nil
		}
		m.showFocus(msg.result)
		// The host renders a move from the live state's revision, and a
		// hostless client from its own pull: the answer carries no state,
		// so the row is asked for again.
		return m, m.pullCmd()
	case compactMsg:
		if msg.err != nil {
			m.fail(msg.err.Error())
			return m, nil
		}
		m.transcript.notice("%s", commands.FormatCompactResult(msg.result))
		m.refreshViewport()
		if msg.result.Compacted {
			return m, m.pullCmd()
		}
		return m, nil
	case catalogMsg:
		if msg.err != nil {
			m.fail("the endpoints could not be asked what they serve: " + msg.err.Error())
			return m, nil
		}
		m.state.ApplyCatalog(msg.catalog)
		m.refresh()
		return m, m.chooseModel(msg.filter)
	case rolesMsg:
		if msg.err != nil {
			m.fail(msg.err.Error())
			return m, nil
		}
		// The wire's answer is the roles the session runs with now,
		// whoever moved them; the listing reads the state this refresh
		// fills, and opens on it.
		m.state.Roles = msg.roles
		m.refresh()
		m.palette = paletteOverlay{open: true, roles: true, filter: ""}
		return m, nil
	case configureDoneMsg:
		if msg.err != nil {
			m.fail(msg.err.Error())
			return m, nil
		}
		// The wire's answer is authoritative: the roles it reads back are
		// what the session answers with now, and the transcript says the
		// move in the repl's words.
		m.state.Roles = msg.res.Models
		m.transcript.notice("%s → %s", msg.role, msg.model)
		m.refreshViewport()
		return m, nil
	case formMsg:
		m.openForm(msg.snapshot, msg.err)
		return m, nil
	case formSubmitMsg:
		m.formSubmitted(msg.form, msg.err)
		return m, nil
	case closedMsg:
		if m.shared && m.sessionID != "" {
			m.detached = true
		}
		return m, tea.Quit
	}
	return m, nil
}

// View draws the interface.
func (m *model) View() tea.View {
	var frame string
	if m.selection == nil {
		frame = m.render()
	} else {
		frame, _ = m.selection.draw()
	}
	view := tea.NewView(frame)
	view.AltScreen = true
	if m.mouse {
		view.MouseMode = tea.MouseModeCellMotion
		view.ReportFocus = true
	}
	return view
}

// animate starts the spinner when a run works and no tick is in flight.
//
// The ticks are the client's own, so the spinner turns between state
// revisions: a run whose state is quiet while the model thinks still reads
// as working.
func (m *model) animate() tea.Cmd {
	if m.spinning || !client.RunActive(m.state) {
		return nil
	}
	m.spinning = true
	return m.spinner.Tick
}

// resize applies the terminal's size, and tells a host about it once the view
// is open.
func (m *model) resize(width, height int) tea.Cmd {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	m.width, m.height = width, height
	m.editor.setWidth(width)
	m.renderer.width = width
	m.refreshViewport()
	if !m.host {
		return nil
	}
	if !m.opened {
		m.opened = true
		m.viewWidth, m.viewHeight = width, height
		return m.openViewCmd()
	}
	if width == m.viewWidth && height == m.viewHeight {
		return nil
	}
	m.viewWidth, m.viewHeight = width, height
	return m.callCmd(protocol.MethodViewResize, protocol.ViewResizeParams{
		SessionID: m.sessionID,
		Width:     width,
		Height:    height,
	})
}

// interruptKey says a key press is the interrupt: the terminal's Ctrl-C,
// whether it arrived as the ETX byte or the modified key.
func interruptKey(k tea.KeyPressMsg) bool { return k.Code == 3 || keyName(k) == "ctrl+c" }

func (m *model) interruptQuits() bool { return strings.TrimSpace(m.editor.text()) == "" }

// key resolves one key press through the keymap. An open overlay takes
// the key first: its scope's bindings, then the keys its own widget
// reads. What it leaves falls through to the focus beneath it, whose
// scope's bindings come first and the global ones after them, and the
// first action that is available wins. A key no action claims is the
// editor's, so typing reaches the draft.
func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	// Ctrl-C is the process's own interrupt whether the terminal delivers it
	// as ETX or as a modified key, and either way an empty draft quits: a
	// draft that is not empty is the editor's to clear, which Ctrl-C does.
	if interruptKey(msg) {
		if m.interruptQuits() {
			if m.shared {
				return m.exit(commands.Quit)
			}
			return tea.Quit
		}
		m.editor.reset()
		return nil
	}
	name := keyName(msg)
	scope, base := m.focus(), m.base()
	if m.shared && scope == scopeEditor && m.interruptQuits() && (name == "ctrl+d" || msg.Code == 4) {
		return m.exit(commands.Quit)
	}
	if scope != base {
		keys := m.keys
		if scope == scopeOverlayAsk {
			keys = m.askKeys
		}
		if cmd, ok := m.resolve(scope, keys.bound(scope, name)); ok {
			return cmd
		}
		if cmd, ok := m.overlayKey(scope, msg); ok {
			return cmd
		}
	}
	// The slash popup reads its keys before the editor's bindings, so esc
	// dismisses it rather than cancelling a run.
	if scope == scopeEditor {
		if cmd, ok := m.completionKey(msg); ok {
			return cmd
		}
	}
	if cmd, ok := m.resolve(base, m.keys.actions(base, name)); ok {
		return cmd
	}
	if base == scopeEditor && !m.editor.atEdge(msg) {
		return m.editor.update(msg)
	}
	return m.scrollKey(msg)
}

// paste puts pasted text in the draft wherever a typed letter would land: the
// editor, or the editor beneath an ask, which leaves the editor the keys it
// does not bind. A paste is text, never keys, so nothing in it reaches a
// binding. A CRLF line end is one break: the text area reads CR and LF each
// as a break of its own. A paste that names a file on this machine attaches
// the file instead.
func (m *model) paste(msg tea.PasteMsg) tea.Cmd {
	switch m.focus() {
	case scopeEditor, scopeOverlayAsk:
		if m.base() != scopeEditor {
			return nil
		}
		// Over ssh, a pasted path names a file on the machine the person
		// sits at, not this one — a path that happens to exist here is
		// not theirs to attach, so it stays text.
		if !m.term.ssh {
			if candidate, ok := fileCandidate(msg.Content); ok {
				return m.attach(candidate, msg.Content)
			}
		}
		return m.editor.paste(msg.Content)
	}
	return nil
}

// resolve runs the first available action a key's bindings name in a scope,
// and reports whether one ran.
func (m *model) resolve(scope string, actions []string) (tea.Cmd, bool) {
	for _, action := range actions {
		if isLocal(action) {
			return m.local(action), true
		}
		// A protected intent answers a permission ask, and only the ask
		// overlay may do that, for the ask it shows: anywhere else the
		// binding resolves to nothing.
		if isProtected(action) {
			if scope == scopeOverlayAsk && len(m.asks) > 0 {
				return m.answer(action), true
			}
			continue
		}
		if scope == scopeEditor && (action == "prompt.submit" || action == "run.steer") {
			if line := strings.TrimSpace(m.editor.area.Value()); strings.HasPrefix(line, "/") {
				// Only a line the shared vocabulary names is a command;
				// an unrecognized "/"-prefixed line is the model's to
				// read, the repl's rule too, and falls through. A known
				// plugin name with text it cannot take is still the
				// plugin's: command() refuses it.
				command, _ := commands.ResolveExtra(line, m.slashExtras())
				name, _, _ := strings.Cut(line, " ")
				_, extra := m.slashEntry(commands.Name(name))
				if command.Name != "" || extra {
					return m.command(line), true
				}
			}
		}
		if enabled, reason := m.enabled(action); !enabled {
			if action == "reasoning.cycle" && !client.RunActive(m.state) {
				m.fail(reason)
				return nil, true
			}
			continue
		}
		return m.intent(action), true
	}
	return nil, false
}

// overlayKey hands a key the overlay's bindings left to the overlay's own
// widget, and reports whether the widget read it.
func (m *model) overlayKey(scope string, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	switch scope {
	case scopeOverlayPalette:
		return m.paletteKey(msg)
	case scopeOverlayPanel:
		m.panelKey(msg)
		return nil, true
	case scopeOverlayForm:
		return m.formKey(msg)
	}
	return nil, false
}

// focus is the scope the keys resolve in first: an ask before every other
// overlay, because it holds a run, then the open form or palette, then the
// focus beneath them.
func (m *model) focus() string {
	switch {
	case len(m.asks) > 0:
		return scopeOverlayAsk
	case m.form != nil:
		return scopeOverlayForm
	case m.palette.open:
		return scopeOverlayPalette
	case m.panel != nil:
		return scopeOverlayPanel
	}
	return m.base()
}

// base is the focus beneath the overlays: the jobs panel when it is open, and
// the editor otherwise.
func (m *model) base() string {
	if m.jobs.open {
		return scopeJobs
	}
	return scopeEditor
}

// local runs a client-local action: one that changes no session state.
// It returns what the action writes to the terminal, if anything.
//
// Opening a surface closes the palette or the form it replaces, so one of
// them draws at a time beneath an ask.
func (m *model) local(action string) tea.Cmd {
	switch action {
	case "local.copy_reply":
		return m.copyReply()
	case "local.insert_newline":
		m.editor.newline()
	case "local.toggle_tool":
		return m.toggleTool(m.transcript.latestTool)
	case "local.toggle_receive":
		m.drag.enabled = !m.drag.enabled
		state := "off"
		if m.drag.enabled {
			state = "on"
		}
		m.transcript.notice("experimental drag receive %s", state)
		m.refreshViewport()
		if !m.drag.enabled {
			return m.replayDrag(m.drag.take())
		}
	case "local.toggle_copy":
		m.copyScreen = !m.copyScreen
		state := "the source"
		if m.copyScreen {
			state = "the screen, wrapped rows as they read"
		}
		m.transcript.notice("drag copies %s", state)
		m.refreshViewport()
	case "local.toggle_mouse":
		m.mouse = !m.mouse
		if m.mouse {
			m.transcript.notice("mouse capture on — drag to copy, click to expand a tool call")
		} else {
			m.transcript.notice("mouse capture off — the terminal selects, and a click no longer expands a tool call")
		}
		m.refreshViewport()
	case "local.open_panel":
		m.panel = &panelOverlay{Panel: protocol.Panel{Title: "Plugin panel", Slot: protocol.SlotPanel}}
	case "local.open_jobs":
		m.palette, m.form = paletteOverlay{}, nil
		m.jobs.open = true
	case "local.open_palette":
		m.form = nil
		m.palette = paletteOverlay{open: true}
	case "local.close_overlay":
		switch {
		case m.form != nil:
			m.form = nil
		case m.palette.open:
			m.palette = paletteOverlay{}
		case m.panel != nil:
			m.panel = nil
		default:
			m.jobs.open = false
		}
	case "local.scroll_down":
		if m.jobs.open {
			m.jobs.move(1, len(m.rows))
			return nil
		}
		m.viewport.ScrollDown(1)
		m.scrolled()
	case "local.scroll_up":
		if m.jobs.open {
			m.jobs.move(-1, len(m.rows))
			return nil
		}
		m.viewport.ScrollUp(1)
		m.scrolled()
	case "local.scroll_top":
		m.viewport.SetYOffset(0)
		m.scrolled()
	case "local.scroll_bottom":
		m.viewport.GotoBottom()
		m.scrolled()
	}
	return nil
}

// copyReply puts the newest reply on the clipboard as the markdown it
// arrived as: the source, not the rows it drew as. A transcript with no reply
// writes nothing, since an empty clipboard write would erase what the person
// had, and says so instead.
func (m *model) copyReply() tea.Cmd {
	reply, ok := m.transcript.lastReply()
	if !ok {
		m.transcript.notice("there is no reply to copy yet")
		m.refreshViewport()
		return nil
	}
	return tea.Raw(m.term.clipboard(reply))
}

// scrollKey scrolls the transcript with the keys no scope binds: in the
// editor, the ones that would move the cursor past the draft's edge. A
// terminal that leaves the wheel to itself sends these keys for it in the
// alternate screen, so they scroll with mouse capture off.
func (m *model) scrollKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.Code {
	case tea.KeyPgUp:
		m.viewport.PageUp()
	case tea.KeyPgDown:
		m.viewport.PageDown()
	case tea.KeyUp:
		m.viewport.ScrollUp(1)
	case tea.KeyDown:
		m.viewport.ScrollDown(1)
	default:
		return nil
	}
	m.scrolled()
	return nil
}

// scrolled takes a scroll the person made: at the bottom the transcript
// follows its newest line again, and above it the view holds still while
// new lines land.
func (m *model) scrolled() {
	m.follow = m.viewport.AtBottom()
}

// intent sends an intent, through the host when there is one and through the
// wire method it names when there is not.
func (m *model) intent(action string) tea.Cmd {
	args, send, err := m.intentArgs(action)
	if err != nil {
		m.fail(err.Error())
		return nil
	}
	if !send {
		return nil
	}
	return m.sendArgs(action, args)
}

func (m *model) sendArgs(action string, args map[string]any) tea.Cmd {
	var raw json.RawMessage
	if len(args) > 0 {
		encoded, err := json.Marshal(args)
		if err != nil {
			m.fail(fmt.Sprintf("the intent's arguments could not be encoded: %v", err))
			return nil
		}
		raw = encoded
	}
	return m.send(action, raw)
}

// send sends an intent with its arguments, through the host when there is one
// and through the wire method the intent names when there is not. Without a
// host the client's one table — the one the view host routes from — names
// the call, so an intent is offered or refused the same on both surfaces. A
// form's opening answers with the form, which the form overlay draws.
func (m *model) send(action string, args json.RawMessage) tea.Cmd {
	var method string
	var params any = protocol.ViewIntentParams{SessionID: m.sessionID, Intent: action, Args: args}
	if m.host {
		method = protocol.MethodViewIntent
	} else {
		var rerr *protocol.Error
		method, params, rerr = client.RouteIntent(client.Router{SessionID: m.sessionID, State: m.state}, action, args)
		if rerr != nil {
			m.fail(rerr.Message)
			return nil
		}
	}
	switch action {
	case "form.open":
		return m.formCmd(method, params)
	case "run.steer":
		return m.queueSteer(method, params, args)
	}
	return m.callCmd(method, params)
}

// intentArgs reads an intent's arguments from where the client holds them: the
// draft for the text intents, the selected row for a job's cancel.
//
// It reports false for an intent with nothing to send — an enter on an empty
// draft, a cancel with no row selected — so the key is consumed and nothing
// reaches the wire.
func (m *model) intentArgs(action string) (map[string]any, bool, error) {
	switch action {
	case "prompt.submit", "run.steer":
		text := m.editor.text()
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return nil, false, nil
		}
		if m.editor.attaching() {
			m.fail("a pasted file is still being attached; enter sends once its path shows")
			return nil, false, nil
		}
		if len(m.editor.pastes) == 0 {
			text = trimmed
		}
		m.editor.reset()
		if action == "prompt.submit" {
			m.transcript.user(text)
			m.refreshViewport()
		}
		return map[string]any{"text": text}, true, nil
	case "job.cancel":
		row, ok := m.jobs.selectedRow(m.rows)
		if !ok || row.Kind != rowJob || !row.Cancel {
			return nil, false, nil
		}
		return map[string]any{"job": row.ID}, true, nil
	case "run.cancel", "run.background", "reasoning.cycle":
		return map[string]any{}, true, nil
	}
	// A named panel's intent carries the marker in the view's intent
	// metadata. The marker, not a rendered slot, makes the binding send.
	if info, ok := m.view.intents[action]; ok && info.Panel && m.host && strings.HasPrefix(action, "plugin.") {
		return nil, true, nil
	}
	// The intents that take other arguments are the palette's: its entries
	// carry them.
	return nil, false, nil
}

// enabled reports whether an intent can run, and why when it cannot.
func (m *model) enabled(intent string) (bool, string) {
	if m.host {
		if entry, ok := m.view.availability[intent]; ok {
			return entry.Enabled, entry.Reason
		}
		// A host sends the snapshot's availability whole, so an intent it
		// never mentioned is one it does not gate.
		return true, ""
	}
	entry, ok := m.availability[intent]
	if !ok {
		return false, "this server's interface does not offer the intent"
	}
	return entry.Enabled, entry.Reason
}

// refresh rebuilds what the state decides: the jobs panel's rows and, without
// a host, the availability of every intent.
func (m *model) refresh() {
	m.rows = rows(m.state, time.Now())
	if !m.host {
		m.refreshAvailability()
	}
}

// refreshAvailability evaluates the base intent table over the state.
//
// The one condition no state answers is the outstanding ask, and the table's
// answer for the protected intents it gates is never read: the ask overlay
// resolves them from the ask it holds.
func (m *model) refreshAvailability() {
	judged, err := m.engine.Availability(m.state, false)
	if err != nil {
		m.fail(fmt.Sprintf("the intent table could not be evaluated: %v", err))
		return
	}
	m.availability = judged
}

// applyState folds a pulled snapshot into the state, keeping the roles the
// session's open and the configure answers named: the snapshot's model row
// names the chat model alone, so the other roles read the client's held
// facts, the repl's overlay kept beside its own state.
func (m *model) applyState(state protocol.LiveState) {
	roles := m.state.Roles
	m.state.LiveState = state
	m.state.Roles = roles
	m.refresh()
	m.announceLimitWait()
}

// announceLimitWait says once that the session will continue by itself.
func (m *model) announceLimitWait() {
	wait := m.state.LimitWait
	if wait == nil || wait.RunID == m.limitWaitShown {
		return
	}
	if at, err := time.Parse(time.RFC3339, wait.Until); err == nil {
		m.limitWaitShown = wait.RunID
		m.transcript.notice("the session continues by itself at %s, /cancel to stop it", resetClock(at, time.Now()))
		m.refreshViewport()
	}
}

// viewState is what a host sent: the chrome, the availability, the keymap and
// the state its last render came from.
type viewState struct {
	// seen says a snapshot was applied, so a later generation or revision can
	// be compared with it.
	seen bool
	// generation is the view generation the client holds.
	generation int64
	// rev is the revision applied within the generation.
	rev int64
	// slots are the chrome, by slot name.
	slots map[string]protocol.Slot
	// availability is the host's answer per intent.
	availability map[string]protocol.Availability
	// intents describe the intents the host routes.
	intents map[string]protocol.IntentInfo
	// keymap and palette come from the host: a non-empty keymap replaces the
	// client's own (an empty one leaves the keys to the client), and the
	// palette rides beside it.
	keymap  []protocol.KeyBinding
	palette []protocol.PaletteEntry
	// theme is the host's theme.
	theme protocol.Theme
	// diagnostics are the host's and the plugins' failures.
	diagnostics []protocol.Diagnostic
}

// applySnapshot applies a view/open answer as the full update it is.
func (m *model) applySnapshot(snapshot protocol.ViewSnapshot) {
	theme := snapshot.Theme
	m.applyView(protocol.ViewUpdate{
		SessionID:    m.sessionID,
		View:         snapshot.View,
		Rev:          snapshot.Rev,
		Full:         true,
		Slots:        snapshot.Slots,
		Availability: snapshot.Availability,
		Intents:      snapshot.Intents,
		Theme:        &theme,
		Keymap:       snapshot.Keymap,
		Palette:      snapshot.Palette,
		State:        snapshot.State,
		Diagnostics:  snapshot.Diagnostics,
	})
}

// applyView folds one view update in, by generation and revision: the
// ordering rule is the wire's own (ViewUpdate.NewerThan), the one the
// connection's accumulator answers by too.
func (m *model) applyView(update protocol.ViewUpdate) {
	if m.view.seen && !update.NewerThan(m.view.generation, m.view.rev) {
		return
	}
	full := update.Full || !m.view.seen || update.View > m.view.generation
	if full {
		m.view.slots = map[string]protocol.Slot{}
		m.view.availability = map[string]protocol.Availability{}
		m.view.intents = map[string]protocol.IntentInfo{}
		m.view.diagnostics = nil
		m.view.keymap = nil
		m.view.palette = nil
		m.view.theme = baseTheme()
	}
	for name, slot := range update.Slots {
		m.view.slots[name] = slot
	}
	for _, name := range update.RemovedSlots {
		delete(m.view.slots, name)
	}
	for intent, availability := range update.Availability {
		m.view.availability[intent] = availability
	}
	if update.Intents != nil {
		m.view.intents = update.Intents
	}
	if update.Theme != nil {
		m.view.theme = *update.Theme
	}
	if update.Keymap != nil {
		m.view.keymap = update.Keymap
		m.keys = baseKeymap().withBindings(update.Keymap)
	}
	if update.Palette != nil {
		m.view.palette = update.Palette
	}
	if update.Diagnostics != nil {
		m.view.diagnostics = update.Diagnostics
	}
	m.view.seen = true
	m.view.generation, m.view.rev = update.View, update.Rev
	m.setTheme(m.view.theme)
	if update.State != nil {
		m.applyViewState(update.State)
	}
}

// applyViewState reads the client state a host rendered from.
func (m *model) applyViewState(raw json.RawMessage) {
	var state client.State
	if err := json.Unmarshal(raw, &state); err != nil {
		m.fail(fmt.Sprintf("the view's state could not be read: %v", err))
		return
	}
	m.state = state
	m.rows = rows(m.state, time.Now())
	m.announceLimitWait()
	// The room the draft takes follows the state: once the view's transcript
	// carries the first turn, the editor holds its compact height again.
	m.fitDraftRoom()
}

// drawDiagnostics puts the server's queued lines in the transcript, once no
// reply is streaming.
//
// A notice ends the stream the transcript is writing, and the deltas after it
// open a new block, so a line drawn mid-reply would cut that reply in two and
// render each half on its own. The lines wait for the reply to settle instead;
// they keep their order among themselves, and none is dropped.
func (m *model) drawDiagnostics() {
	if len(m.pendingDiagnostics) == 0 || m.transcript.streaming != "" {
		return
	}
	for _, line := range m.pendingDiagnostics {
		m.transcript.notice("%s", line)
	}
	m.pendingDiagnostics = nil
	m.refreshViewport()
}

// heldDiagnostics are the lines a reply still streaming kept out of the
// transcript: the interface is ending, so they go to the terminal instead.
func (m *model) heldDiagnostics() []string {
	held := m.pendingDiagnostics
	m.pendingDiagnostics = nil
	return held
}

// takeView takes the pending update a host pushed.
func (m *model) takeView() {
	update, ok := m.conn.TakeView(m.sessionID)
	if !ok {
		return
	}
	m.applyView(update)
}

// event renders one event of the session's run.
func (m *model) event(evt protocol.Event) {
	if (evt.SessionID != "" && evt.SessionID != m.sessionID) || m.steers.hold(evt) {
		return
	}
	switch evt.Type {
	case "message.delta":
		kind, _ := evt.Payload["kind"].(string)
		id, _ := evt.Payload["message_id"].(string)
		text, _ := evt.Payload["text"].(string)
		runID, _ := evt.Payload["run_id"].(string)
		switch kind {
		case "", "text":
			m.transcript.delta(runID, id, text)
		case "thinking":
			m.transcript.reasoning(id, text)
		default:
			return
		}
		m.refreshViewport()
	case "tool.call", "tool.result":
		m.transcript.toolItem(toolview.FromEvent(evt))
		m.refreshViewport()
	case "input.delivered":
		if id, _ := evt.Payload["input_id"].(string); evt.Payload["mode"] == "steer" {
			m.deliverSteer(id)
		}
		if evt.Payload["mode"] == "feed" {
			origin, _ := evt.Payload["origin"].(string)
			text, _ := evt.Payload["text"].(string)
			attachments, count := payloadAttachments(evt.Payload)
			m.transcript.feedDelivered(origin, text, attachments, count)
			m.refreshViewport()
		}
	case "run.started":
		if evt.Payload["trigger"] == "limit_reset" {
			m.transcript.notice("the provider limit reset; continuing")
			m.refreshViewport()
		}
	case "run.settled":
		reason, _ := evt.Payload["reason"].(string)
		detail := client.SettleDetail(evt.Payload)
		m.transcript.notice("the run settled: %s", settleNotice(reason, detail))
		runID, _ := evt.Payload["run_id"].(string)
		m.dropSteers(runID, detail.UndeliveredInput)
		m.refreshViewport()
	case "model.output_limit":
		message, _ := evt.Payload["message"].(string)
		m.transcript.notice("%s", message)
		m.refreshViewport()
	case "permission.answered":
		// An ask the server resolved without this client's answer — the
		// wire budget expired, the chain fell back, the run sealed — is
		// not answerable any more, so the overlay drops it instead of
		// taking a y that would echo into the void.
		id, _ := evt.Payload["ask_id"].(string)
		decision, _ := evt.Payload["decision"].(string)
		m.dropAsk(evt.SessionID, id, decision)
		m.refreshViewport()
	}
}

// fail draws a failure the client hit itself, in the transcript, so it is not
// lost behind a frame.
func (m *model) fail(message string) {
	m.transcript.notice("%s", message)
	m.refreshViewport()
}

// refreshViewport puts the transcript back in the viewport at the current size.
func (m *model) refreshViewport() {
	m.viewport.SetContent(strings.Join(m.transcript.lines(m.width), "\n"))
	m.fitViewport()
}

// fitViewport sizes the viewport to the body and, while the transcript
// follows, keeps its newest line in view: an editor that grows or shrinks
// moves the body's bottom edge, and the newest line stays above it.
func (m *model) fitViewport() {
	m.viewport.SetWidth(m.width)
	m.viewport.SetHeight(m.bodyHeight())
	if m.follow {
		m.viewport.GotoBottom()
	}
}

// bodyHeight is the rows the transcript or the panel gets: what the chrome, the
// editor, the blank rows around the editor and the footer leave of the
// terminal.
func (m *model) bodyHeight() int {
	return max(1, m.height-m.frameRows()-m.footerRows())
}

// frameRows are the rows everything but the body and the footer takes.
func (m *model) frameRows() int {
	return len(m.headerLines()) + len(m.aboveLines()) + len(m.steerLines()) + m.editorHeight() + spacerRows
}

// footerRows is the rows the footer draws in: two when the left slot carries a
// line above its last and the terminal leaves the body a row beside them, and
// one otherwise. The row above is the first the footer gives up — the bottom
// row carries the model and the right slot.
func (m *model) footerRows() int {
	left, _ := m.footerSlots()
	if len(left.Lines) > 1 && m.height-m.frameRows()-2 >= 1 {
		return 2
	}
	return 1
}

// spacerRows are the blank rows the frame keeps around the input: one between
// the body and what sits above the editor, and one between the editor and the
// footer.
const spacerRows = 2

// firstTurn reports that the conversation has not begun: the transcript
// holds no entries a turn wrote — a prompt, a reply, a tool call. The
// frame shows the welcome and lets the draft take the body's rows until
// it does. The client's own notices — a settle, a capture toggle, a
// failure — are not turns, so they leave the welcome and the room alone.
func (m *model) firstTurn() bool {
	return !slices.ContainsFunc(m.transcript.blocks, func(b block) bool {
		return b.kind != blockNotice
	})
}

// fitDraftRoom bounds the draft to the room the frame gives it. The room
// is everything the frame takes but the draft itself, less the one row
// the transcript keeps beside it. A first prompt may take that room, so a
// long initial prompt stays on screen; the overlays, the jobs panel and
// the spinner need the rest of the body to draw in, so the grown room
// applies only while the frame holds the editor alone. The draft's own
// height stays out of the arithmetic, so a draft that grows never shrinks
// the room it grows into.
func (m *model) fitDraftRoom() {
	grown := m.firstTurn() && m.base() == scopeEditor && m.focus() == scopeEditor &&
		!client.RunActive(m.state)
	m.editor.setRoom(m.height-(m.frameRows()-m.editorHeight())-m.footerRows()-draftRoom, grown)
}

// editorHeight is the rows the editor draws in.
func (m *model) editorHeight() int {
	return max(1, strings.Count(m.editor.view(nil), "\n")+1)
}

// headerLines draws the header slot: a host's when one renders it, and
// the client's own welcome while the conversation has not begun.
func (m *model) headerLines() []string {
	if slot, owned := m.view.slots[slotHeader]; owned {
		return m.renderer.slot(slot)
	}
	if !m.firstTurn() {
		return nil
	}
	return m.welcome.lines(m.width)
}

// aboveLines draws the strip above the editor.
func (m *model) aboveLines() []string {
	if !m.host {
		return nil
	}
	return m.renderer.slot(m.view.slots[slotWidgetsAbove])
}

// render draws the whole interface.
func (m *model) render() string {
	return m.renderFrame(nil)
}

func (m *model) renderFrame(s *selection) string {
	m.renderer.width = m.width
	m.editor.mark = promptMark
	if client.RunActive(m.state) {
		m.editor.mark = m.spinner.View() + " "
	}
	m.fitDraftRoom()
	m.fitViewport()

	rows := make([]string, 0, m.height)
	rows = append(rows, m.headerLines()...)
	bodyTop, bodyHeight := len(rows), m.bodyHeight()
	var body []string
	if m.jobs.open {
		body = m.jobs.lines(m.rows, m.width, bodyHeight)
	} else {
		body = strings.Split(strings.TrimRight(m.viewport.View(), "\n"), "\n")
	}
	overlay := m.overlayLines()
	rows = append(rows, cover(body, overlay, bodyHeight)...)
	rows = append(rows, "")
	rows = append(rows, m.aboveLines()...)
	rows = append(rows, m.steerLines()...)
	rows = append(rows, strings.Split(m.editor.view(m.skillNames()), "\n")...)
	rows = append(rows, "")
	rows = append(rows, m.footerLines()...)

	// The frame is exactly the terminal's: a frame one row short leaves the
	// last row of the previous one on the screen.
	clipped := max(0, len(rows)-m.height)
	rows = rows[clipped:]
	if s != nil && !m.copyScreen && !m.jobs.open {
		s.body = max(0, bodyTop-clipped)
		s.bodyEnd = max(s.body, bodyTop+bodyHeight-len(overlay)-clipped)
		s.offset = m.viewport.YOffset() + max(0, clipped-bodyTop)
		s.blocks = m.transcript.visibleBlocks(s.offset, s.bodyEnd-s.body)
	}
	for len(rows) < m.height {
		rows = append(rows, "")
	}
	return strings.Join(rows, "\n")
}

// overlayLines draws the overlay on top, nil when none is open: an overlay
// with the focus, or else the slash popup while the draft calls for it.
func (m *model) overlayLines() []string {
	var lines []protocol.Line
	switch m.focus() {
	case scopeOverlayAsk:
		lines = m.askLines()
	case scopeOverlayForm:
		lines = m.form.lines()
	case scopeOverlayPalette:
		lines = m.paletteLines()
	case scopeOverlayPanel:
		lines = m.panelLines()
	default:
		lines = m.completionLines()
	}
	if len(lines) == 0 {
		return nil
	}
	return m.renderer.slot(protocol.Slot{Lines: lines})
}

// cover draws an overlay over the bottom of the body, which keeps its height
// whether an overlay covers it or not, so the rows below the body stay where
// they are: the newest transcript lines are the ones an overlay hides, and the
// ones above it stay in view.
func cover(body, overlay []string, height int) []string {
	for len(body) < height {
		body = append(body, "")
	}
	overlay = overlay[:min(len(overlay), height)]
	return append(body[:height-len(overlay)], overlay...)
}

// overlayHeading is an overlay's first line: what it is and the keys it reads.
func overlayHeading(text string) protocol.Line {
	return protocol.Line{Segments: []protocol.Segment{
		{Text: text, Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("accent"), Bold: true},
	}}
}

// overlayText is one line of an overlay, in a theme token's tone or, with no
// token, the terminal's own.
func overlayText(text, tone string) protocol.Line {
	segment := protocol.Segment{Text: text}
	if tone != "" {
		segment.Fg = protocol.ColorToken(tone)
	}
	return protocol.Line{Segments: []protocol.Segment{segment}}
}

// footerLines draws the footer: the host's two slots, or the built-in footer a
// hostless server leaves the client, in footerRows rows.
//
// The footer places the slots itself, the left one at the left edge and the
// right one at the right, so neither renders its own alignment. The bottom row
// carries the left slot's last line and the right slot's first: the right one
// renders first, at its own width, and the left one has what remains, so a
// footer wider than the terminal gives way on the left, a segment at a time,
// because the right slot carries the chip and the context fill. A two-row
// footer draws the left slot's line before its last on the row above, at the
// terminal's whole width.
func (m *model) footerLines() []string {
	left, right := m.footerSlots()
	var rows []string
	if m.footerRows() == 2 {
		rows = append(rows, m.renderer.fittedFooter(left.Lines[len(left.Lines)-2], m.width))
	}
	if m.busyPrompt != "" {
		return append(rows, ansi.Truncate(commands.Choices+" · "+m.busyPrompt, m.width, "…"))
	}
	rhs := m.renderer.fittedFooter(firstLine(right), m.width)
	if m.shared {
		rhs = ansi.Truncate("attached · "+rhs, m.width, "…")
	}
	lhs := ""
	if room := m.width - width(rhs) - 1; room > 0 {
		lhs = m.renderer.fittedFooter(lastLine(left), room)
	}
	return append(rows, lhs+strings.Repeat(" ", max(0, m.width-width(lhs)-width(rhs)))+rhs)
}

// firstLine is a slot's first line.
func firstLine(slot protocol.Slot) protocol.Line {
	if len(slot.Lines) == 0 {
		return protocol.Line{}
	}
	return slot.Lines[0]
}

// lastLine is a slot's last line.
func lastLine(slot protocol.Slot) protocol.Line {
	if len(slot.Lines) == 0 {
		return protocol.Line{}
	}
	return slot.Lines[len(slot.Lines)-1]
}

// footerSlots is the chrome the footer draws: the host's when it renders, and
// the footer package's shared lines otherwise — one footer, both doors.
func (m *model) footerSlots() (left, right protocol.Slot) {
	if m.host {
		return m.view.slots[slotFooterLeft], m.view.slots[slotFooterRight]
	}
	return protocol.Slot{Lines: footer.FooterLeft(m.state)}, protocol.Slot{Lines: footer.FooterRight(m.state)}
}

// width is a string's terminal width.
func width(s string) int {
	return ansi.StringWidth(s)
}

// openViewCmd opens the view on the session.
func (m *model) openViewCmd() tea.Cmd {
	conn, session := m.conn, m.sessionID
	params := protocol.ViewOpenParams{SessionID: session, Width: m.width, Height: m.height}
	return func() tea.Msg {
		var snapshot protocol.ViewSnapshot
		err := conn.Call(protocol.MethodViewOpen, params, &snapshot)
		return viewOpenMsg{snapshot: snapshot, err: err}
	}
}

// pullCmd pulls the session's live state.
func (m *model) pullCmd() tea.Cmd {
	conn, session, ctx := m.conn, m.sessionID, m.ctx
	return func() tea.Msg {
		state, err := conn.LiveState(ctx, session)
		return stateMsg{state: state, err: err}
	}
}

// readModelsCmd reads the catalog the connection announced a change to.
func (m *model) readModelsCmd() tea.Cmd {
	conn, ctx := m.conn, m.ctx
	return func() tea.Msg {
		catalog, err := conn.ReadModels(ctx)
		return catalogReadMsg{catalog: catalog, err: err}
	}
}

// formCmd sends the request a form's opening routes to, and reads the form
// it answers with.
func (m *model) formCmd(method string, params any) tea.Cmd {
	conn := m.conn
	return func() tea.Msg {
		var snapshot protocol.FormSnapshot
		err := conn.Call(method, params, &snapshot)
		return formMsg{snapshot: snapshot, err: err}
	}
}

// callCmd sends one request.
func (m *model) callCmd(method string, params any) tea.Cmd {
	conn := m.conn
	return func() tea.Msg {
		var result json.RawMessage
		err := conn.Call(method, params, &result)
		return callDoneMsg{method: method, result: result, err: err}
	}
}

// waitCmd reads the next message off the connection.
//
// One read is in flight at a time: the model issues the next one as it handles
// what this one returned, so two reads never race for the same event.
func (m *model) waitCmd() tea.Cmd {
	conn, ctx := m.conn, m.ctx
	events, asks := conn.Events(), conn.Asks()
	live, views, models := conn.LiveReady(), conn.ViewReady(), conn.ModelsReady()
	return func() tea.Msg {
		select {
		case event, ok := <-events:
			if !ok {
				return closedMsg{}
			}
			return eventMsg{event: event}
		case ask, ok := <-asks:
			if !ok {
				return closedMsg{}
			}
			return askMsg{ask: ask}
		case _, ok := <-live:
			if !ok {
				return closedMsg{}
			}
			return liveWakeMsg{}
		case _, ok := <-views:
			if !ok {
				return closedMsg{}
			}
			return viewWakeMsg{}
		case _, ok := <-models:
			if !ok {
				return closedMsg{}
			}
			return modelsWakeMsg{}
		case <-ctx.Done():
			return closedMsg{}
		}
	}
}
