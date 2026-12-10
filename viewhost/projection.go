package viewhost

import (
	"context"
	"sync"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/gitstatus"
	"github.com/sdougbrown/poo/viewhost/plugin"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The git provider's timing, from the view surface's contract: a status
// every few seconds while a view is open, each bounded so a slow repository
// never holds a refresh.
const (
	// gitInterval is how often an open view reads the repository.
	gitInterval = 4 * time.Second
	// gitTimeout bounds one read.
	gitTimeout = 2 * time.Second
)

// coalesceWindow is the shortest gap between two updates of one view: a
// burst of revisions inside it reaches the client as one update.
const coalesceWindow = 33 * time.Millisecond

// liveSource is what a projection reads of its session: *poo.Session in a
// served connection.
type liveSource interface {
	LiveState() poo.LiveState
	LiveStateChanged() (int64, <-chan struct{})
}

// projection owns one session's client state and its view.
//
// One goroutine (run) owns every field below the channels: the state, the
// current view generation and what the client was last sent. The wire's
// callbacks and the view methods reach it through the channels, so nothing
// the wire calls waits on render work, and nothing races the owner's writes.
type projection struct {
	host *Host
	id   string
	src  liveSource

	// cmds carries work the view methods run on the owner.
	cmds chan func()
	// gitKick asks for a repository read now; drain says the queue lost the
	// view's line. Both are one token deep: a second signal before the owner
	// wakes adds nothing.
	gitKick     chan struct{}
	drain       chan struct{}
	catalogKick chan struct{}
	// gitResults carries finished repository reads back to the owner.
	gitResults chan gitResult
	// done is closed when the projection retires; exited when the owner
	// has returned.
	done       chan struct{}
	exited     chan struct{}
	retireOnce sync.Once

	// state is the session as the host renders it. read says the live
	// state has been read at least once.
	state   client.State
	read    bool
	catalog *protocol.ModelsResult
	// generations counts the views this session has opened on the
	// connection.
	generations int64
	// plugins is the session's run of the host's plugins: their self, the
	// values they publish, their timers and their faults.
	plugins *plugin.Session
	// view is the open view, nil when none is open.
	view *view
	// sibling is what other sessions' plugins read of this one: the facts
	// that say which repository it works in and what it is doing there.
	//
	// The owner writes it on the goroutine that owns the state, and a
	// sibling's owner reads it under siblingMu: a session's state is never
	// read across goroutines without that lock.
	sibling   siblingRow
	siblingMu sync.Mutex

	// afterOpenRead, when set, runs inside view/open after the state is
	// read and before the snapshot is built: a test publishes there.
	afterOpenRead func()
	// afterGit, when set, runs once a finished repository read is applied
	// or discarded, with the generation that started it.
	afterGit func(gen int64)
}

// view is one generation of a session's view.
type view struct {
	gen    int64
	rev    int64
	width  int
	height int
	// sent is what the client holds after the last update it was sent.
	sent rendering
	// stale says the state changed since sent was rendered.
	stale bool
	// lastSend is when the view last sent (or opened); the next update waits
	// for the coalescing window after it.
	lastSend time.Time
	// ctx ends the view's work: retirement cancels it, and a repository
	// read the old generation started stops with it.
	ctx    context.Context
	cancel context.CancelFunc
	// gitDue is when the next repository read starts; gitRunning says one
	// is under way.
	gitDue     time.Time
	gitRunning bool
}

// siblingRow is one session as another session's plugins read it: where it
// works and what it is doing there.
//
// The row is deliberately small. A plugin sees the repository a sibling
// works in, the branch it is on and the shape of its run, and nothing it
// could use to read another session's conversation, its tool arguments or
// its asks.
type siblingRow struct {
	// id is the session's id.
	id string
	// dir is the directory the session works in, as its header names it.
	dir string
	// focus is the repository root the session's writes land in, empty
	// when it works where it was opened.
	focus string
	// branch is the branch checked out at the focus root, empty when the
	// host has no repository to report.
	branch string
	// linked says the focus root is a linked worktree.
	linked bool
	// run reports a run under way, and its phase.
	run bool
	// phase is the run's phase, empty when no run is under way.
	phase string
	// admission is whether the session takes a prompt.
	admission string
	// model is the chat model the session runs.
	model string
}

// setSibling publishes what a sibling's plugins read of this session.
//
// The owner calls it after the state is applied, so a sibling reads the
// session as it is now rather than as the last render left it.
func (p *projection) setSibling(row siblingRow) {
	p.siblingMu.Lock()
	defer p.siblingMu.Unlock()
	p.sibling = row
}

// siblingOf returns what a sibling's plugins read of this session.
func (p *projection) siblingOf() siblingRow {
	p.siblingMu.Lock()
	defer p.siblingMu.Unlock()
	return p.sibling
}

// siblingRowOf builds the row from the state the owner holds.
func siblingRowOf(id string, state client.State) siblingRow {
	row := siblingRow{
		id:        id,
		dir:       state.Session.WorkingDir,
		admission: state.Admission,
		model:     state.Model.Chat,
	}
	if focus := state.Focus; focus != nil {
		row.focus, row.linked = focus.Root, focus.Linked
	}
	if git := state.Git; git != nil {
		row.branch = git.Branch
	}
	if state.Run != nil {
		row.run, row.phase = true, state.Run.Phase
	}
	return row
}

// gitResult is one finished repository read, tagged with the generation that
// started it and the read it made.
//
// The read is what makes the result safe to apply: a focus that moves inside
// one generation starts another read, and the earlier read must not land on
// the row after it. Comparing generations alone cannot see that, because both
// reads belong to the same view.
type gitResult struct {
	gen  int64
	read repoRead
	git  *client.Git
}

// repoRead is one repository read as it was chosen: the directory, and
// whether it is a root the session chose rather than the one it was opened
// in.
//
// A root the session chose is read for its metadata only. `status` runs a
// content filter the repository names, and the focus root is a repository the
// session did not necessarily open in.
type repoRead struct {
	dir      string
	metadata bool
}

// repoReadOf is the read a state calls for, through the client's own
// definition of which repository the row belongs to.
func (p *projection) repoReadOf() repoRead {
	dir := p.state.RepoDir()
	return repoRead{dir: dir, metadata: p.state.Focus != nil && p.state.Focus.Root != ""}
}

func newProjection(h *Host, id string, src liveSource) *projection {
	return &projection{
		host:        h,
		id:          id,
		src:         src,
		cmds:        make(chan func()),
		gitKick:     make(chan struct{}, 1),
		drain:       make(chan struct{}, 1),
		catalogKick: make(chan struct{}, 1),
		gitResults:  make(chan gitResult),
		done:        make(chan struct{}),
		exited:      make(chan struct{}),
		plugins:     h.opts.Plugins.Session(),
	}
}

// signal sets a one-deep wake without waiting.
func (p *projection) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// retire marks the projection closed, which ends the owner and cancels the
// view's work, and waits for the owner to return.
func (p *projection) retire() {
	p.retireOnce.Do(func() { close(p.done) })
	<-p.exited
}

// closed reports that the projection is retiring.
func (p *projection) closed() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// call runs fn on the owner and waits for it. A projection that retired
// before the owner took fn answers session_closed.
func (p *projection) call(fn func()) *protocol.Error {
	ran := make(chan struct{})
	select {
	case p.cmds <- func() { fn(); close(ran) }:
	case <-p.exited:
		return sessionClosed(p.id)
	}
	<-ran
	return nil
}

// run is the owner's loop. Each pass reads what changed, sends what is due,
// and waits for the next wake: a revision, a view method, a repository read,
// a drain, or a deadline.
func (p *projection) run() {
	defer close(p.exited)
	defer p.retireView()
	for {
		// The channel is taken before the state is read, so a commit between
		// the two still wakes the next wait. It is taken with no view open
		// too: the sibling row is rebuilt from this state, and a session
		// nobody is watching must still publish what it is doing.
		_, changed := p.src.LiveStateChanged()
		p.catchUp()
		select {
		case <-p.done:
			return
		case fn := <-p.cmds:
			fn()
		case <-changed:
		case <-p.catalogKick:
		case <-p.gitKick:
			p.kickGit()
		case <-p.drain:
			p.drained()
		case result := <-p.gitResults:
			p.applyGit(result)
		case <-p.deadline():
		}
	}
}

// catchUp acts on everything already pending, whichever wake arrived: the
// latest revision, a drain, a git refresh, and what the clock has made due.
func (p *projection) catchUp() {
	p.refresh()
	select {
	case <-p.drain:
		p.drained()
	default:
	}
	select {
	case <-p.gitKick:
		p.kickGit()
	default:
	}
	p.step()
}

// kickGit makes a repository read due now.
func (p *projection) kickGit() {
	if p.view != nil {
		p.view.gitDue = p.host.opts.Clock.Now()
	}
}

// drained answers the queue's loss of a line the client never read: what the
// client holds is unknown, so the view starts over from a full update.
func (p *projection) drained() {
	if p.view != nil {
		p.sendFull()
	}
}

// refresh reads the live state when it moved past what the projection holds,
// and marks the view stale.
//
// The read happens with no view open too. The sibling row other sessions'
// plugins read is built from this state, and a fleet needs a session nobody is
// watching to say what it is doing: skipping the read there would freeze that
// row at whatever the last render saw. Only the view's staleness needs a view.
func (p *projection) refresh() {
	catalog := p.host.catalog.Load()
	catalogChanged := catalog != nil && catalog != p.catalog
	if catalogChanged {
		p.catalog = catalog
		p.state.ApplyCatalog(*catalog)
	}
	rev, _ := p.src.LiveStateChanged()
	liveChanged := !p.read || rev != p.state.Rev
	if liveChanged {
		focus := p.state.RepoDir()
		p.state.LiveState = wire.LiveStateOf(p.src.LiveState())
		p.read = true
		if p.state.RepoDir() != focus {
			// The session moved to another repository. The row's folder is
			// the new root's now, and a branch left from the old one would
			// pair two repositories on one line: the row clears to no
			// repository until the read of the new root lands. The read is
			// made due rather than waiting out its interval.
			p.state.Git = nil
			p.kickGit()
		}
	}
	if liveChanged {
		p.setSibling(siblingRowOf(p.id, p.state))
	}
	if p.view != nil && (catalogChanged || liveChanged) {
		p.view.stale = true
	}
}

// step runs the plugins' due timers, sends a stale view's update once the
// coalescing window allows, and starts a repository read when one is due.
func (p *projection) step() {
	v := p.view
	if v == nil || p.closed() {
		return
	}
	now := p.host.opts.Clock.Now()
	if p.plugins.Tick(now, p.pluginView()) {
		v.stale = true
	}
	if v.stale && !now.Before(v.lastSend.Add(coalesceWindow)) {
		p.sendPartial()
	}
	if p.host.opts.Git != nil && !v.gitRunning && !now.Before(v.gitDue) {
		p.startGit(now)
	}
}

// deadline returns a channel that fires at the view's next deadline: the end
// of the coalescing window for a stale view, the next repository read, or the
// next plugin timer.
func (p *projection) deadline() <-chan time.Time {
	v := p.view
	if v == nil {
		return nil
	}
	var next time.Time
	if v.stale {
		next = v.lastSend.Add(coalesceWindow)
	}
	if p.host.opts.Git != nil && !v.gitRunning && (next.IsZero() || v.gitDue.Before(next)) {
		next = v.gitDue
	}
	if due := p.plugins.Next(p.state); !due.IsZero() && (next.IsZero() || due.Before(next)) {
		next = due
	}
	if next.IsZero() {
		return nil
	}
	return p.host.opts.Clock.After(next.Sub(p.host.opts.Clock.Now()))
}

// open starts a new view generation and answers its snapshot.
//
// An open view is retired first, so its generation's late results are
// discarded. An open that raced the session's close answers session_closed
// and starts nothing: the check runs after the state is read, the last
// moment before the view would begin.
func (p *projection) open(width, height int) (protocol.ViewSnapshot, *protocol.Error) {
	var (
		snapshot protocol.ViewSnapshot
		rerr     *protocol.Error
	)
	if err := p.call(func() {
		p.retireView()
		p.read = false
		p.refresh()
		if hook := p.afterOpenRead; hook != nil {
			hook()
		}
		if p.closed() {
			rerr = sessionClosed(p.id)
			return
		}
		p.generations++
		ctx, cancel := context.WithCancel(context.Background())
		now := p.host.opts.Clock.Now()
		p.view = &view{
			gen:      p.generations,
			rev:      1,
			width:    width,
			height:   height,
			lastSend: now,
			ctx:      ctx,
			cancel:   cancel,
			gitDue:   now,
		}
		p.plugins.Start(now)
		f := p.render()
		p.view.sent = f
		snapshot = p.snapshot(f)
	}); err != nil {
		return protocol.ViewSnapshot{}, err
	}
	return snapshot, rerr
}

// resize records the client's size and answers the revision the view is at
// once the resize applies.
func (p *projection) resize(width, height int) (protocol.ViewResizeResult, *protocol.Error) {
	var (
		result protocol.ViewResizeResult
		rerr   *protocol.Error
	)
	if err := p.call(func() {
		if p.view == nil {
			rerr = viewNotOpen(p.id)
			return
		}
		p.view.width, p.view.height = width, height
		p.view.stale = true
		p.sendPartial()
		result.Rev = p.view.rev
	}); err != nil {
		return result, err
	}
	return result, rerr
}

// closeView retires the open view.
func (p *projection) closeView() *protocol.Error {
	var rerr *protocol.Error
	if err := p.call(func() {
		if p.view == nil {
			rerr = viewNotOpen(p.id)
			return
		}
		p.retireView()
	}); err != nil {
		return err
	}
	return rerr
}

// current answers the state an intent is judged against, read fresh, and
// the view it targets.
func (p *projection) current() (client.State, *protocol.Error) {
	var (
		state client.State
		rerr  *protocol.Error
	)
	if err := p.call(func() {
		if p.view == nil {
			rerr = viewNotOpen(p.id)
			return
		}
		p.refresh()
		state = p.state
	}); err != nil {
		return state, err
	}
	return state, rerr
}

// pluginView is what the plugins read of the open view: the state, the view's
// size, and the other sessions the connection serves.
func (p *projection) pluginView() plugin.View {
	return plugin.View{
		State:    p.state,
		Width:    p.view.width,
		Height:   p.view.height,
		Siblings: p.host.siblingViews(p.id),
	}
}

// retireView ends the open view: its work is cancelled, and anything it
// started that reports back later is discarded by generation.
func (p *projection) retireView() {
	if p.view == nil {
		return
	}
	p.view.cancel()
	p.view = nil
}

// startGit reads the repository for the open view off the owner.
func (p *projection) startGit(now time.Time) {
	v := p.view
	v.gitRunning = true
	v.gitDue = now.Add(gitInterval)
	run, read, gen := p.host.opts.Git, p.repoReadOf(), v.gen
	ctx, cancel := context.WithTimeout(v.ctx, gitTimeout)
	go func() {
		defer cancel()
		git := readRepo(ctx, run, read)
		select {
		case p.gitResults <- gitResult{gen: gen, read: read, git: git}:
		case <-p.done:
		}
	}()
}

// readRepo runs one chosen read.
func readRepo(ctx context.Context, run gitstatus.Runner, read repoRead) *client.Git {
	if read.metadata {
		return gitstatus.ReadMetadata(ctx, run, read.dir)
	}
	return gitstatus.Read(ctx, run, read.dir)
}

// applyGit folds a finished read into the state, unless the view that
// started it is gone.
func (p *projection) applyGit(result gitResult) {
	if hook := p.afterGit; hook != nil {
		defer hook(result.gen)
	}
	v := p.view
	if v == nil || v.gen != result.gen {
		return
	}
	v.gitRunning = false
	if result.read != p.repoReadOf() {
		// The focus moved while this read ran, and a read of the root it
		// left must not land on the row. The slot is released here, so the
		// read is made due: the move kicked it while this one held the
		// slot, and nothing else would start it.
		p.kickGit()
		return
	}
	if result.git == nil {
		p.state.Git = nil
	} else {
		p.state.ApplyGit(*result.git)
	}
	// The branch a sibling's plugins read comes from this row, so a finished
	// read republishes it here. Waiting for the next live-state revision
	// would leave a sibling's fleet line on the old branch after a checkout,
	// for as long as the session stays idle.
	p.setSibling(siblingRowOf(p.id, p.state))
	v.stale = true
}
