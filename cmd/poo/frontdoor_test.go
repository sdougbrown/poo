package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/ui/tui"
)

// TestTheUIFollowsTheSettings covers the ui a bare invocation
// launches: the settings' name wins, and the binary's default covers
// everything else.
func TestTheUIFollowsTheSettings(t *testing.T) {
	settings := &config.Settings{Version: 1}
	name, err := pickUI(settings, defaultUI, frontDoors)
	if err != nil {
		t.Fatalf("the default ui was refused: %v", err)
	}
	if name != "repl" {
		t.Errorf("the default ui is %q, want repl", name)
	}

	settings.UI = "repl"
	if name, _ := pickUI(settings, defaultUI, frontDoors); name != "repl" {
		t.Errorf("the settings' ui is %q, want repl", name)
	}
}

func TestFrontDoorTransportConflict(t *testing.T) {
	t.Setenv("POO_SETTINGS", filepath.Join(t.TempDir(), "missing.yaml"))
	code, stderr := runCLI(t, "--standalone", "--attach")
	if code != 2 || !strings.Contains(stderr, "--standalone conflicts") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
}

func TestFrontDoorAttachment(t *testing.T) {
	path, _ := startTestServer(t)
	dir := filepath.Dir(path)
	settings := filepath.Join(dir, "client.yaml")
	t.Setenv("POO_SETTINGS", settings)
	t.Setenv("POO_SERVER", "")
	old := runTUI
	t.Cleanup(func() { runTUI = old })
	for _, tc := range []struct {
		args           []string
		socket         string
		attached       bool
		resume, notice string
	}{
		{[]string{"--attach", "--resume", "session-id"}, path, true, "session-id", ""},
		{[]string{"--server", path}, path, true, "", ""},
		{[]string{"--standalone"}, path, false, "", ""},
		{nil, path, true, "", ""},
		{nil, filepath.Join(dir, "missing"), false, "", "poo: server not running; starting standalone"},
	} {
		body := fmt.Sprintf("version: 1\nui: tui\nserver: {auto_attach: true, socket: %q}\n", tc.socket)
		if err := os.WriteFile(settings, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		var got *tui.Options
		runTUI = func(opts tui.Options) int { got = &opts; return 0 }
		code, stderr := runCLI(t, tc.args...)
		if code != 0 || strings.TrimSpace(stderr) != tc.notice || got == nil || got.Attached != tc.attached || got.ResumeID != tc.resume {
			t.Errorf("%+v: exit %d, stderr %q, launch %+v", tc, code, stderr, got)
		}
	}
}

func TestContinueChecksStrictSettingsBeforeChoosingUI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"ui":"ghost","future_flag":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stderr := runCLI(t, "-c", "--settings", path, "--strict-settings")
	if code != usageExitCode || !strings.Contains(stderr, "unknown_field") || !strings.Contains(stderr, "future_flag") {
		t.Fatalf("want strict settings refusal before UI selection, got exit %d: %s", code, stderr)
	}
}

// TestAnUnknownUIIsRefused covers a settings file that names an interface
// the binary does not link: the refusal lists what it offers.
func TestAnUnknownUIIsRefused(t *testing.T) {
	settings := &config.Settings{Version: 1, UI: "ghost"}
	_, err := pickUI(settings, defaultUI, frontDoors)
	if err == nil {
		t.Fatal("an unknown ui was picked")
	}
	if !strings.Contains(err.Error(), "repl") {
		t.Errorf("the refusal does not name what the binary offers: %v", err)
	}
}

// TestTheUIReadsTheSettingsTheCommandResolves covers the bare
// invocation's settings resolution: the project's file decides the
// interface, an environment file that is not there is a refusal, and a
// settings file that fails to load is one too.
func TestTheUIReadsTheSettingsTheCommandResolves(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the project directory: %v", err)
	}
	settings := filepath.Join(project, ".poo", "settings.json")
	if err := os.WriteFile(settings, []byte(`{"version":1,"ui":"ghost"}`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	t.Chdir(project)
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(project, "no-config"))

	if code := runUI(); code != 2 {
		t.Errorf("an unknown ui exited %d, want 2", code)
	}

	// The refusal names the missing environment file: a run that
	// fell through to the project's settings would refuse with the
	// door's name instead.
	missing := filepath.Join(project, "missing.json")
	t.Setenv("POO_SETTINGS", missing)
	t.Chdir(project)
	code, stderr := runCLI(t)
	if code != 2 {
		t.Errorf("a missing environment file exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "missing.json") {
		t.Errorf("the refusal does not name the missing environment file: %q", stderr)
	}

	broken := filepath.Join(project, "broken.json")
	if err := os.WriteFile(broken, []byte(`{"version":1,"sesssion":true}`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	t.Setenv("POO_SETTINGS", broken)
	if code := runUI(); code != 2 {
		t.Errorf("a bad settings file exited %d, want 2", code)
	}
}

// TestACommandReadsTheProjectSettings covers the discovery wiring every
// non-door command shares: a project settings file a command's directory
// holds is the settings the command runs under, without --settings or
// the environment naming it.
func TestACommandReadsTheProjectSettings(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the project directory: %v", err)
	}
	// A key the settings do not have is the observable: the command
	// that loaded the discovered file refuses it, and a command that
	// never found it runs on the defaults.
	if err := os.WriteFile(filepath.Join(project, ".poo", "settings.json"),
		[]byte(`{"version":1,"sesssion":true}`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	t.Chdir(project)
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(project, "no-config"))

	code, stderr := runCLI(t, "models")
	if code != 2 {
		t.Errorf("the command exited %d, want 2 for the discovered settings' refusal", code)
	}
	if !strings.Contains(stderr, "sesssion") {
		t.Errorf("the refusal does not name the discovered file's key: %q", stderr)
	}
}

// TestAStandaloneArgumentIsRefused covers the mistyped invocation: a
// word where a flag belongs is a refusal, not a session on the
// defaults with the word ignored.
func TestAStandaloneArgumentIsRefused(t *testing.T) {
	code, stderr := runCLI(t, "serve", "garbage", "--ephemeral")
	if code != 2 {
		t.Errorf("poo serve exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "unexpected argument") {
		t.Errorf("the refusal does not name the argument: %q", stderr)
	}

	code, stderr = runCLI(t, "repl", "garbage")
	if code != 2 {
		t.Errorf("poo repl exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "unexpected argument") {
		t.Errorf("the refusal does not name the argument: %q", stderr)
	}
}

// TestAFrontDoorIsADeclaredCommand covers the doors: each carries its own
// command, so the declaration and the launch read one entry.
func TestAFrontDoorIsADeclaredCommand(t *testing.T) {
	app := pooApp(io.Discard)
	for door := range frontDoors {
		if app.Find(door) == nil {
			t.Errorf("the front door %q is not a declared command", door)
		}
	}
	if _, ok := frontDoors[defaultUI]; !ok {
		t.Errorf("the default ui %q is not one of the front doors", defaultUI)
	}
}

// TestABareInvocationHandsTheSettingsToTheInterface covers the argv a bare
// invocation dispatches: the settings file the command resolved reaches the
// interface, so the session it opens reads what it read.
func TestABareInvocationHandsTheSettingsToTheInterface(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		explicit bool
		extra    []string
		want     []string
	}{
		{name: "the settings were found", path: "/project/.poo/settings.yaml", want: []string{"repl", "--settings", "/project/.poo/settings.yaml"}},
		{name: "no settings were found", path: "", want: []string{"repl"}},
		{
			name:     "the line names the settings file",
			path:     "/project/.poo/settings.yaml",
			explicit: true,
			extra:    []string{"-c", "--settings", "/mine/settings.json"},
			want:     []string{"repl", "-c", "--settings", "/mine/settings.json"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := frontDoorLine("repl", c.path, c.explicit, c.extra)
			if !slices.Equal(got, c.want) {
				t.Errorf("the argv is %q, want %q", got, c.want)
			}
		})
	}
}

// TestTheFrontDoorReadsTheFlagsOnItsLine covers where the alias's settings
// come from: the line's --settings and --working-dir are the invocation's,
// so `poo -c` reads the file they name and discovers from the directory
// they name, not from the one this process runs in.
//
// Every spelling the repl's parser accepts says the same thing here, and a
// relative directory discovers from where it resolves: the project's file
// is found from a subdirectory of it. A line that reads none of them is a
// refusal rather than a launch, so each case names the answer only its own
// resolution produces: the project's session mode, the user's, or the pinned
// file's bad key.
func TestTheFrontDoorReadsTheFlagsOnItsLine(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.MkdirAll(filepath.Join(project, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the project directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(project, ".poo", "settings.json"),
		[]byte(`{"version":1,"ui":"repl","session":{"mode":"ephemeral"}}`), 0o644); err != nil {
		t.Fatalf("writing the project's settings: %v", err)
	}
	// The user's settings are the answer a run that never finds the
	// project's gives, so a regression here is a refusal that names the
	// wrong file instead of a repl that starts.
	userConfig := filepath.Join(base, "config")
	if err := os.MkdirAll(filepath.Join(userConfig, "poo"), 0o755); err != nil {
		t.Fatalf("writing the user's config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(userConfig, "poo", "settings.json"),
		[]byte(`{"version":1,"ui":"repl"}`), 0o644); err != nil {
		t.Fatalf("writing the user's settings: %v", err)
	}
	pinned := filepath.Join(base, "pinned.json")
	if err := os.WriteFile(pinned, []byte(`{"version":1,"sesssion":true}`), 0o644); err != nil {
		t.Fatalf("writing the pinned settings: %v", err)
	}
	// The broken project's settings are the discovery a run that finds
	// them fails on: the conflict must refuse before they load.
	brokenProject := filepath.Join(base, "broken-project")
	if err := os.MkdirAll(filepath.Join(brokenProject, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the broken project directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(brokenProject, ".poo", "settings.json"),
		[]byte(`{"version":1,"sesssion":true}`), 0o644); err != nil {
		t.Fatalf("writing the broken project's settings: %v", err)
	}
	sub := filepath.Join(project, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("writing the project's subdirectory: %v", err)
	}
	elsewhere := t.TempDir()

	cases := []struct {
		name          string
		cwd           string
		args          []string
		want          string
		wantPrefix    string
		notWantPrefix string
	}{
		{
			name: "the working directory the line names",
			args: []string{"-c", "--working-dir", project},
			want: "session.mode",
		},
		{
			name: "a single-dash working directory",
			args: []string{"-c", "-working-dir", project},
			want: "session.mode",
		},
		{
			name: "a single-dash working directory with an equals sign",
			args: []string{"-c", "-working-dir=" + project},
			want: "session.mode",
		},
		{
			name: "a relative working directory discovers from where it resolves",
			cwd:  sub,
			args: []string{"-c", "--working-dir", "."},
			want: "session.mode",
		},
		{
			name: "the settings file the line names",
			args: []string{"-c", "--settings", pinned},
			want: "sesssion",
		},
		{
			name: "a single-dash settings file",
			args: []string{"-c", "-settings", pinned},
			want: "sesssion",
		},
		{
			// The alias's own settings resolution: a line that names a
			// settings file that will not load is the front door's to
			// report, not the repl's: the front door resolves the line's
			// own --settings before the repl runs, so the refusal carries
			// the front door's prefix, not the repl's.
			name:          "the alias's own settings resolution",
			args:          []string{"-c", "--settings", pinned},
			want:          "sesssion",
			wantPrefix:    "poo: ",
			notWantPrefix: "poo repl: ",
		},
		{
			// A line the repl cannot parse is the repl's to report: the
			// front door dispatches it as it stands, and the no-settings
			// argv is pinned by TestTheContinueAliasIsTheFrontDoor.
			name: "a line the repl refuses is the repl's to report",
			cwd:  project,
			args: []string{"-c", "--modle", "x"},
			want: "modle",
		},
		{
			// The flags conflict before the settings resolve: a line that
			// names a settings file that will not load is still refused
			// for the conflict, under the front door's prefix, not the
			// settings error.
			name:          "the conflict refuses before the settings resolve",
			args:          []string{"-c", "--resume", "s1", "--continue", "--settings", pinned},
			want:          "alternatives",
			wantPrefix:    "poo: ",
			notWantPrefix: "poo repl: ",
		},
		{
			// The same refusal when the discovery is what would fail: the
			// project's settings will not load, and the conflict still
			// refuses first, under the front door's prefix.
			name:          "the conflict refuses before the discovered settings resolve",
			cwd:           brokenProject,
			args:          []string{"-c", "--resume", "s1", "--continue"},
			want:          "alternatives",
			wantPrefix:    "poo: ",
			notWantPrefix: "poo repl: ",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cwd := c.cwd
			if cwd == "" {
				cwd = elsewhere
			}
			t.Chdir(cwd)
			t.Setenv("POO_SETTINGS", "")
			t.Setenv("XDG_CONFIG_HOME", userConfig)

			code, stderr := runCLI(t, c.args...)
			if code != 2 {
				t.Errorf("poo %q exited %d, want 2", c.args, code)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("poo %q refused with %q, want it to name %q", c.args, stderr, c.want)
			}
			if c.wantPrefix != "" && !strings.Contains(stderr, c.wantPrefix) {
				t.Errorf("poo %q refused with %q, want the prefix %q", c.args, stderr, c.wantPrefix)
			}
			if c.notWantPrefix != "" && strings.Contains(stderr, c.notWantPrefix) {
				t.Errorf("poo %q refused with %q, want the prefix %q to be absent", c.args, stderr, c.notWantPrefix)
			}
		})
	}
}

// TestTheAliasFollowsTheSettingsUI covers the alias's dispatch: `poo -c` is the
// settings' interface with the continue flag, so a settings file that names the
// fullscreen interface reopens the session there, and a name the binary does
// not link is refused the way a bare invocation refuses it.
func TestTheAliasFollowsTheSettingsUI(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.MkdirAll(filepath.Join(project, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the project directory: %v", err)
	}
	sessionDir := filepath.Join(base, "sessions")
	recordSession(t, sessionDir, "s-ui", project, time.Now())
	settings := filepath.Join(project, ".poo", "settings.json")
	write := func(ui string) {
		t.Helper()
		body := `{"version":1,"ui":"` + ui + `","session":{"dir":"` + sessionDir + `"}}`
		if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
			t.Fatalf("writing the project's settings: %v", err)
		}
	}
	t.Chdir(project)
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(project, "no-config"))

	var launched *tui.Options
	restore := runTUI
	runTUI = func(opts tui.Options) int {
		launched = &opts
		return 0
	}
	t.Cleanup(func() { runTUI = restore })

	// The settings name the fullscreen interface: the alias launches it with
	// the session --continue picked out of the store.
	write("tui")
	code, stderr := runCLI(t, "-c")
	if code != 0 {
		t.Fatalf("poo -c exited %d: %s", code, stderr)
	}
	if launched == nil {
		t.Fatal("the settings' ui was not launched")
	}
	if launched.ResumeID != "s-ui" {
		t.Errorf("the interface reopens %q, want s-ui", launched.ResumeID)
	}
	if !slices.Contains(launched.ServerArgs, "serve") {
		t.Errorf("the interface's server argv is %q, want the serve subcommand", launched.ServerArgs)
	}

	// A name the binary does not link is refused for both, and the door is
	// not launched on the way to the refusal.
	write("ghost")
	launched = nil
	code, stderr = runCLI(t, "-c")
	if code != 2 {
		t.Errorf("poo -c with an unknown ui exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "no ui") {
		t.Errorf("the refusal is %q, want it to name the missing ui", stderr)
	}
	if launched != nil {
		t.Error("a refused ui still launched an interface")
	}
}

// TestABareInvocationLaunchesTheTUI covers a bare `poo` under ui: tui: the
// settings' interface is the fullscreen one, with no session to reopen.
func TestABareInvocationLaunchesTheTUI(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the project directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(project, ".poo", "settings.json"),
		[]byte(`{"version":1,"ui":"tui"}`), 0o644); err != nil {
		t.Fatalf("writing the project's settings: %v", err)
	}
	t.Chdir(project)
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(project, "no-config"))

	var launched *tui.Options
	restore := runTUI
	runTUI = func(opts tui.Options) int {
		launched = &opts
		return 0
	}
	t.Cleanup(func() { runTUI = restore })

	if code := runUI(); code != 0 {
		t.Fatalf("the bare invocation exited %d", code)
	}
	if launched == nil {
		t.Fatal("the bare invocation did not launch the settings' interface")
	}
	if launched.ResumeID != "" {
		t.Errorf("a bare invocation reopens %q, want a new session", launched.ResumeID)
	}
	if !slices.Contains(launched.ServerArgs, "serve") {
		t.Errorf("the interface's server argv is %q, want the serve subcommand", launched.ServerArgs)
	}
}

// TestTheAliasContinuesTheLoggedSessionUnderTheTUIDoor covers the end of the
// alias's path: the session a line continues is the one on disk, handed to the
// fullscreen interface to load. What the interface does with it — replaying the
// history before the first prompt and sending the next one to the same session
// — is the interface's own test.
func TestTheAliasContinuesTheLoggedSessionUnderTheTUIDoor(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.MkdirAll(filepath.Join(project, ".poo"), 0o755); err != nil {
		t.Fatalf("writing the project directory: %v", err)
	}
	sessionDir := filepath.Join(base, "sessions")
	recordSession(t, sessionDir, "s-logged", project, time.Now())
	if err := os.WriteFile(filepath.Join(project, ".poo", "settings.json"),
		[]byte(`{"version":1,"ui":"tui","session":{"dir":"`+sessionDir+`"}}`), 0o644); err != nil {
		t.Fatalf("writing the project's settings: %v", err)
	}
	t.Chdir(project)
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(project, "no-config"))

	var launched *tui.Options
	restore := runTUI
	runTUI = func(opts tui.Options) int {
		launched = &opts
		return 0
	}
	t.Cleanup(func() { runTUI = restore })

	code, stderr := runCLI(t, "--resume", "s-logged")
	if code != 0 {
		t.Fatalf("poo --resume exited %d: %s", code, stderr)
	}
	if launched == nil || launched.ResumeID != "s-logged" {
		t.Fatalf("the interface was launched with %+v, want the logged session", launched)
	}
}

// TestTheContinueAliasIsTheFrontDoor covers `poo -c`, `poo --continue`
// and `poo --resume <id>`: they launch the front door with the rest of the
// line, so a short invocation is the repl with the flags that reopen a
// session. A leading flag that is not one of them keeps the behaviour it
// has.
//
// The line is also where the front door's own settings come from, so the
// test reads them the way the launch does: the words parsed by the repl's
// own parser, and the argv the interface is started with.
func TestTheContinueAliasIsTheFrontDoor(t *testing.T) {
	cases := []struct {
		name string
		args []string
		door bool
		// parsed is whether the repl's parser read the line at all: one
		// it refuses is dispatched as it stands.
		parsed bool
		// settings and dir are what the line's words name for the
		// settings file and the working directory.
		settings string
		dir      string
		// argv is the line a parsed line starts the interface with,
		// beside the settings file the command resolved. A refused line
		// goes to the repl as it stands, which
		// TestTheFrontDoorReadsTheFlagsOnItsLine covers end to end.
		argv []string
		// ui is the interface the settings name, repl when the case leaves
		// it empty.
		ui string
	}{
		{
			name:   "the shorthand",
			args:   []string{"-c"},
			parsed: true,
			argv:   []string{"repl", "--settings", "/project/settings.yaml", "-c"},
			door:   true,
		},
		{
			// The settings' ui chooses the door the line launches, so the
			// same words reach the fullscreen interface.
			name:   "the settings name the fullscreen interface",
			args:   []string{"-c"},
			parsed: true,
			ui:     "tui",
			argv:   []string{"tui", "--settings", "/project/settings.yaml", "-c"},
			door:   true,
		},
		{
			name:   "the long flag with the repl's flags after it",
			args:   []string{"--continue", "--working-dir", "/work"},
			parsed: true,
			dir:    "/work",
			argv:   []string{"repl", "--settings", "/project/settings.yaml", "--continue", "--working-dir", "/work"},
			door:   true,
		},
		{
			name:     "resume names the session and keeps its own settings",
			args:     []string{"--resume", "s1", "--settings", "/mine/settings.json"},
			parsed:   true,
			settings: "/mine/settings.json",
			argv:     []string{"repl", "--resume", "s1", "--settings", "/mine/settings.json"},
			door:     true,
		},
		{
			name:     "the settings spelled with an equals sign",
			args:     []string{"-c", "--settings=/mine/settings.json"},
			parsed:   true,
			settings: "/mine/settings.json",
			argv:     []string{"repl", "-c", "--settings=/mine/settings.json"},
			door:     true,
		},
		{
			name:   "a single-dash long flag is the flag it spells",
			args:   []string{"-c", "-working-dir", "/work"},
			parsed: true,
			dir:    "/work",
			argv:   []string{"repl", "--settings", "/project/settings.yaml", "-c", "-working-dir", "/work"},
			door:   true,
		},
		{
			name:     "a single-dash settings file with an equals sign",
			args:     []string{"-c", "-settings=/mine/settings.json"},
			parsed:   true,
			settings: "/mine/settings.json",
			argv:     []string{"repl", "-c", "-settings=/mine/settings.json"},
			door:     true,
		},
		{
			// The words after the terminator are positionals, and the
			// repl takes none: the line is refused and goes to the
			// repl as it stands. The terminator's own contract — the
			// words are the prompt, even spelled like the run's flags —
			// is TestThePrintPromptAfterTheTerminator's.
			name: "the words after the terminator are positionals the repl refuses",
			args: []string{"--continue", "--", "--settings", "/mine/settings.json"},
			door: true,
		},
		{
			name: "the print alias is not the front door",
			args: []string{"--print", "hello"},
			door: false,
		},
		{
			name: "a flag no alias names keeps its behaviour",
			args: []string{"--ephemeral"},
			door: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			extra, door := frontDoorAlias(c.args)
			if door != c.door {
				t.Fatalf("frontDoorAlias(%q) is the front door: %t, want %t", c.args, door, c.door)
			}
			if !door {
				return
			}
			o, parsed := frontDoorOptions(extra)
			if parsed != c.parsed {
				t.Fatalf("the repl parsed %q: %t, want %t", extra, parsed, c.parsed)
			}
			if o.settingsFile != c.settings || o.workingDir != c.dir {
				t.Errorf("the line %q names the settings %q in %q, want %q in %q",
					extra, o.settingsFile, o.workingDir, c.settings, c.dir)
			}
			if !parsed {
				return
			}
			ui := c.ui
			if ui == "" {
				ui = "repl"
			}
			if got := frontDoorLine(ui, "/project/settings.yaml", o.settingsFile != "", extra); !slices.Equal(got, c.argv) {
				t.Errorf("the argv is %q, want %q", got, c.argv)
			}
		})
	}
}

func TestFrontDoorEqualsTransportAlias(t *testing.T) {
	extra, ok := frontDoorAlias([]string{"--server=/tmp/poo.sock"})
	if !ok {
		t.Fatal("frontDoorAlias rejected --server=/tmp/poo.sock")
	}
	o, parsed := frontDoorOptions(extra)
	if !parsed || !o.attach || o.server != "/tmp/poo.sock" || o.transportConflict() != nil {
		t.Fatalf("parsed=%t opts=%+v conflict=%v", parsed, o, o.transportConflict())
	}

	emptyExtra, ok := frontDoorAlias([]string{"--server="})
	if !ok {
		t.Fatal("frontDoorAlias rejected --server=")
	}
	emptyOpts, parsed := frontDoorOptions(emptyExtra)
	if !parsed || emptyOpts.transportConflict() == nil {
		t.Fatalf("expected empty --server= conflict, got parsed=%t conflict=%v", parsed, emptyOpts.transportConflict())
	}
}
