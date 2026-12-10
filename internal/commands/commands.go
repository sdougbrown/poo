// Package commands is the slash-command vocabulary of both terminal interfaces.
package commands

import (
	"fmt"
	"slices"
	"strings"
)

type Door uint8

const (
	REPL Door = 1 << iota
	TUI
	both = REPL | TUI
)

type Name string

const (
	Quit     Name = "/quit"
	HelpList Name = "/help"
	Less     Name = "/less"
	Model    Name = "/model"
	Models   Name = "/models"
	Roles    Name = "/roles"
	Cancel   Name = "/cancel"
	Thinking Name = "/thinking"
	BG       Name = "/bg"
	Attach   Name = "/attach"
	CD       Name = "/cd"
)

type Command struct {
	Name Name
	// Help is the command's line in /help and in the TUI's completion.
	Help    string
	arg     string
	doors   Door
	aliases []string
}

var table = []Command{
	{Name: Quit, Help: "leave the session", doors: both, aliases: []string{"/q", "/exit"}},
	{Name: Less, Help: "read the transcript again in less", doors: REPL},
	{Name: Model, arg: "model", Help: "list or switch chat models", doors: both},
	{Name: Models, arg: "model", Help: "re-probe endpoints, then list or switch chat models", doors: both},
	{Name: Roles, arg: "role model", Help: "list the session's roles, or move one to a model", doors: REPL},
	{Name: Thinking, arg: "level", Help: "cycle or set the reasoning level (Shift+Tab cycles)", doors: both},
	{Name: Cancel, Help: "stop the running turn (Esc)", doors: both},
	{Name: BG, Help: "move the running call to a job", doors: both},
	{Name: Attach, arg: "note", Help: "upload files through tssh", doors: TUI},
	{Name: CD, arg: "dir", Help: "show or set the directory the session is working in", doors: both},
	{Name: HelpList, Help: "show this list", doors: both, aliases: []string{"/h", "?"}},
}

func (c Command) Available(door Door) bool { return c.doors&door != 0 }

// Usage is how the command is typed: its name, and its argument in brackets
// when it takes one.
func (c Command) Usage() string {
	if c.arg == "" {
		return string(c.Name)
	}
	return string(c.Name) + " [" + c.arg + "]"
}

// Offered returns the commands a door runs, in the table's order.
func Offered(door Door) []Command {
	var out []Command
	for _, entry := range table {
		if entry.Available(door) {
			out = append(out, entry)
		}
	}
	return out
}

// Resolve recognizes a bare command or a command followed by a space and an
// argument. A line that is not a command returns the zero value.
func Resolve(line string) (Command, string) {
	name, arg, hasArg := strings.Cut(line, " ")
	for _, entry := range table {
		if name == string(entry.Name) || slices.Contains(entry.aliases, name) {
			if !hasArg || entry.arg != "" {
				return entry, strings.TrimSpace(arg)
			}
			break
		}
	}
	return Command{}, ""
}

func Help(door Door) string {
	var lines []string
	for _, entry := range table {
		usage, help := entry.Usage(), entry.Help
		if !entry.Available(door) {
			switch entry.doors {
			case REPL:
				help += " (REPL only)"
			case TUI:
				help += " (TUI only)"
			}
		}
		lines = append(lines, fmt.Sprintf("%-18s%s", usage, help))
	}
	return strings.Join(lines, "\n")
}
