package commands

import (
	"strings"
	"testing"
)

func TestBothDoorsRecognizeTheSameSlashNames(t *testing.T) {
	for _, line := range []string{"/quit", "/q", "/exit", "/help", "/h", "/less", "/model", "/model some model", "/models", "/models other", "/thinking", "/thinking high", "/cancel", "/bg"} {
		r, _ := Resolve(line)
		if !r.Available(REPL) || r.Available(TUI) != (line != "/less") {
			t.Errorf("%q resolved to %v with the wrong availability", line, r.Name)
		}
		for _, door := range []Door{REPL, TUI} {
			if !strings.Contains(Help(door), string(r.Name)) {
				t.Errorf("help for %v omits %s", door, r.Name)
			}
		}
	}
	for _, line := range []string{"/unknown", "/bg extra", "/model\tname", "/help with text"} {
		if cmd, _ := Resolve(line); cmd.Name != "" {
			t.Errorf("%q resolved to %v instead of prompt text", line, cmd.Name)
		}
	}
}
