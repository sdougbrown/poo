package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/umpire-tools/umpire-go"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The messages the connection's goroutines hand the model.
type (
	// eventMsg carries one session event.
	eventMsg struct{ event protocol.Event }
	// askMsg carries one permission ask. The overlay that answers it arrives
	// with the next stage, and until then the handshake does not declare the
	// answering capability — the server resolves asks through the permission
	// chain instead of stalling on a client that holds no ask UI.
	askMsg struct{ ask client.Ask }
	// liveWakeMsg says a session's live state changed.
	liveWakeMsg struct{}
	// viewWakeMsg says a session's view accumulator has something to take.
	viewWakeMsg struct{}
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
		err    error
	}
	// closedMsg says the connection ended.
	closedMsg struct{}
)

// model is the interface: the session's state, what the person typed, and the
// chrome a host rendered.
type model struct {
	// ctx ends the goroutines the model started.
	ctx context.Context
	// conn is the connection the session is on.
	conn *client.Conn
	// sessionID identifies the session the interface drives.
	sessionID string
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
	// engine evaluates the base intent table in hostless mode.
	engine *umpire.Umpire
	// availability is the base intent table's answer, keyed by intent.
	availability map[string]protocol.Availability
	// transcript is the conversation.
	transcript transcript
	// editor is where the person writes.
	editor *editor
	// viewport scrolls the transcript.
	viewport *viewport.Model
	// renderer draws slots.
	renderer *slotRenderer
	// jobs is the jobs panel's state.
	jobs jobsPanel
	// rows are the jobs panel's rows, rebuilt when the state changes.
	rows []jobRow
	// width and height are the terminal's size.
	width, height int
	// viewWidth and viewHeight are the size the host was last told.
	viewWidth, viewHeight int
	// opened says view/open has been sent.
	opened bool
}

// newModel returns the interface over a session.
func newModel(ctx context.Context, sess *session) *model {
	vp := viewport.New()
	m := &model{
		ctx:          ctx,
		conn:         sess.conn,
		sessionID:    sess.info.SessionID,
		host:         sess.host,
		state:        sess.state,
		keys:         baseKeymap(),
		engine:       intentEngine(),
		transcript:   transcript{},
		editor:       newEditor(),
		viewport:     &vp,
		renderer:     newSlotRenderer(),
		availability: map[string]protocol.Availability{},
		width:        80,
		height:       24,
	}
	m.transcript.replay(sess.resumeItems)
	if sess.resumeErr != nil {
		m.transcript.notice("the session's history could not be read: %s", sess.resumeErr)
	}
	if sess.resumeMore {
		m.transcript.notice("older history is not shown")
	}
	m.editor.setWidth(m.width)
	m.refresh()
	return m
}

// intentEngine builds the base intent table's evaluator.
func intentEngine() *umpire.Umpire {
	schema, err := umpire.ParseSchema(base.Intents)
	if err != nil {
		panic(fmt.Sprintf("tui: the base intent table is not an umpire schema: %v", err))
	}
	engine, err := umpire.NewFromSchema(schema)
	if err != nil {
		panic(fmt.Sprintf("tui: the base intent table does not build: %v", err))
	}
	return engine
}

// Init starts the connection read.
func (m *model) Init() tea.Cmd { return m.waitCmd() }

// Update handles one message.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return m, m.resize(msg.Width, msg.Height)
	case tea.KeyPressMsg:
		return m, m.key(msg)
	case eventMsg:
		m.event(msg.event)
		return m, m.waitCmd()
	case askMsg:
		return m, m.waitCmd()
	case liveWakeMsg:
		return m, tea.Batch(m.waitCmd(), m.pullCmd())
	case viewWakeMsg:
		m.takeView()
		return m, m.waitCmd()
	case stateMsg:
		if msg.err != nil {
			// A pull that found nothing newer is the wake that covered a
			// revision already applied, not a failure.
			if msg.err != client.ErrNoNewState && !isNoNewState(msg.err) {
				m.fail(msg.err.Error())
			}
			return m, nil
		}
		m.applyState(msg.state)
		return m, nil
	case viewOpenMsg:
		if msg.err != nil {
			m.fail("the view could not be opened: " + msg.err.Error())
			return m, nil
		}
		m.applySnapshot(msg.snapshot)
		return m, nil
	case callDoneMsg:
		if msg.err != nil {
			m.fail(msg.err.Error())
		}
		return m, nil
	case closedMsg:
		return m, tea.Quit
	}
	return m, nil
}

// View draws the interface.
func (m *model) View() tea.View {
	view := tea.NewView(m.render())
	view.AltScreen = true
	return view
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

// key resolves one key press through the keymap.
//
// The focused scope's bindings come first and the global ones after them, and
// the first action that is available wins. A key no action claims is the
// editor's, so typing reaches the draft.
func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	// Ctrl-C is the process's own interrupt whether the terminal delivers it
	// as ETX or as a modified key, and either way an empty draft quits: a
	// draft that is not empty is the editor's to clear, which Ctrl-C does.
	if msg.Code == 3 || keyName(msg) == "ctrl+c" {
		if strings.TrimSpace(m.editor.text()) == "" {
			return tea.Quit
		}
		m.editor.reset()
		return nil
	}
	scope := m.focus()
	for _, action := range m.keys.actions(scope, keyName(msg)) {
		if isLocal(action) {
			m.local(action)
			return nil
		}
		// A protected intent answers a permission ask, and only the ask
		// overlay may do that: outside it the binding resolves to nothing.
		if isProtected(action) {
			continue
		}
		if enabled, _ := m.enabled(action); !enabled {
			continue
		}
		return m.intent(action)
	}
	if scope == scopeEditor {
		return m.editor.update(msg)
	}
	return m.scrollKey(msg)
}

// focus is the scope the keys resolve in.
func (m *model) focus() string {
	if m.jobs.open {
		return scopeJobs
	}
	return scopeEditor
}

// local runs a client-local action: one that changes no session state.
func (m *model) local(action string) {
	switch action {
	case "local.open_jobs":
		m.jobs.open = true
	case "local.close_overlay":
		m.jobs.open = false
	case "local.scroll_down":
		if m.jobs.open {
			m.jobs.move(1, len(m.rows))
			return
		}
		m.viewport.ScrollDown(1)
	case "local.scroll_up":
		if m.jobs.open {
			m.jobs.move(-1, len(m.rows))
			return
		}
		m.viewport.ScrollUp(1)
	case "local.scroll_top":
		m.viewport.SetYOffset(0)
	case "local.scroll_bottom":
		m.viewport.GotoBottom()
	case "local.open_palette":
		// The palette is an overlay still to come; until it exists the
		// binding says so instead of vanishing.
		m.fail("the command palette is not built yet")
	}
}

// scrollKey scrolls the transcript with the keys no scope binds.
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
	}
	return nil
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
	if m.host {
		var raw json.RawMessage
		if len(args) > 0 {
			encoded, err := json.Marshal(args)
			if err != nil {
				m.fail(fmt.Sprintf("the intent's arguments could not be encoded: %v", err))
				return nil
			}
			raw = encoded
		}
		return m.callCmd(protocol.MethodViewIntent, protocol.ViewIntentParams{
			SessionID: m.sessionID,
			Intent:    action,
			Args:      raw,
		})
	}
	return m.route(action, args)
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
		text := strings.TrimSpace(m.editor.text())
		if text == "" {
			return nil, false, nil
		}
		m.editor.reset()
		m.transcript.user(text)
		m.refreshViewport()
		return map[string]any{"text": text}, true, nil
	case "job.cancel":
		row, ok := m.jobs.selectedRow(m.rows)
		if !ok || row.Kind != rowJob || !row.Cancel {
			return nil, false, nil
		}
		return map[string]any{"job": row.ID}, true, nil
	case "run.cancel", "run.background":
		return map[string]any{}, true, nil
	case "reasoning.cycle":
		level, ok, notice := m.nextLevel()
		if !ok {
			m.fail(notice)
			return nil, false, nil
		}
		return map[string]any{"level": level}, true, nil
	}
	// The intents a palette or a form supplies arguments for have no key of
	// their own in this stage.
	return nil, false, nil
}

// nextLevel is the level a reasoning.cycle moves to.
//
// A model with declared levels climbs its own list; a toggle-mode model
// climbs the named levels poo knows, the same climb the repl offers. A
// model that takes a token budget, or that does not control its
// reasoning, has nothing to cycle, and the notice says what is wrong
// instead of the key vanishing.
func (m *model) nextLevel() (level string, ok bool, notice string) {
	info := m.model()
	levels := info.ReasoningLevels
	if len(levels) == 0 {
		switch info.ReasoningMode {
		case protocol.ReasoningModeBudget:
			return "", false, "the model takes a token budget: a cycle has nothing to climb"
		case protocol.ReasoningModeNone:
			return "", false, "the model does not control its reasoning"
		default:
			levels = protocol.ReasoningLevelNames
		}
	}
	current := info.Reasoning
	for i, level := range levels {
		if level == current {
			return levels[(i+1)%len(levels)], true, ""
		}
	}
	return levels[0], true, ""
}

// model is the chat model the session runs.
func (m *model) model() protocol.LiveModel { return m.state.Model }

// route sends an intent through the wire method it names, for a server with no
// view host.
//
// The host builds these params from the view's own session and the decoded
// arguments; a client that has no host builds the same params itself, and the
// narrowness is the same: only the fields the intent names are set.
func (m *model) route(action string, args map[string]any) tea.Cmd {
	switch action {
	case "prompt.submit":
		return m.callCmd(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: m.sessionID, Text: args["text"].(string)})
	case "run.steer":
		return m.callCmd(protocol.MethodRunMessage, protocol.MessageParams{SessionID: m.sessionID, Text: args["text"].(string), Mode: "steer"})
	case "run.cancel":
		if m.state.Run == nil {
			return nil
		}
		return m.callCmd(protocol.MethodRunCancel, protocol.CancelParams{SessionID: m.sessionID, RunID: m.state.Run.ID})
	case "job.cancel":
		job, _ := args["job"].(string)
		if job == "" {
			return nil
		}
		return m.callCmd(protocol.MethodJobCancel, protocol.JobCancelParams{SessionID: m.sessionID, JobID: job})
	case "reasoning.set", "reasoning.cycle":
		level, _ := args["level"].(string)
		return m.callCmd(protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: m.sessionID, Reasoning: level})
	case "run.background":
		m.fail("moving a call to the background needs a view host: the client cannot tell which call is the newest")
		return nil
	}
	return nil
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
// The one condition no state answers is the outstanding ask, which the client
// supplies; until the ask overlay exists nothing answers an ask, so the
// protected intents stay unavailable.
func (m *model) refreshAvailability() {
	conditions := client.Conditions(m.state)
	conditions[client.ConditionAskOutstanding] = false
	held, err := m.engine.Check(map[string]any{}, conditions, nil)
	if err != nil {
		m.fail(fmt.Sprintf("the intent table could not be evaluated: %v", err))
		return
	}
	out := make(map[string]protocol.Availability, len(held))
	for intent, entry := range held {
		out[intent] = protocol.Availability{Enabled: entry.Enabled, Reason: entry.Reason}
	}
	m.availability = out
}

// applyState folds a pulled snapshot into the state.
func (m *model) applyState(state protocol.LiveState) {
	m.state.LiveState = state
	m.refresh()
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

// applyView folds one view update in, by generation and revision.
func (m *model) applyView(update protocol.ViewUpdate) {
	if m.view.seen {
		if update.View < m.view.generation {
			return
		}
		if update.View == m.view.generation && update.Rev <= m.view.rev {
			return
		}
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
	m.renderer.setTheme(m.view.theme)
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
	if evt.SessionID != "" && evt.SessionID != m.sessionID {
		return
	}
	switch evt.Type {
	case "message.delta":
		kind, _ := evt.Payload["kind"].(string)
		if kind != "" && kind != "text" {
			// A thought is the model's working, not its answer: the
			// transcript shows the answer.
			return
		}
		id, _ := evt.Payload["message_id"].(string)
		text, _ := evt.Payload["text"].(string)
		m.transcript.delta(id, text)
		m.refreshViewport()
	case "tool.call":
		tool, _ := evt.Payload["tool"].(string)
		summary, _ := evt.Payload["summary"].(string)
		runID, handle := toolKey(evt)
		m.transcript.toolCall(runID, handle, tool, summary)
		m.refreshViewport()
	case "tool.result":
		tool, _ := evt.Payload["tool"].(string)
		outcome, _ := evt.Payload["outcome"].(string)
		text, _ := evt.Payload["text"].(string)
		runID, handle := toolKey(evt)
		m.transcript.toolResult(runID, handle, tool, outcome, text)
		m.refreshViewport()
	case "run.settled":
		reason, _ := evt.Payload["reason"].(string)
		m.transcript.notice("the run settled: %s", reason)
		m.refreshViewport()
	case "model.output_limit":
		message, _ := evt.Payload["message"].(string)
		m.transcript.notice("%s", message)
		m.refreshViewport()
	}
}

// toolKey is the run and handle an event names a tool item by.
func toolKey(evt protocol.Event) (runID, handle string) {
	runID, _ = evt.Payload["run_id"].(string)
	handle, _ = evt.Payload["handle"].(string)
	return runID, handle
}

// fail draws a failure the client hit itself, in the transcript, so it is not
// lost behind a frame.
func (m *model) fail(message string) {
	m.transcript.notice("%s", message)
	m.refreshViewport()
}

// refreshViewport puts the transcript back in the viewport at the current size.
func (m *model) refreshViewport() {
	m.viewport.SetWidth(m.width)
	m.viewport.SetHeight(m.bodyHeight())
	m.viewport.SetContent(strings.Join(m.transcript.styled(), "\n"))
	m.viewport.GotoBottom()
}

// bodyHeight is the rows the transcript or the panel gets: what the chrome and
// the editor leave of the terminal.
func (m *model) bodyHeight() int {
	used := len(m.headerLines()) + len(m.aboveLines()) + m.editorHeight() + 1
	return max(1, m.height-used)
}

// editorHeight is the rows the editor draws in.
func (m *model) editorHeight() int {
	return max(1, strings.Count(m.editor.view(), "\n")+1)
}

// headerLines draws the header slot.
func (m *model) headerLines() []string {
	if !m.host {
		return nil
	}
	return m.renderer.slot(m.view.slots[slotHeader])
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
	m.renderer.width = m.width
	m.viewport.SetWidth(m.width)
	m.viewport.SetHeight(m.bodyHeight())

	rows := make([]string, 0, m.height)
	rows = append(rows, m.headerLines()...)
	if m.jobs.open {
		rows = append(rows, m.jobs.lines(m.rows, m.width, m.bodyHeight())...)
	} else {
		rows = append(rows, strings.Split(strings.TrimRight(m.viewport.View(), "\n"), "\n")...)
	}
	rows = append(rows, m.aboveLines()...)
	rows = append(rows, strings.Split(m.editor.view(), "\n")...)
	rows = append(rows, m.footerLine())

	// The frame is exactly the terminal's: a frame one row short leaves the
	// last row of the previous one on the screen.
	if len(rows) > m.height {
		rows = rows[len(rows)-m.height:]
	}
	for len(rows) < m.height {
		rows = append(rows, "")
	}
	return strings.Join(rows, "\n")
}

// footerLine draws the footer: the host's two slots, or the built-in footer a
// hostless server leaves the client.
func (m *model) footerLine() string {
	left, right := m.footerSlots()
	leftLines := m.renderer.slot(left)
	rightLines := m.renderer.slot(right)
	lhs, rhs := "", ""
	if len(leftLines) > 0 {
		lhs = leftLines[0]
	}
	if len(rightLines) > 0 {
		rhs = rightLines[0]
	}
	// A footer wider than the terminal gives way on the left: the right slot
	// carries the chip, which is the part worth the columns.
	if width(lhs)+width(rhs) >= m.width {
		lhs = ansi.Truncate(lhs, max(0, m.width-width(rhs)-1), ellipsis)
	}
	line := lhs + strings.Repeat(" ", max(1, m.width-width(lhs)-width(rhs))) + rhs
	return ansi.Truncate(line, m.width, ellipsis)
}

// footerSlots is the chrome the footer draws: the host's when it renders, and
// the client's own otherwise.
func (m *model) footerSlots() (left, right protocol.Slot) {
	if m.host {
		return m.view.slots[slotFooterLeft], m.view.slots[slotFooterRight]
	}
	return builtinFooterLeft(m.state), builtinFooterRight(m.state)
}

// builtinFooterLeft draws the model and the level a session runs at.
func builtinFooterLeft(state client.State) protocol.Slot {
	model := state.Model.Chat
	if model == "" {
		model = "no model"
	}
	segments := []protocol.Segment{
		{Text: " 💩 " + model + " ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("green"), Bold: true},
	}
	if level := state.Model.Reasoning; level != "" {
		segments = append(segments, protocol.Segment{Text: " " + level + " ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("lifted")})
	}
	return protocol.Slot{Lines: []protocol.Line{{Style: "powerline", Segments: segments}}}
}

// builtinFooterRight draws what the session has spent, how full its context is
// and the job and feed chip.
func builtinFooterRight(state client.State) protocol.Slot {
	segments := []protocol.Segment{}
	if state.Usage.Input > 0 || state.Usage.Output > 0 {
		segments = append(segments, protocol.Segment{
			Text: fmt.Sprintf(" ↑%s ↓%s ", tokens(state.Usage.Input), tokens(state.Usage.Output)),
			Fg:   protocol.ColorToken("muted"), Bg: protocol.ColorToken("raised"),
		})
	}
	if percent := state.ContextPercent(); percent > 0 {
		segments = append(segments, protocol.Segment{
			Text: fmt.Sprintf(" %s ", percentText(percent)),
			Fg:   protocol.ColorToken("ink"), Bg: protocol.ColorToken("green"),
		})
	}
	if chip := jobChip(state); chip != "" {
		tone := protocol.ColorToken("raised")
		if feedFaulted(state) {
			tone = protocol.ColorToken("alert")
		}
		segments = append(segments, protocol.Segment{Text: chip, Fg: protocol.ColorToken("muted"), Bg: tone})
	}
	return protocol.Slot{Lines: []protocol.Line{{Style: "powerline", Align: "right", Segments: segments}}}
}

// jobChip is the footer's job chip: how many jobs are alive, and whether a feed
// wants attention beside them.
func jobChip(state client.State) string {
	running := 0
	for _, job := range state.Jobs {
		if client.JobAlive(job) {
			running++
		}
	}
	faulted := false
	for _, feed := range state.Feeds {
		if feedWarns(feed) {
			faulted = true
		}
	}
	switch {
	case running > 0 && faulted:
		return fmt.Sprintf(" bg %d ⚠ ", running)
	case running > 0:
		return fmt.Sprintf(" bg %d ", running)
	case faulted:
		return " ⚠ "
	}
	return ""
}

// feedWarns reports a feed the footer warns about: one its supervisor keeps
// restarting, or one that failed and says why.
func feedWarns(feed protocol.LiveFeed) bool {
	return feed.Status == "restarting" || feed.Status == "faulted" || feed.LastError != ""
}

// feedFaulted reports any feed in a warning tone.
func feedFaulted(state client.State) bool {
	for _, feed := range state.Feeds {
		if feedWarns(feed) {
			return true
		}
	}
	return false
}

// tokens writes a token count the way the footer shows it.
func tokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// percentText writes a context fill.
func percentText(percent float64) string {
	return fmt.Sprintf("%.0f%%", percent)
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

// callCmd sends one request.
func (m *model) callCmd(method string, params any) tea.Cmd {
	conn := m.conn
	return func() tea.Msg {
		return callDoneMsg{method: method, err: conn.Call(method, params, nil)}
	}
}

// waitCmd reads the next message off the connection.
//
// One read is in flight at a time: the model issues the next one as it handles
// what this one returned, so two reads never race for the same event.
func (m *model) waitCmd() tea.Cmd {
	conn, ctx := m.conn, m.ctx
	events, asks := conn.Events(), conn.Asks()
	live, views := conn.LiveReady(), conn.ViewReady()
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
		case <-ctx.Done():
			return closedMsg{}
		}
	}
}

// isNoNewState reports a pull that found nothing newer than what the model
// already applied.
func isNoNewState(err error) bool {
	return err != nil && strings.Contains(err.Error(), client.ErrNoNewState.Error())
}
