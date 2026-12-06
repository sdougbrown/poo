package client

// The origins a message the person wrote carries: one they typed, or one
// that rode a run — a steer, an interrupt, a follow-up. The record
// vocabulary's other origins — a job's, a feed's, a hook's, the session's
// notice — name work, and no door draws those as the conversation.
const (
	OriginUser      = "user"
	OriginSteer     = "steer"
	OriginInterrupt = "interrupt"
	OriginFollowUp  = "follow_up"
)

// LineKind names how a door draws a history record: the person's own
// prompt, a line that rode a run, or not a line the person wrote.
type LineKind int

const (
	// LineNone is a record no door draws as the conversation.
	LineNone LineKind = iota
	// LinePrompt is a line the person typed.
	LinePrompt
	// LineSteer is a line that rode a run.
	LineSteer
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
	return LineNone
}

// IsUserLine reports whether a history record's origin is a line the person
// wrote, whatever door renders the scrollback.
func IsUserLine(origin string) bool {
	return LineKindOf(origin) != LineNone
}
