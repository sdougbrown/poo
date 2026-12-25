package commands

import (
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestBothDoorsRecognizeTheSameSlashNames(t *testing.T) {
	for _, line := range []string{"/quit", "/q", "/exit", "/detach", "/kill", "/help", "/h", "/less", "/model", "/model some model", "/models", "/models other", "/roles", "/roles decider some model", "/thinking", "/thinking high", "/cancel", "/bg", "/copy", "/compact", "/compact keep errors"} {
		r, _ := Resolve(line)
		name := string(r.Name)
		tuiOK := line != "/less" && !strings.HasPrefix(line, "/roles")
		if !r.Available(REPL) || r.Available(TUI) != tuiOK {
			t.Errorf("%q resolved to %v with the wrong availability", line, name)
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

func TestAnExtraResolvesBesideTheTable(t *testing.T) {
	extras := []Extra{{Name: "/rename", Arg: "name", Help: "rename the session"}}
	for line, want := range map[string]string{
		"/rename":               "",
		"/rename release-scout": "release-scout",
		"/rename  two words ":   "two words",
	} {
		cmd, arg := ResolveExtra(line, extras)
		if cmd.Name != "/rename" || arg != want {
			t.Errorf("%q resolved to %v %q, want /rename %q", line, cmd.Name, arg, want)
		}
	}
	cmd, _ := ResolveExtra("/rename release-scout", extras)
	if !cmd.Available(TUI) || cmd.Available(REPL) {
		t.Errorf("an extra is the TUI's: TUI %v, REPL %v", cmd.Available(TUI), cmd.Available(REPL))
	}
	if got := cmd.Usage(); got != "/rename [name]" {
		t.Errorf("usage is %q, want /rename [name]", got)
	}
	// A command that takes no argument refuses a trailing one, as the
	// table's own do.
	if cmd, _ := ResolveExtra("/ping now", []Extra{{Name: "/ping", Help: "ping"}}); cmd.Name != "" {
		t.Errorf("/ping now resolved to %v, want prompt text", cmd.Name)
	}
	// The table's own commands win the name.
	if cmd, _ := ResolveExtra("/quit", extras); cmd.Name != Quit {
		t.Errorf("/quit resolved to %v, want the table's %v", cmd.Name, Quit)
	}
}

func TestExtrasAreOfferedAndHelped(t *testing.T) {
	extras := []Extra{{Name: "/rename", Arg: "name", Help: "rename the session"}}
	var offered []string
	for _, cmd := range OfferedExtra(TUI, extras) {
		offered = append(offered, string(cmd.Name))
	}
	if !slices.Contains(offered, "/rename") {
		t.Errorf("TUI offerings omit /rename: %v", offered)
	}
	for _, cmd := range OfferedExtra(REPL, extras) {
		if cmd.Name == "/rename" {
			t.Error("the REPL offers an extra")
		}
	}
	if help := HelpExtra(TUI, extras); !strings.Contains(help, "/rename [name]") {
		t.Errorf("TUI help omits the extra:\n%s", help)
	}
	if help := HelpExtra(REPL, extras); !strings.Contains(help, "(TUI only)") {
		t.Errorf("REPL help does not mark the extra TUI-only:\n%s", help)
	}
}

func TestReservedNamesCoverTheTable(t *testing.T) {
	reserved := Reserved()
	for _, want := range []string{"/quit", "/q", "/exit", "/detach", "/kill", "/help", "/h", "?"} {
		if !slices.Contains(reserved, want) {
			t.Errorf("reserved names omit %q", want)
		}
	}
}

func TestParseExitChoice(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Name
		ok   bool
	}{
		{"d", Detach, true},
		{"DETACH", Detach, true},
		{"k", Kill, true},
		{"kill", Kill, true},
		{"c", "", true},
		{"cancel", "", true},
		{"esc", "", true},
		{"", "", true},
		{"y", "", false},
	} {
		got, ok := ParseExitChoice(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseExitChoice(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestFormatCompactResult(t *testing.T) {
	cases := []struct {
		res  protocol.CompactResult
		want string
	}{
		{protocol.CompactResult{Compacted: false, Reason: "fewer than 2 turns"}, "nothing to compact: fewer than 2 turns"},
		{protocol.CompactResult{Compacted: true, Strategy: "pointer", Form: "replace", ReplacedTurns: 3, BeforeTokens: 1000, AfterTokens: 200}, "compacted 3 turns with pointer (1000 → 200 tokens)"},
		{protocol.CompactResult{Compacted: true, Strategy: "summary", Form: "replace", ReplacedTurns: 1, BeforeTokens: 500, AfterTokens: 100}, "compacted 1 turn with summary (500 → 100 tokens)"},
		{protocol.CompactResult{Compacted: true, Strategy: "native", Form: "window", BeforeTokens: 2000, AfterTokens: 400}, "compacted window with native (2000 → 400 tokens)"},
		{protocol.CompactResult{Compacted: true, Strategy: "handoff", Form: "end", BeforeTokens: 900}, "wrote handoff handoff (900 tokens)"},
	}
	for _, tc := range cases {
		if got := FormatCompactResult(tc.res); got != tc.want {
			t.Errorf("FormatCompactResult(%+v) = %q, want %q", tc.res, got, tc.want)
		}
	}
}
