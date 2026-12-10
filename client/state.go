package client

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/sdougbrown/poo/wire/protocol"
)

// State is one session as a client draws it: the wire's live-state snapshot
// plus the few facts only a client knows.
//
// The snapshot is embedded, so a field the server publishes reads the same in
// a State as it does on the wire, and a fitted snapshot keeps the shape the
// server fit it to. The client adds what the server's state cannot carry: the
// directory the session works in, the repository found there, and the catalog
// the connection listed once.
//
// The host assembles a State from a pulled snapshot and the facts it holds —
// State{LiveState: snapshot}, then ApplyGit and ApplyCatalog — and derives
// everything it renders from the result.
type State struct {
	protocol.LiveState
	// Roles are the model roles the session answers with. The snapshot's
	// model row names the chat model alone, so the decider and compaction
	// roles read what the session's open and the configure answers named —
	// the same facts the repl keeps beside its state.
	Roles protocol.ModelRoles `json:"roles,omitempty"`
	// Git is the repository state of the session's working directory — the
	// snapshot's session.working_dir — and nil when the client has no
	// repository to report.
	Git *Git `json:"git,omitempty"`
	// Catalog is what the connection's catalog says about each model, by the
	// name the wire uses.
	Catalog map[string]CatalogEntry `json:"catalog,omitempty"`
}

// Git is the repository state a client shows beside the session.
//
// A session that works in a repository other than the one it was opened in
// carries the branch of the one it works in: the client reads the focus
// root and gives its repository facts to this row.
type Git struct {
	// Branch is the checked-out branch, and empty for a detached head.
	Branch string `json:"branch,omitempty"`
	// Ahead and Behind count the commits the branch is from its upstream.
	Ahead  int `json:"ahead,omitempty"`
	Behind int `json:"behind,omitempty"`
	// Untracked, Staged and Unstaged count the worktree's paths in each
	// state.
	Untracked int `json:"untracked,omitempty"`
	Staged    int `json:"staged,omitempty"`
	Unstaged  int `json:"unstaged,omitempty"`
}

// CatalogEntry is what a client needs about one model: what the session can
// run it for, how its reasoning is controlled, and how large a prompt it
// takes.
//
// The catalog answers what the session could run, where the snapshot's model
// row answers what it runs now: a client offering another model, or a level
// for it, reads the model it would switch to — and the switch is only legal
// for a model that serves the chat operation, so the entry carries that
// eligibility beside the limits a prompt needs.
type CatalogEntry struct {
	// Ops are the operations the model serves. A model that does not serve
	// the chat operation is not a candidate for model.select: the server
	// refuses the switch.
	Ops []string `json:"ops,omitempty"`
	// ReasoningMode is how the model's reasoning is controlled: none, toggle,
	// effort or budget.
	ReasoningMode string `json:"reasoning_mode,omitempty"`
	// ReasoningLevels are the levels the model accepts, lowest first, and
	// empty for a model its control alone sets.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	// InputLimit is the largest prompt the endpoint accepts, and 0 when the
	// context window is the only limit.
	InputLimit int `json:"input_limit,omitempty"`
	// ContextLimit is the model's context window, which bounds the prompt
	// with the input limit: a prompt the model accepts still has to fit the
	// window the endpoint serves it in.
	ContextLimit int `json:"context_limit,omitempty"`
}

// RepoDir is the directory the session's repository is the one to read:
// the focus root when it works in another repository, and its own working
// directory otherwise.
//
// One definition, because three surfaces draw one row from it. The footer
// names the folder and branch, and the repl and the view host read the
// repository; a surface that decided this for itself could pair one
// repository's folder with another's branch.
func (s State) RepoDir() string {
	if s.Focus != nil && s.Focus.Root != "" {
		return s.Focus.Root
	}
	return s.Session.WorkingDir
}

// ApplyGit sets the repository state the client read for the session's
// directory.
//
// A client with no repository to report leaves State.Git nil rather than
// applying an empty Git: no repository and a clean one are different answers,
// and a client draws them differently.
func (s *State) ApplyGit(git Git) {
	s.Git = &git
}

// ApplyCatalog folds a models/list result into the catalog.
//
// A listing most often arrives once, but the catalog can change during a
// session — a re-probe republishes it, and a later listing replaces the
// earlier one. The entries' level lists are copied rather than shared with
// the result: the state outlives the answer it was built from.
func (s *State) ApplyCatalog(catalog protocol.ModelsResult) {
	entries := make(map[string]CatalogEntry, len(catalog.Models))
	for _, model := range catalog.Models {
		entries[model.Name] = CatalogEntry{
			Ops:             slices.Clone(model.Ops),
			ReasoningMode:   model.ReasoningMode,
			ReasoningLevels: slices.Clone(model.ReasoningLevels),
			InputLimit:      model.InputLimit,
			ContextLimit:    model.ContextLimit,
		}
	}
	s.Catalog = entries
}

// CacheHitRate is the share of the last main-run request's input the endpoint
// served from its cache, from 0 to 1.
//
// The rate is the current run's, not the session's: the usage totals sum every
// request the session has made, run, job and compaction alike, and a rate over
// those totals would move with work the run in front of the user never sent.
// The snapshot's last_request is the last main-run request's own report, which
// is the one a rate describes.
//
// A state that has sent no request yet, or whose request reported no input,
// answers 0: there is no share to take, and a client draws zero as a request
// that read no cache rather than as an unknown.
func (s State) CacheHitRate() float64 {
	last := s.LastRequest
	if last == nil || last.Input == nil || last.CacheRead == nil || *last.Input <= 0 {
		return 0
	}
	return float64(*last.CacheRead) / float64(*last.Input)
}

// ContextPercent is how full the session's context is, from 0 to 100.
//
// The count is the current run's, like the cache rate: the input the last
// main-run request reported, over the largest prompt the session may send. A
// state with no report yet, or with no limit to measure against, answers 0.
func (s State) ContextPercent() float64 {
	if s.Context.InputTokens == nil || s.Context.Limit <= 0 {
		return 0
	}
	return 100 * float64(*s.Context.InputTokens) / float64(s.Context.Limit)
}

// MarshalJSON encodes a State as the snapshot's own document plus the
// client-only fields.
//
// The embedded snapshot carries a MarshalJSON of its own, to encode the fitted
// form Fit measured, and an embedded method is promoted: without this one a
// State would encode as the wire document and drop what only the client knows.
// A state decoded from a wire response carries no form, so this re-encodes the
// plain full document rather than the fitted one; the fitted shape survives
// only as the field data it set (the counts, the truncation mark, the nil
// collections).
func (s State) MarshalJSON() ([]byte, error) {
	snapshot, err := json.Marshal(s.LiveState)
	if err != nil {
		return nil, err
	}
	own, err := json.Marshal(struct {
		Roles   protocol.ModelRoles     `json:"roles,omitempty"`
		Git     *Git                    `json:"git,omitempty"`
		Catalog map[string]CatalogEntry `json:"catalog,omitempty"`
	}{Roles: s.Roles, Git: s.Git, Catalog: s.Catalog})
	if err != nil {
		return nil, err
	}
	document := map[string]json.RawMessage{}
	for _, part := range [][]byte{snapshot, own} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(part, &fields); err != nil {
			return nil, err
		}
		maps.Copy(document, fields)
	}
	return json.Marshal(document)
}
