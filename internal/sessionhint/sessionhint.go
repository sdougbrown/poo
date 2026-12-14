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
// session works in (empty when unknown). serverArgs are the flags the
// interface started its server with; the store-selection flags among
// them are carried into the resume command so it finds the session.
func Resume(door, id, name, dir string, serverArgs []string) string {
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
	for _, flag := range storeFlags(serverArgs) {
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

// storeFlags returns the flags a resume needs to reopen the session's
// store: the settings file and the session directory, when the line
// supplied them.
func storeFlags(args []string) []flagValue {
	var out []flagValue
	for i := 0; i < len(args); i++ {
		arg := args[i]
		for _, name := range []string{"settings", "session-dir"} {
			prefix := "--" + name
			if arg == prefix && i+1 < len(args) {
				out = append(out, flagValue{name: name, value: args[i+1]})
				i++
				break
			}
			if value, ok := strings.CutPrefix(arg, prefix+"="); ok {
				out = append(out, flagValue{name: name, value: value})
				break
			}
		}
	}
	return out
}

// flagValue is one store-selection flag carried into the resume command.
type flagValue struct {
	name  string
	value string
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
