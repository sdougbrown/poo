package client

import "strings"

// The origins a message the person wrote carries: one they typed, or one
// that rode a run — a steer, an interrupt, a follow-up. The record
// vocabulary's other origins — a job's, a feed's, a hook's, the session's
// notice — name work, and no door draws those as a prompt or steer.
const (
	OriginUser      = "user"
	OriginSteer     = "steer"
	OriginInterrupt = "interrupt"
	OriginFollowUp  = "follow_up"
	// OriginFeedPrefix starts a feed's origin, which carries the feed
	// instance after the prefix.
	OriginFeedPrefix = "feed:"
)

// LineKind names how a door draws a history record: the person's own
// prompt, a line that rode a run, a feed input, or not a line the person
// wrote.
type LineKind int

const (
	// LineNone is a record no door draws as the conversation.
	LineNone LineKind = iota
	// LinePrompt is a line the person typed.
	LinePrompt
	// LineSteer is a line that rode a run.
	LineSteer
	// LineFeed is a feed input. It is not the person's line; the TUI
	// draws it as a collapsed feed block.
	LineFeed
)

// LineKindOf classifies a history record's origin the way every door
// draws the scrollback, so a new origin edits this one switch. A record
// with no origin predates the origin field, and reads as the prompt it
// always did.
func LineKindOf(origin string) LineKind {
	switch origin {
	case "", OriginUser:
		return LinePrompt
	case OriginSteer, OriginInterrupt, OriginFollowUp:
		return LineSteer
	}
	if strings.HasPrefix(origin, OriginFeedPrefix) {
		return LineFeed
	}
	return LineNone
}

// IsUserLine reports whether a history record's origin is a line the person
// wrote, whatever door renders the scrollback.
func IsUserLine(origin string) bool {
	switch LineKindOf(origin) {
	case LinePrompt, LineSteer:
		return true
	}
	return false
}
