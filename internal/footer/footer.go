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

// FooterLeft is where the session works and what it talks to, a line each:
// the place — the working directory's folder and the branch with the
// worktree's markers, in the repl statusline's glyphs — above the model with
// its reasoning level. A state that knows neither a directory nor a branch has
// no place line. The place line drops the branch before the folder; the model
// line is the slot's last, the one a footer keeps when it gives up a row.
func FooterLeft(state client.State) []protocol.Line {
	var lines []protocol.Line
	if place := FooterPlace(state); len(place) > 0 {
		lines = append(lines, footerLine("left", place))
	}
	model := state.Model.Chat
	if model == "" {
		model = "no model"
	}
	if level := state.Model.Reasoning; level != "" {
		model += " · " + level
	}
	return append(lines, footerLine("left", []protocol.Segment{footerSegment(model, "accent", 3)}))
}

// FooterPlace is the place line's segments: the folder, then the branch.
// It is the shared renderer the doors that draw the place line themselves
// read, so the row's segments come from the footer's own layout instead
// of a copy of it.
func FooterPlace(state client.State) []protocol.Segment {
	var segs []protocol.Segment
	dir := state.Session.WorkingDir
	focus := state.Focus
	if focus != nil && focus.Root != "" {
		// The session works in another repository: the folder and the
		// branch are that repository's, so the row says where the work
		// is rather than where the session was opened.
		dir = focus.Root
	}
	if dir != "" {
		segs = append(segs, footerSegment("⌂ "+filepath.Base(dir), "muted", 1))
	}
	if git := state.Git; git != nil && git.Branch != "" {
		segs = append(segs, footerSegment("⎇ "+git.Branch+gitMarkers(*git), "muted", 0))
	}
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

// FooterRight is what the session spends and runs, on one line: the job
// chip, the usage, the cache rate and the context fill.
func FooterRight(state client.State) []protocol.Line {
	return []protocol.Line{footerLine("right", footerSpend(state))}
}

// footerSpend is the right line's segments.
func footerSpend(state client.State) []protocol.Segment {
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

// ContextText is the context fill's plain text, for a door that draws the
// row itself: the tokens against the window and the fill they leave, with
// the guess's mark when the count is an estimate. A state with no limit
// has no fill to report.
func ContextText(state client.State) (string, bool) {
	segment, ok := contextSegment(state)
	return segment.Text, ok
}

// footerLine is one footer line, drawn plain.
func footerLine(align string, segs []protocol.Segment) protocol.Line {
	return protocol.Line{Style: "plain", Align: align, Segments: segs}
}

// footerSegment is one footer segment: plain text in a token foreground.
// A background left unset stays a zero color, since an empty token
// encodes as "" and a client refuses to read one.
func footerSegment(text, tone string, priority int) protocol.Segment {
	return protocol.Segment{Text: sanitize.Line(text), Fg: protocol.ColorToken(tone), Priority: priority}
}
