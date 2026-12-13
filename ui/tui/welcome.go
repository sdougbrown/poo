package tui

import (
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

// welcome is what the frame draws where the header goes while the
// conversation has not started: the mark, the build and the profile beside
// one line of keys, so an opened client reads as poo's own before the first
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
// option, or the handshake's default when it named none.
func welcomeOf(sess *session) welcome {
	name := sess.init.Build.Name
	if name == "" {
		name = "poo"
	}
	if version := sess.init.Build.Version; version != "" {
		name += " v" + version
	}
	return welcome{build: name, profile: sess.openedProfile}
}

// setTheme restyles the welcome from the theme's tokens.
func (w *welcome) setTheme(theme protocol.Theme) {
	w.mark = tokenStyle(theme.Tokens, "accent")
	w.ink = tokenStyle(theme.Tokens, "muted")
}

// lines renders the welcome: the brand beside the build, the facts under
// it, and one line of keys. The facts row always draws, so the welcome's
// height does not move with what the session knows; a fact the session
// does not know is left out of it.
func (w welcome) lines(width int) []string {
	if width <= 0 {
		return nil
	}
	brand := w.mark.Render("◆ poo")
	if w.build != "" {
		brand += "  " + w.ink.Render(w.build)
	}
	var facts []string
	if w.profile != "" {
		facts = append(facts, "profile "+w.profile)
	}
	return []string{
		brand,
		w.ink.Render(strings.Join(facts, " · ")),
		"",
		w.ink.Render("Type a prompt and press enter; / for commands."),
	}
}
