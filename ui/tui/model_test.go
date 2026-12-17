package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAJobsWheelStepsOneRowWhereverThePointerIs covers the wheel's Y: it is
// the pointer's row, not a distance — a tick at the top row and a tick at
// row twenty move the selection one job alike, and the horizontal wheel
// moves nothing.
func TestAJobsWheelStepsOneRowWhereverThePointerIs(t *testing.T) {
	state := baseState("s1")
	state.Jobs = map[string]protocol.LiveJob{
		"j1": {Tool: "bash", Status: "running", StartedAt: time.Now().Format(time.RFC3339)},
		"j2": {Tool: "grep", Status: "running", StartedAt: time.Now().Format(time.RFC3339)},
		"j3": {Tool: "find", Status: "ended", StartedAt: time.Now().Format(time.RFC3339)},
	}
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	m.mouse = true
	size(t, m, 80, 24)
	m.jobs.open = true

	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown, Y: 0})
	if m.jobs.selected != 1 {
		t.Errorf("a tick at row 0 moved the selection to %d, want one job down", m.jobs.selected)
	}
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown, Y: 20})
	if m.jobs.selected != 2 {
		t.Errorf("a tick at row 20 moved the selection to %d, want one job down", m.jobs.selected)
	}
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelLeft, Y: 5})
	if m.jobs.selected != 2 {
		t.Errorf("a horizontal tick moved the selection to %d, want it still", m.jobs.selected)
	}
}

// TestTheMouseScrollsOnlyWhenCaptured covers --mouse: without it the view
// captures nothing; with it the view captures cell motion and the wheel
// scrolls the transcript both ways.
func TestTheMouseScrollsOnlyWhenCaptured(t *testing.T) {
	state := baseState("s1")
	state.Jobs = map[string]protocol.LiveJob{
		"j1": {Tool: "bash", Status: "running", StartedAt: time.Now().Format(time.RFC3339)},
		"j2": {Tool: "grep", Status: "ended", StartedAt: time.Now().Format(time.RFC3339)},
	}
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	m.mouse = true
	size(t, m, 80, 24)
	for i := range 40 {
		m.transcript.delta("", fmt.Sprintf("m%d", i), strings.Repeat("a line of reply ", 4))
	}
	m.refreshViewport()

	if mode := m.View().MouseMode; mode != tea.MouseModeCellMotion {
		t.Errorf("with --mouse the view captures %v, want cell motion", mode)
	}
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown, Y: 3})
	scrolled := m.viewport.YOffset()
	if scrolled == 0 {
		t.Error("the wheel scrolled the transcript nowhere")
	}

	// With the jobs panel open, the wheel scrolls the panel — the surface
	// the body draws — and not the transcript it covers.
	m.jobs.open = true
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown, Y: 1})
	if m.jobs.selected != 1 {
		t.Errorf("with the panel open the wheel's selection is %d, want one row down", m.jobs.selected)
	}
	if m.viewport.YOffset() != scrolled {
		t.Errorf("with the panel open the wheel scrolled the covered transcript to %d", m.viewport.YOffset())
	}
	// Closing the panel, the wheel scrolls the transcript again: back to
	// the top.
	m.jobs.open = false
	for range 40 {
		m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelUp, Y: 3})
	}
	if m.viewport.YOffset() != 0 {
		t.Errorf("after scrolling back up the offset is %d, want the top", m.viewport.YOffset())
	}

	m.mouse = false
	if mode := m.View().MouseMode; mode != 0 {
		t.Errorf("without --mouse the view captures mouse mode %v", mode)
	}
}

// TestTheMouseToggleHandsTheMouseToTheTerminal covers the capture toggle: the
// palette's entry and alt+m flip the view's mouse mode between frames, each
// with a notice, and with capture off a click no longer expands a tool call.
// TestTheEdgeRowIsTheDraftsLastRowWhateverItsHeight covers the draft's own
// scrolling: down past the draft's last row reaches the transcript whatever
// the number of rows the draft takes, since the window's height adapts to
// the draft and a fixed row count away from the offset is not the bottom.
func TestTheEdgeRowIsTheDraftsLastRowWhateverItsHeight(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)
	for lines := 2; lines <= 7; lines++ {
		m, _ := openTestModel(t, &fakeServer{t: t}, nil)
		m.term = &adapter{mouse: true}
		size(t, m, 80, 24)
		typeText(t, m, "row")
		for i := 1; i < lines; i++ {
			press(t, m, "ctrl+j")
			typeText(t, m, "row")
		}
		if !m.editor.atEdge(tea.KeyPressMsg{Code: tea.KeyDown}) {
			info := m.editor.area.LineInfo()
			t.Errorf("a %d-line draft: down on its last row is not past the draft (line=%d rowoff=%d height=%d count=%d)", lines, m.editor.area.Line(), info.RowOffset, info.Height, m.editor.area.LineCount())
		}
		if m.editor.atEdge(tea.KeyPressMsg{Code: tea.KeyPgDown}) != m.editor.atEdge(tea.KeyPressMsg{Code: tea.KeyDown}) {
			t.Errorf("a %d-line draft: pgdown disagrees with down at the last row", lines)
		}
	}
	// On a mid-draft row the key belongs to the editor: the cursor moves
	// a row and nothing scrolls.
	if m.editor.area.Line() != 0 && m.editor.atEdge(tea.KeyPressMsg{Code: tea.KeyUp}) {
		t.Error("up on a middle row read as the draft's edge")
	}
}

func TestTheMouseToggleHandsTheMouseToTheTerminal(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, func(opts *Options) { opts.Mouse = true })
	size(t, m, 80, 24)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "bash", "outcome": "ok", "text": "the listing"})
	if mode := m.View().MouseMode; mode != tea.MouseModeCellMotion {
		t.Fatalf("with --mouse the view captures %v, want cell motion", mode)
	}

	press(t, m, "ctrl+p")
	typeText(t, m, "mouse")
	press(t, m, "enter")
	if mode := m.View().MouseMode; mode != tea.MouseModeNone {
		t.Errorf("the palette's toggle left the view capturing %v", mode)
	}
	if frame := screenText(m); !strings.Contains(frame, "mouse capture off") {
		t.Errorf("turning capture off drew no notice:\n%s", frame)
	}
	clickHead(t, m, "bash")
	if strings.Contains(screenText(m), "the listing") {
		t.Error("with capture off a click expanded the tool call")
	}

	press(t, m, "alt+m")
	if mode := m.View().MouseMode; mode != tea.MouseModeCellMotion {
		t.Errorf("alt+m left the view capturing %v, want cell motion", mode)
	}
	if frame := screenText(m); !strings.Contains(frame, "mouse capture on") {
		t.Errorf("turning capture on drew no notice:\n%s", frame)
	}
	clickHead(t, m, "bash")
	if !strings.Contains(screenText(m), "the listing") {
		t.Error("with capture back on a click did not expand the tool call")
	}
}

// TestTheArrowsScrollPastTheDraftsEdge covers the keys a terminal sends for
// the wheel when it keeps the mouse: up on the draft's first row and down on
// its last scroll the transcript, and inside a draft of several lines they
// move the cursor and leave the transcript where it was.
func TestTheArrowsScrollPastTheDraftsEdge(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)
	for i := range 40 {
		m.transcript.delta("", fmt.Sprintf("m%d", i), fmt.Sprintf("reply number %d", i))
	}
	m.refreshViewport()
	bottom := m.viewport.YOffset()

	press(t, m, "up")
	if got := m.viewport.YOffset(); got != bottom-1 {
		t.Fatalf("up on an empty draft scrolled to %d, want %d", got, bottom-1)
	}
	press(t, m, "down")
	if got := m.viewport.YOffset(); got != bottom || !m.follow {
		t.Errorf("down back to the bottom scrolled to %d, following %v", got, m.follow)
	}

	typeText(t, m, "one")
	press(t, m, "ctrl+j")
	typeText(t, m, "two")
	press(t, m, "up")
	if m.editor.area.Line() != 0 || m.viewport.YOffset() != bottom {
		t.Errorf("up from the draft's second line moved to line %d and scrolled to %d", m.editor.area.Line(), m.viewport.YOffset())
	}
	press(t, m, "up")
	if got := m.viewport.YOffset(); got != bottom-1 || m.editor.text() != "one\ntwo" {
		t.Errorf("up on the draft's first line scrolled to %d with the draft %q", got, m.editor.text())
	}
}

// openTestModel opens a session against a fake server and returns the model the
// interface drives.
func openTestModel(t *testing.T, server *fakeServer, mutate func(*Options)) (*model, *session) {
	t.Helper()
	stdin, stdout := server.pipeUp()
	opts := Options{
		WorkingDir: t.TempDir(),
		StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return stdin, stdout, func() error { return nil }, nil
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sess, err := open(ctx, opts)
	if err != nil {
		t.Fatalf("opening the session: %v", err)
	}
	t.Cleanup(sess.close)
	m := newModel(ctx, sess, &adapter{mouse: opts.Mouse})
	m.copyScreen = opts.CopyScreen
	return m, sess
}

// size feeds the model a terminal size and runs the command it returns.
func size(t *testing.T, m *model, width, height int) {
	t.Helper()
	if cmd := feed(m, tea.WindowSizeMsg{Width: width, Height: height}); cmd != nil {
		runCmd(t, m, cmd)
	}
}

// feed hands the model one message and returns the command it asked for.
func feed(m *model, msg tea.Msg) tea.Cmd {
	_, cmd := m.Update(msg)
	return cmd
}

// runCmd runs one command and hands its message back to the model.
func runCmd(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("the interface returned no command")
	}
	if msg := cmd(); msg != nil {
		m.Update(msg)
	}
}

// typeText types a draft into the editor, one key at a time.
func typeText(t *testing.T, m *model, text string) {
	t.Helper()
	for _, r := range text {
		feed(m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// press sends one key by the name the keymap uses.
func press(t *testing.T, m *model, name string) tea.Cmd {
	t.Helper()
	switch name {
	case "enter":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	case "esc":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	// The raw control bytes a terminal delivers: ctrl+j is 0x0a, ctrl+a
	// is 0x01, no modifier flag riding along.
	case "ctrl+c":
		return feed(m, tea.KeyPressMsg{Code: 3})
	case "ctrl+j":
		return feed(m, tea.KeyPressMsg{Code: 0x0a})
	case "ctrl+a":
		return feed(m, tea.KeyPressMsg{Code: 0x01})
	case "ctrl+p":
		return feed(m, tea.KeyPressMsg{Code: 0x10})
	case "ctrl+o":
		return feed(m, tea.KeyPressMsg{Code: 0x0f})
	// What a terminal's ESC j decodes to: the letter with the alt flag and
	// no text.
	case "alt+j":
		return feed(m, tea.KeyPressMsg{Code: 'j', Mod: tea.ModAlt})
	case "alt+m":
		return feed(m, tea.KeyPressMsg{Code: 'm', Mod: tea.ModAlt})
	// What a terminal's CSI Z decodes to.
	case "shift+tab":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	case "tab":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyTab})
	case "up":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyUp})
	case "backspace":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	case "down":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyDown})
	case "left":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	case "right":
		return feed(m, tea.KeyPressMsg{Code: tea.KeyRight})
	}
	if r := []rune(name); len(r) == 1 {
		return feed(m, tea.KeyPressMsg{Code: r[0], Text: name})
	}
	t.Fatalf("the test has no key %q", name)
	return nil
}

// screen is the frame the model draws, as lines.
func screen(m *model) []string {
	return strings.Split(m.render(), "\n")
}

// screenText is the frame with the styles stripped.
func screenText(m *model) string {
	return ansi.Strip(strings.Join(screen(m), "\n"))
}

// welcomeRows is the rows a fresh session's welcome draws: the brand, the
// facts line, a blank, and the keys line.
const welcomeRows = 4

// baseState is a live state with the collections a rendering state carries.
func baseState(sessionID string) protocol.LiveState {
	return protocol.LiveState{
		Session:   protocol.LiveSession{ID: sessionID, WorkingDir: "/work"},
		Admission: "open",
		Asks:      map[string]protocol.LiveAsk{},
		Calls:     map[string]protocol.LiveCall{},
		Jobs:      map[string]protocol.LiveJob{},
		Results:   map[string]protocol.LiveResult{},
		Feeds:     map[string]protocol.LiveFeed{},
		Model:     protocol.LiveModel{Chat: "gemma4", Reasoning: "low", ReasoningMode: "toggle"},
		Context:   protocol.LiveContext{Limit: 1000},
		Rev:       1,
	}
}

// hostSnapshot is a view/open answer whose chrome the interface draws.
func hostSnapshot(state protocol.LiveState, availability map[string]protocol.Availability) protocol.ViewSnapshot {
	raw, _ := json.Marshal(client.State{LiveState: state})
	theme := baseTheme()
	return protocol.ViewSnapshot{
		View:         1,
		Rev:          1,
		Theme:        theme,
		Keymap:       []protocol.KeyBinding{},
		Palette:      []protocol.PaletteEntry{},
		Intents:      map[string]protocol.IntentInfo{},
		Availability: availability,
		Slots: map[string]protocol.Slot{
			slotFooterLeft: {Lines: []protocol.Line{{Style: "powerline", Segments: []protocol.Segment{
				{Text: " host ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("green")},
			}}}},
		},
		State:       raw,
		Diagnostics: []protocol.Diagnostic{},
	}
}

// TestTheHandshakeDeclaresTheContracts covers what the interface asks a server
// for: permission answers, which the ask overlay gives; the live-state
// contract; and the view surface with the slots it renders. Without permission
// answers the server never asks this client, without live state there is no
// state to draw, and without the view surface nothing renders host-side.
func TestTheHandshakeDeclaresTheContracts(t *testing.T) {
	server := &fakeServer{t: t}
	_, _ = openTestModel(t, server, nil)

	handshake := server.handshakeSent()
	capabilities := handshake.Client.Capabilities
	if !capabilities.PermissionAnswers {
		t.Error("the handshake does not declare permission answers, so no ask reaches the overlay")
	}
	if capabilities.View == nil {
		t.Fatal("the handshake does not declare the view surface")
	}
	if capabilities.View.Version != protocol.ViewVersion {
		t.Errorf("the view version is %d, want %d", capabilities.View.Version, protocol.ViewVersion)
	}
	if !slices.Equal(capabilities.View.Slots, []string{"header", "footer.left", "footer.right", "widgets.above_editor"}) {
		t.Errorf("the declared slots are %v, want the view surface's v1 vocabulary", capabilities.View.Slots)
	}
	// The view capability is sent beside live_state, which it requires: the
	// connection injects it when it declares the view.
	if !capabilities.LiveState {
		t.Error("the view is declared without live_state")
	}
}

// TestAnOlderServerIsRefusedWithAnUpgrade covers a server that refuses the
// declared capabilities: the interface stops with what the person can do about
// it, rather than retrying a handshake without them.
func TestAnOlderServerIsRefusedWithAnUpgrade(t *testing.T) {
	server := &fakeServer{t: t, refuse: `json: unknown field "live_state"`}
	stdin, stdout := server.pipeUp()
	opts := Options{StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
		return stdin, stdout, func() error { return nil }, nil
	}}
	_, err := open(context.Background(), opts)
	if err == nil {
		t.Fatal("the refusal was accepted")
	}
	if !strings.Contains(err.Error(), "upgrade poo") {
		t.Errorf("the refusal does not say what to do: %v", err)
	}
	if !strings.Contains(err.Error(), "live_state") {
		t.Errorf("the refusal does not name the contract: %v", err)
	}
}

// TestTheWelcomeOpensTheSession covers the fresh session's frame: the
// welcome takes the header's position with the build the handshake named
// and the profile the client opened under, and the draft may take the
// body's rows while the conversation has not begun.
func TestTheWelcomeOpensTheSession(t *testing.T) {
	server := &fakeServer{t: t, defaultProfile: "code", build: protocol.Build{Name: "poo-test", Version: "3.2.1"}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	rows := screen(m)
	if got := ansi.Strip(rows[0]); !strings.Contains(got, "◆ poo") || !strings.Contains(got, "poo-test v3.2.1") {
		t.Errorf("the frame's first row is %q, want the welcome's brand beside the build", got)
	}
	if got := ansi.Strip(rows[1]); got != "profile code" {
		t.Errorf("the welcome's facts row is %q, want the profile", got)
	}
	if !strings.Contains(screenText(m), "Type a prompt") {
		t.Error("the welcome carries no line of keys")
	}
	if _, owned := m.view.slots[slotHeader]; owned {
		t.Error("a hostless session holds a header slot")
	}

	// A draft grows into the room beside the welcome: the body minus one
	// transcript row, well past the compact height.
	room := m.editor.area.MaxHeight
	if room <= 6 {
		t.Errorf("the draft holds %d rows before the first turn, want the body's room", room)
	}
	typeText(t, m, strings.Repeat("long first prompt ", 40))
	if got := m.editor.area.MaxHeight; got != room {
		t.Errorf("typing moved the draft's room from %d to %d", room, got)
	}
}

// TestTheWelcomeNamesTheBuildOnce covers the brand row: a build whose
// name is poo's own reads as the version alone, so the row does not say
// poo twice, and a differently named binary keeps its name.
func TestTheWelcomeNamesTheBuildOnce(t *testing.T) {
	server := &fakeServer{t: t, build: protocol.Build{Name: "poo", Version: "1.2.3"}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	if got := ansi.Strip(screen(m)[0]); strings.Contains(got, "poo poo") || !strings.Contains(got, "v1.2.3") {
		t.Errorf("the brand row is %q, want the version without the doubled name", got)
	}

	server = &fakeServer{t: t, build: protocol.Build{Name: "apoo", Version: "9.9.9"}}
	m, _ = openTestModel(t, server, nil)
	size(t, m, 80, 24)
	if got := ansi.Strip(screen(m)[0]); !strings.Contains(got, "apoo v9.9.9") {
		t.Errorf("the brand row is %q, want the other binary's name with its version", got)
	}
}

// TestTheWelcomeYieldsToAHeaderSlotAndTheFirstTurn covers the welcome's
// two off switches: a host that renders the header slot owns the position,
// and the frame drops the welcome once the conversation has begun.
func TestTheWelcomeYieldsToAHeaderSlotAndTheFirstTurn(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	// With no header slot in the snapshot the welcome draws.
	if got := ansi.Strip(screen(m)[0]); !strings.Contains(got, "◆ poo") {
		t.Errorf("a host frame without a header slot shows no welcome: %q", got)
	}

	// A header slot in the snapshot replaces it; the newer revision is
	// what lets the client apply the changed snapshot again.
	snapshot.Rev = 2
	snapshot.Slots[slotHeader] = protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: " the plugin's header "}}}}}
	m.applySnapshot(snapshot)
	if got := ansi.Strip(screen(m)[0]); !strings.Contains(got, "the plugin's header") {
		t.Errorf("the frame's first row is %q, want the host's header slot", got)
	}
	if strings.Contains(screenText(m), "◆ poo") {
		t.Error("the welcome stayed beside the host's header slot")
	}

	// The snapshot's user turn starts the conversation: the welcome drops
	// and the draft holds its compact height. A notice the client drew on
	// the way is not a turn: it keeps both.
	snapshot.Rev = 3
	snapshot.Slots = map[string]protocol.Slot{}
	m.applySnapshot(snapshot)
	m.transcript.notice("mouse capture off")
	if got := ansi.Strip(screen(m)[0]); !strings.Contains(got, "◆ poo") {
		t.Errorf("a notice dropped the welcome: %q", got)
	}
	if got := m.editor.area.MaxHeight; got <= compactDraftHeight {
		t.Errorf("a notice took the grown room back to %d rows", got)
	}
	m.transcript.user("hello")
	if got := ansi.Strip(screen(m)[0]); strings.Contains(got, "◆ poo") {
		t.Errorf("a conversation under way kept the welcome: %q", got)
	}
	if got := m.editor.area.MaxHeight; got != compactDraftHeight {
		t.Errorf("after the first turn the draft holds %d rows, want the compact %d", got, compactDraftHeight)
	}
}

// TestTheGrownDraftYieldsTheBodyBack covers the grown draft's handoff: an
// overlay takes the body back while it is open, and a terminal that
// shrank reflows the draft at the next render instead of at the next key.
func TestTheGrownDraftYieldsTheBodyBack(t *testing.T) {
	server := &fakeServer{t: t, defaultProfile: "code"}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 30)
	for i := 0; i < 10; i++ {
		typeText(t, m, "line")
		feed(m, tea.KeyPressMsg{Code: 0x0a})
	}
	if got := m.editor.area.Height(); got <= compactDraftHeight {
		t.Fatalf("the draft holds %d rows, want the grown room", got)
	}

	// The palette takes the body: the draft holds its compact height while
	// it is open, and the palette's rows are in the frame. The room applies
	// at the render, the way the running interface draws it.
	press(t, m, "ctrl+p")
	rows := screen(m)
	if got := m.editor.area.MaxHeight; got != compactDraftHeight {
		t.Errorf("with the palette open the draft holds %d rows, want the compact %d", got, compactDraftHeight)
	}
	if len(rows) != 30 {
		t.Errorf("the frame is %d rows, want 30:\n%s", len(rows), screenText(m))
	}
	if !strings.Contains(screenText(m), "commands") {
		t.Errorf("the palette is not in the frame:\n%s", screenText(m))
	}
	press(t, m, "esc")

	// A terminal that shrank reflows the draft at the next render.
	size(t, m, 80, 14)
	if rows := screen(m); len(rows) != 14 {
		t.Errorf("the frame is %d rows, want 14", len(rows))
	}
	if got := m.editor.area.Height(); got > m.editor.area.MaxHeight {
		t.Errorf("the draft draws %d rows over its %d-row cap", got, m.editor.area.MaxHeight)
	}
}

// TestEnterSubmitsWhenIdle covers the hostless mode's first key: an idle
// session takes the draft as a prompt, through the wire method the base intent
// table's prompt.submit names.
func TestEnterSubmitsWhenIdle(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "hello")
	runCmd(t, m, press(t, m, "enter"))

	if got := server.promptsSent(); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("the prompts sent are %q, want [hello]", got)
	}
	if sent := strings.Join(server.methodsSent(), " "); strings.Contains(sent, protocol.MethodRunMessage) {
		t.Errorf("an idle enter steered: %s", sent)
	}
	if !strings.Contains(screenText(m), "hello") {
		t.Error("the transcript does not show the line that was sent")
	}
}

// TestCtrlJBreaksTheDraftsLine covers the editor's line break: ctrl+j puts a
// newline in the draft and opens nothing, and enter sends the lines as one
// prompt.
func TestCtrlJBreaksTheDraftsLine(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "first")
	if cmd := press(t, m, "ctrl+j"); cmd != nil {
		runCmd(t, m, cmd)
	}
	typeText(t, m, "second")
	if m.jobs.open {
		t.Error("ctrl+j opened the jobs panel")
	}
	runCmd(t, m, press(t, m, "enter"))

	if got := server.promptsSent(); len(got) != 1 || got[0] != "first\nsecond" {
		t.Fatalf("the prompts sent are %q, want one of two lines", got)
	}
}

// TestEnterSteersWhenRunning covers the same key against a run: the base
// table's steer is the available action, and the line goes as a steer.
func TestEnterSteersWhenRunning(t *testing.T) {
	state := baseState("s1")
	state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"}
	server := &fakeServer{t: t, state: state}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "hold on")
	runCmd(t, m, press(t, m, "enter"))

	if got := server.steersSent(); len(got) != 1 || got[0] != "hold on" {
		t.Fatalf("the steers sent are %q, want [hold on]", got)
	}
	if got := server.promptsSent(); len(got) != 0 {
		t.Errorf("an active run took a prompt: %q", got)
	}
}

// TestEnterSubmitsThroughTheHost covers the same key with a host: the intent
// goes to the host, which routes it, and the client sends no method of its own.
func TestEnterSubmitsThroughTheHost(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, map[string]protocol.Availability{
		"prompt.submit": {Enabled: true},
		"run.steer":     {Enabled: false, Reason: "no run is under way"},
	})}
	m, sess := openTestModel(t, server, nil)
	if !sess.host {
		t.Fatal("the host's capability was not negotiated")
	}
	size(t, m, 80, 24)

	typeText(t, m, "hello host")
	runCmd(t, m, press(t, m, "enter"))

	sent := server.intentsSent()
	if len(sent) != 1 || sent[0].intent != "prompt.submit" {
		t.Fatalf("the intents sent are %+v, want one prompt.submit", sent)
	}
	var args struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(sent[0].args, &args); err != nil || args.Text != "hello host" {
		t.Errorf("the intent's args are %s (%v), want the draft", sent[0].args, err)
	}
	if prompts := server.promptsSent(); len(prompts) != 0 {
		t.Errorf("the client sent run/prompt itself: %q", prompts)
	}
}

// TestEnterSteersThroughTheHost covers the running half with a host: the
// available action is the steer, and that is the intent the host receives.
func TestEnterSteersThroughTheHost(t *testing.T) {
	state := baseState("s1")
	state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"}
	server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, map[string]protocol.Availability{
		"prompt.submit": {Enabled: false, Reason: "a run is under way"},
		"run.steer":     {Enabled: true},
	})}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "steer this")
	runCmd(t, m, press(t, m, "enter"))

	sent := server.intentsSent()
	if len(sent) != 1 || sent[0].intent != "run.steer" {
		t.Fatalf("the intents sent are %+v, want one run.steer", sent)
	}
}

// TestTheSpinnerTurnsWhileARunWorks covers the run's activity: once a working
// run's state lands, the editor's mark turns on the client's own ticks, with
// no revision between frames, and the tick that finds the run over stops it
// and puts the prompt's mark back. Each mode receives its state its own way.
func TestTheSpinnerTurnsWhileARunWorks(t *testing.T) {
	working := func(state *protocol.LiveState) { state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"} }
	settled := func(state *protocol.LiveState) { state.Run = nil }
	for _, mode := range []struct {
		name string
		// open opens a model on a working run and returns the command the
		// run's state asked for, and a func that lands the run's end.
		open func(t *testing.T) (m *model, start tea.Cmd, end func())
	}{
		{
			name: "hostless",
			open: func(t *testing.T) (*model, tea.Cmd, func()) {
				server := &fakeServer{t: t}
				m, _ := openTestModel(t, server, nil)
				size(t, m, 80, 24)
				server.publish(working)
				return m, feed(m, m.pullCmd()()), func() {
					server.publish(settled)
					feed(m, m.pullCmd()())
				}
			},
		},
		{
			name: "host",
			open: func(t *testing.T) (*model, tea.Cmd, func()) {
				state := baseState("s1")
				working(&state)
				server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, nil)}
				m, sess := openTestModel(t, server, nil)
				return m, feed(m, feed(m, tea.WindowSizeMsg{Width: 80, Height: 24})()), func() {
					settled(&state)
					raw, _ := json.Marshal(client.State{LiveState: state})
					server.pushView(protocol.ViewUpdate{SessionID: sess.info.SessionID, View: 1, Rev: 2, State: raw})
					select {
					case <-sess.conn.ViewReady():
					case <-time.After(5 * time.Second):
						t.Fatal("the update never reached the connection")
					}
					feed(m, viewWakeMsg{})
				}
			},
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			m, start, end := mode.open(t)
			if start == nil {
				t.Fatal("a working run started no spinner")
			}
			mark := func() string {
				for _, line := range screen(m) {
					if text := ansi.Strip(line); strings.Contains(text, "sk for something") {
						return strings.Fields(text)[0]
					}
				}
				t.Fatalf("the frame has no editor:\n%s", screenText(m))
				return ""
			}

			msg := start()
			frames := []string{mark()}
			for range 3 {
				next := feed(m, msg)
				if next == nil {
					t.Fatal("the spinner stopped while the run works")
				}
				frames = append(frames, mark())
				msg = next()
			}
			for i, frame := range frames {
				if frame == strings.TrimSpace(promptMark) {
					t.Errorf("frame %d is the idle mark: %q", i, frames)
				}
				if i > 0 && frame == frames[i-1] {
					t.Errorf("frames %d and %d are the same glyph: %q", i-1, i, frames)
				}
			}

			end()
			if got := mark(); got != strings.TrimSpace(promptMark) {
				t.Errorf("with the run over the mark is %q, want the prompt's", got)
			}
			if next := feed(m, msg); next != nil {
				t.Error("the tick after the run ended asked for another")
			}
		})
	}
}

// TestTheViewResizeFollowsTheTerminal covers the size the host is told: the
// first size opens the view, and a later one resizes it once.
func TestTheViewResizeFollowsTheTerminal(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, nil)}
	m, _ := openTestModel(t, server, nil)

	size(t, m, 80, 24)
	size(t, m, 100, 30)
	size(t, m, 100, 30)

	server.waitFor("the resize", func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return len(server.resizes) > 0
	})
	// The count is taken once the reader has gone quiet: a duplicate the
	// regression would send has this window to land in before it is read.
	time.Sleep(100 * time.Millisecond)
	server.mu.Lock()
	resizes := append([]protocol.ViewResizeParams(nil), server.resizes...)
	server.mu.Unlock()
	if len(resizes) != 1 {
		t.Fatalf("the host was resized %d times, want 1: %+v", len(resizes), resizes)
	}
	if resizes[0].Width != 100 || resizes[0].Height != 30 {
		t.Errorf("the resize is %dx%d, want 100x30", resizes[0].Width, resizes[0].Height)
	}
}

// TestTheJobsPanelListsLiveStateAndCancelsTheSelectedJob covers the panel: its
// rows come from the live state, and x cancels the job the selection points at.
func TestTheJobsPanelListsLiveStateAndCancelsTheSelectedJob(t *testing.T) {
	state := baseState("s1")
	started := time.Now().Add(-90 * time.Second).Format(time.RFC3339)
	state.Jobs = map[string]protocol.LiveJob{
		"j1": {Tool: "bash", Status: "running", StartedAt: started},
		"j2": {Tool: "grep", Status: "ended", StartedAt: time.Now().Format(time.RFC3339)},
	}
	state.Feeds = map[string]protocol.LiveFeed{
		"f1": {Name: "avenor-status", Target: []string{"view"}, Status: "running"},
	}
	server := &fakeServer{t: t, state: state}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	if cmd := press(t, m, "alt+j"); cmd != nil {
		t.Fatalf("opening the panel asked for a command")
	}
	frame := screenText(m)
	for _, want := range []string{"bash", "running", "grep", "ended", "avenor-status"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the panel does not show %q:\n%s", want, frame)
		}
	}
	if !strings.Contains(frame, "1m") {
		t.Errorf("the panel does not show the running job's age:\n%s", frame)
	}

	runCmd(t, m, press(t, m, "x"))
	if got := server.jobsSent(); len(got) != 1 || got[0] != "j1" {
		t.Fatalf("the jobs cancelled are %q, want [j1]", got)
	}

	// The row under the selection now is j2, whose work has ended: the
	// panel offers no cancel for it, and the key sends nothing.
	press(t, m, "j")
	press(t, m, "x")
	if got := server.jobsSent(); len(got) != 1 {
		t.Errorf("the ended job's cancel left the client: %q", got)
	}
}

// TestTheJobsPanelKeepsTheEditorAnchored covers the frame with the panel
// open: the panel takes the body's rows from the top, and the editor and the
// footer stay on the rows they hold without it.
func TestTheJobsPanelKeepsTheEditorAnchored(t *testing.T) {
	state := baseState("s1")
	state.Jobs = map[string]protocol.LiveJob{
		"j1": {Tool: "bash", Status: "running", StartedAt: time.Now().Format(time.RFC3339)},
	}
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	size(t, m, 80, 24)
	typeText(t, m, "a draft")
	editorRow := func() int {
		for i, line := range screen(m) {
			if strings.Contains(ansi.Strip(line), "a draft") {
				return i
			}
		}
		t.Fatalf("the frame has no editor:\n%s", screenText(m))
		return -1
	}
	closed := editorRow()

	press(t, m, "alt+j")
	rows := screen(m)
	if len(rows) != 24 {
		t.Fatalf("the frame is %d rows, want the terminal's 24", len(rows))
	}
	if open := editorRow(); open != closed {
		t.Errorf("the editor moved from row %d to row %d with the panel open:\n%s", closed, open, screenText(m))
	}
	// The welcome takes the header's position in a fresh session's frame,
	// so the panel starts under welcomeRows rows, not at the top.
	if !strings.Contains(rows[welcomeRows], "jobs and feeds") || !strings.Contains(rows[welcomeRows+1], "bash") {
		t.Errorf("the panel does not take the body from the top:\n%s", screenText(m))
	}
	if !strings.Contains(rows[23], "gemma4") {
		t.Errorf("the footer is not on the last row:\n%s", screenText(m))
	}
}

// TestAMaliciousJobNameRendersAsText covers the output boundary: a job whose
// name carries a terminal escape sequence paints as the text it is, so a tool
// cannot set the clipboard or retitle the window by finishing.
func TestAMaliciousJobNameRendersAsText(t *testing.T) {
	state := baseState("s1")
	state.Jobs = map[string]protocol.LiveJob{
		"j1": {Tool: "bash\x1b]52;c;ZWNobyBoaQ==\x07", Status: "running", StartedAt: time.Now().Format(time.RFC3339)},
	}
	server := &fakeServer{t: t, state: state}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	press(t, m, "alt+j")

	frame := m.render()
	if strings.Contains(frame, "ZWNobyBoaQ") || strings.Contains(frame, "\x1b]52") || strings.Contains(frame, "\x07") {
		t.Errorf("the frame carries the payload the job put there: %q", frame)
	}
	if !strings.Contains(frame, "bash") {
		t.Errorf("the job's own text is gone:\n%s", frame)
	}
}

// TestTheLiveStateWakePullsANewSnapshot covers the hostless mode's updates: the
// wake asks for a pull, and the pull's state is what the interface renders
// from.
func TestTheLiveStateWakePullsANewSnapshot(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	if cmd := feed(m, liveWakeMsg{}); cmd == nil {
		t.Fatal("a wake asked for no pull")
	}
	server.publish(func(state *protocol.LiveState) { state.Model.Reasoning = "high" })
	msg := m.pullCmd()()
	m.Update(msg)
	if m.state.Model.Reasoning != "high" {
		t.Errorf("the pulled state says the level is %q, want high", m.state.Model.Reasoning)
	}
}

// TestResumeReplaysThePriorMessageAndContinuesTheSameSession covers a reopened
// session: the history below the load's bound is paged in before the editor
// takes a line, the items a conversation is made of draw in their own shapes,
// and the next line goes to the same session.
func TestResumeReplaysThePriorMessageAndContinuesTheSameSession(t *testing.T) {
	server := &fakeServer{t: t, historyBeforeSeq: 12, history: []protocol.HistoryItem{
		{Seq: 1, Type: "message", Role: "user", Origin: "user", Text: "earlier question"},
		{Seq: 2, Type: "message", Role: "assistant", Thinking: "earlier reasoning", Text: "earlier answer"},
		{Seq: 3, Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "list the files"},
		{Seq: 4, Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "bash", Outcome: "ok", Text: "file one\nfile two"},
		{Seq: 5, Type: "compaction", Text: "the session was summarized"},
		{Seq: 6, Type: "message", Role: "user", Origin: "feed:ticker", Text: "a feed line no prompt is"},
		{Seq: 7, Type: "message", Role: "user", Origin: "job", Text: "a job line no prompt is"},
		{Seq: 8, Type: "message", Role: "user", Origin: "hook:lint", Text: "a hook line no prompt is"},
		{Seq: 9, Type: "message", Role: "user", Origin: "steer", Text: "a line that rode the run"},
		{Seq: 10, Type: "message", Role: "user", Origin: "follow_up", Text: "a line that followed up"},
		{Seq: 12, Type: "message", Role: "user", Text: "a record of the new opening"},
	}}
	m, _ := openTestModel(t, server, func(opts *Options) { opts.ResumeID = "s9" })
	size(t, m, 80, 24)

	frame := screenText(m)
	if !strings.Contains(frame, "earlier question") || !strings.Contains(frame, "earlier answer") {
		t.Fatalf("the replayed transcript is missing the prior conversation:\n%s", frame)
	}
	if !strings.Contains(frame, "· thinking ·") || !strings.Contains(frame, "earlier reasoning") {
		t.Errorf("the replayed transcript is missing the recorded reasoning:\n%s", frame)
	}
	if strings.Index(frame, "earlier reasoning") > strings.Index(frame, "earlier answer") {
		t.Errorf("the replayed reasoning drew after its answer:\n%s", frame)
	}
	if !strings.Contains(frame, "list the files · ⚑ ok") || strings.Contains(frame, "file one") {
		t.Errorf("the replayed transcript did not collapse the tool result:\n%s", frame)
	}
	press(t, m, "ctrl+o")
	if expanded := screenText(m); !strings.Contains(expanded, "file one") {
		t.Errorf("the replayed tool did not expand:\n%s", expanded)
	}
	press(t, m, "ctrl+o")
	if !strings.Contains(frame, "the view was compacted: the session was summarized") {
		t.Errorf("the replayed transcript is missing the compaction line:\n%s", frame)
	}
	if strings.Contains(frame, "a feed line no prompt is") || strings.Contains(frame, "a job line no prompt is") || strings.Contains(frame, "a hook line no prompt is") {
		t.Errorf("the transcript drew a user-role record a job, feed or hook wrote:\n%s", frame)
	}
	// A line that rode a run draws with the steer mark, not the prompt's.
	for _, want := range []string{"» a line that rode the run", "» a line that followed up"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the replayed transcript is missing %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "❯ a line that rode the run") {
		t.Errorf("the replayed steer drew with the prompt mark:\n%s", frame)
	}
	if strings.Contains(frame, "a record of the new opening") {
		t.Errorf("the transcript replayed a record the load's bound excludes:\n%s", frame)
	}
	pages := server.historyPagesSent()
	if len(pages) == 0 {
		t.Fatal("the history was never paged")
	}
	if pages[0].BeforeSeq != 12 {
		t.Errorf("the first page starts before %d, want the load's bound 12", pages[0].BeforeSeq)
	}
	if !pages[0].IncludeThinking {
		t.Error("the history page did not request thinking")
	}

	typeText(t, m, "next question")
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); len(got) != 1 || got[0] != "next question" {
		t.Fatalf("the prompts sent are %q, want [next question]", got)
	}
	sent := strings.Join(server.methodsSent(), " ")
	if strings.Contains(sent, protocol.MethodSessionCreate) {
		t.Errorf("the resumed session was started again: %s", sent)
	}
	if m.sessionID != "s9" {
		t.Errorf("the interface drives session %q, want s9", m.sessionID)
	}
}

// TestResumeFallsBackForOlderServersWithoutThinking covers an older server that
// refuses include_thinking: the page retries without it and the reply still
// replays.
func TestResumeFallsBackForOlderServersWithoutThinking(t *testing.T) {
	server := &fakeServer{
		t:                      t,
		historyBeforeSeq:       12,
		historyRejectsThinking: true,
		history: []protocol.HistoryItem{
			{Seq: 1, Type: "message", Role: "user", Origin: "user", Text: "earlier question"},
			{Seq: 2, Type: "message", Role: "assistant", Text: "earlier answer"},
		},
	}
	m, _ := openTestModel(t, server, func(opts *Options) { opts.ResumeID = "s9" })
	size(t, m, 80, 24)
	frame := screenText(m)
	if !strings.Contains(frame, "earlier answer") {
		t.Fatalf("the replayed transcript is missing the answer:\n%s", frame)
	}
	pages := server.historyPagesSent()
	if len(pages) != 2 || !pages[0].IncludeThinking || pages[1].IncludeThinking {
		t.Fatalf("history requests = %+v, want thinking then fallback", pages)
	}
}

// TestAStreamedReplyReachesTheTranscript covers the transcript's live path: a
// delta the connection demuxes is rendered as the model writes it.
func TestAStreamedReplyReachesTheTranscript(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	server.pushEvent(protocol.Event{
		SessionID: sess.info.SessionID,
		Type:      "message.delta",
		Payload:   map[string]any{"message_id": "m1", "kind": "thinking", "text": "the model is "},
	})
	select {
	case event := <-sess.conn.Events():
		feed(m, eventMsg{event: event})
	case <-time.After(5 * time.Second):
		t.Fatal("the thinking delta never reached the connection")
	}
	feed(m, eventMsg{event: protocol.Event{Type: "message.delta", Payload: map[string]any{
		"message_id": "m1", "kind": "thinking", "text": "reasoning",
	}}})
	if frame := screenText(m); strings.Count(frame, "· thinking ·") != 1 || !strings.Contains(frame, "the model is reasoning") {
		t.Fatalf("expected one live thinking block:\n%s", frame)
	}
	server.pushEvent(protocol.Event{
		SessionID: sess.info.SessionID,
		Type:      "message.delta",
		Payload:   map[string]any{"message_id": "m1", "kind": "text", "text": "streamed reply"},
	})
	select {
	case event := <-sess.conn.Events():
		feed(m, eventMsg{event: event})
	case <-time.After(5 * time.Second):
		t.Fatal("the delta never reached the connection")
	}
	frame := screenText(m)
	if !strings.Contains(frame, "streamed reply") {
		t.Errorf("the transcript does not show the reply:\n%s", frame)
	}
	if i := strings.Index(frame, "the model is reasoning"); i < 0 || i >= strings.Index(frame, "streamed reply") {
		t.Errorf("expected reasoning above the reply:\n%s", frame)
	}
}

// TestAHostUpdatePatchesTheChrome covers the host's pushed updates: a newer
// revision patches the slot and the availability it carries, and a revision the
// client already applied changes nothing.
func TestAHostUpdatePatchesTheChrome(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, map[string]protocol.Availability{
		"prompt.submit": {Enabled: false, Reason: "the session is not taking prompts"},
	})}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	footer := protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: " patched "}}}}}
	server.pushView(protocol.ViewUpdate{
		SessionID:    sess.info.SessionID,
		View:         1,
		Rev:          2,
		Slots:        map[string]protocol.Slot{slotFooterRight: footer},
		Availability: map[string]protocol.Availability{"prompt.submit": {Enabled: true}},
	})
	select {
	case <-sess.conn.ViewReady():
	case <-time.After(5 * time.Second):
		t.Fatal("the update never reached the connection")
	}
	m.takeView()

	if !strings.Contains(screenText(m), "patched") {
		t.Errorf("the patched slot is not drawn:\n%s", screenText(m))
	}
	if enabled, _ := m.enabled("prompt.submit"); !enabled {
		t.Error("the patched availability was not applied")
	}

	// An older revision is one the client has already applied.
	m.applyView(protocol.ViewUpdate{
		SessionID: sess.info.SessionID,
		View:      1,
		Rev:       1,
		Slots:     map[string]protocol.Slot{slotFooterRight: {Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: " stale "}}}}}},
	})
	if strings.Contains(screenText(m), "stale") {
		t.Errorf("an old revision replaced the newer one:\n%s", screenText(m))
	}
}

// TestAHistoryHiccupOpensTheSessionWithANotice covers the paging failure a
// store hiccup gives a resumed session: what arrived stays, the transcript
// says what did not load, and the session still opens — a store hiccup is no
// reason a session is unreachable.
func TestAHistoryHiccupOpensTheSessionWithANotice(t *testing.T) {
	server := &fakeServer{t: t, historyBeforeSeq: 3, historyFails: true}
	m, _ := openTestModel(t, server, func(opts *Options) { opts.ResumeID = "s9" })
	size(t, m, 80, 24)

	frame := screenText(m)
	if !strings.Contains(frame, "the session's history could not be read") {
		t.Errorf("the transcript does not say the history did not load:\n%s", frame)
	}
	typeText(t, m, "still here")
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); len(got) != 1 || got[0] != "still here" {
		t.Fatalf("the prompts sent are %q, want [still here]", got)
	}
}

// TestTheReasoningCycleOnAModelWithNoLevels covers the cycle a model with no
// declared levels takes: a toggle-mode model climbs the named levels poo
// knows and cycles, while a model that takes a budget, or that does not
// control its reasoning, answers the key with what is wrong instead of
// eating it.
func TestTheReasoningCycleOnAModelWithNoLevels(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)

	m.state.Model = protocol.LiveModel{ReasoningMode: protocol.ReasoningModeToggle, Reasoning: "low"}
	runCmd(t, m, m.intent("reasoning.cycle"))
	if got := strings.Join(server.configuresSent(), " "); !strings.Contains(got, "medium") {
		t.Fatalf("a toggle-mode model's cycle configured %q, want a medium level", got)
	}

	m.state.Model = protocol.LiveModel{ReasoningMode: protocol.ReasoningModeBudget}
	m.intent("reasoning.cycle")
	if frame := screenText(m); !strings.Contains(frame, "no levels to climb") {
		t.Errorf("a budget model's cycle drew no notice:\n%s", frame)
	}

	m.state.Model = protocol.LiveModel{ReasoningMode: protocol.ReasoningModeNone}
	m.intent("reasoning.cycle")
	if frame := screenText(m); !strings.Contains(frame, "no levels to climb") {
		t.Errorf("a reasoning-less model's cycle drew no notice:\n%s", frame)
	}
}

// TestAServersDiagnosticDrawsAsARow covers the writer the server's stderr
// lands in: a partial line waits for its newline, a line that lands before
// the interface runs waits for it, and the text the server wrote is
// sanitized the same as its wire text.
func TestAServersDiagnosticDrawsAsARow(t *testing.T) {
	var d diagnostics
	d.Write([]byte("provider failed: \x1b]52;c;x\x07pasted"))
	if d.held == "" || len(d.backlog) != 0 {
		t.Fatalf("a line without its newline was not held: backlog=%q held=%q", d.backlog, d.held)
	}
	d.Write([]byte("\nand again\n"))
	if len(d.backlog) != 2 {
		t.Fatalf("the backlog holds %d lines, want 2", len(d.backlog))
	}
	if strings.Contains(d.backlog[0], "\x1b]") {
		t.Errorf("the diagnostic kept an escape sequence: %q", d.backlog[0])
	}
	d.Flush()
	if d.held != "" {
		t.Errorf("the flush left %q behind", d.held)
	}
}

// TestTheFrameFitsTheTerminal covers the layout: the chrome the host renders
// sits where the interface draws it, and the frame is exactly the terminal's,
// so a narrow terminal never wraps a row into the next one.
func TestTheFrameFitsTheTerminal(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Slots[slotHeader] = protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: " the header "}}}}}
	snapshot.Slots[slotWidgetsAbove] = protocol.Slot{Lines: []protocol.Line{
		{Segments: []protocol.Segment{{Text: "above one"}}},
		{Segments: []protocol.Segment{{Text: "above two"}}},
	}}
	snapshot.Slots[slotFooterRight] = protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{
		{Text: " a footer segment far wider than the terminal "},
	}}}}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 40, 12)

	lines := screen(m)
	if len(lines) != 12 {
		t.Fatalf("the frame is %d rows, want 12:\n%s", len(lines), strings.Join(lines, "\n|"))
	}
	for i, line := range lines {
		if width(line) > 40 {
			t.Errorf("row %d is %d cells wide, want at most 40: %q", i, width(line), line)
		}
	}
	joined := strings.Join(lines, "\n")
	header, above, footer := strings.Index(joined, "the header"), strings.Index(joined, "above one"), strings.Index(joined, "footer segment")
	if header < 0 || above < 0 || footer < 0 {
		t.Fatalf("the frame lost a slot:\n%s", joined)
	}
	if !(header < above && above < footer) {
		t.Errorf("the slots are out of order: header %d, above %d, footer %d", header, above, footer)
	}
	if !strings.Contains(lines[len(lines)-1], "footer segm") {
		t.Errorf("the footer is not on the last row:\n%s", joined)
	}
}

// TestAHostIgnoresTheLiveStateHints covers the state's one answer in host
// mode: the connection's live-state hints pull nothing, because the state
// the frame draws arrives through the view's updates — the pulls would be
// a second, competing answer to what the session is doing. A regressed
// batch would pull the moment it runs, and the fake answers immediately;
// the window is that round-trip's, and no ask lands in it.
func TestAHostIgnoresTheLiveStateHints(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, nil)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	cmd := feed(m, liveWakeMsg{})
	if cmd == nil {
		t.Fatal("the wake asked for no wait")
	}
	go func() { _ = cmd() }()

	deadline := time.Now().Add(250 * time.Millisecond)
	for server.liveAsksSent() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if asks := server.liveAsksSent(); asks != 0 {
		t.Errorf("the host-mode wake pulled the live state %d time(s)", asks)
	}
}

func TestAPasteLandsInTheDraft(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "see: ")
	feed(m, tea.PasteMsg{Content: "single line "})
	feed(m, tea.PasteMsg{Content: "first line\n\tindented\r\nlast line "})
	if frame := screenText(m); !strings.Contains(frame, "see: single line [Pasted 3 lines]") || strings.Contains(frame, "indented") {
		t.Fatalf("the editor did not show the paste inline:\n%s", frame)
	}
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{"see: single line first line\n\tindented\nlast line "}) {
		t.Fatalf("the server got %q, want the pasted text and its whitespace", got)
	}

	press(t, m, "ctrl+p")
	if !m.palette.open {
		t.Fatal("ctrl+p opened no palette")
	}
	feed(m, tea.PasteMsg{Content: "into the palette"})
	if got := m.editor.text(); got != "" {
		t.Errorf("a paste under the palette reached the draft: %q", got)
	}
}

// TestTheTranscriptHoldsWhereThePersonScrolled covers the viewport's follow:
// at the bottom the newest line stays in view as lines land, scrolled up the
// view holds still while they land, and back at the bottom it follows again.
func TestTheTranscriptHoldsWhereThePersonScrolled(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)
	reply := func(id, text string) {
		feed(m, eventMsg{event: protocol.Event{Type: "message.delta", Payload: map[string]any{"message_id": id, "text": text}}})
	}
	for i := range 40 {
		reply(fmt.Sprintf("m%d", i), fmt.Sprintf("reply number %d", i))
	}
	if frame := screenText(m); !strings.Contains(frame, "reply number 39") {
		t.Fatalf("the newest reply is out of view:\n%s", frame)
	}

	for range 3 {
		feed(m, tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	}
	held := m.viewport.YOffset()
	reply("m40", "a reply that lands while reading")
	if got := m.viewport.YOffset(); got != held {
		t.Errorf("a reply moved the scrolled view from %d to %d", held, got)
	}
	if frame := screenText(m); strings.Contains(frame, "lands while reading") {
		t.Errorf("a reply pulled the scrolled view to the bottom:\n%s", frame)
	}

	for range 10 {
		feed(m, tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	}
	reply("m41", "a reply after scrolling back")
	if frame := screenText(m); !strings.Contains(frame, "after scrolling back") {
		t.Errorf("back at the bottom the view does not follow:\n%s", frame)
	}
}

// TestTheInputHasBlankRowsAroundIt covers the frame's spacing: a blank row
// between the transcript's last row and the editor, and one between the
// editor and the footer, with a transcript that fills the body too.
func TestTheInputHasBlankRowsAroundIt(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t, state: baseState("s1")}, nil)
	size(t, m, 80, 24)
	for i := range 40 {
		feed(m, eventMsg{event: protocol.Event{Type: "message.delta", Payload: map[string]any{
			"message_id": fmt.Sprintf("m%d", i), "text": fmt.Sprintf("reply number %d", i),
		}}})
	}

	rows := strings.Split(screenText(m), "\n")
	if len(rows) != 24 {
		t.Fatalf("the frame is %d rows, want the terminal's 24", len(rows))
	}
	editor := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, "ask for something") })
	if editor < 1 {
		t.Fatalf("the frame has no editor below the transcript:\n%s", strings.Join(rows, "\n"))
	}
	footer := len(rows) - 2
	if !strings.Contains(rows[footer], "⌂ work") || !strings.Contains(rows[footer+1], "gemma4") {
		t.Errorf("the last rows are %q, want the footer's two", rows[footer:])
	}
	if strings.TrimSpace(rows[editor-1]) != "" {
		t.Errorf("the row above the editor is %q, want blank", rows[editor-1])
	}
	if !strings.Contains(rows[editor-2], "reply number 39") {
		t.Errorf("the row above the gap is %q, want the newest transcript row", rows[editor-2])
	}
	if editor+2 != footer || strings.TrimSpace(rows[editor+1]) != "" {
		t.Errorf("between the editor (row %d) and the footer (row %d) is %q, want one blank row", editor, footer, rows[editor+1:footer])
	}
}

// TestShiftTabCyclesTheReasoningLevel covers the cycle on its key: shift+tab
// configures the level after the session's, the footer's chip follows the
// state the server publishes, a run under way takes the key without a
// request, and a model with one level stays where it is.
func TestShiftTabCyclesTheReasoningLevel(t *testing.T) {
	levelled := func(levels ...string) protocol.LiveState {
		state := baseState("s1")
		state.Model = protocol.LiveModel{Chat: "gemma4", Reasoning: levels[0], ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: levels}
		return state
	}
	footer := func(m *model) string {
		rows := screen(m)
		return ansi.Strip(rows[len(rows)-1])
	}

	t.Run("levels", func(t *testing.T) {
		server := &fakeServer{t: t, state: levelled("low", "medium", "high")}
		m, _ := openTestModel(t, server, nil)
		size(t, m, 80, 24)

		runCmd(t, m, press(t, m, "shift+tab"))
		if got := server.configuresSent(); !slices.Equal(got, []string{"medium"}) {
			t.Fatalf("shift+tab configured %q, want [medium]", got)
		}
		feed(m, m.pullCmd()())
		if got := footer(m); !strings.Contains(got, " medium ") {
			t.Errorf("the footer is %q, want the medium chip", got)
		}
	})

	t.Run("run under way", func(t *testing.T) {
		state := levelled("low", "medium", "high")
		state.Admission = "busy"
		state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"}
		server := &fakeServer{t: t, state: state}
		m, _ := openTestModel(t, server, nil)
		size(t, m, 80, 24)

		press(t, m, "shift+tab")
		if got := m.editor.text(); got != "" {
			t.Errorf("shift+tab during a run reached the draft: %q", got)
		}
		if got := footer(m); !strings.Contains(got, " low ") {
			t.Errorf("the footer is %q, want the low chip still", got)
		}
	})

	t.Run("one level", func(t *testing.T) {
		server := &fakeServer{t: t, state: levelled("high")}
		m, _ := openTestModel(t, server, nil)
		size(t, m, 80, 24)

		if cmd := press(t, m, "shift+tab"); cmd != nil {
			runCmd(t, m, cmd)
		}
		for _, level := range server.configuresSent() {
			if level != "high" {
				t.Errorf("a one-level model's cycle configured %q", level)
			}
		}
		if got := footer(m); !strings.Contains(got, " high ") {
			t.Errorf("the footer is %q, want the high chip still", got)
		}
	})
}
