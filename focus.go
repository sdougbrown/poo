package poo

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"github.com/sdougbrown/poo/decide"
)

// Focus is the directory the session is working in, as opposed to the
// directory it was opened in.
//
// The session's working directory is fixed at open: it is what relative
// paths resolve against, what the permission boundary is judged by, and
// what a resume is keyed to. A session that opens its work in a linked
// worktree does it by absolute path, and the working directory stays the
// checkout it started in. The focus is the display answer to where the
// work is, and it moves nothing else.
//
// Root is the repository root the work is in, and empty when nothing has
// been touched outside the session's own root. Linked says the root is a
// linked worktree rather than a checkout.
type Focus struct {
	// Root is the repository root the session is working in.
	Root string `json:"root,omitempty"`
	// Linked reports that Root is a linked worktree rather than a
	// checkout.
	Linked bool `json:"linked,omitempty"`
}

// focusTracker derives the session's focus from the calls that touch a
// repository.
//
// The derivation is arithmetic on purpose: a tool call that writes to a
// path outside the session's own root is one touch of that root, and a
// root becomes the focus on its second touch when no other root has
// reached two. A path outside any repository, such as /tmp, names no root
// at all, so no score is taken for it.
//
// The decision model is asked only where the arithmetic cannot answer:
// when a second root reaches the threshold too, the two are a contest and
// the model picks between them.
type focusTracker struct {
	mu sync.Mutex
	// touches counts the calls that wrote into each root, keyed by the
	// root's resolved path.
	touches map[string]int
	// roots carries each root's linked flag, as the walk found it.
	roots map[string]bool
	// focus is the published focus.
	focus Focus
	// pinned reports that the focus is held: the derivation does not move
	// it. byPerson says a person set it, and a person's pin outranks the
	// decision model, which only settles a derivation the arithmetic
	// could not.
	pinned   bool
	byPerson bool
	// generation counts the changes a person made. An answer the decision
	// model gives is applied only when the generation it was asked about
	// still holds, so an answer in flight across a person's pin is dropped
	// rather than taking the focus back.
	generation int
	// cache maps a directory the walk has already resolved to the root it
	// found, so a session that edits the same tree all day walks it once.
	// A directory that resolves to no root is cached as the empty string.
	cache map[string]string
	// asking reports that a decision model is answering about the roots it
	// was given. One call is in flight at a time: a tie that is already
	// being judged does not start a second request.
	asking bool
	// asked is the root set the last answer was about, with the generation it
	// was asked at, so the same tie is not put to the model twice while that
	// state still holds. A person's change steps the generation and lets the
	// tie be asked again.
	asked   []string
	askedAt int
	// first is the root that reached the threshold first, and it keeps that
	// place. A later root that is touched more often does not displace it:
	// "first to the threshold" is what the derivation falls back to, and
	// most-touched is a different question.
	first string
}

// claimQuestion reports whether this tie is one the model has not already
// answered for the focus that currently holds.
//
// The answer is remembered with the generation it was given at. A person's
// pin or clear steps that generation, so the same roots are asked again
// rather than suppressed by an answer about a state that no longer holds.
// claimQuestion reports whether this tie is one to put to the model, and the
// generation to ask at.
//
// A person's pin settles the focus, so no question is asked while one holds:
// the answer would be rejected at the commit and the request billed for
// nothing. The generation is captured under the same lock, so the answer is
// judged against the state the question was asked about rather than one a
// later call happened to find.
func (t *focusTracker) claimQuestion(roots []string) (int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.asking || t.byPerson {
		return 0, false
	}
	if slices.Equal(t.asked, roots) && t.askedAt == t.generation {
		return 0, false
	}
	t.asking = true
	t.asked = slices.Clone(roots)
	t.askedAt = t.generation
	return t.generation, true
}

// releaseQuestion ends the ask. An answer that named a root is the tie's
// answer for good; one that failed leaves the tie open, so a decision
// model that was briefly unreachable is asked about it again. Only one
// ask is ever in flight, so a failing model costs one request, not one
// per call.
func (t *focusTracker) releaseQuestion(answered bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.asking = false
	if !answered {
		t.asked = nil
	}
}

// focusThreshold is how many calls must touch one root before it can
// become the focus. One touch is a stray absolute path; two is a session
// working somewhere.
const focusThreshold = 2

// newFocusTracker returns an empty tracker.
func newFocusTracker() *focusTracker {
	return &focusTracker{
		touches: map[string]int{},
		roots:   map[string]bool{},
		cache:   map[string]string{},
	}
}

// focusOf returns the focus the tracker would publish.
func (t *focusTracker) focusOf() Focus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.focus
}

// setPin sets the focus by hand and holds it.
func (t *focusTracker) setPin(root string, linked bool) Focus {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.focus = Focus{Root: root, Linked: linked}
	t.pinned, t.byPerson = root != "", root != ""
	t.generation++
	return t.focus
}

// clearPin releases a pinned focus and drops the row it set, so the footer
// follows the work again.
//
// The roots keep their scores: a person who clears the pin because the
// footer should follow the work has not said the work is gone. The
// generation steps, so an answer the decision model is composing about the
// pinned state is dropped rather than putting a focus back.
//
// The derivation's own answer is restored under the same hold. Leaving the
// row blank would strand the footer on the session's opening directory
// while a contest no root can win suppresses the model, which is the state
// /cd - is supposed to leave behind.
func (t *focusTracker) clearPin() Focus {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pinned, t.byPerson = false, false
	t.generation++
	t.focus = t.deriveLocked()
	return t.focus
}

// deriveLocked is the focus the arithmetic alone names: the root that
// reached the threshold first, and none before any root has.
//
// It is the answer that survives a person's clear, and the one a session
// without a decision model relies on. A later root with more touches does not
// displace it: most-touched answers a different question, and a footer that
// moved on every busier repository is the flapping the threshold exists to
// stop. The caller holds t.mu.
func (t *focusTracker) deriveLocked() Focus {
	if t.first == "" {
		return Focus{}
	}
	return Focus{Root: t.first, Linked: t.roots[t.first]}
}

// touch records one call's write into a root and returns the focus to
// publish, nil when the touch did not move it.
//
// The caller must publish the returned row inside the same lock hold that
// took it: see s.observeFocus. A row read here and published after the lock
// is released can be overtaken by another operation, and the commit would
// then carry a focus the tracker no longer holds.
//
// own is the session's own root: a touch inside it is the session working
// where it was opened, which is where the focus already is. A path with no
// repository above it is not a candidate at all.
func (t *focusTracker) touch(root, own string) *Focus {
	if root == "" || root == own {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.touches[root]++
	if t.touches[root] == focusThreshold && t.first == "" {
		t.first = root
	}
	if t.pinned {
		return nil
	}
	if t.focus.Root == root {
		// A sticky focus stays put: more work in the focused root is not a
		// move, and it raises the score the next contender has to beat.
		return nil
	}
	if t.touches[root] < focusThreshold {
		return nil
	}
	// Another root at the threshold is a contest the derivation does not
	// settle. The held focus stays where it is — moving on each new
	// repository is the flapping the threshold exists to stop — and the
	// contest is reported, so a decision model can pick between them. With
	// no model configured the held focus is the answer, and the root that
	// reached the threshold first is what a clear falls back to.
	if t.contestedLocked(root) {
		return nil
	}
	t.focus = Focus{Root: root, Linked: t.roots[root]}
	row := t.focus
	return &row
}

// establishedLocked returns the roots that have reached the threshold, and
// whether more than one has. The caller holds t.mu.
//
// This is the one definition of a contest: two or more roots the session has
// worked in enough to be the focus. The derivation refuses to pick between
// them, and contenders hands the same set to the decision model. One
// definition, so a root the derivation declines to choose is always a root
// the model is asked about.
func (t *focusTracker) establishedLocked() (roots []string, many bool) {
	for candidate, count := range t.touches {
		if count >= focusThreshold {
			roots = append(roots, candidate)
		}
	}
	slices.Sort(roots)
	return roots, len(roots) > 1
}

// contestedLocked reports whether another root has reached the threshold
// too. The caller holds t.mu.
func (t *focusTracker) contestedLocked(root string) bool {
	established, many := t.establishedLocked()
	if !many {
		return false
	}
	for _, candidate := range established {
		if candidate != root {
			return true
		}
	}
	return false
}

// contenders returns the roots with touches, most touched first, and
// whether the highest count is shared. A caller that has to ask a
// decision model names these.
func (t *focusTracker) contenders() (roots []string, tied bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	type scored struct {
		root  string
		count int
	}
	all := make([]scored, 0, len(t.touches))
	for root, count := range t.touches {
		all = append(all, scored{root: root, count: count})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].count != all[j].count {
			return all[i].count > all[j].count
		}
		return all[i].root < all[j].root
	})
	// A contest is two or more roots at the threshold. The count ordering
	// is how a person reads the list, not which roots the model is asked
	// about, so 3 touches against 2 is the same contest as 2 against 2.
	_, tied = t.establishedLocked()
	// Every root the session worked in is offered, most touched first: a
	// root touched once is still one the session chose to write into, and
	// the model may name one the threshold alone would not.
	for _, entry := range all {
		roots = append(roots, entry.root)
	}
	return roots, tied
}

// resolve asks the decision model which of the contested roots the
// session is working in, and pins the answer.
//
// An answer that names no contender, a decider that failed, and a session
// with no decision model all leave the focus alone: a focus that cannot
// be chosen is not a focus to move.
func (s *Session) resolveFocus(ctx context.Context, roots []string, generation int) (Focus, bool) {
	decider := s.Decider()
	if decider == nil || len(roots) < 2 {
		return Focus{}, false
	}
	choices := make([]decide.ChoiceOption, 0, len(roots))
	for _, root := range roots {
		choices = append(choices, decide.ChoiceOption{
			Value:       root,
			Description: "the repository root " + root,
		})
	}
	question := decide.Question{
		ID: "focus",
		Instructions: "The session is writing into more than one repository and the call counts do not " +
			"say which one it is working in. Choose the repository root the session is working in: the one " +
			"its task belongs to. A root it writes to only in passing, such as a scratch directory, is not " +
			"the answer.",
		Kind: decide.Choice{Choices: choices},
	}
	if err := decide.ValidateQuestions([]decide.Question{question}); err != nil {
		return Focus{}, false
	}
	answers, err := decider.Decide(ctx, decide.Evidence(
		EvidenceTurns(s.view(), DefaultEvidenceTurns),
		decide.EvidenceOptions{WorkingDir: s.opts.WorkingDir},
	), question.Instructions, []decide.Question{question})
	if err != nil {
		return Focus{}, false
	}
	if err := decide.ValidateAnswers([]decide.Question{question}, answers); err != nil {
		return Focus{}, false
	}
	for _, answer := range answers {
		if answer.ID != question.ID || answer.Choice == "" {
			continue
		}
		if !slices.Contains(roots, answer.Choice) {
			// A choice outside the offered roots is not an answer to the
			// question that was asked.
			return Focus{}, false
		}
		return Focus{Root: answer.Choice, Linked: s.focus.linkedOf(answer.Choice)}, true
	}
	return Focus{}, false
}

// linkedOf reports whether root is a linked worktree, as the walk found
// it.
func (t *focusTracker) linkedOf(root string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.roots[root]
}

// ownRoot is the repository the session was opened in, from its opening
// directory.
//
// The directory is often a subdirectory of the checkout, and the checkout is
// where the session works: a write inside it is not a move to another
// repository. An opening directory with no repository above it has no root,
// and then no path is the session's own.
func (t *focusTracker) ownRoot(dir string) string {
	if dir == "" {
		return ""
	}
	return t.rootOf(dir)
}

// rootOf resolves a path to the repository root that holds it, through
// the cache. The walk is the tracker's own, so it must not run under the
// lock the cache is guarded by.
func (t *focusTracker) rootOf(path string) string {
	// The cache key is where the walk starts, not where the caller's path
	// happens to sit. Keying a file by its parent and a directory by the
	// directory itself would answer a file under a checkout from the
	// checkout's own resolution, and a worktree would answer for its parent.
	dir := existingAncestor(path)
	if dir == "" {
		return ""
	}
	t.mu.Lock()
	cached, ok := t.cache[dir]
	t.mu.Unlock()
	// A cached answer is only good while nothing has been created between
	// the directory and the root it named. A `git init`, or a worktree added
	// at a path a call had already written to, makes a nearer root that the
	// old answer would hide. Checking the directories on the way up is a
	// stat each, which is what the walk would cost anyway.
	if ok && cacheStillHolds(dir, cached) {
		return cached
	}
	root, linked := repositoryRootOf(dir)
	t.mu.Lock()
	t.cache[dir] = root
	if root != "" {
		t.roots[root] = linked
	}
	t.mu.Unlock()
	return root
}

// cacheStillHolds reports whether a cached root is still the nearest one for
// dir: no directory between dir and the root has become a repository since.
//
// A cached root of the empty string never holds: the directory itself may
// have become a repository, so the walk is taken again.
func cacheStillHolds(dir, root string) bool {
	if root == "" {
		return false
	}
	current := dir
	for current != "" && current != root {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			// A nearer repository exists, and the cached answer is stale.
			return false
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return true
}

// repositoryRootOf returns the nearest directory at or above path that
// holds a .git entry, and whether that entry is a file.
//
// A .git directory is a checkout's root. A .git file is a linked
// worktree's, which names the checkout it was created from: the second
// result is what tells them apart, and it is the one fact about a root
// the core can know without running git.
//
// The walk starts from the nearest existing directory at or above path,
// so a call that creates a file resolves from where it would create it.
// A stat that fails for a reason other than the entry being absent — a
// permission refusal — stops the walk with no answer: a root the walk
// cannot read is not one it can name.
func repositoryRootOf(path string) (root string, linked bool) {
	if path == "" {
		return "", false
	}
	dir := existingAncestor(path)
	for dir != "" {
		info, err := os.Stat(filepath.Join(dir, ".git"))
		switch {
		case err == nil:
			return dir, !info.IsDir()
		case !os.IsNotExist(err):
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
	return "", false
}

// existingAncestor returns the nearest existing directory at or above
// path, and the empty string when the walk reaches the filesystem root
// without finding one.
func existingAncestor(path string) string {
	dir := path
	for {
		info, err := os.Stat(dir)
		switch {
		case err == nil:
			if info.IsDir() {
				return dir
			}
			return filepath.Dir(dir)
		case !os.IsNotExist(err):
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// noteFocus records the repository a call writes into and publishes the
// focus when the call moved it.
//
// The call counts only when it resolved the paths it writes to: a tool
// that writes no path, and a call that failed to prepare, say nothing
// about where the session is working. A bash command is not counted at
// all — its paths are not a list the core can read out of its arguments,
// and a command may touch anything.
func (s *Session) noteFocus(owner *callOwner, plan callPlan) {
	targets, ok := plan.prepared.(TargetLister)
	if !ok {
		return
	}
	// One touch per root per call. A patch that writes three files in one
	// repository is one call that worked there, and counting each path
	// would make a single patch outvote a session that worked elsewhere
	// twice.
	own := s.focus.ownRoot(s.opts.WorkingDir)
	seen := map[string]bool{}
	for _, path := range targets.Targets() {
		root := s.focus.rootOf(path)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		if focus := s.observeFocus(owner, root, own); focus != nil {
			_ = focus
		}
	}
	if roots, tied := s.focus.contenders(); tied {
		s.askFocus(s.jobCtx, roots)
	}
}

// observeFocus records one touch and publishes the row it moved, in one
// serialized step.
//
// The tracker's change and the live-state commit happen under the session's
// lock together. Splitting them lets a person's /cd land between the change
// and the commit, so the later commit publishes a focus the tracker no
// longer holds.
func (s *Session) observeFocus(owner *callOwner, root, own string) *Focus {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A run that settled while the walk ran owns no focus: the tracker is
	// not touched, so a cancelled call neither counts nor drops a row that
	// the finalization has already published.
	if owner.sealed || s.closed {
		return nil
	}
	focus := s.focus.touch(root, own)
	if focus == nil {
		return nil
	}
	s.commitFocusLocked(*focus)
	return focus
}

// commitFocusLocked stages a focus row and commits it. The caller holds the
// session's lock.
func (s *Session) commitFocusLocked(focus Focus) {
	tx := s.liveTxLocked()
	tx.stage(func(state *LiveState) {
		if focus.Root == "" {
			state.Focus = nil
			return
		}
		state.Focus = &LiveFocus{Root: focus.Root, Linked: focus.Linked}
	})
	tx.commitLocked()
}

// askFocus resolves an ambiguous focus with the decision model, off the
// call that found it.
//
// A model request inside a tool call would hold the call open for a
// request that concerns only what the footer draws, so the request runs
// on the session's job context: it ends with the session, and it never
// ends a run.
func (s *Session) askFocus(ctx context.Context, roots []string) {
	if s.Decider() == nil {
		return
	}
	generation, claimed := s.focus.claimQuestion(roots)
	if !claimed {
		return
	}
	go func() {
		focus, ok := s.resolveFocus(ctx, roots, generation)
		// The tracker's change and its publication are one step, taken
		// under the session's lock: the answer was computed outside it, so
		// the generation is checked again here rather than where the
		// question was asked.
		held := false
		if ok {
			s.mu.Lock()
			if !s.closed {
				held = s.focus.applyModelLocked(focus, generation)
				if held {
					s.commitFocusLocked(focus)
				}
			}
			s.mu.Unlock()
		}
		s.focus.releaseQuestion(held)
	}()
}

// SetFocus pins the session's focus to a directory and holds it there.
//
// A person sets it when the derivation cannot see the work: a session
// that does all its work through shell commands, or one whose work is in
// another session entirely.
//
// The directory is resolved to a repository root, and a directory with no
// repository above it is refused: a focus names a repository, because the
// footer draws its branch.
func (s *Session) SetFocus(dir string) (Focus, bool) {
	if dir == "" {
		return s.ClearFocus(), true
	}
	// A relative directory is the person's, typed in the session they are
	// looking at, so it resolves from where the session works. The server
	// process's own directory is a different place, and usually not one the
	// person can see.
	abs := filepath.Join(s.opts.WorkingDir, dir)
	if filepath.IsAbs(dir) {
		abs = dir
	}
	if s.opts.WorkingDir == "" {
		var err error
		if abs, err = filepath.Abs(dir); err != nil {
			return Focus{}, false
		}
	}
	root, linked := repositoryRootOf(abs)
	if root == "" {
		return Focus{}, false
	}
	// The pin and its publication are one step: an answer in flight, or a
	// call's own touch, must not commit a focus the tracker has moved past.
	s.mu.Lock()
	defer s.mu.Unlock()
	focus := s.focus.setPin(root, linked)
	s.commitFocusLocked(focus)
	return focus, true
}

// ClearFocus drops a pin, so the derivation follows the session's own
// calls again.
//
// The focus goes with the pin: a row left pointing at the pinned
// repository would say the session works there, when what the person
// asked for is the derivation's own answer.
func (s *Session) ClearFocus() Focus {
	s.mu.Lock()
	defer s.mu.Unlock()
	focus := s.focus.clearPin()
	s.commitFocusLocked(focus)
	return focus
}

// CurrentFocus is the focus the session publishes, without changing it.
func (s *Session) CurrentFocus() Focus { return s.focus.focusOf() }

// FocusRoots returns the repository roots the session has written to,
// most touched first.
func (s *Session) FocusRoots() []string {
	roots, _ := s.focus.contenders()
	return roots
}

// applyModelLocked applies a decision model's answer, if the state it was
// asked about still holds.
//
// It runs under the session's lock, in the same hold that publishes the
// answer. The generation is the one the question was asked at: a person's
// pin or clear moves it, and an answer that straddles either is dropped
// rather than taking the focus back.
func (t *focusTracker) applyModelLocked(focus Focus, generation int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byPerson || t.generation != generation {
		return false
	}
	t.focus = Focus{Root: focus.Root, Linked: focus.Linked}
	t.pinned = focus.Root != ""
	return true
}
