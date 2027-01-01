package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/docs"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/workspace/remote"
)

const (
	workspaceHostTestEnv    = "POO_STAGE9_HOST_TOKEN"
	workspaceHostTestSecret = "poo-workspace-host-secret-0123456789"
)

// requireWorkspaceHostContainment skips the real-host cases on a machine
// where bubblewrap cannot run its strict launch path. A provisioned lane sets
// POO_REQUIRE_CONTAINMENT to require them instead.
func requireWorkspaceHostContainment(t *testing.T) {
	t.Helper()
	if _, err := bwrap.New(bwrap.Options{}); err != nil {
		if os.Getenv("POO_REQUIRE_CONTAINMENT") != "" {
			t.Fatalf("containment is required by POO_REQUIRE_CONTAINMENT but unavailable: %v", err)
		}
		t.Skipf("skip: host containment is unavailable on this host: %v", err)
	}
}

// setHostTestEnv sets, empties or removes one environment variable for the
// test and restores the previous state.
func setHostTestEnv(t *testing.T, name, value string, present bool) {
	t.Helper()
	if present {
		t.Setenv(name, value)
		return
	}
	old, had := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("unsetting %s: %v", name, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(name, old)
			return
		}
		_ = os.Unsetenv(name)
	})
}

func writeHostTestFile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("creating %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

func hostPolicyJSON(t *testing.T, protectedPaths []string, restrict map[string]bool) string {
	t.Helper()
	document := map[string]any{}
	if protectedPaths != nil {
		document["protected_paths"] = protectedPaths
	}
	if restrict != nil {
		document["restrict"] = restrict
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshaling host policy: %v", err)
	}
	return string(raw)
}

// shortWorkspaceHostDir creates a short temporary directory for a Unix
// workspace host socket.
func shortWorkspaceHostDir(t *testing.T) string {
	t.Helper()
	for _, root := range []string{os.TempDir(), "/tmp"} {
		dir, err := os.MkdirTemp(root, "poo-ws-")
		if err != nil {
			continue
		}
		if len(filepath.Join(dir, "ws.sock")) <= 100 {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
	}
	t.Fatal("no short temporary directory for a workspace host socket")
	return ""
}

func canonicalHostRoot(t *testing.T, root string) string {
	t.Helper()
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("resolving %s: %v", root, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("resolving symlinks in %s: %v", root, err)
	}
	return resolved
}

func workspaceHostCLIArgs(listen, credentialEnv, root, policy string) []string {
	return []string{
		"workspace", "host",
		"--listen", listen,
		"--credential-env", credentialEnv,
		"--root", root,
		"--settings", policy,
	}
}

func TestWorkspaceHostCommandHelp(t *testing.T) {
	code, stderr, stdout := runCLIWithStdout(t, "workspace", "host", "--help")
	if code != 0 {
		t.Fatalf("poo workspace host --help exited %d: %s", code, stderr)
	}
	for _, want := range []string{
		"poo workspace host",
		"poo workspace host --listen ADDRESS --credential-env ENV [--root DIR] --settings FILE",
		"--listen",
		"--credential-env",
		"--root",
		"--settings",
		"--settings FILE is required",
		"only shared flag",
		"protected_paths",
		"restrict",
		"/srv/project/**/.env",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the help does not name %q:\n%s", want, stdout)
		}
	}
	for _, forbidden := range []string{
		"Global Flags",
		"--profile",
		"--model",
		"--session-dir",
		"--ephemeral",
		"--feeds-path",
		"--system-prompt",
		"--credential ",
		"--credential=",
		"--token",
		"--secret",
	} {
		if strings.Contains(stdout, forbidden) {
			t.Errorf("the help advertises %q:\n%s", forbidden, stdout)
		}
	}
	for _, invocation := range [][]string{
		{"workspace", "host", "-h"},
		{"help", "workspace", "host"},
		{"--settings", "host.yaml", "workspace", "host", "--help"},
		{"workspace", "--settings", "host.yaml", "host", "-h"},
		{"workspace", "host", "-help"},
		{"workspace", "host", "-h=true"},
		{"workspace", "host", "--help=1"},
		{"workspace", "host", "--help=true"},
		{"workspace", "host", "--ephemeral", "--help"},
		{"workspace", "host", "--ephemeral=false", "--help"},
		{"--profile", "code", "workspace", "host", "--help"},
		{"workspace", "--settings", "host.yaml", "host", "--root", ".", "--help"},
		{"--settings", "host.yaml", "help", "workspace", "host"},
		{"help", "--settings", "host.yaml", "workspace", "host"},
		{"help", "workspace", "host", "--settings", "host.yaml"},
		{"workspace", "host", "--listen", "unix:///tmp/unused.sock", "--help"},
		{"workspace", "host", "-settings", "host.yaml", "--help"},
		{"-settings", "host.yaml", "workspace", "host", "--help"},
		{"workspace", "host", "--root", "..", "--help"},
	} {
		code, stderr, other := runCLIWithStdout(t, invocation...)
		if code != 0 {
			t.Fatalf("poo %s exited %d: %s", strings.Join(invocation, " "), code, stderr)
		}
		if other != stdout {
			t.Errorf("poo %s printed different help:\n%s", strings.Join(invocation, " "), other)
		}
	}

	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{"listen value consumes help", []string{"workspace", "host", "--listen", "--help"}, 2},
		{"settings value consumes help", []string{"workspace", "host", "--settings", "--help"}, 2},
		{"profile value consumes help", []string{"workspace", "host", "--profile", "--help"}, 2},
		{"terminator hides help", []string{"workspace", "host", "--", "--help"}, 2},
		{"help false dispatches", []string{"workspace", "host", "--help=false"}, 2},
		{"help zero dispatches", []string{"workspace", "host", "--help=0"}, 2},
		{"help invalid value refused", []string{"workspace", "host", "--help=maybe"}, 2},
		{"unknown flag before help refused", []string{"workspace", "host", "--bogus", "--help"}, 2},
		{"unknown flag after help refused", []string{"workspace", "host", "--help", "--bogus"}, 2},
		{"unknown shorthand before help refused", []string{"workspace", "host", "-bogus", "--help"}, 2},
		{"help command own help", []string{"help", "workspace", "host", "--help"}, 0},
		{"workspace group help", []string{"workspace", "--help", "host"}, 0},
		{"shorthand consumes host", []string{"workspace", "-h", "host", "--help"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, other := runCLIWithStdout(t, tc.args...)
			if code != tc.wantCode {
				t.Fatalf("poo %s exited %d, want %d: %s", strings.Join(tc.args, " "), code, tc.wantCode, stderr)
			}
			if other == stdout {
				t.Errorf("poo %s printed the workspace host leaf help", strings.Join(tc.args, " "))
			}
		})
	}

	command := pooApp(io.Discard).Find("workspace host")
	if command == nil {
		t.Fatal("the app declares no workspace host command")
	}
	if command.Name != "host" {
		t.Fatalf("command name = %q, want host", command.Name)
	}
	flags := map[string]clicontract.Flag{}
	for _, flag := range command.Flags {
		flags[flag.Name] = flag
	}
	for _, name := range []string{"listen", "credential-env", "root"} {
		if _, ok := flags[name]; !ok {
			t.Errorf("workspace host declares no --%s flag", name)
		}
	}
	if len(flags) != 3 {
		t.Errorf("workspace host declares %d flags, want exactly listen, credential-env and root: %v", len(flags), flags)
	}
	if !flags["listen"].Required || !flags["credential-env"].Required {
		t.Error("--listen and --credential-env must be required")
	}
	if flags["root"].Required {
		t.Error("--root must be optional")
	}
	for name := range flags {
		switch name {
		case "listen", "credential-env", "root":
		default:
			t.Errorf("workspace host declares unexpected flag --%s", name)
		}
	}

	helpCode, helpStderr, helpStdout := runCLIWithStdout(t, "help", "workspace", "host")
	if helpCode != 0 {
		t.Fatalf("poo help workspace host exited %d: %s", helpCode, helpStderr)
	}
	for _, want := range []string{"poo workspace host", "--listen", "--credential-env", "--root", "--settings"} {
		if !strings.Contains(helpStdout, want) {
			t.Errorf("poo help workspace host does not name %q:\n%s", want, helpStdout)
		}
	}

	for _, flag := range []string{"--credential", "--token"} {
		t.Run("unknown "+flag, func(t *testing.T) {
			code, stderr, _ := runCLIWithStdout(t, "workspace", "host", flag, workspaceHostTestSecret)
			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if !strings.Contains(stderr, "unknown flag") || !strings.Contains(stderr, flag) {
				t.Errorf("stderr = %q, want an unknown flag refusal naming %s", stderr, flag)
			}
			if strings.Contains(stderr, workspaceHostTestSecret) {
				t.Errorf("the refusal echoed the credential value: %q", stderr)
			}
		})
	}
}

func TestWorkspaceHostRefusesWithoutCredentialEnv(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	policy := writeHostTestFile(t, filepath.Join(dir, "host-policy.json"),
		hostPolicyJSON(t, []string{filepath.Join(root, "secret.txt")}, nil))
	socket := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
	listen := "unix://" + socket

	t.Run("unset variable", func(t *testing.T) {
		name := "POO_STAGE9_UNSET_TOKEN"
		setHostTestEnv(t, name, "", false)
		code, stderr, stdout := runCLIWithStdout(t, workspaceHostCLIArgs(listen, name, root, policy)...)
		if code != 2 {
			t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, name) {
			t.Errorf("stderr = %q, want it to name the variable %s", stderr, name)
		}
		if strings.TrimSpace(stdout) != "" {
			t.Errorf("stdout = %q, want empty", stdout)
		}
		if _, err := os.Lstat(socket); !os.IsNotExist(err) {
			t.Errorf("socket exists after refused startup: %v", err)
		}
	})

	t.Run("empty variable", func(t *testing.T) {
		name := "POO_STAGE9_EMPTY_TOKEN"
		setHostTestEnv(t, name, "", true)
		code, stderr, _ := runCLIWithStdout(t, workspaceHostCLIArgs(listen, name, root, policy)...)
		if code != 2 {
			t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, name) {
			t.Errorf("stderr = %q, want it to name the variable %s", stderr, name)
		}
	})

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"empty name", ""},
		{"whitespace name", "   "},
		{"digit-leading name", "1BAD"},
		{"value-looking name", "bad=credential-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, stdout := runCLIWithStdout(t, workspaceHostCLIArgs(listen, tc.value, root, policy)...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
			}
			if !strings.Contains(stderr, "environment variable name") {
				t.Errorf("stderr = %q, want it to require an environment variable name", stderr)
			}
			if tc.value != "" && strings.Contains(stderr, tc.value) {
				t.Errorf("stderr echoed the refused value %q: %s", tc.value, stderr)
			}
			if strings.TrimSpace(stdout) != "" {
				t.Errorf("stdout = %q, want empty", stdout)
			}
		})
	}
}

// runWorkspaceHostRefusal runs a host command that must refuse before it
// listens, bounded in a child process. A host that starts instead of refusing
// fails the test and its cleanup kills it.
func runWorkspaceHostRefusal(t *testing.T, binary string, args, env []string) (int, []string, string) {
	t.Helper()
	process := startWorkspaceHostProcess(t, binary, args, env)
	deadline := time.After(15 * time.Second)
	for {
		select {
		case <-process.done:
			exitErr := process.waitExit(t, time.Second)
			stdoutLines, _ := process.snapshot()
			return hostProcessExitCode(exitErr), stdoutLines, process.stderrText()
		case <-process.updated:
			stdoutLines, _ := process.snapshot()
			for _, line := range stdoutLines {
				if strings.HasPrefix(line, "listening on ") {
					t.Fatalf("the host started instead of refusing: %s", line)
				}
			}
		case <-deadline:
			t.Fatalf("the host neither refused nor started within the timeout; stderr: %s", process.stderrText())
		}
	}
}

func TestWorkspaceHostRefusesUnusableCredentialValue(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	policy := writeHostTestFile(t, filepath.Join(dir, "host-policy.json"),
		hostPolicyJSON(t, []string{filepath.Join(root, "secret.txt")}, nil))
	binary := buildTheBinary(t, nil)
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"spaces only", "   "},
		{"tab only", "\t"},
		{"trailing newline", "hello-token\n"},
		{"embedded newline", "hello-token\nmore"},
		{"carriage return", "hello-token\rmore"},
		{"leading space", " hello-token"},
		{"trailing space", "hello-token "},
		{"internal space", "hello token"},
		{"internal tab", "hello\ttoken"},
		{"control character", "hello-token\x01"},
		{"delete character", "hello-token\x7f"},
		{"C1 control character", "test\u009f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "POO_STAGE9_UNUSABLE_TOKEN"
			socket := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
			listen := "unix://" + socket
			code, stdoutLines, stderr := runWorkspaceHostRefusal(t, binary,
				workspaceHostCLIArgs(listen, name, root, policy),
				workspaceHostProcessEnv(name+"="+tc.value))
			if code != 2 {
				t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
			}
			if !strings.Contains(stderr, name) {
				t.Errorf("stderr = %q, want it to name the variable %s", stderr, name)
			}
			if strings.Contains(tc.value, "hello") && strings.Contains(stderr, tc.value) {
				t.Errorf("stderr echoed the credential value %q: %s", tc.value, stderr)
			}
			if len(stdoutLines) != 0 {
				t.Errorf("stdout = %q, want empty", stdoutLines)
			}
			if _, err := os.Lstat(socket); !os.IsNotExist(err) {
				t.Errorf("socket exists after refused startup: %v", err)
			}
		})
	}
}

func TestWorkspaceHostNeverLogsCredential(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	policy := writeHostTestFile(t, filepath.Join(dir, "host-policy.json"),
		hostPolicyJSON(t, []string{filepath.Join(root, "secret.txt")}, nil))
	socket := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
	listen := "unix://" + socket
	setHostTestEnv(t, workspaceHostTestEnv, workspaceHostTestSecret, true)

	code, stderr, stdout := runCLIWithStdout(t, "workspace", "host", "--help")
	if code != 0 {
		t.Fatalf("--help exited %d: %s", code, stderr)
	}
	if strings.Contains(stdout+stderr, workspaceHostTestSecret) {
		t.Errorf("help output holds the credential: %s %s", stdout, stderr)
	}

	badPolicy := writeHostTestFile(t, filepath.Join(dir, "bad-policy.json"), `{"tools":{"protected_paths":["/tmp/**"]}}`)
	code, stderr, stdout = runCLIWithStdout(t, workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, badPolicy)...)
	if code == 0 {
		t.Fatal("malformed host policy was accepted")
	}
	if strings.Contains(stdout+stderr, workspaceHostTestSecret) {
		t.Errorf("policy refusal holds the credential: stdout=%q stderr=%q", stdout, stderr)
	}

	code, stderr, stdout = runCLIWithStdout(t, workspaceHostCLIArgs(listen, workspaceHostTestSecret, root, policy)...)
	if code != 2 {
		t.Errorf("secret-as-env-name exit code = %d, want 2; stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "environment variable name") {
		t.Errorf("stderr = %q, want it to require an environment variable name", stderr)
	}
	if strings.Contains(stdout+stderr, workspaceHostTestSecret) {
		t.Errorf("refusal echoed the secret passed as --credential-env: stdout=%q stderr=%q", stdout, stderr)
	}

	requireWorkspaceHostContainment(t)
	binary := buildTheBinary(t, nil)
	process := startWorkspaceHostProcess(t, binary,
		workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy),
		workspaceHostProcessEnv(workspaceHostTestEnv+"="+workspaceHostTestSecret))
	line := process.waitForStartup(t, 15*time.Second)
	if strings.Contains(line, workspaceHostTestSecret) || strings.Contains(line, workspaceHostTestEnv) {
		t.Errorf("startup line holds connection secrets: %q", line)
	}
	wantLine := "listening on " + listen + " (root " + canonicalHostRoot(t, root) + ")"
	if line != wantLine {
		t.Errorf("startup line = %q, want %q", line, wantLine)
	}
	t.Run("live argv omits credential", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skipf("procfs unavailable on %s", runtime.GOOS)
		}
		if _, err := os.Stat("/proc/self/cmdline"); err != nil {
			t.Skipf("procfs unavailable: %v", err)
		}
		cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(process.cmd.Process.Pid) + "/cmdline")
		if err != nil {
			t.Fatalf("reading live /proc argv: %v", err)
		}
		if len(cmdline) == 0 {
			t.Fatal("live /proc argv is empty")
		}
		if !strings.Contains(string(cmdline), filepath.Base(binary)) || !strings.Contains(string(cmdline), "workspace") {
			t.Errorf("live /proc argv does not identify the host: %q", cmdline)
		}
		if strings.Contains(string(cmdline), workspaceHostTestSecret) {
			t.Errorf("process argv holds the credential: %q", cmdline)
		}
	})
	if err := process.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signaling host: %v", err)
	}
	exitErr := process.waitExit(t, 15*time.Second)
	if code := hostProcessExitCode(exitErr); code != 0 {
		t.Errorf("exit code after SIGTERM = %d, want 0; stderr: %s", code, process.stderrText())
	}
	stdoutLines, stderrLines := process.snapshot()
	if strings.Contains(strings.Join(stdoutLines, "\n")+strings.Join(stderrLines, "\n"), workspaceHostTestSecret) {
		t.Errorf("process output holds the credential: stdout=%q stderr=%q", stdoutLines, stderrLines)
	}
}

// workspaceHostProcessEnv returns the test process environment with the
// given NAME=value entries replacing any inherited setting of the same name.
func workspaceHostProcessEnv(overrides ...string) []string {
	names := make(map[string]bool, len(overrides))
	for _, entry := range overrides {
		name, _, _ := strings.Cut(entry, "=")
		names[name] = true
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !names[name] {
			env = append(env, entry)
		}
	}
	return append(env, overrides...)
}

func TestWorkspaceHostStartupAndSignalExit(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalRoot := canonicalHostRoot(t, root)
	writeHostTestFile(t, filepath.Join(root, "allowed.txt"), "allowed-content-sentinel\n")
	protectedPath := writeHostTestFile(t, filepath.Join(root, "protected.txt"), "protected-content-sentinel\n")
	policyBody := hostPolicyJSON(t, []string{protectedPath}, map[string]bool{
		"read": true, "grep": true, "edit": false, "write": false, "patch": true,
	})
	policy := writeHostTestFile(t, filepath.Join(dir, "host-policy.json"), policyBody)
	setHostTestEnv(t, workspaceHostTestEnv, workspaceHostTestSecret, true)
	socket := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
	unixListen := "unix://" + socket

	t.Run("required flags", func(t *testing.T) {
		cases := []struct {
			name string
			args []string
			want string
		}{
			{"missing listen", []string{"workspace", "host", "--credential-env", workspaceHostTestEnv, "--settings", policy}, "--listen"},
			{"missing credential env", []string{"workspace", "host", "--listen", unixListen, "--settings", policy}, "--credential-env"},
			{"missing settings", []string{"workspace", "host", "--listen", unixListen, "--credential-env", workspaceHostTestEnv, "--root", root}, "--settings"},
			{"other shared flag", []string{"workspace", "host", "--listen", unixListen, "--credential-env", workspaceHostTestEnv, "--root", root, "--settings", policy, "--profile", "code"}, "--profile"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				code, stderr, stdout := runCLIWithStdout(t, tc.args...)
				if code != 2 {
					t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
				}
				if !strings.Contains(stderr, tc.want) {
					t.Errorf("stderr = %q, want it to name %s", stderr, tc.want)
				}
				if strings.TrimSpace(stdout) != "" {
					t.Errorf("stdout = %q, want empty", stdout)
				}
			})
		}
	})

	t.Run("config failures", func(t *testing.T) {
		emptyDir := t.TempDir()
		fileRoot := writeHostTestFile(t, filepath.Join(emptyDir, "not-a-dir"), "x")
		cases := []struct {
			name string
			args []string
			want string
		}{
			{"invalid address scheme", workspaceHostCLIArgs("http://127.0.0.1:1", workspaceHostTestEnv, root, policy), "scheme must be unix or tcp"},
			{"relative unix address", workspaceHostCLIArgs("unix://relative.sock", workspaceHostTestEnv, root, policy), "unix address"},
			{"missing root", workspaceHostCLIArgs(unixListen, workspaceHostTestEnv, filepath.Join(emptyDir, "missing"), policy), "root"},
			{"file root", workspaceHostCLIArgs(unixListen, workspaceHostTestEnv, fileRoot, policy), "root"},
			{"missing policy file", workspaceHostCLIArgs(unixListen, workspaceHostTestEnv, root, filepath.Join(emptyDir, "missing-policy.json")), "host policy"},
			{"malformed policy", workspaceHostCLIArgs(unixListen, workspaceHostTestEnv, root, writeHostTestFile(t, filepath.Join(emptyDir, "malformed.json"), `{"tools":{"protected_paths":["/tmp/**"]}}`)), "tools"},
			{"empty policy", workspaceHostCLIArgs(unixListen, workspaceHostTestEnv, root, writeHostTestFile(t, filepath.Join(emptyDir, "empty.json"), `{}`)), "at least one protection"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				code, stderr, stdout := runCLIWithStdout(t, tc.args...)
				if code != 2 {
					t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
				}
				if !strings.Contains(stderr, tc.want) {
					t.Errorf("stderr = %q, want it to name %q", stderr, tc.want)
				}
				if strings.TrimSpace(stdout) != "" {
					t.Errorf("stdout = %q, want empty", stdout)
				}
			})
		}
	})

	t.Run("policy schema refusals", func(t *testing.T) {
		cases := []struct {
			name string
			ext  string
			body string
			want string
		}{
			{"tools wrapper", ".yaml", "tools:\n  protected_paths:\n    - \"/tmp/**\"\n", "tools"},
			{"unknown top-level", ".json", `{"protected_paths":["/tmp/**"],"version":1}`, "version"},
			{"unknown restrict tool", ".json", `{"protected_paths":["/tmp/**"],"restrict":{"bash":true}}`, "restrict.bash"},
			{"restrict not object", ".yaml", "restrict: true\n", "restrict"},
			{"protected paths not array", ".yaml", "protected_paths: \"/tmp/**\"\n", "protected_paths"},
			{"protected paths non-string", ".json", `{"protected_paths":[1]}`, "protected_paths[0]"},
			{"restrict non-boolean", ".yaml", "protected_paths:\n  - \"/tmp/**\"\nrestrict:\n  read: \"yes\"\n", "restrict.read"},
			{"restrict number", ".json", `{"protected_paths":["/tmp/**"],"restrict":{"read":1}}`, "restrict.read"},
			{"only false restrict", ".json", `{"restrict":{"read":false}}`, "at least one protection"},
			{"empty protected paths", ".json", `{"protected_paths":[]}`, "at least one protection"},
			{"malformed glob", ".json", `{"protected_paths":["relative/**"]}`, "protected_paths"},
			{"unknown extension", ".txt", "protected_paths:\n  - \"/tmp/**\"\n", ".yaml"},
			{"bad yaml syntax", ".yaml", "protected_paths: [\n", "YAML"},
			{"bad json syntax", ".json", "{\"protected_paths\":", "JSON"},
			{"json duplicate protected_paths", ".json", `{"protected_paths":["/tmp/**"],"protected_paths":[]}`, "duplicate"},
			{"json duplicate restrict masks invalid", ".json", `{"protected_paths":["/tmp/**"],"restrict":{"oops":1},"restrict":{"read":true}}`, "duplicate"},
			{"json duplicate restrict member", ".json", `{"protected_paths":["/tmp/**"],"restrict":{"read":"oops","read":true}}`, "duplicate"},
			{"json invalid UTF-8 path", ".json", "{\"protected_paths\":[\"/tmp/\xff\"],\"restrict\":{\"read\":true}}", "UTF-8"},
			{"json unpaired surrogate path", ".json", `{"protected_paths":["/tmp/\ud800"],"restrict":{"read":true}}`, "surrogate"},
			{"json trailing document", ".json", `{"protected_paths":["/tmp/**"]}{"restrict":{"read":true}}`, "JSON"},
			{"yaml second document", ".yaml", "protected_paths:\n  - \"/tmp/**\"\n---\ntools: {}\n", "document"},
			{"yaml invalid trailing document", ".yaml", "protected_paths:\n  - \"/tmp/**\"\n---\ninvalid: [\n", "YAML"},
			{"yaml trailing document marker", ".yaml", "protected_paths:\n  - \"/tmp/**\"\n---\n", "document"},
			{"yaml null key", ".yaml", "protected_paths:\n  - \"/tmp/**\"\nnull: false\n", "string"},
			{"yaml binary tag", ".yaml", "protected_paths:\n  - \"/tmp/**\"\n  - !!binary L3RtcA==\n", "binary"},
			{"yaml merge key", ".yaml", "protected_paths: [\"/tmp/**\"]\nrestrict:\n  <<: {read: true}\n", "merge"},
			{"yaml duplicate key", ".yaml", "protected_paths: [\"/tmp/**\"]\nrestrict:\n  read: true\n  read: false\n", "duplicate"},
			{"toml duplicate key", ".toml", "protected_paths = [\"/tmp/**\"]\nprotected_paths = [\"/tmp/other/**\"]\n", "protected_paths"},
		}
		binary := buildTheBinary(t, nil)
		baseDir := t.TempDir()
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				policyPath := writeHostTestFile(t, filepath.Join(baseDir, "policy-"+strconv.Itoa(i)+tc.ext), tc.body)
				socket := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
				listen := "unix://" + socket
				code, stdoutLines, stderr := runWorkspaceHostRefusal(t, binary,
					workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policyPath),
					workspaceHostProcessEnv(workspaceHostTestEnv+"="+workspaceHostTestSecret))
				if code != 2 {
					t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
				}
				if !strings.Contains(stderr, tc.want) {
					t.Errorf("stderr = %q, want it to name %q", stderr, tc.want)
				}
				if len(stdoutLines) != 0 {
					t.Errorf("stdout = %q, want empty", stdoutLines)
				}
				if _, err := os.Lstat(socket); !os.IsNotExist(err) {
					t.Errorf("socket exists after refused policy: %v", err)
				}
			})
		}
	})

	t.Run("fail closed without containment", func(t *testing.T) {
		emptyBin := t.TempDir()
		binary := buildTheBinary(t, nil)
		socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
		listen := "unix://" + socketPath
		env := []string{}
		for _, entry := range os.Environ() {
			if strings.HasPrefix(entry, "PATH=") {
				continue
			}
			env = append(env, entry)
		}
		env = append(env, "PATH="+emptyBin, workspaceHostTestEnv+"="+workspaceHostTestSecret)
		process := startWorkspaceHostProcess(t, binary, workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy), env)
		err := process.waitExit(t, 15*time.Second)
		if code := hostProcessExitCode(err); code != 1 {
			t.Errorf("exit code = %d, want 1; stderr: %s", code, process.stderrText())
		}
		if !strings.Contains(process.stderrText(), "containment unavailable") {
			t.Errorf("stderr = %q, want a containment refusal", process.stderrText())
		}
		stdoutLines, stderrLines := process.snapshot()
		if len(stdoutLines) != 0 {
			t.Errorf("stdout = %q, want empty on failed startup", stdoutLines)
		}
		if strings.Contains(strings.Join(stderrLines, "\n"), workspaceHostTestSecret) {
			t.Errorf("stderr holds the credential: %q", stderrLines)
		}
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after failed startup: %v", err)
		}
	})

	t.Run("failed startup after resource acquisition", func(t *testing.T) {
		if _, err := os.Stat("/dev/full"); err != nil {
			t.Skip("no /dev/full on this platform")
		}
		requireWorkspaceHostContainment(t)
		full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Skipf("opening /dev/full: %v", err)
		}
		defer full.Close()
		binary := buildTheBinary(t, nil)
		socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
		listen := "unix://" + socketPath
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy)...)
		cmd.Stdout = full
		cmd.Env = workspaceHostProcessEnv(workspaceHostTestEnv + "=" + workspaceHostTestSecret)
		var stderr syncBuffer
		cmd.Stderr = &stderr
		err = cmd.Run()
		if ctx.Err() != nil {
			t.Fatalf("host did not exit within the timeout; stderr: %s", stderr.String())
		}
		if err == nil {
			t.Fatal("the host started with a failing startup-line writer")
		} else if code := hostProcessExitCode(err); code != 1 {
			t.Errorf("exit code = %d, want 1; stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "startup line") {
			t.Errorf("stderr = %q, want it to name the startup line failure", stderr.String())
		}
		if strings.Contains(stderr.String(), workspaceHostTestSecret) {
			t.Errorf("stderr holds the credential: %q", stderr.String())
		}
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after failed startup: %v", err)
		}
	})

	t.Run("failed startup on closed stdout pipe", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket and SIGPIPE behavior are Unix-specific")
		}
		requireWorkspaceHostContainment(t)
		binary := buildTheBinary(t, nil)
		dir := shortWorkspaceHostDir(t)
		socketPath := filepath.Join(dir, "ws.sock")
		unrelated := filepath.Join(dir, "unrelated-keep")
		if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		listen := "unix://" + socketPath
		readEnd, writeEnd, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := readEnd.Close(); err != nil {
			t.Fatalf("closing pipe reader: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy)...)
		cmd.Stdout = writeEnd
		cmd.Env = workspaceHostProcessEnv(workspaceHostTestEnv + "=" + workspaceHostTestSecret)
		var stderr syncBuffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			_ = writeEnd.Close()
			t.Fatalf("starting host with closed stdout pipe: %v", err)
		}
		if err := writeEnd.Close(); err != nil {
			t.Fatalf("closing parent pipe writer: %v", err)
		}
		err = cmd.Wait()
		if ctx.Err() != nil {
			t.Fatalf("host did not exit within the timeout; stderr: %s", stderr.String())
		}
		if err == nil {
			t.Fatal("host started with a closed stdout pipe")
		}
		if code := hostProcessExitCode(err); code != 1 {
			t.Errorf("exit = %v (code %d), want exit code 1; stderr: %s", err, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "startup line") {
			t.Errorf("stderr = %q, want it to name the startup line failure", stderr.String())
		}
		if strings.Contains(stderr.String(), workspaceHostTestSecret) {
			t.Errorf("stderr holds the credential: %q", stderr.String())
		}
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after failed startup: %v", err)
		}
		if body, err := os.ReadFile(unrelated); err != nil || string(body) != "keep" {
			t.Errorf("unrelated file = %q, %v; want it left alone", body, err)
		}
	})

	t.Run("real host", func(t *testing.T) {
		requireWorkspaceHostContainment(t)
		binary := buildTheBinary(t, nil)
		for _, transport := range []string{"unix", "tcp"} {
			transport := transport
			t.Run(transport+" operation and signal", func(t *testing.T) {
				listen, socketPath := workspaceHostListen(t, transport)
				policy := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy.json"), policyBody)
				process := startWorkspaceHostProcess(t, binary,
					workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy),
					workspaceHostProcessEnv(workspaceHostTestEnv+"="+workspaceHostTestSecret))
				line := process.waitForStartup(t, 15*time.Second)
				addr := parseWorkspaceHostStartup(t, line, canonicalRoot)
				if transport == "tcp" && !strings.HasPrefix(addr, "tcp://127.0.0.1:") {
					t.Errorf("startup address = %q, want a loopback tcp address", addr)
				}

				client := dialWorkspaceHost(t, addr, workspaceHostTestEnv, workspaceHostTestSecret)
				info := client.Info()
				if info.Root != canonicalRoot {
					t.Errorf("host root = %q, want %q", info.Root, canonicalRoot)
				}
				if !containsString(info.Tools, "read") {
					t.Errorf("host tools = %v, want read linked", info.Tools)
				}
				allowed := callWorkspaceHostRead(t, client, "allowed.txt")
				if allowed.IsError || !strings.Contains(allowed.Text, "allowed-content-sentinel") {
					t.Errorf("allowed read = %+v, want the file content", allowed)
				}
				protected := callWorkspaceHostRead(t, client, "protected.txt")
				if !protected.IsError || strings.Contains(protected.Text, "protected-content-sentinel") {
					t.Errorf("protected read = %+v, want a refusal without the protected content", protected)
				}

				wrong := dialerWithCredential(workspaceHostTestEnv, "not-the-credential")
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				_, err := wrong.Dial(ctx, core.WorkspaceTarget{Name: "ws", Address: addr, CredentialEnv: workspaceHostTestEnv})
				cancel()
				if err == nil || !errors.Is(err, remote.ErrAuthentication) {
					t.Errorf("unauthenticated dial error = %v, want authentication refused", err)
				}
				if err != nil && strings.Contains(err.Error(), workspaceHostTestSecret) {
					t.Errorf("authentication error holds the credential: %v", err)
				}

				if err := os.WriteFile(policy, []byte(`{"protected_paths":["/nonexistent/**"],"restrict":{"read":true}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				stillProtected := callWorkspaceHostRead(t, client, "protected.txt")
				if !stillProtected.IsError || strings.Contains(stillProtected.Text, "protected-content-sentinel") {
					t.Errorf("protected read after policy rewrite = %+v, want the loaded policy enforced", stillProtected)
				}

				signal := syscall.SIGINT
				if transport == "tcp" {
					signal = syscall.SIGTERM
				}
				if err := process.cmd.Process.Signal(signal); err != nil {
					t.Fatalf("signaling host: %v", err)
				}
				exitErr := process.waitExit(t, 15*time.Second)
				if code := hostProcessExitCode(exitErr); code != 0 {
					t.Errorf("exit code = %d, want 0; stderr: %s", code, process.stderrText())
				}
				verifyWorkspaceHostStopped(t, transport, socketPath, addr)
				stdoutLines, stderrLines := process.snapshot()
				if len(stdoutLines) != 1 || stdoutLines[0] != line {
					t.Errorf("stdout = %q, want one startup line %q", stdoutLines, line)
				}
				if len(stderrLines) != 0 {
					t.Errorf("stderr = %q, want empty", stderrLines)
				}
			})
		}
		for _, tc := range []struct {
			transport string
			signal    syscall.Signal
		}{{"unix", syscall.SIGTERM}, {"tcp", syscall.SIGINT}} {
			tc := tc
			t.Run(tc.transport+" signal shutdown", func(t *testing.T) {
				listen, socketPath := workspaceHostListen(t, tc.transport)
				process := startWorkspaceHostProcess(t, binary,
					workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy),
					workspaceHostProcessEnv(workspaceHostTestEnv+"="+workspaceHostTestSecret))
				line := process.waitForStartup(t, 15*time.Second)
				addr := parseWorkspaceHostStartup(t, line, canonicalRoot)
				if err := process.cmd.Process.Signal(tc.signal); err != nil {
					t.Fatalf("signaling host: %v", err)
				}
				exitErr := process.waitExit(t, 15*time.Second)
				if code := hostProcessExitCode(exitErr); code != 0 {
					t.Errorf("exit code = %d, want 0; stderr: %s", code, process.stderrText())
				}
				verifyWorkspaceHostStopped(t, tc.transport, socketPath, addr)
				stdoutLines, stderrLines := process.snapshot()
				if len(stdoutLines) != 1 {
					t.Errorf("stdout = %q, want one startup line", stdoutLines)
				}
				if len(stderrLines) != 0 {
					t.Errorf("stderr = %q, want empty", stderrLines)
				}
			})
		}
		t.Run("unix listen collision leaves existing path", func(t *testing.T) {
			socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
			writeHostTestFile(t, socketPath, "keep")
			listen := "unix://" + socketPath
			process := startWorkspaceHostProcess(t, binary,
				workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy),
				workspaceHostProcessEnv(workspaceHostTestEnv+"="+workspaceHostTestSecret))
			err := process.waitExit(t, 15*time.Second)
			if code := hostProcessExitCode(err); code != 1 {
				t.Errorf("exit code = %d, want 1; stderr: %s", code, process.stderrText())
			}
			body, readErr := os.ReadFile(socketPath)
			if readErr != nil || string(body) != "keep" {
				t.Errorf("existing unix path = %q, %v; want it left alone", body, readErr)
			}
			stdoutLines, _ := process.snapshot()
			if len(stdoutLines) != 0 {
				t.Errorf("stdout = %q, want empty", stdoutLines)
			}
		})
		t.Run("tcp listen collision", func(t *testing.T) {
			foreign, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer foreign.Close()
			listen := "tcp://" + foreign.Addr().String()
			process := startWorkspaceHostProcess(t, binary,
				workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy),
				workspaceHostProcessEnv(workspaceHostTestEnv+"="+workspaceHostTestSecret))
			err = process.waitExit(t, 15*time.Second)
			if code := hostProcessExitCode(err); code != 1 {
				t.Errorf("exit code = %d, want 1; stderr: %s", code, process.stderrText())
			}
			if !strings.Contains(process.stderrText(), "tcp") && !strings.Contains(process.stderrText(), "address already in use") {
				t.Errorf("stderr = %q, want a listen refusal", process.stderrText())
			}
			stdoutLines, _ := process.snapshot()
			if len(stdoutLines) != 0 {
				t.Errorf("stdout = %q, want empty", stdoutLines)
			}
		})
	})
}

func parseWorkspaceHostOptions(t *testing.T, args ...string) (workspaceHostOptions, error) {
	t.Helper()
	inv, err := clicontract.Parse(pooApp(io.Discard), append([]string{"workspace", "host"}, args...))
	if err != nil {
		t.Fatalf("parsing workspace host flags: %v", err)
	}
	return workspaceHostOptionsFrom(inv)
}

func TestWorkspaceHostResolvesNamedPathsLikeTheOS(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	other := filepath.Join(base, "other")
	sub := filepath.Join(other, "sub")
	for _, dir := range []string{work, sub} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	goodPolicy := writeHostTestFile(t, filepath.Join(other, "host.yaml"),
		"protected_paths:\n  - \"/tmp/ok/**\"\n")
	writeHostTestFile(t, filepath.Join(work, "host.yaml"),
		"tools:\n  protected_paths: [\"/tmp/ok/**\"]\n")
	if err := os.Symlink("../other/sub", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(goodPolicy, filepath.Join(work, "policy.yaml")); err != nil {
		t.Fatal(err)
	}
	envName := "POO_STAGE9_PATH_TOKEN"
	setHostTestEnv(t, envName, workspaceHostTestSecret, true)
	listen := "unix://" + filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
	wantOther := canonicalHostRoot(t, other)
	wantWork := canonicalHostRoot(t, work)

	t.Run("root symlink dotdot", func(t *testing.T) {
		t.Chdir(work)
		opts, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--root", "link/..", "--settings", goodPolicy)
		if err != nil {
			t.Fatalf("resolving link/..: %v", err)
		}
		if opts.root != wantOther {
			t.Errorf("resolved root = %q, want the OS target %q", opts.root, wantOther)
		}
	})

	t.Run("root missing component", func(t *testing.T) {
		t.Chdir(work)
		_, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--root", "missing/..", "--settings", goodPolicy)
		if err == nil {
			t.Fatal("a root with a missing component resolved as an existing directory")
		}
		if !strings.Contains(err.Error(), "root") {
			t.Errorf("error = %v, want it to name the root", err)
		}
	})

	t.Run("root plain symlink", func(t *testing.T) {
		t.Chdir(work)
		opts, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--root", "link", "--settings", goodPolicy)
		if err != nil {
			t.Fatalf("resolving symlink root: %v", err)
		}
		if opts.root != canonicalHostRoot(t, sub) {
			t.Errorf("resolved root = %q, want %q", opts.root, canonicalHostRoot(t, sub))
		}
	})

	t.Run("root omitted uses the current directory", func(t *testing.T) {
		t.Chdir(work)
		opts, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--settings", goodPolicy)
		if err != nil {
			t.Fatalf("resolving the current directory: %v", err)
		}
		if opts.root != wantWork {
			t.Errorf("resolved root = %q, want the current directory %q", opts.root, wantWork)
		}
	})

	t.Run("logical PWD root resolution", func(t *testing.T) {
		link := filepath.Join(work, "link")
		t.Chdir(link)
		t.Setenv("PWD", link)
		for _, arg := range []string{".", "..", ""} {
			want, err := filepath.EvalSymlinks(link + string(filepath.Separator) + arg)
			if err != nil {
				t.Fatalf("OS resolution for %q: %v", arg, err)
			}
			root, err := resolveWorkspaceHostRoot(arg)
			if err != nil {
				t.Errorf("resolveWorkspaceHostRoot(%q): %v", arg, err)
				continue
			}
			if root != want {
				t.Errorf("resolveWorkspaceHostRoot(%q) = %q, want the OS target %q", arg, root, want)
			}
		}
	})

	t.Run("settings symlink dotdot", func(t *testing.T) {
		t.Chdir(work)
		opts, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--root", other, "--settings", "link/../host.yaml")
		if err != nil {
			t.Fatalf("loading link/../host.yaml: %v", err)
		}
		if !reflect.DeepEqual(opts.policy.ProtectedPaths, []string{"/tmp/ok/**"}) {
			t.Errorf("loaded policy = %+v, want the policy the OS opens through link/..", opts.policy)
		}
	})

	t.Run("settings plain symlink", func(t *testing.T) {
		t.Chdir(work)
		opts, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--root", other, "--settings", "policy.yaml")
		if err != nil {
			t.Fatalf("loading policy.yaml: %v", err)
		}
		if !reflect.DeepEqual(opts.policy.ProtectedPaths, []string{"/tmp/ok/**"}) {
			t.Errorf("loaded policy = %+v, want the symlink target's policy", opts.policy)
		}
	})

	t.Run("settings missing component", func(t *testing.T) {
		t.Chdir(work)
		_, err := parseWorkspaceHostOptions(t, "--listen", listen, "--credential-env", envName, "--root", other, "--settings", "missing/../host.yaml")
		if err == nil {
			t.Fatal("a settings path with a missing component loaded")
		}
		if !strings.Contains(err.Error(), "missing") {
			t.Errorf("error = %v, want it to name the supplied path with the missing component", err)
		}
	})

	t.Run("real host root matches OS resolution", func(t *testing.T) {
		requireWorkspaceHostContainment(t)
		binary := buildTheBinary(t, nil)
		t.Chdir(work)
		dir := shortWorkspaceHostDir(t)
		socketPath := filepath.Join(dir, "ws.sock")
		listen := "unix://" + socketPath
		process := startWorkspaceHostProcess(t, binary,
			workspaceHostCLIArgs(listen, envName, "link/..", "link/../host.yaml"),
			workspaceHostProcessEnv(envName+"="+workspaceHostTestSecret))
		line := process.waitForStartup(t, 15*time.Second)
		addr := parseWorkspaceHostStartup(t, line, wantOther)
		client := dialWorkspaceHost(t, addr, envName, workspaceHostTestSecret)
		if info := client.Info(); info.Root != wantOther {
			t.Errorf("host root = %q, want %q", info.Root, wantOther)
		}
		if err := process.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("signaling host: %v", err)
		}
		exitErr := process.waitExit(t, 15*time.Second)
		if code := hostProcessExitCode(exitErr); code != 0 {
			t.Errorf("exit code = %d, want 0; stderr: %s", code, process.stderrText())
		}
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after shutdown: %v", err)
		}
	})

	t.Run("real host root with logical PWD", func(t *testing.T) {
		requireWorkspaceHostContainment(t)
		binary := buildTheBinary(t, nil)
		link := filepath.Join(work, "link")
		for _, tc := range []struct {
			name string
			arg  string
		}{
			{"dot", "."},
			{"dotdot", ".."},
			{"omitted", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				want, err := filepath.EvalSymlinks(link + string(filepath.Separator) + tc.arg)
				if err != nil {
					t.Fatalf("OS resolution for %q: %v", tc.arg, err)
				}
				socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
				listen := "unix://" + socketPath
				args := []string{"workspace", "host", "--listen", listen, "--credential-env", envName, "--settings", goodPolicy}
				if tc.arg != "" {
					args = append(args, "--root", tc.arg)
				}
				process := startWorkspaceHostProcessInDir(t, binary, link, args,
					workspaceHostProcessEnv(envName+"="+workspaceHostTestSecret, "PWD="+link))
				line := process.waitForStartup(t, 15*time.Second)
				addr := parseWorkspaceHostStartup(t, line, want)
				client := dialWorkspaceHost(t, addr, envName, workspaceHostTestSecret)
				if info := client.Info(); info.Root != want {
					t.Errorf("host root = %q, want the OS target %q", info.Root, want)
				}
				if err := process.cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatalf("signaling host: %v", err)
				}
				exitErr := process.waitExit(t, 15*time.Second)
				if code := hostProcessExitCode(exitErr); code != 0 {
					t.Errorf("exit code = %d, want 0; stderr: %s", code, process.stderrText())
				}
				if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
					t.Errorf("socket exists after shutdown: %v", err)
				}
			})
		}
	})
}

func TestWorkspaceHostRefusesControlCharactersInRoot(t *testing.T) {
	base := t.TempDir()
	good := filepath.Join(base, "root")
	if err := os.MkdirAll(good, 0o700); err != nil {
		t.Fatal(err)
	}
	newline := filepath.Join(base, "a\nb")
	if err := os.MkdirAll(newline, 0o700); err != nil {
		t.Fatal(err)
	}
	c1 := filepath.Join(base, "a\u009fb")
	if err := os.MkdirAll(c1, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(newline, link); err != nil {
		t.Fatal(err)
	}
	policy := writeHostTestFile(t, filepath.Join(base, "host-policy.json"),
		hostPolicyJSON(t, []string{filepath.Join(good, "secret.txt")}, nil))
	envName := "POO_STAGE9_LF_TOKEN"

	binary := buildTheBinary(t, nil)
	checkRefused := func(t *testing.T, args []string, socketPath string) {
		t.Helper()
		code, stdoutLines, stderr := runWorkspaceHostRefusal(t, binary, args,
			workspaceHostProcessEnv(envName+"="+workspaceHostTestSecret))
		if code != 2 {
			t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "control") || !strings.Contains(stderr, "root") {
			t.Errorf("stderr = %q, want a control-character root refusal", stderr)
		}
		if strings.Count(strings.TrimSuffix(stderr, "\n"), "\n") != 0 {
			t.Errorf("stderr = %q, want the refusal on one line", stderr)
		}
		if len(stdoutLines) != 0 {
			t.Errorf("stdout = %q, want empty", stdoutLines)
		}
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after refused root: %v", err)
		}
	}
	shortSocket := func(t *testing.T) (string, string) {
		t.Helper()
		socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
		return "unix://" + socketPath, socketPath
	}
	t.Run("direct argument", func(t *testing.T) {
		listen, socketPath := shortSocket(t)
		checkRefused(t, workspaceHostCLIArgs(listen, envName, newline, policy), socketPath)
	})
	t.Run("resolved symlink", func(t *testing.T) {
		listen, socketPath := shortSocket(t)
		checkRefused(t, workspaceHostCLIArgs(listen, envName, link, policy), socketPath)
	})
	t.Run("resolved cwd", func(t *testing.T) {
		t.Chdir(newline)
		listen, socketPath := shortSocket(t)
		checkRefused(t, []string{"workspace", "host", "--listen", listen, "--credential-env", envName, "--settings", policy}, socketPath)
	})
	t.Run("explicit relative root", func(t *testing.T) {
		t.Chdir(newline)
		listen, socketPath := shortSocket(t)
		checkRefused(t, workspaceHostCLIArgs(listen, envName, ".", policy), socketPath)
	})
	t.Run("C1 control argument", func(t *testing.T) {
		listen, socketPath := shortSocket(t)
		checkRefused(t, workspaceHostCLIArgs(listen, envName, c1, policy), socketPath)
	})
	t.Run("C1 control cwd", func(t *testing.T) {
		t.Chdir(c1)
		listen, socketPath := shortSocket(t)
		checkRefused(t, []string{"workspace", "host", "--listen", listen, "--credential-env", envName, "--settings", policy}, socketPath)
	})
}

// createRawByteHostFixture creates the non-UTF-8 root directory and its
// symlink, or returns a skip reason when the filesystem refuses or rewrites
// such names. Unexpected setup failures stay fatal.
func createRawByteHostFixture(t *testing.T, base, rawName, rawDir, rawLink string) string {
	t.Helper()
	if err := os.Mkdir(rawDir, 0o700); err != nil {
		if isUnsupportedRawByteFilenameError(err) {
			return "skip: filesystem refuses non-UTF-8 file names: " + err.Error()
		}
		t.Fatalf("creating raw byte root fixture: %v", err)
	}
	entry, err := os.Lstat(rawDir)
	if err != nil {
		t.Fatalf("statting raw byte root fixture: %v", err)
	}
	if !entry.IsDir() {
		t.Fatal("raw byte root fixture is not a directory")
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatalf("reading raw byte fixture parent: %v", err)
	}
	found := false
	for _, entry := range entries {
		if entry.Name() == rawName {
			found = true
			break
		}
	}
	if !found {
		return "skip: filesystem rewrites non-UTF-8 file names"
	}
	if err := os.Symlink(rawDir, rawLink); err != nil {
		if isUnsupportedRawByteFilenameError(err) {
			return "skip: filesystem refuses a symlink beside non-UTF-8 file names: " + err.Error()
		}
		t.Fatalf("creating raw byte root symlink fixture: %v", err)
	}
	return ""
}

func isUnsupportedRawByteFilenameError(err error) bool {
	return errors.Is(err, syscall.EILSEQ) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP)
}

func TestWorkspaceHostRootEncoding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("raw byte file names are Unix-specific")
	}
	base := t.TempDir()
	replacementDir := filepath.Join(base, "replacement-\uFFFD")
	hanDir := filepath.Join(base, "漢字-root")
	for _, dir := range []string{replacementDir, hanDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{replacementDir, hanDir} {
		writeHostTestFile(t, filepath.Join(dir, "hello.txt"), "hello-root-encoding")
	}
	policy := writeHostTestFile(t, filepath.Join(base, "host-policy.json"),
		hostPolicyJSON(t, []string{"/tmp/poo-stage9-root-encoding/**"}, nil))
	envName := "POO_STAGE9_ENCODING_TOKEN"

	binary := buildTheBinary(t, nil)
	checkRefused := func(t *testing.T, args []string, socketPath string) {
		t.Helper()
		code, stdoutLines, stderr := runWorkspaceHostRefusal(t, binary, args,
			workspaceHostProcessEnv(envName+"="+workspaceHostTestSecret))
		if code != 2 {
			t.Errorf("exit code = %d, want 2; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "UTF-8") || !strings.Contains(stderr, "root") {
			t.Errorf("stderr = %q, want a UTF-8 root refusal", stderr)
		}
		if strings.Contains(stderr, string([]byte{0xff})) || !strings.Contains(stderr, `\xff`) {
			t.Errorf("stderr = %q, want the root quoted with its raw byte escaped", stderr)
		}
		if strings.Count(strings.TrimSuffix(stderr, "\n"), "\n") != 0 {
			t.Errorf("stderr = %q, want the refusal on one line", stderr)
		}
		if len(stdoutLines) != 0 {
			t.Errorf("stdout = %q, want empty", stdoutLines)
		}
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after refused root: %v", err)
		}
	}
	shortSocket := func(t *testing.T) (string, string) {
		t.Helper()
		socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
		return "unix://" + socketPath, socketPath
	}
	rawName := "not-utf8-" + string([]byte{0xff})
	if utf8.ValidString(rawName) {
		t.Fatal("the raw root name is valid UTF-8")
	}
	rawDir := filepath.Join(base, rawName)
	rawLink := filepath.Join(base, "raw-link")
	rawSkipReason := createRawByteHostFixture(t, base, rawName, rawDir, rawLink)
	requireRawFixture := func(t *testing.T) {
		t.Helper()
		if rawSkipReason != "" {
			t.Skip(rawSkipReason)
		}
	}
	t.Run("raw byte cwd", func(t *testing.T) {
		requireRawFixture(t)
		t.Chdir(rawDir)
		listen, socketPath := shortSocket(t)
		checkRefused(t, []string{"workspace", "host", "--listen", listen, "--credential-env", envName, "--settings", policy}, socketPath)
	})
	t.Run("raw byte explicit relative root", func(t *testing.T) {
		requireRawFixture(t)
		t.Chdir(rawDir)
		listen, socketPath := shortSocket(t)
		checkRefused(t, workspaceHostCLIArgs(listen, envName, ".", policy), socketPath)
	})
	t.Run("raw byte symlink target", func(t *testing.T) {
		requireRawFixture(t)
		listen, socketPath := shortSocket(t)
		checkRefused(t, workspaceHostCLIArgs(listen, envName, rawLink, policy), socketPath)
	})

	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"replacement character root", replacementDir},
		{"Han root", hanDir},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			want := canonicalHostRoot(t, tc.dir)
			root, err := resolveWorkspaceHostRoot(tc.dir)
			if err != nil {
				t.Fatalf("resolveWorkspaceHostRoot(%q): %v", tc.dir, err)
			}
			if root != want {
				t.Errorf("resolved root = %q, want %q", root, want)
			}
			requireWorkspaceHostContainment(t)
			socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
			listen := "unix://" + socketPath
			process := startWorkspaceHostProcess(t, binary,
				workspaceHostCLIArgs(listen, envName, tc.dir, policy),
				workspaceHostProcessEnv(envName+"="+workspaceHostTestSecret))
			line := process.waitForStartup(t, 15*time.Second)
			addr := parseWorkspaceHostStartup(t, line, want)
			client := dialWorkspaceHost(t, addr, envName, workspaceHostTestSecret)
			if info := client.Info(); info.Root != want {
				t.Errorf("host root = %q, want %q", info.Root, want)
			}
			result := callWorkspaceHostRead(t, client, "hello.txt")
			if result.IsError || !strings.Contains(result.Text, "hello-root-encoding") {
				t.Errorf("read = %+v, want the file content", result)
			}
			if err := process.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("signaling host: %v", err)
			}
			exitErr := process.waitExit(t, 15*time.Second)
			if code := hostProcessExitCode(exitErr); code != 0 {
				t.Errorf("exit code = %d, want 0; stderr: %s", code, process.stderrText())
			}
			if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
				t.Errorf("socket exists after shutdown: %v", err)
			}
		})
	}
}

func extractHostPolicyExampleYAMLFromHelp(t *testing.T, help string) string {
	t.Helper()
	lines := strings.Split(help, "\n")
	start := -1
	for i, line := range lines {
		if line == "  protected_paths:" {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("the help has no host-policy example:\n%s", help)
	}
	var out []string
	for i := start; i < len(lines); i++ {
		line := lines[i]
		if !strings.HasPrefix(line, "  ") {
			break
		}
		out = append(out, strings.TrimPrefix(line, "  "))
	}
	return strings.Join(out, "\n") + "\n"
}

func extractHostPolicyExampleYAMLFromDocs(t *testing.T) string {
	t.Helper()
	page, err := docs.Lookup("remote-workspaces")
	if err != nil {
		t.Fatalf("looking up the remote-workspaces docs page: %v", err)
	}
	const marker = "The host-policy file accepts exactly two top-level keys:"
	index := strings.Index(page.Body, marker)
	if index < 0 {
		t.Fatalf("the remote-workspaces page has no host-policy example")
	}
	rest := page.Body[index+len(marker):]
	const open = "```yaml\n"
	fence := strings.Index(rest, open)
	if fence < 0 {
		t.Fatalf("the host-policy example is not a yaml block")
	}
	body := rest[fence+len(open):]
	end := strings.Index(body, "\n```")
	if end < 0 {
		t.Fatalf("the host-policy yaml block is not closed")
	}
	return body[:end+1]
}

func TestWorkspaceHostPolicyExampleLoads(t *testing.T) {
	code, stderr, help := runCLIWithStdout(t, "workspace", "host", "--help")
	if code != 0 {
		t.Fatalf("poo workspace host --help exited %d: %s", code, stderr)
	}
	examples := map[string]string{
		"help": extractHostPolicyExampleYAMLFromHelp(t, help),
		"docs": extractHostPolicyExampleYAMLFromDocs(t),
	}
	want := workspaceHostPolicy{
		ProtectedPaths: []string{"~/.ssh/**", "/srv/project/**/.env"},
		RestrictRead:   true,
		RestrictGrep:   true,
		RestrictEdit:   true,
		RestrictWrite:  false,
		RestrictPatch:  true,
	}
	for name, example := range examples {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(example, "/srv/project/**/.env") {
				t.Errorf("the example does not use an absolute glob:\n%s", example)
			}
			if strings.Contains(example, "\"**/.env\"") {
				t.Errorf("the example keeps the relative glob:\n%s", example)
			}
			path := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy.yaml"), example)
			policy, err := loadWorkspaceHostPolicy(path)
			if err != nil {
				t.Fatalf("the published host-policy example does not load: %v\n%s", err, example)
			}
			if !reflect.DeepEqual(policy, want) {
				t.Errorf("loaded example policy = %+v, want %+v", policy, want)
			}
		})
	}
}

func workspaceHostListen(t *testing.T, transport string) (listen, socketPath string) {
	t.Helper()
	if transport == "tcp" {
		return "tcp://127.0.0.1:0", ""
	}
	if runtime.GOOS == "windows" {
		t.Skip("unix socket paths are unavailable on Windows")
	}
	socketPath = filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
	return "unix://" + socketPath, socketPath
}

func parseWorkspaceHostStartup(t *testing.T, line, root string) string {
	t.Helper()
	const prefix = "listening on "
	suffix := " (root " + root + ")"
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, suffix) {
		t.Fatalf("startup line = %q, want %q<address>%q", line, prefix, suffix)
	}
	address := strings.TrimSuffix(strings.TrimPrefix(line, prefix), suffix)
	if address == "" {
		t.Fatalf("startup line = %q, want an address", line)
	}
	return address
}

func verifyWorkspaceHostStopped(t *testing.T, transport, socketPath, address string) {
	t.Helper()
	if transport == "unix" {
		if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
			t.Errorf("socket exists after shutdown: %v", err)
		}
		return
	}
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(address, "tcp://"), time.Second)
	if err == nil {
		conn.Close()
		t.Errorf("tcp host still accepts connections after shutdown at %s", address)
	}
}

func dialerWithCredential(envName, credential string) *remote.Dialer {
	dialer := remote.NewDialer()
	dialer.LookupEnv = func(name string) (string, bool) {
		if name == envName {
			return credential, true
		}
		return "", false
	}
	return dialer
}

func dialWorkspaceHost(t *testing.T, address, envName, credential string) core.WorkspaceClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := dialerWithCredential(envName, credential).Dial(ctx, core.WorkspaceTarget{
		Name:          "ws",
		Address:       address,
		CredentialEnv: envName,
	})
	if err != nil {
		t.Fatalf("dialing %s: %v", address, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func callWorkspaceHostRead(t *testing.T, client core.WorkspaceClient, path string) core.ToolResult {
	t.Helper()
	args, err := json.Marshal(map[string]any{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	info := client.Info()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, err := client.Call(ctx, core.WorkspaceRequest{
		Workspace: "ws",
		Root:      info.Root,
		Tool:      "read",
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return result
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// hostProcess is one `poo workspace host` child process driven by a test.
type hostProcess struct {
	cmd *exec.Cmd

	mu          sync.Mutex
	stdoutLines []string
	stderrLines []string
	exitErr     error

	updated chan struct{}
	done    chan struct{}
}

func startWorkspaceHostProcess(t *testing.T, binary string, args, env []string) *hostProcess {
	t.Helper()
	return startWorkspaceHostProcessInDir(t, binary, "", args, env)
}

func startWorkspaceHostProcessInDir(t *testing.T, binary, dir string, args, env []string) *hostProcess {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = env
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	process := &hostProcess{
		cmd:     cmd,
		updated: make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	notify := func() {
		select {
		case process.updated <- struct{}{}:
		default:
		}
	}
	var wg sync.WaitGroup
	scan := func(reader io.Reader, dst *[]string) {
		defer wg.Done()
		buf := make([]byte, 4096)
		var partial strings.Builder
		for {
			n, readErr := reader.Read(buf)
			if n > 0 {
				partial.Write(buf[:n])
			}
			for {
				text := partial.String()
				index := strings.IndexByte(text, '\n')
				if index < 0 {
					break
				}
				line := text[:index]
				partial.Reset()
				partial.WriteString(text[index+1:])
				process.mu.Lock()
				*dst = append(*dst, line)
				process.mu.Unlock()
				notify()
			}
			if readErr != nil {
				if remaining := partial.String(); remaining != "" {
					process.mu.Lock()
					*dst = append(*dst, remaining)
					process.mu.Unlock()
					notify()
				}
				return
			}
		}
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting poo workspace host: %v", err)
	}
	wg.Add(2)
	go scan(stdoutPipe, &process.stdoutLines)
	go scan(stderrPipe, &process.stderrLines)
	go func() {
		wg.Wait()
		waitErr := cmd.Wait()
		process.mu.Lock()
		process.exitErr = waitErr
		process.mu.Unlock()
		close(process.done)
	}()
	t.Cleanup(func() {
		select {
		case <-process.done:
			return
		default:
		}
		if process.cmd.Process != nil {
			_ = process.cmd.Process.Kill()
		}
		select {
		case <-process.done:
		case <-time.After(5 * time.Second):
			t.Errorf("workspace host process did not exit after kill")
		}
	})
	return process
}

func (p *hostProcess) snapshot() (stdoutLines, stderrLines []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.stdoutLines...), append([]string(nil), p.stderrLines...)
}

func (p *hostProcess) stderrText() string {
	_, lines := p.snapshot()
	return strings.Join(lines, "\n")
}

func (p *hostProcess) waitForStartup(t *testing.T, timeout time.Duration) string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		p.mu.Lock()
		for _, line := range p.stdoutLines {
			if strings.HasPrefix(line, "listening on ") {
				p.mu.Unlock()
				return line
			}
		}
		p.mu.Unlock()
		select {
		case <-p.updated:
		case <-p.done:
			t.Fatalf("host exited before its startup line; stderr: %s", p.stderrText())
		case <-timer.C:
			t.Fatalf("startup line not seen within %s; stderr: %s", timeout, p.stderrText())
		}
	}
}

func (p *hostProcess) waitExit(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(timeout):
		t.Fatalf("host process did not exit within %s; stderr: %s", timeout, p.stderrText())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitErr
}

func hostProcessExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(data)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWorkspaceHostPolicyFileFormats(t *testing.T) {
	documents := map[string]string{
		"host-policy.json": `{"protected_paths":["/tmp/one","/tmp/two"],"restrict":{"read":true,"grep":true,"edit":false,"write":false,"patch":true}}`,
		"host-policy.yaml": "protected_paths:\n  - \"/tmp/one\"\n  - \"/tmp/two\"\nrestrict:\n  read: true\n  grep: true\n  edit: false\n  write: false\n  patch: true\n",
		"host-policy.yml":  "protected_paths:\n  - \"/tmp/one\"\n  - \"/tmp/two\"\nrestrict:\n  read: true\n  grep: true\n  edit: false\n  write: false\n  patch: true\n",
		"host-policy.toml": "protected_paths = [\"/tmp/one\", \"/tmp/two\"]\n[restrict]\nread = true\ngrep = true\nedit = false\nwrite = false\npatch = true\n",
	}
	want := workspaceHostPolicy{
		ProtectedPaths: []string{"/tmp/one", "/tmp/two"},
		RestrictRead:   true,
		RestrictGrep:   true,
		RestrictEdit:   false,
		RestrictWrite:  false,
		RestrictPatch:  true,
	}
	for name, body := range documents {
		t.Run(name, func(t *testing.T) {
			path := writeHostTestFile(t, filepath.Join(t.TempDir(), name), body)
			got, err := loadWorkspaceHostPolicy(path)
			if err != nil {
				t.Fatalf("loadWorkspaceHostPolicy: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("loaded policy = %+v, want %+v", got, want)
			}
		})
	}

	t.Run("restrict only", func(t *testing.T) {
		path := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy.yaml"), "restrict:\n  read: true\n")
		got, err := loadWorkspaceHostPolicy(path)
		if err != nil {
			t.Fatalf("loadWorkspaceHostPolicy: %v", err)
		}
		want := workspaceHostPolicy{RestrictRead: true}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("loaded policy = %+v, want %+v", got, want)
		}
	})

	t.Run("json valid unicode escapes", func(t *testing.T) {
		path := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy.json"),
			`{"protected_paths":["/tmp/\ud834\udd1e","/tmp/\ufffd"],"restrict":{"read":true}}`)
		got, err := loadWorkspaceHostPolicy(path)
		if err != nil {
			t.Fatalf("loadWorkspaceHostPolicy: %v", err)
		}
		want := workspaceHostPolicy{ProtectedPaths: []string{"/tmp/\U0001D11E", "/tmp/\uFFFD"}, RestrictRead: true}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("loaded policy = %+v, want %+v", got, want)
		}
	})

	t.Run("yaml scalar alias", func(t *testing.T) {
		path := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy.yaml"),
			"protected_paths:\n  - \"/tmp/ok/**\"\nrestrict:\n  read: &flag true\n  grep: *flag\n")
		got, err := loadWorkspaceHostPolicy(path)
		if err != nil {
			t.Fatalf("loadWorkspaceHostPolicy: %v", err)
		}
		want := workspaceHostPolicy{ProtectedPaths: []string{"/tmp/ok/**"}, RestrictRead: true, RestrictGrep: true}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("loaded policy = %+v, want %+v", got, want)
		}
	})
}

func TestWorkspaceHostPolicyRejects(t *testing.T) {
	cases := []struct {
		name string
		file string
		body string
		want string
	}{
		{"empty file", "host-policy.yaml", "", "mapping"},
		{"json null", "host-policy.json", "null", "mapping"},
		{"yaml list", "host-policy.yaml", "- \"/tmp/**\"\n", "not valid YAML"},
		{"protected path null", "host-policy.json", `{"protected_paths":null}`, "protected_paths"},
		{"protected path null element", "host-policy.json", `{"protected_paths":[null]}`, "protected_paths[0]"},
		{"restrict null", "host-policy.json", `{"protected_paths":["/tmp/**"],"restrict":null}`, "restrict"},
		{"restrict bool null", "host-policy.json", `{"protected_paths":["/tmp/**"],"restrict":{"read":null}}`, "restrict.read"},
		{"unknown restrict key", "host-policy.yaml", "protected_paths: [\"/tmp/**\"]\nrestrict:\n  search: true\n", "restrict.search"},
		{"unknown top-level key", "host-policy.yaml", "protected_paths: [\"/tmp/**\"]\nversion: 1\n", "version"},
		{"tools wrapper", "host-policy.yaml", "tools:\n  protected_paths: [\"/tmp/**\"]\n", "tools"},
		{"only empty glob", "host-policy.yaml", "protected_paths: [\"\"]\n", "at least one protection"},
		{"no protection", "host-policy.toml", "restrict = { read = false }\n", "at least one protection"},
		{"control in glob", "host-policy.json", `{"protected_paths":["/tmp/\u0000/**"]}`, "protected_paths[0]"},
		{"unknown extension", "host-policy.ini", "protected_paths=[\"/tmp/**\"]\n", ".yaml"},
		{"json duplicate protected_paths", "host-policy.json", `{"protected_paths":["/tmp/ok/**"],"protected_paths":[]}`, "duplicate"},
		{"json duplicate restrict masks invalid", "host-policy.json", `{"protected_paths":["/tmp/ok/**"],"restrict":{"oops":1},"restrict":{"read":true}}`, "duplicate"},
		{"json duplicate restrict member", "host-policy.json", `{"protected_paths":["/tmp/ok/**"],"restrict":{"read":"oops","read":true}}`, "duplicate"},
		{"json trailing document", "host-policy.json", `{"protected_paths":["/tmp/ok/**"]}{"restrict":{"read":true}}`, "trailing"},
		{"json invalid UTF-8 path", "host-policy.json", "{\"protected_paths\":[\"/tmp/\xff\"],\"restrict\":{\"read\":true}}", "UTF-8"},
		{"json high surrogate path", "host-policy.json", `{"protected_paths":["/tmp/\ud800"],"restrict":{"read":true}}`, "surrogate"},
		{"json low surrogate path", "host-policy.json", `{"protected_paths":["/tmp/\udc00"],"restrict":{"read":true}}`, "surrogate"},
		{"json high surrogate not paired", "host-policy.json", `{"protected_paths":["/tmp/\ud834x"],"restrict":{"read":true}}`, "surrogate"},
		{"json null key impossible", "host-policy.json", `{"protected_paths":["/tmp/ok/**"],"restrict":{"read":null}}`, "restrict.read"},
		{"yaml second document", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\n---\ntools: {}\n", "document"},
		{"yaml invalid trailing document", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\n---\ninvalid: [\n", "document"},
		{"yaml trailing document marker", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\n---\n", "document"},
		{"yaml null key", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\nnull: false\n", "string"},
		{"yaml binary tag", "host-policy.yaml", "protected_paths:\n  - \"/tmp/ok/**\"\n  - !!binary L3RtcA==\n", "binary"},
		{"yaml merge key", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\nrestrict:\n  <<: {read: true}\n", "merge"},
		{"yaml duplicate key", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\nrestrict:\n  read: true\n  read: false\n", "duplicate"},
		{"yaml duplicate top key", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\nprotected_paths: [\"/tmp/other/**\"]\n", "duplicate"},
		{"yaml alias wrong type", "host-policy.yaml", "protected_paths: [\"/tmp/ok/**\"]\nrestrict:\n  read: &flag \"true\"\n  grep: *flag\n", "must be a boolean"},
		{"yaml alias binary tag", "host-policy.yaml", "protected_paths:\n  - \"/tmp/ok/**\"\n  - &raw !!binary L3RtcA==\n  - *raw\n", "binary"},
		{"toml duplicate top key", "host-policy.toml", "protected_paths = [\"/tmp/ok/**\"]\nprotected_paths = [\"/tmp/other/**\"]\n", "protected_paths"},
		{"toml duplicate restrict key", "host-policy.toml", "protected_paths = [\"/tmp/ok/**\"]\n[restrict]\nread = true\nread = false\n", "read"},
		{"toml duplicate restrict table", "host-policy.toml", "protected_paths = [\"/tmp/ok/**\"]\n[restrict]\nread = true\n[restrict]\ngrep = true\n", "restrict"},
		{"toml duplicate inline key", "host-policy.toml", "protected_paths = [\"/tmp/ok/**\"]\nrestrict = { read = true, read = false }\n", "read"},
	}
	baseDir := t.TempDir()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeHostTestFile(t, filepath.Join(baseDir, "policy-"+strconv.Itoa(i)+filepath.Ext(tc.file)), tc.body)
			_, err := loadWorkspaceHostPolicy(path)
			if err == nil {
				t.Fatal("loadWorkspaceHostPolicy accepted an invalid policy")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to name %q", err, tc.want)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.json")
		_, err := loadWorkspaceHostPolicy(missing)
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("error = %v, want it to name %s", err, missing)
		}
	})
}

func TestWorkspaceHostPolicyIsDedicatedAndReadOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	path := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy.yaml"),
		"protected_paths:\n  - \"/tmp/protected/**\"\nrestrict:\n  read: true\n")
	first, err := loadWorkspaceHostPolicy(path)
	if err != nil {
		t.Fatalf("loading the dedicated host policy: %v", err)
	}
	if strings.Join(first.ProtectedPaths, ",") != "/tmp/protected/**" || !first.RestrictRead {
		t.Fatalf("loaded policy = %+v, want the file's values", first)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("loading a host policy created files in the home directory: %v", entries)
	}
	if err := os.WriteFile(path, []byte("protected_paths:\n  - \"/tmp/other/**\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if strings.Join(first.ProtectedPaths, ",") != "/tmp/protected/**" {
		t.Errorf("the loaded policy changed after the file was rewritten: %+v", first)
	}
	second, err := loadWorkspaceHostPolicy(path)
	if err != nil {
		t.Fatalf("reloading the host policy: %v", err)
	}
	if strings.Join(second.ProtectedPaths, ",") != "/tmp/other/**" || second.RestrictRead {
		t.Errorf("reloaded policy = %+v, want the rewritten values", second)
	}

	sessionSettings := writeHostTestFile(t, filepath.Join(t.TempDir(), "settings.yaml"),
		"version: 1\ntools:\n  protected_paths:\n    - \"/tmp/protected/**\"\n")
	if _, err := loadWorkspaceHostPolicy(sessionSettings); err == nil {
		t.Error("a session settings file was accepted as a host policy")
	} else if !strings.Contains(err.Error(), "tools") {
		t.Errorf("session settings refusal = %v, want it to name the unsupported key", err)
	}
}

func TestWorkspaceHostFlagsReachTheOptions(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	policy := writeHostTestFile(t, filepath.Join(dir, "host-policy.yaml"),
		"protected_paths:\n  - \"/tmp/protected/**\"\nrestrict:\n  read: true\n  patch: true\n")
	name := "POO_STAGE9_BIND_TOKEN"
	setHostTestEnv(t, name, workspaceHostTestSecret, true)
	listen := "unix://" + filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
	inv, err := clicontract.Parse(pooApp(io.Discard), []string{
		"workspace", "host",
		"--listen", listen,
		"--credential-env", name,
		"--root", root,
		"--settings", policy,
	})
	if err != nil {
		t.Fatalf("parsing workspace host flags: %v", err)
	}
	opts, err := workspaceHostOptionsFrom(inv)
	if err != nil {
		t.Fatalf("binding workspace host flags: %v", err)
	}
	if opts.listen != listen {
		t.Errorf("listen = %q, want %q", opts.listen, listen)
	}
	if opts.credentialEnv != name {
		t.Errorf("credentialEnv = %q, want %q", opts.credentialEnv, name)
	}
	if opts.root != canonicalHostRoot(t, root) {
		t.Errorf("root = %q, want %q", opts.root, canonicalHostRoot(t, root))
	}
	if !reflect.DeepEqual(opts.policy, workspaceHostPolicy{
		ProtectedPaths: []string{"/tmp/protected/**"},
		RestrictRead:   true,
		RestrictPatch:  true,
	}) {
		t.Errorf("policy = %+v, want the loaded policy", opts.policy)
	}
}
