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

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/core"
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
		"--listen",
		"--credential-env",
		"--root",
		"--settings",
		"protected_paths",
		"restrict",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the help does not name %q:\n%s", want, stdout)
		}
	}
	for _, forbidden := range []string{"--credential ", "--credential=", "--token", "--secret"} {
		if strings.Contains(stdout, forbidden) {
			t.Errorf("the help advertises a credential value flag %q:\n%s", forbidden, stdout)
		}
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
	if err := process.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signaling host: %v", err)
	}
	_ = process.waitExit(t, 15*time.Second)
	stdoutLines, stderrLines := process.snapshot()
	if strings.Contains(strings.Join(stdoutLines, "\n")+strings.Join(stderrLines, "\n"), workspaceHostTestSecret) {
		t.Errorf("process output holds the credential: stdout=%q stderr=%q", stdoutLines, stderrLines)
	}
	if runtime.GOOS == "linux" {
		cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(process.cmd.Process.Pid) + "/cmdline")
		if err == nil && strings.Contains(string(cmdline), workspaceHostTestSecret) {
			t.Errorf("process argv holds the credential: %q", cmdline)
		}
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
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				policyPath := writeHostTestFile(t, filepath.Join(t.TempDir(), "host-policy"+tc.ext), tc.body)
				code, stderr, stdout := runCLIWithStdout(t, workspaceHostCLIArgs(unixListen, workspaceHostTestEnv, root, policyPath)...)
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
		full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Skipf("opening /dev/full: %v", err)
		}
		defer full.Close()
		binary := buildTheBinary(t, nil)
		socketPath := filepath.Join(shortWorkspaceHostDir(t), "ws.sock")
		listen := "unix://" + socketPath
		cmd := exec.Command(binary, workspaceHostCLIArgs(listen, workspaceHostTestEnv, root, policy)...)
		cmd.Stdout = full
		cmd.Env = workspaceHostProcessEnv(workspaceHostTestEnv + "=" + workspaceHostTestSecret)
		var stderr syncBuffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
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
	cmd := exec.Command(binary, args...)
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeHostTestFile(t, filepath.Join(t.TempDir(), tc.file), tc.body)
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
