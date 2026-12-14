// Package sessionhint renders the line a terminal interface prints on exit
// so a person can find the session again and resume it.
package sessionhint

import (
	"fmt"
	"strings"
)

// Resume renders the exit line for a session. door is the command that
// opened the session ("poo repl" or "poo tui"), id the session id, name
// the session's name (empty when unnamed), and dir the directory the
// session works in (empty when unknown).
func Resume(door, id, name, dir string) string {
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
	if dir != "" {
		b.WriteString(" --working-dir ")
		b.WriteString(shellQuote(dir))
	}
	return b.String()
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
