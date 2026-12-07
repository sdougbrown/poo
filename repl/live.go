package repl

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/footer"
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
	l.applyGit(dir)
	return l, nil
}

// errorsIsNoNewState says an error is the pull's nothing-newer answer,
// which leaves the state the connection already holds.
func errorsIsNoNewState(err error) bool {
	return err != nil && strings.Contains(err.Error(), client.ErrNoNewState.Error())
}

// gitBranch returns the branch of the repository at dir.
//
// A directory that is not a repository, or a git the repl cannot run,
// has no branch: the footer leaves the segment out.
func gitBranch(dir string) (string, bool) {
	out, err := exec.Command("git", "-C", dir, "symbolic-ref", "--short", "HEAD").Output()
	if err == nil {
		if branch := strings.TrimSpace(string(out)); branch != "" {
			return branch, true
		}
	}
	// A detached head has no symbolic ref; the commit names it.
	out, err = exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err == nil {
		if branch := strings.TrimSpace(string(out)); branch != "" {
			return branch, true
		}
	}
	return "", false
}

// applyGit reads the repository at dir into the state. A directory
// that is not a repository leaves the state's git nil, which the
// footer renders as no branch.
func (l *live) applyGit(dir string) {
	if dir == "" {
		return
	}
	if branch, ok := gitBranch(dir); ok {
		l.state.ApplyGit(client.Git{Branch: branch})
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

// pull reads one snapshot on a wake and folds it in. A pull that
// answers nothing newer has already left the state alone.
func (l *live) pull(ctx context.Context, conn *client.Conn, session string) {
	state, err := conn.LiveState(ctx, session)
	if err != nil && !errorsIsNoNewState(err) {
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
	if ctx := contextText(state); ctx != "" {
		texts = append(texts, ctx)
	}
	if len(texts) == 0 {
		return ""
	}
	return ansiDim + strings.Join(texts, " │ ") + ansiReset
}

// placeTexts renders the place line's segments as plain text: the
// folder, then the branch.
func placeTexts(state client.State) []string {
	var texts []string
	for _, line := range footer.FooterLeft(state) {
		for _, seg := range line.Segments {
			texts = append(texts, seg.Text)
		}
	}
	// The footer's left line ends with the model, which the row names
	// itself: the place is every line but that one.
	if n := len(texts); n > 0 {
		texts = texts[:n-1]
	}
	return texts
}

// contextText renders the state's context as the fill segment does:
// the tokens against the limit, with the guess's mark when the count
// is an estimate.
func contextText(state client.State) string {
	limit := state.Context.Limit
	if limit <= 0 {
		return ""
	}
	mark := ""
	if state.Context.Estimated {
		mark = "~"
	}
	if state.Context.InputTokens == nil {
		return "ctx " + client.Tokens(limit)
	}
	return fmt.Sprintf("ctx %s%s/%s %s%.0f%%", mark, client.Tokens(*state.Context.InputTokens), client.Tokens(limit), mark, state.ContextPercent())
}

// spendTexts renders the spend line's segments as plain text.
func spendTexts(state client.State) []string {
	var texts []string
	for _, line := range footer.FooterRight(state) {
		for _, seg := range line.Segments {
			texts = append(texts, seg.Text)
		}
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

// promptLimit returns the largest prompt the model takes: the smaller
// of its window and its endpoint's input cap. Zero says the state does
// not know it.
func (l *live) promptLimit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return poo.PromptLimitOf(l.state.Model.ContextLimit, l.state.Model.InputLimit)
}
