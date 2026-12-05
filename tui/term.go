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
// startup and what came of each question, and the one writer of the OSC
// sequences the interface sends. `poo tui --doctor` prints it.
type adapter struct {
	// term is $TERM.
	term string
	// tty says the interface's input and output are a terminal. When they
	// are not, nothing is asked and every query falls back.
	tty bool
	// tmux says $TMUX is set: the title and the clipboard go through tmux to
	// the terminal outside it.
	tmux bool
	// mouse says --mouse turned mouse capture on.
	mouse bool
	// queries are the questions asked, in the order they were asked, each
	// with its answer and what the answer decided.
	queries []query
}

// query is one question the interface asked the terminal, and what came of
// it.
type query struct {
	// name is what the question asks, as the report says it.
	name string
	// seq is the bytes the interface wrote.
	seq string
	// answer is the terminal's answer as the report prints it, empty when
	// none came.
	answer string
	// on says the answer confirmed the feature.
	on bool
	// effect is what the interface does: the feature it turns on when the
	// answer confirmed it, and the fallback when it did not.
	effect string
	// relay is the report the run loop takes from a confirming answer, so the
	// renderer turns on what it confirms. Nil when there is nothing to turn
	// on.
	relay tea.Msg
}

// question is one startup query: what it writes, which answer is its own, and
// what follows either way.
type question struct {
	name string
	seq  string
	// read reports whether an event answers the question, how the report
	// prints the answer, and whether it confirms the feature.
	read func(uv.Event) (answer string, on, ok bool)
	// on and off are what the interface does with the feature and without it.
	on, off string
	// relay is the run loop's report of a confirming answer, nil when the run
	// loop has nothing to turn on.
	relay func(uv.Event) tea.Msg
}

// questions are what the interface asks the terminal at startup, in order.
//
// Bubble Tea pushes the keyboard protocol's disambiguation flag at every
// terminal and lets one that does not speak the protocol ignore it, which
// leaves the legacy key encoding in place: the answer here says which
// happened.
var questions = []question{
	{
		name: "keyboard protocol",
		seq:  ansi.RequestKittyKeyboard,
		read: func(ev uv.Event) (string, bool, bool) {
			report, ok := ev.(uv.KeyboardEnhancementsEvent)
			return fmt.Sprintf("flags %d", report.Flags), true, ok
		},
		on:  "kitty keyboard protocol",
		off: "legacy key encoding",
	},
	{
		name: "synchronized output",
		seq:  ansi.RequestModeSynchronizedOutput,
		read: func(ev uv.Event) (string, bool, bool) {
			report, ok := ev.(uv.ModeReportEvent)
			if !ok || report.Mode != ansi.ModeSynchronizedOutput {
				return "", false, false
			}
			// The renderer turns the mode on only from a report that it is
			// known and off, so that is the answer that confirms it.
			return modeSettings[report.Value], report.Value == ansi.ModeReset, true
		},
		on:    "synchronized output",
		off:   "unsynchronized frames",
		relay: func(ev uv.Event) tea.Msg { return tea.ModeReportMsg(ev.(uv.ModeReportEvent)) },
	},
	{
		name: "truecolor",
		seq:  ansi.RequestTermcap("RGB"),
		read: func(ev uv.Event) (string, bool, bool) {
			report, ok := ev.(uv.CapabilityEvent)
			if !ok || (report.Content != "RGB" && !strings.HasPrefix(report.Content, "RGB=")) {
				return "", false, false
			}
			return report.Content, true, true
		},
		on:  "24-bit color",
		off: "the colors $TERM and $COLORTERM name",
		// The run loop reads the capability by its bare name.
		relay: func(uv.Event) tea.Msg { return tea.CapabilityMsg{Content: "RGB"} },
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

// deviceAttributes is the question asked last. A terminal answers in order,
// so its answer says every question before it that went unanswered is one the
// terminal does not speak, and the wait ends there rather than at the timeout.
const deviceAttributes = "device attributes"

// cancelReader is the terminal's input, read so that the read can be stopped
// once the answers are in: the bytes after them are the run loop's.
type cancelReader interface {
	io.Reader
	Cancel() bool
}

// newAdapter is the adapter for the terminal the environment names, before
// anything is asked.
func newAdapter(getenv func(string) string) *adapter {
	return &adapter{term: getenv("TERM"), tmux: getenv("TMUX") != ""}
}

// probeTerminal asks the terminal behind in and out what the interface may
// turn on, and records what it answered. Input or output that is not a
// terminal is asked nothing, and every question falls back.
func probeTerminal(in io.Reader, out io.Writer, getenv func(string) string, clk clock) *adapter {
	a := newAdapter(getenv)
	if !termpkg.IsTerminal(in) || !termpkg.IsTerminal(out) {
		a.settle(nil, nil)
		return a
	}
	restore, err := termpkg.MakeRaw(in)
	if err != nil {
		a.settle(nil, nil)
		return a
	}
	defer restore()
	reader, err := uv.NewCancelReader(in)
	if err != nil {
		a.settle(nil, nil)
		return a
	}
	defer reader.Close()
	a.ask(reader, out, clk)
	return a
}

// ask writes the questions and reads the answers until the terminal answers
// the device attributes request behind them, or the timeout runs out. An answer
// that lands later is the run loop's, whose reader parses it as the report it
// is.
func (a *adapter) ask(in cancelReader, out io.Writer, clk clock) {
	a.tty = true
	ctx, stop := context.WithCancel(context.Background())
	events := make(chan uv.Event)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = uv.NewTerminalReader(in, a.term).StreamEvents(ctx, events)
	}()

	answers := make([]uv.Event, len(questions))
	var attrs uv.Event
	var seq strings.Builder
	for _, q := range questions {
		seq.WriteString(q.seq)
	}
	seq.WriteString(ansi.RequestPrimaryDeviceAttributes)
	if _, err := io.WriteString(out, seq.String()); err == nil {
		deadline := clk.After(queryTimeout)
	wait:
		for attrs == nil {
			select {
			case ev := <-events:
				if _, ok := ev.(uv.PrimaryDeviceAttributesEvent); ok {
					attrs = ev
					continue
				}
				for i, q := range questions {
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
			a.settle(answers, attrs)
			return
		}
	}
}

// settle records each question with its answer and what the answer decides.
// A nil answer is a question the terminal left unanswered, or one never asked.
func (a *adapter) settle(answers []uv.Event, attrs uv.Event) {
	a.queries = a.queries[:0]
	for i, q := range questions {
		rec := query{name: q.name, seq: q.seq, effect: "fallback: " + q.off}
		if i < len(answers) && answers[i] != nil {
			rec.answer, rec.on, _ = q.read(answers[i])
			if rec.on {
				rec.effect = "on: " + q.on
				if q.relay != nil {
					rec.relay = q.relay(answers[i])
				}
			}
		}
		a.queries = append(a.queries, rec)
	}
	rec := query{
		name:   deviceAttributes,
		seq:    ansi.RequestPrimaryDeviceAttributes,
		effect: "silent: every unanswered query fell back at the timeout",
	}
	if da1, ok := attrs.(uv.PrimaryDeviceAttributesEvent); ok {
		parts := make([]string, len(da1))
		for i, attr := range da1 {
			parts[i] = fmt.Sprint(attr)
		}
		rec.answer, rec.on, rec.effect = strings.Join(parts, ";"), true, "the terminal answers queries"
	}
	a.queries = append(a.queries, rec)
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
