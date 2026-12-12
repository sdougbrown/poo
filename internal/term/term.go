// Package term owns what a command asks of the input a person types on: whether there is a
// terminal on the other end of it, how to read a line without echoing what was typed, and how
// to read the terminal's own answers raw.
//
// One owner, because the alternative is two: a mode check on the file and an isatty call
// disagree on a character device that is not a tty, and a command that asks one while the repl
// asks the other behaves differently on the same input. The hidden read is here for the same
// reason, and so is raw mode. It is the terminal's own echo and line discipline that are turned
// off, so they belong beside the question that says there is a terminal.
package term

import (
	"errors"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// descriptor is the descriptor behind f, for the calls x/term makes.
//
// A file that names no descriptor has none, which is what an in-memory buffer
// is.
func descriptor(f any) (int, bool) {
	file, ok := f.(interface{ Fd() uintptr })
	if !ok {
		return 0, false
	}
	return int(file.Fd()), true
}

// IsTerminal reports whether the file behind f is a terminal.
func IsTerminal(f any) bool {
	fd, ok := descriptor(f)
	if !ok {
		return false
	}
	return term.IsTerminal(fd)
}

// MakeRaw puts the terminal behind f in raw mode, so what it answers arrives
// byte by byte and unechoed, and returns the call that puts it back. The
// restore reports its error: a terminal that cannot be put back leaves the
// person with a broken line discipline, and saying nothing would leave them
// to guess why.
func MakeRaw(f any) (restore func() error, err error) {
	fd, ok := descriptor(f)
	if !ok {
		return nil, errors.New("term: the input names no descriptor, so nothing is a terminal")
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() error { return term.Restore(fd, state) }, nil
}

// ReadPassword reads a line from the terminal behind f without echoing it.
func ReadPassword(f any) (string, error) {
	fd, ok := descriptor(f)
	if !ok {
		return "", errors.New("term: the input names no descriptor, so nothing is a terminal")
	}
	hidden, err := term.ReadPassword(fd)
	if err != nil {
		return "", err
	}
	return string(hidden), nil
}

// InTmux reports whether the terminal runs inside tmux.
func InTmux(getenv func(string) string) bool {
	return getenv("TMUX") != ""
}

// Clipboard is the sequence that puts text on the system clipboard: OSC 52,
// the one clipboard write both front doors send.
//
// tmux keeps the sequence for itself unless passthrough is on, so inside tmux
// it is wrapped for tmux to hand to the terminal outside. A tmux without
// allow-passthrough drops it, which is why the tui's docs ask for the setting.
func Clipboard(text string, tmux bool) string {
	seq := ansi.SetSystemClipboard(text)
	if !tmux {
		return seq
	}
	return ansi.TmuxPassthrough(seq)
}
