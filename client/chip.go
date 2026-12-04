package client

import (
	"fmt"

	"github.com/sdougbrown/poo/wire/protocol"
)

// JobChip describes the state's background work for a footer to show: how
// many jobs are alive, and whether a feed wants attention — one its
// supervisor keeps restarting, or one that failed and said why. The text is
// what a footer shows for that, the second result is the tone the chip
// takes, and the third is false when there is nothing to say: no work under
// way, and no feed complaining.
func JobChip(state State) (text string, warn bool, ok bool) {
	running := 0
	for _, job := range state.Jobs {
		if JobAlive(job) {
			running++
		}
	}
	for _, feed := range state.Feeds {
		if FeedWarns(feed) {
			warn = true
		}
	}
	if running == 0 && !warn {
		return "", false, false
	}
	text = fmt.Sprintf(" bg %d ", running)
	if warn {
		text += "! "
	}
	return text, warn, true
}

// FeedWarns reports a feed the footer warns about: one its supervisor keeps
// restarting, or one that failed and says why.
func FeedWarns(feed protocol.LiveFeed) bool {
	return feed.Status == "restarting" || feed.Status == "faulted" || feed.LastError != ""
}
