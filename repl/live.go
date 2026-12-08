package repl

import (
	"context"
	"os/exec"
	"strings"
	"sync"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/footer"
	"github.com/sdougbrown/poo/internal/gitstatus"
	"github.com/sdougbrown/poo/wire/protocol"
)

// live is what the shared footer renders: the client state the
// connection pulls, kept under the lock the mutations and the render
// share.
//
// The state is the same client.State the fullscreen client and the
// view host draw from — the wire's live-state snapshot plus the
// repository facts — so every door renders one session the same way.
// The repl's old status fields are gone: the state's model row,
// reasoning and context answer where they stood.
type live struct {
	mu sync.Mutex
	// state is the last assembled state.
	state client.State
}

// newLive pulls the session's first snapshot and assembles the state.
//
// The git facts ride the assembly here, unlike the fullscreen client's
// hostless mode: the footer's place line names the branch, and the
// repl is the surface the branch has always shown. The context limit
// rides the snapshot's model row, so no catalog read feeds the line.
func newLive(ctx context.Context, conn *client.Conn, session string, dir string) (*live, error) {
	l := &live{}
	state, err := conn.LiveState(ctx, session)
	if err != nil && !errorsIsNoNewState(err) {
		return nil, err
	}
	l.state = client.State{LiveState: state}
	l.state.Session.WorkingDir = dir
	l.applyGit(ctx, dir)
	return l, nil
}

// errorsIsNoNewState says an error is the pull's nothing-newer answer,
// which leaves the state the connection already holds.
func errorsIsNoNewState(err error) bool {
	return err != nil && strings.Contains(err.Error(), client.ErrNoNewState.Error())
}

// execGit runs git the plain way: the repl reads the terminal's own
// environment, not a session tool's scrubbed one.
func execGit(ctx context.Context, dir string, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	return cmd.Output()
}

// applyGit reads the repository at dir into the state through the shared
// git reader. A directory that is not a repository leaves the state's
// git nil, which the footer renders as no branch.
func (l *live) applyGit(ctx context.Context, dir string) {
	if dir == "" {
		return
	}
	if git := gitstatus.Read(ctx, execGit, dir); git != nil {
		l.state.ApplyGit(*git)
	}
}

// apply folds a pulled snapshot into the state, keeping the facts the
// snapshot does not carry: the working directory and the repository.
func (l *live) apply(state protocol.LiveState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dir, git := l.state.Session.WorkingDir, l.state.Git
	l.state = client.State{LiveState: state}
	l.state.Session.WorkingDir = dir
	l.state.Git = git
}

// pull reads one snapshot on a wake and folds it in. A pull that answers
// nothing newer — or one that failed — leaves the state alone: such an
// answer's zero snapshot must not fold over the held state, or the row
// loses the model, the level and the fill until the next real change.
func (l *live) pull(ctx context.Context, conn *client.Conn, session string) {
	state, err := conn.LiveState(ctx, session)
	if err != nil {
		return
	}
	l.apply(state)
}

// line renders the repl's statusline from the state: the place the
// session works — the shared footer's own place line — then the model
// with its reasoning, then the context's fill. The row is the one row
// the pinned footer owns, and a footerless host rides the same line in
// its prompt. The spend's usage has no segment here: the settle notice
// reads the run's accounting, and the row stays inside a narrow pane.
func (l *live) line() string {
	l.mu.Lock()
	state := l.state
	l.mu.Unlock()
	var texts []string
	texts = append(texts, placeTexts(state)...)
	model := state.Model.Chat
	if model == "" {
		model = "no model"
	}
	if level := state.Model.Reasoning; level != "" {
		model += " · 🧠 " + level
	}
	texts = append(texts, model)
	if ctx, ok := footer.ContextText(state); ok {
		texts = append(texts, ctx)
	}
	if len(texts) == 0 {
		return ""
	}
	return ansiDim + strings.Join(texts, " │ ") + ansiReset
}

// placeTexts renders the shared footer's place line as plain text: the
// folder, then the branch.
func placeTexts(state client.State) []string {
	var texts []string
	for _, seg := range footer.FooterPlace(state) {
		texts = append(texts, seg.Text)
	}
	return texts
}

// applyModel folds a configure answer's model row into the held
// state. The wire's answer is authoritative, and the repl's lines read
// it back synchronously — a pull that confirms it lands behind the
// hint the configure wakes.
func (l *live) applyModel(chat, reasoning string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if chat != "" {
		l.state.Model.Chat = chat
	}
	l.state.Model.Reasoning = reasoning
}

// applyLimit folds a configure answer's prompt limit into the held
// state, so the fill reads the new model's window from the moment the
// answer lands instead of the confirming pull's. A limit of zero — a
// model the catalog does not describe — leaves the last one standing.
func (l *live) applyLimit(limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit > 0 {
		l.state.Context.Limit = limit
	}
}

// chatModel returns the name the session's chat model answers to.
func (l *live) chatModel() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state.Model.Chat
}

// reasoning returns the level the session runs at.
func (l *live) reasoning() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state.Model.Reasoning
}
