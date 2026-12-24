package repl

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/footer"
	"github.com/sdougbrown/poo/internal/gitstatus"
	"github.com/sdougbrown/poo/internal/sessionhint"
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
	// noLiveState says the server does not serve live state: the pulls
	// stop, and the model row rides the session answer.
	noLiveState bool
	// decider is the model the session's decider role answers to. The
	// snapshot's model row names the chat model alone, so the repl keeps
	// this beside the state the way it keeps the repository facts: the
	// session answer opened it, a configure answer moves it, and a pull
	// cannot fold it over.
	decider string
	// onChange repaints the footer after a repository read that the pull
	// started. It is set once the machine is built, which is after
	// newLive returns.
	onChange func()
	// gitReading says a repository read is in flight, and gitAgain says
	// the focus moved while it ran, so another read is due.
	gitReading bool
	gitAgain   bool
}

// gitTimeout bounds one repository read, the way the view host bounds
// its own: a git that hangs cannot hold the repl's start open.
const gitTimeout = 2 * time.Second

// newLive pulls the session's first snapshot and assembles the state.
//
// The git facts ride the assembly here, unlike the fullscreen client's
// hostless mode: the footer's place line names the branch, and the
// repl is the surface the branch has always shown. The context limit
// rides the snapshot's model row, so no catalog read feeds the line.
func newLive(ctx context.Context, conn *client.Conn, session string, dir string, serveLiveState, attached bool, chatModel string) (*live, error) {
	l := &live{noLiveState: !serveLiveState}
	if serveLiveState {
		state, err := conn.LiveState(ctx, session)
		if err != nil {
			// A server that announced live state but did not open the
			// session for it, or refused the method, leaves the row to
			// the session answer's model: the start does not fail for
			// a capability the rest of the session works without.
			if errors.Is(err, client.ErrNoOpening) || isMethodNotFound(err) {
				l.noLiveState = true
			} else {
				return nil, err
			}
		} else {
			l.state = client.State{LiveState: state}
		}
	}
	if chatModel != "" {
		l.state.Model.Chat = chatModel
	}
	if !attached || l.state.Session.WorkingDir == "" {
		l.state.Session.WorkingDir = dir
	}
	// The repository is the focus's when the first snapshot already names
	// one: a session that resumed into another repository would otherwise
	// draw its opening directory's branch until the focus next moved.
	gitCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	l.applyGit(gitCtx, l.readRequestLocked())
	return l, nil
}

// session returns the session identity the live state carries: its
// name, its working directory and its id. The zero id says the state has
// not carried a session yet.
func (l *live) session() (name, dir, id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state.Session.Name, l.state.Session.WorkingDir, l.state.Session.ID
}

// withLive folds the live state's session identity into the exit hint's
// identity: a state that carries no id yet leaves the opened session's
// facts standing, and a fitted form that carries the id without the name
// or directory keeps those from the opened session too.
func withLive(l *live, id sessionhint.Identity) sessionhint.Identity {
	if l == nil {
		return id
	}
	name, dir, liveID := l.session()
	if liveID == "" {
		return id
	}
	id.LiveID, id.LiveName, id.LiveDir = liveID, name, dir
	return id
}

// isMethodNotFound says a refusal is the wire's unknown-method answer.
func isMethodNotFound(err error) bool {
	var refusal *protocol.Error
	return errors.As(err, &refusal) && refusal.Code == protocol.CodeMethodNotFound
}

// execGit runs git the plain way: the repl reads the terminal's own
// environment, not a session tool's scrubbed one.
func execGit(ctx context.Context, dir string, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	return cmd.Output()
}

// repoRead is one repository read as it was chosen: the directory, and
// whether it is a root the session chose rather than the one it was opened
// in.
//
// The two are captured together and carried together. Sampling the focus
// again in the goroutine can pair a path with the other reader: a focus
// cleared between the choice and the read would read the old focus root's
// worktree with the full read, which runs that repository's content filters.
type repoRead struct {
	dir string
	// metadata says read the root for its metadata only.
	metadata bool
}

// readRequestLocked is the read the state calls for. The caller holds l.mu.
func (l *live) readRequestLocked() repoRead {
	return repoRead{
		dir:      l.state.RepoDir(),
		metadata: l.state.Focus != nil && l.state.Focus.Root != "",
	}
}

// applyGit reads a repository into the state through the shared git reader.
// A directory that is not a repository leaves the state's git nil, which the
// footer renders as no branch. It runs before newLive returns, while the live
// is still unshared — no other goroutine can reach the state yet, so it
// writes without taking the lock its siblings hold.
func (l *live) applyGit(ctx context.Context, req repoRead) {
	if req.dir == "" {
		return
	}
	if git := readRepo(ctx, req); git != nil {
		l.state.ApplyGit(*git)
	}
}

// readRepo runs one captured read.
func readRepo(ctx context.Context, req repoRead) *client.Git {
	if req.metadata {
		return gitstatus.ReadMetadata(ctx, execGit, req.dir)
	}
	return gitstatus.Read(ctx, execGit, req.dir)
}

// apply folds a pulled snapshot into the state, keeping the facts the
// snapshot does not carry: the working directory and the repository.
//
// A snapshot that moved the focus leaves the held repository behind: the
// branch on the row would be the old root's until the read of the new one
// lands. The read is started off the pull, and the answer repaints the
// footer, so a focus the session set arrives without a prompt.
func (l *live) apply(state protocol.LiveState) {
	l.mu.Lock()
	dir, git := l.state.Session.WorkingDir, l.state.Git
	decider := l.decider
	moved := !sameFocus(l.state.Focus, state.Focus)
	l.state = client.State{LiveState: state}
	l.state.Session.WorkingDir = dir
	l.decider = decider
	// A moved focus leaves the held repository behind: the folder on the
	// row is the new root's while the branch would still be the old one's.
	// The row clears to no repository until the read of the new root lands,
	// rather than pairing one repository's folder with another's branch.
	if moved {
		l.state.Git = nil
	} else {
		l.state.Git = git
	}
	l.mu.Unlock()
	if moved {
		l.refreshGit()
	}
}

// limitWait is the session's wait for a provider limit to reset, if it has one.
func (l *live) limitWait() *protocol.LiveLimitWait {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state.LimitWait
}

// sameFocus reports whether two focus rows name the same repository.
func sameFocus(a, b *protocol.LiveFocus) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Root == b.Root && a.Linked == b.Linked
}

// refreshGit re-reads the repository the state points at and repaints
// the footer.
//
// The read is the live's own: the repl reads a directory with the plain
// git binary, and the read is bounded the way the start's is. One read is
// in flight at a time, and a focus that moves while one runs starts
// another when it lands, so the last focus is the one the footer ends on.
func (l *live) refreshGit() {
	// The busy check and the claim are one step under the lock. Sampling
	// busy and setting gitAgain separately lets a finished read clear the
	// flag between them: the wake is lost and the new root is never read.
	l.mu.Lock()
	req := l.readRequestLocked()
	if l.onChange == nil || req.dir == "" {
		l.mu.Unlock()
		return
	}
	if l.gitReading {
		// The request is remembered too: a focus that moves while a read
		// runs must be read the way the new state calls for, not the way the
		// one already in flight did.
		l.gitAgain = true
		l.mu.Unlock()
		return
	}
	l.gitReading = true
	l.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
		defer cancel()
		l.applyGitRead(ctx, req)
		l.onChange()
		l.mu.Lock()
		l.gitReading = false
		again := l.gitAgain
		l.gitAgain = false
		l.mu.Unlock()
		if again {
			l.refreshGit()
		}
	}()
}

// applyGitRead reads dir and folds the result in, clearing a repository
// the read could not name.
//
// The read runs outside the lock: a git that hangs for its bound is not a
// footer that hangs with it. A focus that moved while the read ran is not
// overwritten with the read of the root it left.
func (l *live) applyGitRead(ctx context.Context, req repoRead) {
	git := readRepo(ctx, req)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.readRequestLocked() != req {
		return
	}
	if git != nil {
		l.state.ApplyGit(*git)
	} else {
		l.state.Git = nil
	}
}

// pull reads one snapshot on a wake and folds it in. A pull that answers
// nothing newer — or one that failed — leaves the state alone: such an
// answer's zero snapshot must not fold over the held state, or the row
// loses the model, the level and the fill until the next real change.
func (l *live) pull(ctx context.Context, conn *client.Conn, session string) {
	l.mu.Lock()
	skip := l.noLiveState
	l.mu.Unlock()
	if skip {
		return
	}
	state, err := conn.LiveState(ctx, session)
	if err != nil {
		if errors.Is(err, client.ErrNoOpening) || isMethodNotFound(err) {
			l.mu.Lock()
			l.noLiveState = true
			l.mu.Unlock()
		}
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

// applyDecider folds a configure answer's decider role into the held
// facts. An empty answer leaves the last one standing, the way
// applyLimit reads a limit of zero.
func (l *live) applyDecider(decider string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if decider != "" {
		l.decider = decider
	}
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

// models reads the roles the session answers with. The snapshot's model
// row names the chat model alone, so the decider role reads the fact a
// configure answer last named, and compaction — which no move has
// reached — reads empty.
func (l *live) models() protocol.ModelRoles {
	l.mu.Lock()
	defer l.mu.Unlock()
	return protocol.ModelRoles{Chat: l.state.Model.Chat, Decider: l.decider}
}

// reasoning returns the level the session runs at.
func (l *live) reasoning() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state.Model.Reasoning
}
