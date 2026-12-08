package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	termpkg "github.com/sdougbrown/poo/internal/term"
)

// queryTimeout is the longest the interface waits for the terminal to answer
// its startup queries. A terminal that answers does so in milliseconds; one
// that never does — a tmux that swallows the query, a lagging ssh — costs this
// much once, and every feature it would have confirmed stays off.
const queryTimeout = 150 * time.Millisecond

// clock is the time the startup queries wait on. The interface's is the wall
// clock; the tests drive their own.
type clock interface {
	After(time.Duration) <-chan time.Time
}

// wallClock is the clock the interface runs on.
type wallClock struct{}

func (wallClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// adapter is the interface's terminal adapter: what it asked the terminal at
// startup and what came of each query, and the one writer of the OSC
// sequences the interface sends. `poo tui --doctor` prints it.
type adapter struct {
	// term is $TERM.
	term string
	// tmux says $TMUX is set: the title and the clipboard go through tmux to
	// the terminal outside it.
	tmux bool
	// ssh says $SSH_CONNECTION is set: a file dragged in from the machine
	// the person sits at is not on this one.
	ssh         bool
	interactive bool
	// mouse says the interface starts capturing the mouse: --mouse, on
	// unless the line turns it off. The person toggles it from there.
	mouse bool
	// unasked says why nothing was asked, and is empty when the queries went
	// out. Unasked, every query falls back.
	unasked string
	// queries are the queries in the order asked, each with what came of it.
	queries []query
}

// query is one question the interface asks the terminal at startup, and what
// came of it.
type query struct {
	// name is what the query asks, as the report says it.
	name string
	// seq is the bytes the interface writes.
	seq string
	// read reports whether an event answers the query, how the report prints
	// the answer, and whether the answer confirms the feature.
	read func(uv.Event) (answer string, confirmed, ok bool)
	// feature and fallback are what the interface does with a confirming
	// answer and without one.
	feature, fallback string
	// report is what the run loop takes from a confirming answer, so the
	// renderer turns on what it confirms. Nil when there is nothing to turn
	// on.
	report func(uv.Event) tea.Msg

	// answer is the terminal's answer as the report prints it, empty when
	// none came.
	answer string
	// confirmed says the answer confirmed the feature.
	confirmed bool
	// effect is what the interface does as a result: the feature, or the
	// fallback.
	effect string
	// relay is the report of a confirming answer, for the run loop.
	relay tea.Msg
}

// startupQueries are what the interface asks the terminal at startup, in
// order.
//
// Bubble Tea pushes the keyboard protocol's disambiguation flag at every
// terminal and lets one that does not speak the protocol ignore it, which
// leaves the legacy key encoding in place: the answer here says which
// happened.
var startupQueries = []query{
	{
		name: "keyboard protocol",
		seq:  ansi.RequestKittyKeyboard,
		read: func(ev uv.Event) (string, bool, bool) {
			flags, ok := ev.(uv.KeyboardEnhancementsEvent)
			// Flags 0 is protocol recognized with none granted — the
			// keys still arrive in the legacy encoding, so the answer
			// does not confirm the feature.
			return fmt.Sprintf("flags %d", flags.Flags), flags.Flags != 0, ok
		},
		feature:  "kitty keyboard protocol",
		fallback: "legacy key encoding",
	},
	{
		name: "synchronized output",
		seq:  ansi.RequestModeSynchronizedOutput,
		read: func(ev uv.Event) (string, bool, bool) {
			mode, ok := ev.(uv.ModeReportEvent)
			if !ok || mode.Mode != ansi.ModeSynchronizedOutput {
				return "", false, false
			}
			// The renderer turns the mode on only from a report that it is
			// known and off, so that is the answer that confirms it.
			return modeSettings[mode.Value], mode.Value == ansi.ModeReset, true
		},
		feature:  "synchronized output",
		fallback: "unsynchronized frames",
		report:   func(ev uv.Event) tea.Msg { return tea.ModeReportMsg(ev.(uv.ModeReportEvent)) },
	},
	{
		name: "truecolor",
		seq:  ansi.RequestTermcap("RGB"),
		read: func(ev uv.Event) (string, bool, bool) {
			capability, ok := ev.(uv.CapabilityEvent)
			if !ok || (capability.Content != "RGB" && !strings.HasPrefix(capability.Content, "RGB=")) {
				return "", false, false
			}
			return capability.Content, true, true
		},
		feature:  "24-bit color",
		fallback: "the colors $TERM and $COLORTERM name",
		// The run loop reads the capability by its bare name.
		report: func(uv.Event) tea.Msg { return tea.CapabilityMsg{Content: "RGB"} },
	},
}

// modeSettings are DECRPM's answers, as the report prints them.
var modeSettings = map[ansi.ModeSetting]string{
	ansi.ModeNotRecognized:    "not recognized",
	ansi.ModeSet:              "set",
	ansi.ModeReset:            "reset",
	ansi.ModePermanentlySet:   "permanently set",
	ansi.ModePermanentlyReset: "permanently reset",
}

// deviceAttributes is the query asked last. A terminal answers in order, so
// its answer says every query before it that went unanswered is one the
// terminal does not speak, and the wait ends there rather than at the timeout.
const deviceAttributes = "device attributes"

// cancelReader is the terminal's input, read so that the read can be stopped
// once the answers are in: the bytes after them are the run loop's.
type cancelReader interface {
	io.Reader
	Cancel() bool
}

// newAdapter is the adapter for the terminal the environment names, before
// anything is asked. Mouse says the interface starts capturing the mouse:
// the flag is part of what the adapter is, so no entry point can forget to
// stamp it.
func newAdapter(getenv func(string) string, mouse bool) *adapter {
	return &adapter{term: getenv("TERM"), tmux: getenv("TMUX") != "", ssh: getenv("SSH_CONNECTION") != "", mouse: mouse}
}

// probeTerminal asks the terminal behind in and out what the interface may
// turn on, and records what it answered. Input or output that is not a
// terminal is asked nothing, and every query falls back.
func probeTerminal(in io.Reader, out io.Writer, getenv func(string) string, clk clock, mouse bool) *adapter {
	a := newAdapter(getenv, mouse)
	if !termpkg.IsTerminal(in) || !termpkg.IsTerminal(out) {
		a.settle("input or output is not a terminal", nil, nil)
		return a
	}
	a.interactive = true
	restore, err := termpkg.MakeRaw(in)
	if err != nil {
		a.settle(fmt.Sprintf("the terminal refused raw mode: %v", err), nil, nil)
		return a
	}
	defer restore()
	reader, err := uv.NewCancelReader(in)
	if err != nil {
		a.settle(fmt.Sprintf("the terminal's input cannot be read: %v", err), nil, nil)
		return a
	}
	defer reader.Close()
	a.ask(reader, out, clk)
	return a
}

// ask writes the queries and reads the answers until the terminal answers the
// device attributes request behind them, or the timeout runs out. An answer
// that lands later is the run loop's, whose reader parses it as the report it
// is.
func (a *adapter) ask(in cancelReader, out io.Writer, clk clock) {
	ctx, stop := context.WithCancel(context.Background())
	events := make(chan uv.Event)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = uv.NewTerminalReader(in, a.term).StreamEvents(ctx, events)
	}()

	answers := make([]uv.Event, len(startupQueries))
	var attrs uv.Event
	var seq strings.Builder
	for _, q := range startupQueries {
		seq.WriteString(q.seq)
	}
	seq.WriteString(ansi.RequestPrimaryDeviceAttributes)
	var unasked string
	if _, err := io.WriteString(out, seq.String()); err != nil {
		unasked = fmt.Sprintf("the queries could not be written: %v", err)
	} else {
		deadline := clk.After(queryTimeout)
	wait:
		for attrs == nil {
			select {
			case ev := <-events:
				if _, ok := ev.(uv.PrimaryDeviceAttributesEvent); ok {
					attrs = ev
					continue
				}
				for i, q := range startupQueries {
					if _, _, ok := q.read(ev); ok {
						answers[i] = ev
					}
				}
			case <-deadline:
				break wait
			}
		}
	}

	// The reader stops without taking another byte: what the terminal sends
	// next is the run loop's.
	stop()
	in.Cancel()
	for {
		select {
		case <-events:
		case <-done:
			a.settle(unasked, answers, attrs)
			return
		}
	}
}

// settle records each query with its answer and what the answer decides. A
// nil answer is a query the terminal left unanswered, or one never asked.
func (a *adapter) settle(unasked string, answers []uv.Event, attrs uv.Event) {
	a.unasked = unasked
	a.queries = a.queries[:0]
	for i, q := range startupQueries {
		q.effect = "fallback: " + q.fallback
		if i < len(answers) && answers[i] != nil {
			q.answer, q.confirmed, _ = q.read(answers[i])
			if q.confirmed {
				q.effect = "on: " + q.feature
				if q.report != nil {
					q.relay = q.report(answers[i])
				}
			}
		}
		a.queries = append(a.queries, q)
	}
	da1 := query{
		name:   deviceAttributes,
		seq:    ansi.RequestPrimaryDeviceAttributes,
		effect: "silent: every unanswered query fell back at the timeout",
	}
	if unasked != "" {
		da1.effect = "not asked: every query falls back"
	}
	if reported, ok := attrs.(uv.PrimaryDeviceAttributesEvent); ok {
		parts := make([]string, len(reported))
		for i, attr := range reported {
			parts[i] = fmt.Sprint(attr)
		}
		da1.answer, da1.confirmed, da1.effect = strings.Join(parts, ";"), true, "the terminal answers queries"
	}
	a.queries = append(a.queries, da1)
}

// startup is what the interface writes once it runs: the title, and the
// reports of what the terminal confirmed, which the run loop takes as it
// would from the terminal itself.
func (a *adapter) startup(title string) tea.Cmd {
	cmds := []tea.Cmd{tea.Raw(a.title(title))}
	for _, q := range a.queries {
		if q.relay != nil {
			relay := q.relay
			cmds = append(cmds, func() tea.Msg { return relay })
		}
	}
	return tea.Batch(cmds...)
}

// title is the sequence that sets the terminal's title.
func (a *adapter) title(text string) string {
	return a.passthrough(ansi.SetWindowTitle(text))
}

// clipboard is the sequence that puts text on the system clipboard.
func (a *adapter) clipboard(text string) string {
	return a.passthrough(ansi.SetSystemClipboard(text))
}

// passthrough wraps a sequence for tmux, when the interface runs inside it, so
// tmux hands it to the terminal outside: `ESC P tmux;`, the sequence with each
// ESC doubled, then `ESC \`. A tmux without allow-passthrough drops it.
func (a *adapter) passthrough(seq string) string {
	if !a.tmux {
		return seq
	}
	return ansi.TmuxPassthrough(seq)
}
