package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/ui/repl"
	"github.com/sdougbrown/poo/ui/tui"
)

// TestTheTUIBindsTheReplsFlags covers the fullscreen door's line: it is the
// repl's flag set, so the flags that reopen a session bind, and the server argv
// the interface is handed is the serve subcommand with the flags the line
// spelled.
func TestTheTUIBindsTheReplsFlags(t *testing.T) {
	inv, err := clicontract.Parse(pooApp(io.Discard), []string{
		"tui",
		"--continue",
		"--working-dir", "/work",
		"--ephemeral",
		"--endpoint", "http://localhost:4000/v1",
		"--model-id", "test-model",
		"--context-limit", "8192",
	})
	if err != nil {
		t.Fatalf("parsing the tui's flags: %v", err)
	}
	var o replOptions
	o.bind(inv)
	if !o.cont {
		t.Error("--continue did not bind")
	}
	if o.workingDir != "/work" {
		t.Errorf("--working-dir bound %q, want /work", o.workingDir)
	}
	if !o.ephemeral {
		t.Error("--ephemeral did not bind")
	}

	argv := o.serverArgs(inv, nil)
	if len(argv) == 0 || argv[0] != repl.ServeSubcommand {
		t.Fatalf("the server argv is %q, want the serve subcommand first", argv)
	}
	for _, want := range []string{"--ephemeral", "--endpoint=", "--model-id=", "--context-limit="} {
		found := slices.ContainsFunc(argv, func(arg string) bool { return strings.HasPrefix(arg, want) })
		if !found {
			t.Errorf("the server argv %q does not carry %s", argv, want)
		}
	}
}

// TestTheDoctorStartsNothing covers poo tui --doctor: it prints the terminal
// report and exits zero, resolving no session and starting no interface — a
// --resume that names no session is not refused — and the mouse capture
// reaches the report: on by default, off only for --mouse=false.
func TestTheDoctorStartsNothing(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("POO_SETTINGS", "")
	var doctored *tui.Options
	restoreDoctor, restoreTUI := runDoctor, runTUI
	runDoctor = func(opts tui.Options) int {
		doctored = &opts
		return 0
	}
	runTUI = func(tui.Options) int {
		t.Error("--doctor started the interface")
		return 1
	}
	t.Cleanup(func() { runDoctor, runTUI = restoreDoctor, restoreTUI })

	for _, tc := range []struct {
		flags []string
		mouse bool
	}{
		{nil, true},
		{[]string{"--mouse"}, true},
		{[]string{"--mouse=false"}, false},
	} {
		doctored = nil
		args := append([]string{"tui", "--doctor", "--resume", "no-such-session"}, tc.flags...)
		code, stderr := runCLI(t, args...)
		if code != 0 {
			t.Fatalf("poo %v exited %d: %s", args, code, stderr)
		}
		if doctored == nil {
			t.Fatalf("poo %v did not print the report", args)
		}
		if doctored.Mouse != tc.mouse {
			t.Errorf("poo %v reports mouse capture %v, want %v", args, doctored.Mouse, tc.mouse)
		}
	}
}

// TestUICopyReachesTheInterface covers the ui_copy setting: the resolved
// session carries it to the fullscreen interface, and a value the schema does
// not allow is refused before the interface starts.
func TestUICopyReachesTheInterface(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		value      string
		copyScreen bool
		refused    bool
	}{
		{"source", false, false},
		{"screen", true, false},
		{"", false, false},
		{"clipboard", false, true},
	} {
		settings := filepath.Join(t.TempDir(), "settings.yaml")
		body := "version: 1\n"
		if tc.value != "" {
			body += "ui_copy: " + tc.value + "\n"
		}
		if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
			t.Fatalf("writing the settings: %v", err)
		}
		t.Setenv("POO_SETTINGS", settings)

		var started *tui.Options
		restoreTUI := runTUI
		runTUI = func(opts tui.Options) int {
			started = &opts
			return 0
		}
		code, stderr := runCLI(t, "tui", "--working-dir", t.TempDir())
		runTUI = restoreTUI
		if tc.refused {
			if code == 0 || !strings.Contains(stderr, "ui_copy") {
				t.Errorf("ui_copy %q was not refused: exit %d: %s", tc.value, code, stderr)
			}
			continue
		}
		if code != 0 {
			t.Fatalf("poo tui exited %d: %s", code, stderr)
		}
		if started == nil || started.CopyScreen != tc.copyScreen {
			t.Errorf("ui_copy %q did not reach the interface: %+v", tc.value, started)
		}
	}
}
