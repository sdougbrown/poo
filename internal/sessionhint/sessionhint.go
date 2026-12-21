// Package sessionhint renders the line a terminal interface prints on exit
// so a person can find the session again and resume it.
package sessionhint

import (
	"fmt"
	"strings"

	"github.com/sdougbrown/poo/internal/sanitize"
)

// Resume renders the exit line for a session. door is the command that
// opened the session ("poo repl" or "poo tui"), id the session id, name
// the session's name (empty when unnamed), and dir the directory the
// session works in (empty when unknown). serverArgs are the flags the
// interface resolved; StoreFlags builds them, and the resume command
// carries them so it finds the session.
func Resume(door, id, name, dir string, serverArgs []flagValue) string {
	var b strings.Builder
	b.WriteString("session ")
	b.WriteString(id)
	if name != "" {
		fmt.Fprintf(&b, " (%s)", name)
	}
	b.WriteString(": resume with ")
	b.WriteString(door)
	b.WriteString(" --resume ")
	b.WriteString(shellQuote(id))
	for _, flag := range serverArgs {
		b.WriteString(" --")
		b.WriteString(flag.name)
		b.WriteString(" ")
		b.WriteString(shellQuote(flag.value))
	}
	if dir != "" {
		b.WriteString(" --working-dir ")
		b.WriteString(shellQuote(dir))
	}
	return b.String()
}

// StoreFlags returns the flags a resume needs to reopen the session's
// store: the settings file and the session directory, when the door
// resolved them. An empty path adds no flag.
func StoreFlags(settingsPath, sessionDir string) []flagValue {
	var out []flagValue
	if settingsPath != "" {
		out = append(out, flagValue{name: "settings", value: settingsPath})
	}
	if sessionDir != "" {
		out = append(out, flagValue{name: "session-dir", value: sessionDir})
	}
	return out
}

// flagValue is one store-selection flag carried into the resume command.
type flagValue struct {
	name  string
	value string
}

// Identity is what a door knows about the session it opened, and the
// gate and name selection both doors read. LiveName and LiveDir are the
// live state's answer; either may be empty when the state is a fitted
// form that carries the id without the field, and an empty one falls
// back to the opened session's.
type Identity struct {
	ID       string
	Mode     string
	OpenName string
	OpenDir  string
	LiveID   string
	LiveName string
	LiveDir  string
	// StoreFlags are the store-selection flags the door resolved, built
	// by StoreFlags; the printed command carries them so it finds the
	// session's store.
	StoreFlags []flagValue
}

// Exit renders the line a door prints on exit, and the empty string when
// the session has nothing a resume can open: no id, or the ephemeral
// mode. The gate and the identity selection are here once, so both doors
// print the same hint for the same session.
func Exit(door string, id Identity) string {
	if id.ID == "" || id.Mode == "ephemeral" {
		return ""
	}
	name, dir := id.OpenName, id.OpenDir
	if id.LiveID != "" {
		if id.LiveName != "" {
			name = id.LiveName
		}
		if id.LiveDir != "" {
			dir = id.LiveDir
		}
	}
	return Resume(door, id.ID, name, dir, id.StoreFlags)
}

// Reconnect renders the exit line for a detached or disconnected attached
// session so the person can reattach to it on the shared server.
func Reconnect(id, server string) string {
	cleanID := sanitize.Line(id)
	if cleanID == "" {
		return ""
	}
	transport := "--attach"
	if server != "" {
		transport = "--server " + shellQuote(sanitize.Line(server))
	}
	return fmt.Sprintf("Session %s detached; reconnect with: poo %s --resume %s", cleanID, transport, shellQuote(cleanID))
}

// shellQuote leaves a safe word bare and quotes a word a shell would split.
func shellQuote(value string) string {
	if value != "" && strings.IndexFunc(value, unsafeShellRune) < 0 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// unsafeShellRune reports whether r needs to be quoted for a shell.
func unsafeShellRune(r rune) bool {
	if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
		return false
	}
	return !strings.ContainsRune("._-/@:+", r)
}
