package viewhost

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The built-in chrome's slots.
const (
	slotFooterLeft  = "footer.left"
	slotFooterRight = "footer.right"
)

// cacheDropBelow is the footer width under which a client drops the cache
// segment: the least a narrow footer needs.
const cacheDropBelow = 55

// chrome renders the built-in slots from the state: where the session works
// and what it talks to on the left, what it has spent and is running on the
// right. Every value is the state's own; a field the state does not carry
// (a fitted snapshot's rows, a repository the host could not read) is left
// out rather than guessed.
func chrome(state client.State) map[string]protocol.Slot {
	return map[string]protocol.Slot{
		slotFooterLeft:  {Lines: []protocol.Line{{Style: "powerline", Align: "left", Segments: footerLeft(state)}}},
		slotFooterRight: {Lines: []protocol.Line{{Style: "powerline", Align: "right", Segments: footerRight(state)}}},
	}
}

// footerLeft is the directory, the branch and the model.
func footerLeft(state client.State) []protocol.Segment {
	var segs []protocol.Segment
	if dir := state.Session.WorkingDir; dir != "" {
		segs = append(segs, seg(" "+filepath.Base(dir)+" ", "ink", "green"))
	}
	if git := state.Git; git != nil && git.Branch != "" {
		segs = append(segs, seg(" "+git.Branch+gitMarkers(*git)+" ", "ink", "gold"))
	}
	if model := state.Model.Chat; model != "" {
		text := " " + model
		if reasoning := state.Model.Reasoning; reasoning != "" {
			text += " · " + reasoning
		}
		segs = append(segs, seg(text+" ", "fg", "raised"))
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
	segs = append(segs, seg(" ↑"+tokens(usage.Input)+" ↓"+tokens(usage.Output)+" ", "muted", "raised"))
	if last := state.LastRequest; last != nil && last.CacheRead != nil && *last.CacheRead > 0 {
		cache := seg(fmt.Sprintf(" cache %.0f%% ", 100*state.CacheHitRate()), "muted", "raised")
		cache.DropBelow = cacheDropBelow
		segs = append(segs, cache)
	}
	if context, ok := contextSegment(state); ok {
		segs = append(segs, context)
	}
	return segs
}

// jobChip counts the jobs still alive, and takes the warning tone when a
// feed is between attempts or has faulted: a feed the person relies on has
// stopped delivering.
func jobChip(state client.State) (protocol.Segment, bool) {
	running := 0
	for _, job := range state.Jobs {
		if client.JobAlive(job) {
			running++
		}
	}
	warn := false
	for _, feed := range state.Feeds {
		if feed.Status == "restarting" || feed.Status == "faulted" {
			warn = true
		}
	}
	if running == 0 && !warn {
		return protocol.Segment{}, false
	}
	text := fmt.Sprintf(" bg %d ", running)
	if warn {
		return seg(text+"! ", "ink", "warn"), true
	}
	return seg(text, "muted", "raised"), true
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
		return seg(" ctx "+tokens(limit)+" ", "ink", "green"), true
	}
	mark := ""
	if state.Context.Estimated {
		mark = "~"
	}
	text := fmt.Sprintf(" ctx %s%s/%s %s%.0f%% ", mark, tokens(*state.Context.InputTokens), tokens(limit), mark, state.ContextPercent())
	segment := seg(text, "ink", "green")
	segment.Italic = state.Context.Estimated
	return segment, true
}

// seg builds a segment with theme-token colors and sanitized text.
func seg(text, fg, bg string) protocol.Segment {
	return protocol.Segment{Text: sanitize(text), Fg: protocol.ColorToken(fg), Bg: protocol.ColorToken(bg)}
}

// tokens writes a token count the way a footer has room for: 950, 1.2k, 34k,
// 1.5M.
func tokens(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	case n < 1_000_000:
		return fmt.Sprintf("%dk", n/1000)
	case n < 10_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	return fmt.Sprintf("%dM", n/1_000_000)
}

// sanitize removes what a terminal would act on from text the state carries:
// escape sequences first, then every remaining C0 and C1 control. A path or a
// model name is data, and the client's terminal adapter is the only thing
// that emits sequences.
func sanitize(text string) string {
	var b strings.Builder
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == 0x1b && i+1 < len(runes):
			i = skipEscape(runes, i+1)
		case r == 0x9b || r == 0x9d || r == 0x90 || r == 0x98 || r == 0x9e || r == 0x9f:
			// The 8-bit introducers of CSI, OSC, DCS, SOS, PM and APC.
			i = skipSequence(runes, i+1, r == 0x9b)
		case unicode.IsControl(r):
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// skipEscape skips the sequence an ESC at i-1 introduced, and returns the
// index of its last rune.
func skipEscape(runes []rune, i int) int {
	switch runes[i] {
	case '[':
		return skipSequence(runes, i+1, true)
	case ']', 'P', 'X', '^', '_':
		return skipSequence(runes, i+1, false)
	}
	// A two-rune escape: the rune after ESC is its final.
	return i
}

// skipSequence skips a sequence's body from i, and returns the index of its
// last rune. A CSI ends at its final byte (0x40–0x7e); a string sequence ends
// at BEL, ST (ESC \) or the 8-bit ST. An unterminated one runs to the end.
func skipSequence(runes []rune, i int, csi bool) int {
	for ; i < len(runes); i++ {
		r := runes[i]
		switch {
		case csi && r >= 0x40 && r <= 0x7e:
			return i
		case !csi && (r == 0x07 || r == 0x9c):
			return i
		case !csi && r == 0x1b && i+1 < len(runes) && runes[i+1] == '\\':
			return i + 1
		}
	}
	return len(runes) - 1
}
