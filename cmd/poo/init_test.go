package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/auth"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/ui/tui"
)

const opencodeModel = "opencode/glm-5.3"

var starterNames = []string{"settings.yaml", "roles.yaml", "profiles.yaml"}

// initHome is an unconfigured machine with an OpenCode credential, a Linux
// host and the named programs on PATH.
func initHome(t *testing.T, onPath ...string) string {
	t.Helper()
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	t.Chdir(t.TempDir())
	storeCredential(t, auth.Opencode, auth.Credential{Kind: auth.KindAPIKey, Key: "oc-key"})
	previousPath, previousOS := lookPath, hostOS
	t.Cleanup(func() { lookPath, hostOS = previousPath, previousOS })
	hostOS = "linux"
	lookPath = func(name string) (string, error) {
		if slices.Contains(onPath, name) {
			return "/usr/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}
	dir, err := config.UserConfigDir()
	if err != nil {
		t.Fatalf("the user config directory is not resolvable here: %v", err)
	}
	return dir
}

// atTerminal makes the piped input count as a terminal's.
func atTerminal(t *testing.T) {
	t.Helper()
	previous := interactive
	interactive = func() bool { return true }
	t.Cleanup(func() { interactive = previous })
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// checkStarter holds a written configuration to what a session needs: it
// loads strictly, and the launch roles resolve under the default profile
// and under the example one.
func checkStarter(t *testing.T, dir, chat string) *config.Settings {
	t.Helper()
	path := filepath.Join(dir, "settings.yaml")
	settings, err := config.LoadStrict(path)
	if err != nil {
		t.Fatalf("the written settings do not load: %v", err)
	}
	for _, profileName := range []string{"code", "coder"} {
		info, err := resolveStarterRole(path, profileName, catalog.RoleChat)
		if err != nil {
			t.Fatalf("roles.chat does not resolve under %s: %v", profileName, err)
		}
		if info.Name != chat {
			t.Errorf("the chat role under %s is %q, want %q", profileName, info.Name, chat)
		}
	}
	return settings
}

// checkBuilds builds the runtime a session would, under the profile: the
// load alone does not say the askers and the executor can be assembled.
func checkBuilds(t *testing.T, settings *config.Settings, profileName string) {
	t.Helper()
	opts := pooOptions(settings, config.Overrides{Profile: profileName}, t.TempDir()).BuildOptions()
	if _, err := config.Build(opts); err != nil {
		t.Fatalf("a session cannot be built under %s: %v", profileName, err)
	}
}

func TestInitWritesEveryPosture(t *testing.T) {
	for _, tc := range []struct {
		name, posture, unmatched string
		onPath                   []string
		sandbox, tripwire        bool
		protected                int
	}{
		{name: "balanced", posture: "balanced", unmatched: "allow", onPath: []string{"bwrap"}, tripwire: true},
		{name: "careful with bwrap", posture: "careful", unmatched: "ask", onPath: []string{"bwrap"}, sandbox: true, protected: 4},
		{name: "careful without bwrap", posture: "careful", unmatched: "ask", protected: 4},
		{name: "yolo", posture: "yolo", unmatched: "allow", onPath: []string{"bwrap"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := initHome(t, tc.onPath...)
			code, stderr := runCLI(t, "init", "--yes", "--model", opencodeModel, "--posture", tc.posture)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			settings := checkStarter(t, dir, opencodeModel)
			body := readFileString(t, filepath.Join(dir, "settings.yaml"))
			for want, present := range map[string]bool{
				"unmatched: " + tc.unmatched: true,
				"rm -rf":                     tc.tripwire,
				"executor: bwrap":            tc.sandbox,
				"fallback: deny":             tc.posture == "careful",
				"askers:":                    false,
			} {
				if strings.Contains(body, want) != present {
					t.Errorf("settings.yaml holds %q = %v, want %v:\n%s", want, !present, present, body)
				}
			}
			if got := len(settings.Tools.ProtectedPaths); got != tc.protected {
				t.Errorf("protected paths = %d, want %d", got, tc.protected)
			}
			if tc.protected > 0 {
				guard, err := protect.Compile(settings.Tools.ProtectedPaths)
				if err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{"~/.ssh/id", "~/proj/.env", "~/proj/sub/.env.local"} {
					path = strings.Replace(path, "~", os.Getenv("HOME"), 1)
					if !guard.Match(path) {
						t.Errorf("%s is not protected", path)
					}
				}
			}
			// The sandbox needs a host that can create one.
			if !tc.sandbox {
				checkBuilds(t, settings, "code")
				checkBuilds(t, settings, "coder")
			}
		})
	}
}

func TestInitDeclinesTheSandbox(t *testing.T) {
	dir := initHome(t, "bwrap")
	atTerminal(t)
	withStdin(t, "n\n")
	code, stderr := runCLI(t, "init", "--model", opencodeModel, "--ui", "repl", "--posture", "careful")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if body := readFileString(t, filepath.Join(dir, "settings.yaml")); strings.Contains(body, "executor: bwrap") {
		t.Errorf("the sandbox was declined and written anyway:\n%s", body)
	}
}

func TestInitWithADeciderNamesTheAskers(t *testing.T) {
	dir := initHome(t)
	storeCredential(t, auth.Typesafe, auth.Credential{Kind: auth.KindAPIKey, Key: "ts-key"})
	atTerminal(t)
	withStdin(t, "1\n")
	code, stderr := runCLI(t, "init", "--model", opencodeModel, "--ui", "tui", "--posture", "balanced")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	settings := checkStarter(t, dir, opencodeModel)
	if !slices.Equal(settings.Permission.Askers, []string{"decide", "wire"}) {
		t.Errorf("askers = %v, want decide then wire", settings.Permission.Askers)
	}
	decider, err := resolveStarterRole(filepath.Join(dir, "settings.yaml"), "coder", catalog.RoleDecider)
	if err != nil || !strings.HasPrefix(decider.Name, "typesafe/") {
		t.Errorf("decider = %q, %v, want the TypeSafe model picked", decider.Name, err)
	}
	checkBuilds(t, settings, "coder")
}

func TestInitWithALocalEndpoint(t *testing.T) {
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		authorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen3:8b","max_model_len":8192},{"id":"org/gemma:latest"}]}`))
	}))
	defer server.Close()
	previous := localClient
	localClient = server.Client()
	t.Cleanup(func() { localClient = previous })

	for _, tc := range []struct {
		name, base, keyEnv, answers, chat, header string
		limit                                     int
	}{
		{name: "picked without advertised window", base: server.URL + "/v1/", keyEnv: "LOCAL_KEY", answers: "1\n\n", chat: "local/org/gemma:latest", header: "Bearer secret", limit: 131072},
		{name: "picked with advertised max_model_len", base: server.URL + "/v1/", keyEnv: "LOCAL_KEY", answers: "2\n\n", chat: "local/qwen3:8b", header: "Bearer secret", limit: 8192},
		{name: "typed when the list is unreadable", base: server.URL + "/nothing", answers: "my-model\n4096\n", chat: "local/my-model", limit: 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := initHome(t)
			atTerminal(t)
			t.Setenv("LOCAL_KEY", "secret")
			authorization = ""
			withStdin(t, "2\n"+tc.base+"\n"+tc.keyEnv+"\n"+tc.answers)
			code, stderr := runCLI(t, "init", "--ui", "tui", "--posture", "balanced")
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			settings := checkStarter(t, dir, tc.chat)
			if got := settings.Models[tc.chat].ContextLimit; got != tc.limit {
				t.Errorf("context limit = %d, want %d", got, tc.limit)
			}
			if got := settings.Endpoints["local"].APIKeyEnv; got != tc.keyEnv {
				t.Errorf("api_key_env = %q, want %q", got, tc.keyEnv)
			}
			if authorization != tc.header {
				t.Errorf("the probe sent %q, want %q", authorization, tc.header)
			}
			checkBuilds(t, settings, "code")
		})
	}
}

func TestInitWithClaudeAgent(t *testing.T) {
	fakeName := "fakeclaude"
	if runtime.GOOS == "windows" {
		fakeName += ".exe"
	}
	fakeCLI := filepath.Join(t.TempDir(), fakeName)
	build := exec.Command("go", "build", "-o", fakeCLI, "../../provider/claudeagent/testdata/fakeclaude")
	build.Env = os.Environ()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building fakeclaude: %v\n%s", err, out)
	}
	for name, tc := range map[string]struct {
		args          []string
		answers, chat string
	}{
		"the default": {answers: "3\n\n", chat: "claude-agent/sonnet"},
		"opus":        {answers: "3\n2\n", chat: "claude-agent/opus"},
		"--model":     {args: []string{"--model", "claude-agent/opus"}, chat: "claude-agent/opus"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := initHome(t, "claude")
			// Point the probe at the test fixture CLI so it never calls a
			// real local claude binary.
			t.Setenv(config.EnvClaudePath, fakeCLI)
			t.Setenv("FAKE_CLAUDE_STATE", t.TempDir())
			t.Setenv("FAKE_CLAUDE_CONTEXT", "123456")
			atTerminal(t)
			withStdin(t, tc.answers)
			code, stderr := runCLI(t, append([]string{"init", "--ui", "tui", "--posture", "balanced"}, tc.args...)...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			path := filepath.Join(dir, "settings.yaml")
			settings, err := config.LoadStrict(path)
			if err != nil {
				t.Fatalf("the written settings do not load: %v", err)
			}
			if got := settings.Endpoints["claude-agent"].Command; got != "claude" {
				t.Errorf("command = %q, want claude", got)
			}
			if len(settings.Models) != 0 {
				t.Errorf("models = %v, want empty so the CLI probe supplies model metadata", settings.Models)
			}
			for _, profileName := range []string{"code", "coder"} {
				resolution, err := settings.ResolveLaunchRoles(config.Overrides{}, profileName)
				if err != nil {
					t.Fatalf("ResolveLaunchRoles(%s): %v", profileName, err)
				}
				if got := resolution.Roles[catalog.RoleChat]; got != tc.chat {
					t.Errorf("roles.chat under %s = %q, want %q", profileName, got, tc.chat)
				}
				checkBuilds(t, settings, profileName)
			}
		})
	}
}

func TestInitRefusesToOverwriteWithoutForce(t *testing.T) {
	collisions := append(config.SettingsFileNames(), starterRolesName, starterProfilesName)
	for _, existing := range collisions {
		t.Run(existing, func(t *testing.T) {
			dir := initHome(t)
			path := filepath.Join(dir, existing)
			const operators = "version: 1\n"
			if err := os.WriteFile(path, []byte(operators), 0o644); err != nil {
				t.Fatal(err)
			}
			code, stderr := runCLI(t, "init", "--yes", "--model", opencodeModel)
			if code != operationalExitCode || !strings.Contains(stderr, path) {
				t.Fatalf("exit %d: %s, want a refusal naming %s", code, stderr, path)
			}
			for _, name := range starterNames {
				if _, err := os.Stat(filepath.Join(dir, name)); name != existing && !os.IsNotExist(err) {
					t.Errorf("a refused init left %s behind", name)
				}
			}
			if body := readFileString(t, path); body != operators {
				t.Errorf("%s now holds %q", existing, body)
			}

			code, stderr = runCLI(t, "init", "--yes", "--force", "--model", opencodeModel)
			if code != 0 {
				t.Fatalf("--force exit %d: %s", code, stderr)
			}
			checkStarter(t, dir, opencodeModel)
			found, err := config.FindSettings("", t.TempDir())
			if err != nil || found != filepath.Join(dir, "settings.yaml") {
				t.Errorf("discovery finds %q, %v, want the new settings.yaml", found, err)
			}
			if existing == "settings.json" {
				if body := readFileString(t, path+".bak"); body != operators {
					t.Errorf("the backup holds %q, want the old settings", body)
				}
			}
		})
	}
}

func TestWriteStarterForceKeepsSettingsJSONOnFailure(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, config.SettingsFileName)
	const operators = `{"version":1}`
	if err := os.WriteFile(oldPath, []byte(operators), 0o644); err != nil {
		t.Fatal(err)
	}
	// Block profiles.yaml with a directory so the forced write fails partway.
	if err := os.Mkdir(filepath.Join(dir, starterProfilesName), 0o755); err != nil {
		t.Fatal(err)
	}
	s := starter{model: opencodeModel, ui: "tui", posture: postureBalanced}
	if _, _, err := writeStarter(dir, s.files(), true); err == nil {
		t.Fatal("writeStarter succeeded despite directory at profiles.yaml")
	}
	if got := readFileString(t, oldPath); got != operators {
		t.Errorf("settings.json holds %q, want original intact", got)
	}
	if _, err := os.Stat(oldPath + ".bak"); !os.IsNotExist(err) {
		t.Errorf("failed forced write created settings.json.bak: %v", err)
	}
}

func TestWriteStarterNonForceRemovesFailedFile(t *testing.T) {
	dir := t.TempDir()
	previous := writeFileString
	t.Cleanup(func() { writeFileString = previous })
	calls := 0
	writeFileString = func(file *os.File, body string) (int, error) {
		calls++
		if calls == 2 {
			return 0, errors.New("simulated disk full")
		}
		return file.WriteString(body)
	}
	s := starter{model: opencodeModel, ui: "tui", posture: postureBalanced}
	if _, _, err := writeStarter(dir, s.files(), false); err == nil {
		t.Fatal("writeStarter succeeded despite simulated write error")
	}
	for _, name := range starterNames {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("failed non-force write left %s behind", name)
		}
	}
}

func TestInitDryRunWritesNothing(t *testing.T) {
	dir := initHome(t)
	before, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	code, stderr, stdout := runCLIWithStdout(t, "init", "--yes", "--dry-run", "--model", opencodeModel)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, name := range starterNames {
		if !strings.Contains(stdout, "--- "+filepath.Join(dir, name)+" ---\n") {
			t.Errorf("stdout has no header for %s:\n%s", name, stdout)
		}
	}
	after, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Errorf("a dry run changed the directory: %v", after)
	}
}

func TestInitDerivesUIFromFrontDoors(t *testing.T) {
	saved := frontDoors
	t.Cleanup(func() { frontDoors = saved })
	frontDoors = map[string]func(io.Writer) *clicontract.Command{
		"repl": replCommand,
	}

	dir := initHome(t)
	code, stderr := runCLI(t, "init", "--yes", "--ui", "tui")
	if code == 0 || !strings.Contains(stderr, "repl") {
		t.Fatalf("unlinked --ui tui: exit %d, stderr %q, want refusal naming repl", code, stderr)
	}

	code, stderr = runCLI(t, "init", "--yes")
	if code != 0 {
		t.Fatalf("--yes with repl-only frontDoors: exit %d: %s", code, stderr)
	}
	settings := checkStarter(t, dir, "opencode-anthropic/claude-haiku-5-5")
	if settings.UI != "repl" {
		t.Errorf("settings.UI = %q, want repl", settings.UI)
	}
}

func TestInitYesTakesTheDefaults(t *testing.T) {
	dir := initHome(t)
	code, stderr := runCLI(t, "init", "--yes")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	settings := checkStarter(t, dir, "opencode-anthropic/claude-haiku-5-5")
	body := readFileString(t, filepath.Join(dir, "settings.yaml"))
	if settings.UI != "tui" || !strings.Contains(body, "Posture: balanced") {
		t.Errorf("ui %q, want tui and balanced:\n%s", settings.UI, body)
	}
}

func TestInitRefusesBadArguments(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no terminal":   {[]string{"init"}, "--yes"},
		"posture":       {[]string{"init", "--yes", "--posture", "reckless"}, "reckless"},
		"ui":            {[]string{"init", "--yes", "--ui", "gui"}, "gui"},
		"unknown model": {[]string{"init", "--yes", "--model", "nowhere/nothing"}, "nowhere/nothing"},
		"settings flag": {[]string{"init", "--yes", "--settings", "x.yaml"}, "--settings"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := initHome(t)
			withStdin(t, "")
			code, stderr := runCLI(t, tc.args...)
			if code == 0 || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d: %q, want a refusal naming %q", code, stderr, tc.want)
			}
			if _, err := os.Stat(filepath.Join(dir, "settings.yaml")); !os.IsNotExist(err) {
				t.Errorf("a refused init wrote settings")
			}
		})
	}
}

func TestInitYesWithoutACredentialNamesLogin(t *testing.T) {
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	code, stderr := runCLI(t, "init", "--yes")
	if code == 0 || !strings.Contains(stderr, "poo login") {
		t.Errorf("exit %d: %q, want a refusal naming poo login", code, stderr)
	}
}

func TestTheInitFlagsReachTheOptions(t *testing.T) {
	inv, err := clicontract.Parse(pooApp(io.Discard), []string{"init", "--posture", "yolo", "--ui", "repl", "--model", "m", "--dry-run", "--force", "--yes"})
	if err != nil {
		t.Fatalf("parsing init's flags: %v", err)
	}
	var got initOptions
	got.bind(inv)
	if want := (initOptions{posture: "yolo", ui: "repl", model: "m", dryRun: true, force: true, yes: true}); got != want {
		t.Errorf("options = %+v, want %+v", got, want)
	}
}

// TestTheFirstRunOpensTheChosenInterface covers the reload after the
// welcome flow: the interface is the one the new settings name, not the
// default the empty settings before them resolved to.
func TestTheFirstRunOpensTheChosenInterface(t *testing.T) {
	dir := initHome(t)
	atTerminal(t)
	t.Setenv("POO_SERVER", "")
	var launched *tui.Options
	previous := runTUI
	runTUI = func(opts tui.Options) int { launched = &opts; return 0 }
	t.Cleanup(func() { runTUI = previous })
	withStdin(t, "1\n1\n1\n1\n")

	code, stderr := runCLI(t)
	if code != 0 || launched == nil {
		t.Fatalf("exit %d, tui launched = %v: %s", code, launched != nil, stderr)
	}
	if body := readFileString(t, filepath.Join(dir, "settings.yaml")); !strings.Contains(body, "ui: tui") {
		t.Errorf("settings = %q, want ui: tui", body)
	}
}
