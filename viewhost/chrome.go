package viewhost

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The built-in chrome's slots, read from the view surface's vocabulary.
const (
	slotFooterLeft  = protocol.SlotFooterLeft
	slotFooterRight = protocol.SlotFooterRight
)

// cacheDropBelow is the footer width under which a client drops the cache
// segment: the least a narrow footer needs.
const cacheDropBelow = 55

// chrome renders the built-in slots from the state: where the session works
// and what it talks to on the left, what it has spent and is running on the
// right. Every value is the state's own; a field the state does not carry
// (a fitted snapshot's rows, a repository the host could not read) is left
// out rather than guessed. The footer draws plain: text in theme-token
// foregrounds, the powerline look living only in the plugins that opt into
// it.
func chrome(state client.State) map[string]protocol.Slot {
	return map[string]protocol.Slot{
		slotFooterLeft:  {Lines: []protocol.Line{{Style: "plain", Align: "left", Segments: footerLeft(state)}}},
		slotFooterRight: {Lines: []protocol.Line{{Style: "plain", Align: "right", Segments: footerRight(state)}}},
	}
}

// footerLeft is the directory, the branch and the model. A footer too narrow
// for all three drops the directory first and the model last: what the
// session talks to is the line's point, and the branch says more than the
// directory it is checked out in.
func footerLeft(state client.State) []protocol.Segment {
	var segs []protocol.Segment
	if dir := state.Session.WorkingDir; dir != "" {
		segs = append(segs, seg(filepath.Base(dir), "muted", ""))
	}
	if git := state.Git; git != nil && git.Branch != "" {
		branch := seg(git.Branch+gitMarkers(*git), "muted", "")
		branch.Priority = 1
		segs = append(segs, branch)
	}
	if model := state.Model.Chat; model != "" {
		text := model
		if reasoning := state.Model.Reasoning; reasoning != "" {
			text += " · " + reasoning
		}
		chat := seg(text, "accent", "")
		chat.Priority = 2
		segs = append(segs, chat)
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

// footerRight is the job chip, the usage, the cache rate and the context.
func footerRight(state client.State) []protocol.Segment {
	var segs []protocol.Segment
	if chip, ok := jobChip(state); ok {
		segs = append(segs, chip)
	}
	usage := state.Usage
	segs = append(segs, seg("↑"+client.Tokens(usage.Input)+" ↓"+client.Tokens(usage.Output), "muted", ""))
	if last := state.LastRequest; last != nil && last.CacheRead != nil && *last.CacheRead > 0 {
		cache := seg(fmt.Sprintf("cache %.0f%%", 100*state.CacheHitRate()), "muted", "")
		cache.DropBelow = cacheDropBelow
		segs = append(segs, cache)
	}
	if context, ok := contextSegment(state); ok {
		segs = append(segs, context)
	}
	return segs
}

// jobChip is the footer's job chip: muted while the work runs, in the
// warning tone when a feed wants attention — a feed the person relies on
// has stopped delivering.
func jobChip(state client.State) (protocol.Segment, bool) {
	text, warn, ok := client.JobChip(state)
	if !ok {
		return protocol.Segment{}, false
	}
	if warn {
		return seg(text, "warn", ""), true
	}
	return seg(text, "muted", ""), true
}

// contextSegment says how full the context is. A count that is a
// compaction's estimate rather than a request's report is marked "~" and set
// in italics, so the person reads it as the guess it is.
func contextSegment(state client.State) (protocol.Segment, bool) {
	limit := state.Context.Limit
	if limit <= 0 {
		return protocol.Segment{}, false
	}
	if state.Context.InputTokens == nil {
		return seg("ctx "+client.Tokens(limit), "muted", ""), true
	}
	mark := ""
	if state.Context.Estimated {
		mark = "~"
	}
	text := fmt.Sprintf("ctx %s%s/%s %s%.0f%%", mark, client.Tokens(*state.Context.InputTokens), client.Tokens(limit), mark, state.ContextPercent())
	segment := seg(text, "muted", "")
	segment.Italic = state.Context.Estimated
	return segment, true
}

// seg builds a segment with theme-token colors and sanitized text: the one
// filter every surface draws untrusted text through, so a hardening fix to
// it is a fix to the host's chrome and the doors' transcript alike.
func seg(text, fg, bg string) protocol.Segment {
	s := protocol.Segment{Text: sanitize.Line(text), Fg: protocol.ColorToken(fg)}
	// An unset background stays a zero color: an empty token would
	// encode as "" and the client refuses to read one.
	if bg != "" {
		s.Bg = protocol.ColorToken(bg)
	}
	return s
}
