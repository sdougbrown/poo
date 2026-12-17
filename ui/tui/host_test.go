package tui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/ui/viewhost"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// hostFactory is a wire factory whose sessions talk to a scripted model that
// calls a side-effecting tool the policy asks about, then answers. Its catalog
// disagrees about reasoning, so the session form has levels to derive.
type hostFactory struct {
	mu         sync.Mutex
	configures []protocol.ConfigureParams
}

func (f *hostFactory) Profiles() []protocol.ProfileInfo {
	return []protocol.ProfileInfo{{Name: "code", Unmatched: string(perm.ActionAsk)}}
}
func (f *hostFactory) DefaultProfile() string { return "code" }
func (f *hostFactory) Capabilities() protocol.Capabilities {
	return protocol.Capabilities{LiveState: true, Persistence: []string{"ephemeral"}}
}
func (f *hostFactory) Roles() protocol.ModelRoles { return protocol.ModelRoles{Chat: "flash"} }

func (f *hostFactory) Create(ctx context.Context, params protocol.CreateParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	policy, err := perm.New(perm.Options{Unmatched: perm.ActionAsk, WorkingDir: params.WorkingDir,
		Askers: []perm.Asker{perm.NewWireAsker(env.Client, 0)}})
	if err != nil {
		return nil, nil, err
	}
	sess, err := core.New(core.Options{
		Transport: pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "touch", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		),
		Tools:     map[string]core.Tool{"touch": touchTool{}},
		ToolOrder: []string{"touch"},
		Sink:      pootest.NewSink(),
		SessionID: "s1",
		Model: core.ModelInfo{Name: "flash", ModelID: "flash", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 8192,
			Tools:           core.ToolCalling{Mode: core.ToolsNative},
			Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
			ReasoningLevels: []string{"low", "medium", "high"}},
		WorkingDir: params.WorkingDir,
		ToolsMode:  "native",
	}, core.WithObserver(env.Observer), core.WithPolicy(policy))
	if err != nil {
		return nil, nil, err
	}
	if err := sess.SetReasoning("medium"); err != nil {
		return nil, nil, err
	}
	return sess, &wire.Info{Mode: "ephemeral", Models: f.Roles()}, nil
}

func (f *hostFactory) Load(context.Context, protocol.LoadParams, wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	return nil, nil, errors.New("the test factory loads nothing")
}

func (f *hostFactory) Configure(ctx context.Context, sess *core.Session, params protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.configures = append(f.configures, params)
	return protocol.ConfigureResult{Models: *params.Models, Reasoning: params.Reasoning}, nil
}

func (f *hostFactory) configured() []protocol.ConfigureParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.ConfigureParams(nil), f.configures...)
}

func (f *hostFactory) Models(context.Context, bool) ([]protocol.ModelInfo, error) {
	return []protocol.ModelInfo{
		{Name: "flash", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: []string{"low", "medium", "high"}},
		{Name: "pro", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: []string{"low", "high"}},
		{Name: "plain", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeNone},
	}, nil
}

func (f *hostFactory) Settings(context.Context) (map[string]any, error) {
	return map[string]any{"version": 1}, nil
}

// touchTool is a side-effecting tool, so the policy asks before it runs.
type touchTool struct{}

func (touchTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "touch", Description: "touches a file",
		Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), Class: core.ClassSideEffecting}
}
func (touchTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return touchCall{}, nil
}
func (touchTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "touched"}, nil
}

type touchCall struct{}

func (touchCall) Summary() string { return "touch the build stamp" }

// loop runs the model the way the program does, one message at a time on the
// test's goroutine, with each command's message coming back through msgs.
type loop struct {
	t    *testing.T
	m    *model
	ctx  context.Context
	msgs chan tea.Msg
}

// do runs a command off the test's goroutine, a batch's commands each.
func (l *loop) do(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, cmd := range batch {
				l.do(cmd)
			}
			return
		}
		if msg == nil {
			return
		}
		select {
		case l.msgs <- msg:
		case <-l.ctx.Done():
		}
	}()
}

// press sends one key and runs what it asks for.
func (l *loop) press(name string) tea.Cmd {
	l.t.Helper()
	cmd := press(l.t, l.m, name)
	l.do(cmd)
	return cmd
}

// until handles messages until the frame shows a text.
func (l *loop) until(text string) {
	l.t.Helper()
	l.wait("the frame to show "+text, func() bool { return strings.Contains(screenText(l.m), text) })
}

// wait handles messages until cond holds.
func (l *loop) wait(what string, cond func() bool) {
	l.t.Helper()
	deadline := time.After(10 * time.Second)
	for !cond() {
		select {
		case msg := <-l.msgs:
			_, cmd := l.m.Update(msg)
			l.do(cmd)
		case <-deadline:
			l.t.Fatalf("timed out waiting for %s:\n%s", what, screenText(l.m))
		}
	}
}

// TestTheOverlaysAgainstTheViewHost covers the three overlays against the
// view host a server links, over the wire: a prompt's tool call raises an ask
// the overlay answers; the palette opens the session form through
// view/intent; the form derives each drafted model's reasoning levels locally,
// hides the level for a model without reasoning control, and submits a fair
// draft that reaches session/configure.
func TestTheOverlaysAgainstTheViewHost(t *testing.T) {
	factory := &hostFactory{}
	l := openHostLoop(t, factory, t.TempDir(), 100, 30)

	typeText(t, l.m, "touch it")
	l.press("enter")
	l.until("permission —")
	if frame := screenText(l.m); !strings.Contains(frame, "touch the build stamp") {
		t.Fatalf("the ask overlay does not show the call:\n%s", frame)
	}
	l.press("y")
	l.until("the run settled")
	l.press("ctrl+o")
	if frame := screenText(l.m); !strings.Contains(frame, "touched") {
		t.Errorf("the allowed call did not run:\n%s", frame)
	}

	l.press("ctrl+p")
	typeText(t, l.m, "model")
	l.press("enter")
	l.until("Chat model: flash")
	if frame := screenText(l.m); !strings.Contains(frame, "Reasoning: medium   (low · medium · high)") {
		t.Fatalf("the form does not offer flash's levels:\n%s", frame)
	}

	// Each draft model's levels come from the derived table the form
	// carried: the arrows ask the host nothing.
	if cmd := l.press("right"); cmd != nil {
		t.Fatal("drafting a model sent a request")
	}
	if frame := screenText(l.m); !strings.Contains(frame, "Chat model: plain") || strings.Contains(frame, "Reasoning:") {
		t.Fatalf("a model without reasoning control still shows a level:\n%s", frame)
	}
	l.press("right")
	frame := screenText(l.m)
	if !strings.Contains(frame, "Reasoning: medium   (low · high)") || !strings.Contains(frame, "does not declare this level") {
		t.Fatalf("pro's levels did not replace flash's:\n%s", frame)
	}
	l.press("down")
	l.press("right")
	l.press("enter")
	// The form closes on the host's answer, which follows the configure.
	l.wait("the form to close", func() bool { return !strings.Contains(screenText(l.m), "session form") })
	configured := factory.configured()
	if len(configured) != 1 || configured[0].Models == nil || configured[0].Models.Chat != "pro" || configured[0].Reasoning != "low" {
		t.Fatalf("the session was configured with %+v, want pro at low", configured)
	}
}

// TestTheFooterShowsTheModelLineAgainstTheViewHost covers the footer a
// linked view host renders: the left slot's place — the directory — on the
// row above, and its model with its level sharing the bottom row with the
// right slot's spend and context, each whole, at the terminal's width. A
// terminal too narrow for the directory cuts it with a mark, and one too short
// for the body and both rows gives up the place row.
func TestTheFooterShowsTheModelLineAgainstTheViewHost(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a-rather-long-working-directory")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := openHostLoop(t, &hostFactory{}, dir, 100, 30)
	for _, c := range []struct {
		width int
		place string
	}{{100, "⌂ " + filepath.Base(dir)}, {60, "⌂ " + filepath.Base(dir)}, {20, "⌂ a-rather-long-wor…"}} {
		size(t, l.m, c.width, 30)
		if place := strings.TrimRight(ansi.Strip(screen(l.m)[28]), " "); place != c.place {
			t.Errorf("at width %d the place row is %q, want %q", c.width, place, c.place)
		}
		if c.width < 60 {
			continue
		}
		footer := screen(l.m)[29]
		text := ansi.Strip(footer)
		for _, want := range []string{"flash · medium", "↑0 ↓0", "ctx 8.2k"} {
			if !strings.Contains(text, want) {
				t.Errorf("at width %d the footer does not show %q whole: %q", c.width, want, text)
			}
		}
		if strings.Contains(text, powerlineTransition) {
			t.Errorf("at width %d the footer drew a powerline transition: %q", c.width, text)
		}
		if got := ansi.StringWidth(footer); got != c.width {
			t.Errorf("at width %d the footer is %d wide: %q", c.width, got, text)
		}
	}
	size(t, l.m, 100, 5)
	if rows := screen(l.m); strings.Contains(screenText(l.m), filepath.Base(dir)) || !strings.HasPrefix(ansi.Strip(rows[4]), "flash · medium") {
		t.Errorf("a short terminal kept the place row or lost the model:\n%s", screenText(l.m))
	}
}

// openHostLoop opens a session over the wire against a server that links the
// view host, and returns the loop once the host's footer has drawn.
func openHostLoop(t *testing.T, factory *hostFactory, workingDir string, width, height int) *loop {
	t.Helper()
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- wire.Serve(wire.Options{In: serverIn, Out: serverOut, Factory: factory,
			Build: protocol.Build{Name: "poo-test", Version: "0"}, View: viewhost.New(viewhost.Options{})})
		_ = serverOut.Close()
	}()
	t.Cleanup(func() {
		_ = clientOut.Close()
		<-served
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sess, err := open(ctx, Options{WorkingDir: workingDir,
		StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return clientOut, clientIn, func() error { return nil }, nil
		}}, newDiagnostics())
	if err != nil {
		t.Fatalf("opening the session: %v", err)
	}
	t.Cleanup(sess.close)
	if !sess.host {
		t.Fatal("the server did not negotiate the view surface")
	}
	l := &loop{t: t, m: newModel(ctx, sess, &adapter{}), ctx: ctx, msgs: make(chan tea.Msg, 64)}
	l.do(l.m.Init())
	_, cmd := l.m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	l.do(cmd)
	// The host's footer is the view open: before it the client holds no
	// availability to judge enter by.
	l.until("ctx")
	return l
}
