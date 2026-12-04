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

// IsUserLine reports whether a history record's origin is a line the person
// wrote, whatever door renders the scrollback.
func IsUserLine(origin string) bool {
	switch origin {
	case OriginUser, OriginSteer, OriginInterrupt, OriginFollowUp:
		return true
	}
	return false
}
