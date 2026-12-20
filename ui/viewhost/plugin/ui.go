package plugin

import (
	"maps"
	"path/filepath"
	"slices"
	"time"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// uiState is the part of the ui a plugin reads that the session's state and
// the view's size decide, built once for every call a pass makes.
//
// It is the contract boundary in data: what a plugin can see of a session is
// what this builds, and nothing reaches a plugin past it. Rows the server's
// state carries that could hold a tool's arguments — an ask's summary, a
// result's payload — are left out, so they never cross into plugin-rendered
// chrome.
type uiState struct {
	fields starlark.StringDict
}

// record is a struct a plugin reads by attribute: ui.git.branch.
func record(fields starlark.StringDict) *starlarkstruct.Struct {
	return starlarkstruct.FromStringDict(starlarkstruct.Default, fields)
}

// uiState builds what a pass's calls read.
//
// A collection a fitted snapshot dropped reads empty, as the conditions do,
// and a repository the host could not read is None rather than a clean one.
func (s *Session) uiState(view View) *uiState {
	state := view.State
	conditions := client.Conditions(state)
	cwd := record(starlark.StringDict{"path": starlark.String(state.Session.WorkingDir), "base": starlark.String("")})
	if dir := state.Session.WorkingDir; dir != "" {
		cwd = record(starlark.StringDict{"path": starlark.String(dir), "base": starlark.String(filepath.Base(dir))})
	}
	var focus starlark.Value = starlark.None
	if f := state.Focus; f != nil && f.Root != "" {
		focus = record(starlark.StringDict{
			"root": starlark.String(f.Root), "base": starlark.String(filepath.Base(f.Root)),
			"linked": starlark.Bool(f.Linked),
		})
	}
	run := starlark.StringDict{"active": starlark.Bool(conditions["run_active"] == true), "id": starlark.String(""), "phase": starlark.String("")}
	if state.Run != nil {
		run["id"], run["phase"] = starlark.String(state.Run.ID), starlark.String(state.Run.Phase)
	}
	levels := make([]starlark.Value, 0, len(state.Model.ReasoningLevels))
	for _, level := range state.Model.ReasoningLevels {
		levels = append(levels, starlark.String(level))
	}
	var inputTokens starlark.Value = starlark.None
	if state.Context.InputTokens != nil {
		inputTokens = starlark.MakeInt(*state.Context.InputTokens)
	}
	var git starlark.Value = starlark.None
	if g := state.Git; g != nil {
		git = record(starlark.StringDict{
			"branch": starlark.String(g.Branch), "ahead": starlark.MakeInt(g.Ahead), "behind": starlark.MakeInt(g.Behind),
			"untracked": starlark.MakeInt(g.Untracked), "staged": starlark.MakeInt(g.Staged), "unstaged": starlark.MakeInt(g.Unstaged),
		})
	}
	jobs := starlark.NewDict(len(state.Jobs))
	for _, id := range slices.Sorted(maps.Keys(state.Jobs)) {
		job := state.Jobs[id]
		_ = jobs.SetKey(starlark.String(id), record(starlark.StringDict{
			"tool": starlark.String(job.Tool), "status": starlark.String(job.Status), "started_at": starlark.String(job.StartedAt),
		}))
	}
	results := make([]starlark.Value, 0, len(state.Results))
	for _, id := range slices.Sorted(maps.Keys(state.Results)) {
		result := state.Results[id]
		results = append(results, record(starlark.StringDict{
			"origin_kind": starlark.String(result.OriginKind), "origin": starlark.String(result.Origin), "state": starlark.String(result.State),
		}))
	}
	asks := make([]starlark.Value, 0, len(state.Asks))
	for _, id := range slices.Sorted(maps.Keys(state.Asks)) {
		ask := state.Asks[id]
		asks = append(asks, record(starlark.StringDict{
			"tool": starlark.String(ask.Tool), "class": starlark.String(ask.Class), "deadline": starlark.String(ask.Deadline),
		}))
	}
	return &uiState{fields: starlark.StringDict{
		"focus":     focus,
		"siblings":  siblings(view.Siblings),
		"rev":       starlark.MakeInt64(state.Rev),
		"width":     starlark.MakeInt(view.Width),
		"height":    starlark.MakeInt(view.Height),
		"cwd":       cwd,
		"name":      starlark.String(state.Session.Name),
		"admission": starlark.String(state.Admission),
		"run":       record(run),
		"model": record(starlark.StringDict{
			"chat": starlark.String(state.Model.Chat), "reasoning": starlark.String(state.Model.Reasoning),
			"reasoning_mode": starlark.String(state.Model.ReasoningMode), "reasoning_levels": starlark.NewList(levels),
			"context_limit": starlark.MakeInt(state.Model.ContextLimit),
		}),
		"context": record(starlark.StringDict{
			"input_tokens": inputTokens, "limit": starlark.MakeInt(state.Context.Limit),
			"estimated": starlark.Bool(state.Context.Estimated), "percent": starlark.Float(state.ContextPercent()),
		}),
		"usage": record(starlark.StringDict{
			"input": starlark.MakeInt(state.Usage.Input), "output": starlark.MakeInt(state.Usage.Output),
			"cache_read": starlark.MakeInt(state.Usage.CacheRead), "cache_hit_rate": starlark.Float(state.CacheHitRate()),
		}),
		"git":     git,
		"jobs":    jobs,
		"results": starlark.NewList(results),
		"asks":    starlark.NewList(asks),
		"feeds":   feeds(state.Feeds),
	}}
}

// value is the ui one call reads: the pass's state beside the values
// published so far, frozen, so a render reads truth it cannot change.
func (u *uiState) value(s *Session) starlark.Value {
	fields := maps.Clone(u.fields)
	pub := starlark.NewDict(len(s.published))
	for _, key := range slices.Sorted(maps.Keys(s.published)) {
		_ = pub.SetKey(starlark.String(key), s.published[key])
	}
	fields["pub"] = pub
	ui := record(fields)
	ui.Freeze()
	return ui
}

// feeds projects the state's feed instances by feed name: the state keys them
// by instance, and a plugin asks for the feed it installed. A name with
// several instances reads as the one whose value is newest.
func feeds(rows map[string]protocol.LiveFeed) *starlark.Dict {
	chosen := map[string]protocol.LiveFeed{}
	for _, id := range slices.Sorted(maps.Keys(rows)) {
		row := rows[id]
		if held, ok := chosen[row.Name]; !ok || newer(row, held) {
			chosen[row.Name] = row
		}
	}
	out := starlark.NewDict(len(chosen))
	for _, name := range slices.Sorted(maps.Keys(chosen)) {
		row := chosen[name]
		var value starlark.Value = starlark.None
		if len(row.Value) > 0 {
			if decoded, err := decodeJSON(nil, row.Value); err == nil {
				value = decoded
			}
		}
		_ = out.SetKey(starlark.String(name), record(starlark.StringDict{
			"value": value, "status": starlark.String(row.Status),
			"last_error": starlark.String(row.LastError), "value_rev": starlark.MakeInt64(row.ValueRev),
		}))
	}
	return out
}

// siblings projects the other sessions on the connection: the repository each
// works in, the branch it is on, and the shape of its run.
//
// A sibling is a row, never a state: what a plugin reads is the fields below
// and nothing the other session's conversation, tool arguments or asks carry.
func siblings(rows []Sibling) *starlark.Dict {
	out := starlark.NewDict(len(rows))
	for _, row := range rows {
		var focus starlark.Value = starlark.None
		if row.Focus != "" {
			focus = record(starlark.StringDict{
				"root": starlark.String(row.Focus), "base": starlark.String(filepath.Base(row.Focus)),
				"linked": starlark.Bool(row.Linked),
			})
		}
		_ = out.SetKey(starlark.String(row.ID), record(starlark.StringDict{
			"id":        starlark.String(row.ID),
			"dir":       starlark.String(row.Dir),
			"dir_base":  starlark.String(filepath.Base(row.Dir)),
			"focus":     focus,
			"branch":    starlark.String(row.Branch),
			"run":       record(starlark.StringDict{"active": starlark.Bool(row.Run), "phase": starlark.String(row.Phase)}),
			"admission": starlark.String(row.Admission),
			"model":     starlark.String(row.Model),
		}))
	}
	return out
}

// newer reports that a feed row's value is newer than another's: a row with a
// value beats one without, and of two with values the later published wins.
func newer(row, held protocol.LiveFeed) bool {
	if len(row.Value) == 0 || len(held.Value) == 0 {
		return len(row.Value) > 0 && len(held.Value) == 0
	}
	at, errAt := time.Parse(time.RFC3339Nano, row.ValueAt)
	heldAt, errHeld := time.Parse(time.RFC3339Nano, held.ValueAt)
	if errAt != nil || errHeld != nil {
		return false
	}
	return at.After(heldAt)
}
