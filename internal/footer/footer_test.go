package footer

import (
	"testing"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// placeText joins the place line's segments, for the assertions below.
func placeText(state client.State) string {
	text := ""
	for _, seg := range FooterPlace(state) {
		if text != "" {
			text += " "
		}
		text += seg.Text
	}
	return text
}

// TestThePlaceLineDrawsTheFocusRepository covers a session working in
// another repository: the folder and the branch are that repository's,
// because that is where the work is.
func TestThePlaceLineDrawsTheFocusRepository(t *testing.T) {
	state := client.State{
		LiveState: protocol.LiveState{
			Session: protocol.LiveSession{WorkingDir: "/home/me/Code/poo"},
			Focus:   &protocol.LiveFocus{Root: "/home/me/Code/_wt/poo-focus", Linked: true},
		},
		Git: &client.Git{Branch: "worktree-focus", Ahead: 2},
	}
	got := placeText(state)
	want := "⌂ poo-focus ⎇ worktree-focus ↑2"
	if got != want {
		t.Errorf("the place line reads %q, want %q", got, want)
	}
}

// TestThePlaceLineDrawsTheSessionsOwnRepositoryWithoutAFocus covers the
// ordinary case: a session that works where it was opened reads exactly
// what it read before focus existed.
func TestThePlaceLineDrawsTheSessionsOwnRepositoryWithoutAFocus(t *testing.T) {
	state := client.State{
		LiveState: protocol.LiveState{
			Session: protocol.LiveSession{WorkingDir: "/home/me/Code/poo"},
		},
		Git: &client.Git{Branch: "main"},
	}
	got := placeText(state)
	want := "⌂ poo ⎇ main"
	if got != want {
		t.Errorf("the place line reads %q, want %q", got, want)
	}
}
