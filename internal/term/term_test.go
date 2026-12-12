package term

import (
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// TestClipboardWrapsForTmux covers the one clipboard sequence both doors
// write: OSC 52 as it is, and inside tmux wrapped for passthrough so tmux
// hands it to the terminal outside instead of keeping it.
func TestClipboardWrapsForTmux(t *testing.T) {
	for _, tc := range []struct {
		name string
		tmux bool
		want string
	}{
		{"outside tmux", false, ansi.SetSystemClipboard("hi")},
		{"inside tmux", true, ansi.TmuxPassthrough(ansi.SetSystemClipboard("hi"))},
	} {
		if got := Clipboard("hi", tc.tmux); got != tc.want {
			t.Errorf("%s: wrote %q, want %q", tc.name, got, tc.want)
		}
	}
}
