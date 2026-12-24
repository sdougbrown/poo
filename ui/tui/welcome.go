package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// welcome is what the frame draws where the header goes while the
// conversation has not started: the mark, the build and the profile beside
// the keys, so an opened client reads as poo's own before the first
// turn fills the screen.
//
// It is the client's own, and only while the transcript is empty: a session
// whose history is drawn shows no welcome. It yields the header's position
// to a host that renders the slot — a UI plugin owns its chrome — and turns
// off after the first turn; neither path needs a line of wire or host code.
//
// A build the handshake named none of draws without a version, and an
// unnamed profile is left out: the welcome draws only what it knows.
type welcome struct {
	// build names the binary the handshake announced, as "poo v1.2.3".
	build string
	// profile names the profile the session was opened under, empty when
	// none was named.
	profile string
	// mark is the brand's style: the theme's accent.
	mark lipgloss.Style
	// ink is the facts' style: the theme's muted foreground.
	ink lipgloss.Style
}

// welcomeOf reads the welcome's facts from what the session holds: the
// handshake's build, and the profile open() resolved — the client's own
// option, or the handshake's default when it named none. A build whose
// name is the brand's own, or empty, reads as the version alone: the row
// would otherwise say poo twice. The strings go through the one filter
// untrusted text draws with, and lose any line breaks a name carried: the
// welcome draws fixed rows, and its height is part of the frame's
// arithmetic.
func welcomeOf(sess *session) welcome {
	name, version := sanitize.Line(sess.init.Build.Name), sanitize.Line(sess.init.Build.Version)
	// A release's version arrives with its own v, as v0.27.5; a bare one
	// is given the same v, so the row reads one way whatever the source.
	if version != "" && !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	switch {
	case name == "poo" || name == "":
		name = version
	case version != "":
		name += " " + version
	}
	return welcome{build: name, profile: sanitize.Line(sess.openedProfile)}
}

// setTheme restyles the welcome from the theme's tokens.
func (w *welcome) setTheme(theme protocol.Theme) {
	w.mark = tokenStyle(theme.Tokens, "accent")
	w.ink = tokenStyle(theme.Tokens, "muted")
}

// lines renders the welcome: the brand beside the build, the facts under
// it, and two lines of keys. The rows are cut to the width, so a long build
// or profile name cannot push the frame past the terminal's columns.
func (w welcome) lines(width int) []string {
	if width <= 0 {
		return nil
	}
	cut := func(s string) string { return ansi.Truncate(s, width, "…") }
	brand := w.mark.Render("◆ poo")
	if w.build != "" {
		brand += "  " + w.ink.Render(w.build)
	}
	var facts []string
	if w.profile != "" {
		facts = append(facts, "profile "+w.profile)
	}
	return []string{
		cut(brand),
		cut(w.ink.Render(strings.Join(facts, " · "))),
		"",
		cut(w.ink.Render("Type a prompt and press enter; / for commands.")),
		cut(w.ink.Render("Ctrl-P palette · Shift-Tab reasoning · /help commands")),
	}
}
