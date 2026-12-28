package client

import "testing"

// TestLineKindOfPinsTheOriginsTheDoorsDraw covers the one classifier both
// doors read: the person-typed origins read as prompts, the rode-a-run
// origins read as steers, the work origins read as nothing, and a record
// older than the origin field reads as the prompt it always did.
func TestLineKindOfPinsTheOriginsTheDoorsDraw(t *testing.T) {
	cases := []struct {
		origin string
		want   LineKind
	}{
		{OriginUser, LinePrompt},
		{OriginSteer, LineSteer},
		{OriginInterrupt, LineSteer},
		{OriginFollowUp, LineSteer},
		{"", LinePrompt},
		{"job", LineNone},
		{"feed:ticker", LineFeed},
		{"feed:git-feedback[url=https%3A%2F%2Fexample.com]", LineFeed},
		{"hook:lint", LineNone},
		{"notice", LineNone},
		{"ask", LineNone},
	}
	for _, c := range cases {
		if got := LineKindOf(c.origin); got != c.want {
			t.Errorf("LineKindOf(%q) is %d, want %d", c.origin, got, c.want)
		}
		wantUser := c.want == LinePrompt || c.want == LineSteer
		if got := IsUserLine(c.origin); got != wantUser {
			t.Errorf("IsUserLine(%q) is %v, want %v", c.origin, got, wantUser)
		}
	}
}
