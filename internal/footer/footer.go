package footer

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The footer's segments, one implementation every door reads: the built-in
// chrome and the fullscreen client's own footer draw the same state the
// same way. Plain text in theme-token foregrounds — the powerline look
// lives with the plugins that opt into it.

// footerCacheDropBelow is the footer width under which the cache rate
// drops: the first thing to go.
const footerCacheDropBelow = 55

// FooterLeft is what the session talks to: the model with its reasoning
// level, the branch with the worktree's markers, and the working
// directory. A footer too narrow for all three drops the directory first
// and the model last — the model is the line's point.
func FooterLeft(state client.State) []protocol.Segment {
	var segs []protocol.Segment
	if dir := state.Session.WorkingDir; dir != "" {
		segs = append(segs, footerSegment(filepath.Base(dir), "muted", 0))
	}
	if git := state.Git; git != nil && git.Branch != "" {
		segs = append(segs, footerSegment(git.Branch+gitMarkers(*git), "muted", 1))
	}
	model := state.Model.Chat
	if model == "" {
		model = "no model"
	}
	if level := state.Model.Reasoning; level != "" {
		model += " · " + level
	}
	segs = append(segs, footerSegment(model, "accent", 3))
	return segs
}

// gitMarkers says how the worktree differs from its branch: untracked,
// staged and unstaged paths, then commits ahead of and behind the upstream.
func gitMarkers(git client.Git) string {
	var b strings.Builder
	for _, marker := range []struct {
		on   bool
		text string
	}{
		{git.Untracked > 0, "?"},
		{git.Staged > 0, "+"},
		{git.Unstaged > 0, "!"},
		{git.Ahead > 0, fmt.Sprintf("↑%d", git.Ahead)},
		{git.Behind > 0, fmt.Sprintf("↓%d", git.Behind)},
	} {
		if marker.on {
			b.WriteString(marker.text)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return " " + b.String()
}

// FooterRight is what the session spends and runs: the job chip, the
// usage, the cache rate and the context fill.
func FooterRight(state client.State) []protocol.Segment {
	var segs []protocol.Segment
	if text, warn, ok := client.JobChip(state); ok {
		tone := "muted"
		if warn {
			tone = "warn"
		}
		segs = append(segs, footerSegment(text, tone, 3))
	}
	segs = append(segs, footerSegment(fmt.Sprintf("↑%s ↓%s", client.Tokens(state.Usage.Input), client.Tokens(state.Usage.Output)), "muted", 1))
	if last := state.LastRequest; last != nil && last.CacheRead != nil && *last.CacheRead > 0 {
		cache := footerSegment(fmt.Sprintf("cache %.0f%%", 100*state.CacheHitRate()), "muted", 0)
		cache.DropBelow = footerCacheDropBelow
		segs = append(segs, cache)
	}
	if context, ok := contextSegment(state); ok {
		segs = append(segs, context)
	}
	return segs
}

// contextSegment says how full the context is: the tokens against the
// window and the fill they leave. A count that is a compaction's estimate
// rather than a request's report is marked "~" and set in italics, so the
// person reads it as the guess it is.
func contextSegment(state client.State) (protocol.Segment, bool) {
	limit := state.Context.Limit
	if limit <= 0 {
		return protocol.Segment{}, false
	}
	if state.Context.InputTokens == nil {
		return footerSegment("ctx "+client.Tokens(limit), "muted", 2), true
	}
	mark := ""
	if state.Context.Estimated {
		mark = "~"
	}
	text := fmt.Sprintf("ctx %s%s/%s %s%.0f%%", mark, client.Tokens(*state.Context.InputTokens), client.Tokens(limit), mark, state.ContextPercent())
	segment := footerSegment(text, "muted", 2)
	segment.Italic = state.Context.Estimated
	return segment, true
}

// footerSegment is one footer segment: plain text in a token foreground.
// A background left unset stays a zero color, since an empty token
// encodes as "" and a client refuses to read one.
func footerSegment(text, tone string, priority int) protocol.Segment {
	return protocol.Segment{Text: sanitize.Line(text), Fg: protocol.ColorToken(tone), Priority: priority}
}
