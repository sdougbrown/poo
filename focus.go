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
	// pinned reports that a person set the focus, or that the decision
	// model did on an ambiguous call. A pinned focus is not moved by a
	// later touch.
	pinned bool
	// cache maps a directory the walk has already resolved to the root it
	// found, so a session that edits the same tree all day walks it once.
	// A directory that resolves to no root is cached as the empty string.
	cache map[string]string
	// asking reports that a decision model is answering about the roots it
	// was given. One call is in flight at a time: a tie that is already
	// being judged does not start a second request.
	asking bool
	// asked is the root set the last answer was about, so the same tie is
	// not put to the model twice.
	asked []string
}

// claimQuestion reports whether this tie is one the model has not already
// answered, and marks it as being asked.
func (t *focusTracker) claimQuestion(roots []string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.asking || slices.Equal(t.asked, roots) {
		return false
	}
	t.asking = true
	t.asked = slices.Clone(roots)
	return true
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
	t.pinned = root != ""
	return t.focus
}

// clearPin releases a pinned focus. The scores are kept, so the next
// derivation still sees the work that was done.
func (t *focusTracker) clearPin() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pinned = false
}

// abandonPin releases a pinned focus and drops the row it set, so the
// footer goes back to the repository the session was opened in until a
// touch moves it again.
//
// The root the pin named keeps its score: a person who clears the pin
// because the footer should follow the work has not said the work is
// gone.
func (t *focusTracker) abandonPin() Focus {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.focus = Focus{}
	return t.focus
}

// touch records one call's write into path and reports the focus the
// tracker now holds, along with whether the call changed it.
//
// own is the session's own root: a touch inside it is the session working
// where it was opened, which is where the focus already is. A path with no
// repository above it is not a candidate at all.
func (t *focusTracker) touch(path, own string) (Focus, bool) {
	root := t.rootOf(path)
	if root == "" || root == own {
		return Focus{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.touches[root]++
	if t.pinned {
		return Focus{}, false
	}
	if t.focus.Root == root {
		// A sticky focus stays put: more work in the focused root is not a
		// move, and it raises the score the next contender has to beat.
		return Focus{}, false
	}
	if t.touches[root] < focusThreshold {
		return Focus{}, false
	}
	// Another root at the threshold is a contest the derivation does not
	// settle: two repositories the session works in evenly are the case
	// the decision model answers, and the focus waits for it.
	if t.contestedLocked(root) {
		return Focus{}, false
	}
	t.focus = Focus{Root: root, Linked: t.roots[root]}
	return t.focus, true
}

// contestedLocked reports whether another root has reached the threshold
// too. The caller holds t.mu.
func (t *focusTracker) contestedLocked(root string) bool {
	for candidate, count := range t.touches {
		if candidate != root && count >= focusThreshold {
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
	if len(all) > 1 && all[0].count == all[1].count && all[0].count >= focusThreshold {
		tied = true
	}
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
func (s *Session) resolveFocus(ctx context.Context, roots []string) (Focus, bool) {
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
		return s.focus.setPin(answer.Choice, s.focus.linkedOf(answer.Choice)), true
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

// rootOf resolves a path to the repository root that holds it, through
// the cache. The walk is the tracker's own, so it must not run under the
// lock the cache is guarded by.
func (t *focusTracker) rootOf(path string) string {
	dir := filepath.Dir(path)
	t.mu.Lock()
	cached, ok := t.cache[dir]
	t.mu.Unlock()
	if ok {
		return cached
	}
	root, linked := repositoryRootOf(path)
	t.mu.Lock()
	t.cache[dir] = root
	if root != "" {
		t.roots[root] = linked
	}
	t.mu.Unlock()
	return root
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
	for _, path := range targets.Targets() {
		if focus, moved := s.focus.touch(path, s.opts.WorkingDir); moved {
			s.publishFocus(owner, focus)
		}
	}
	if roots, tied := s.focus.contenders(); tied {
		s.askFocus(s.jobCtx, roots)
	}
}

// publishFocus publishes a focus the tracker moved, beside the call that
// moved it.
//
// The revision is the call's own: the row is staged and committed in one
// transaction, so a client that reads the live state when it sees the
// tool.call already reads the focus the call set.
func (s *Session) publishFocus(owner *callOwner, focus Focus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner.sealed {
		return
	}
	tx := s.liveTxLocked()
	tx.stage(func(state *LiveState) {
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
	if s.Decider() == nil || !s.focus.claimQuestion(roots) {
		return
	}
	go func() {
		focus, ok := s.resolveFocus(ctx, roots)
		s.focus.releaseQuestion(ok)
		if !ok {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return
		}
		tx := s.liveTxLocked()
		tx.stage(func(state *LiveState) {
			state.Focus = &LiveFocus{Root: focus.Root, Linked: focus.Linked}
		})
		tx.commitLocked()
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
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Focus{}, false
	}
	root, linked := repositoryRootOf(abs)
	if root == "" {
		return Focus{}, false
	}
	focus := s.focus.setPin(root, linked)
	s.publishFocusRow(focus)
	return focus, true
}

// publishFocusRow publishes the focus as a revision of its own, outside
// any call. A person's change and a cleared pin take this path; a call's
// own touch publishes beside the call.
func (s *Session) publishFocusRow(focus Focus) {
	s.mu.Lock()
	defer s.mu.Unlock()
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

// ClearFocus drops a pin, so the derivation follows the session's own
// calls again.
//
// The focus goes with the pin: a row left pointing at the pinned
// repository would say the session works there, when what the person
// asked for is the derivation's own answer.
func (s *Session) ClearFocus() Focus {
	s.focus.clearPin()
	focus := s.focus.abandonPin()
	s.publishFocusRow(focus)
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
