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
	Cancel   Name = "/cancel"
	Thinking Name = "/thinking"
	BG       Name = "/bg"
)

type Command struct {
	Name    Name
	arg     string
	help    string
	doors   Door
	aliases []string
}

var table = []Command{
	{Name: Quit, help: "leave the session", doors: both, aliases: []string{"/q", "/exit"}},
	{Name: Less, help: "read the transcript again in less", doors: REPL},
	{Name: Model, arg: "model", help: "list or switch chat models", doors: both},
	{Name: Models, arg: "model", help: "re-probe endpoints, then list or switch chat models", doors: both},
	{Name: Thinking, arg: "level", help: "cycle or set the reasoning level (Shift+Tab cycles)", doors: both},
	{Name: Cancel, help: "stop the running turn (Esc)", doors: both},
	{Name: BG, help: "move the running call to a job", doors: both},
	{Name: HelpList, help: "show this list", doors: both, aliases: []string{"/h", "?"}},
}

func (c Command) Available(door Door) bool { return c.doors&door != 0 }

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
		usage, help := string(entry.Name), entry.help
		if entry.arg != "" {
			usage += " [" + entry.arg + "]"
		}
		if !entry.Available(door) {
			help += " (REPL only)"
		}
		lines = append(lines, fmt.Sprintf("%-18s%s", usage, help))
	}
	return strings.Join(lines, "\n")
}
