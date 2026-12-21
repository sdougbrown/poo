package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/ui/repl"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestAttachEmptyServer(t *testing.T) {
	t.Setenv(client.EnvServer, "relative")
	for _, door := range []string{"repl", "tui"} {
		if code, msg := runCLI(t, door, "--server="); code != 2 || !strings.Contains(msg, "--server") {
			t.Errorf("%s: %d %s", door, code, msg)
		}
		if code, msg := runCLI(t, door, "--server", "relative"); code != 2 || strings.Contains(msg, "--standalone") {
			t.Errorf("%s invalid --server: %d %s", door, code, msg)
		}
	}
}

func TestAttachedContinueSkipsExternalLock(t *testing.T) {
	path, _ := startTestServer(t)
	dir := filepath.Dir(path)
	conn, _ := dialTestServer(t, path)
	create := func(mode string) string {
		var info protocol.SessionInfo
		serverCall(t, conn, protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: dir, Mode: mode}, &info)
		return info.SessionID
	}
	older := create("ephemeral")
	newer := create("logged")
	serverCall(t, conn, protocol.MethodSessionClose, protocol.CloseParams{SessionID: newer}, nil)
	lock, err := session.Acquire(session.LockPath(filepath.Join(dir, "sessions"), newer))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	got, err := commands.Open(conn, commands.Session{WorkingDir: dir, Continue: true})
	if err != nil || got.SessionID != older {
		t.Fatalf("continue: got %q, %v; want %q", got.SessionID, err, older)
	}
	emptyDir := t.TempDir()
	s, code, msg := resolveDoor(t, "--server", path, "--working-dir", emptyDir, "--continue")
	if code != 0 || s.startServer == nil {
		t.Fatalf("resolveDoor continue empty: %d %s", code, msg)
	}
	var out strings.Builder
	code = repl.Run(repl.Options{WorkingDir: emptyDir, Attached: true, Continue: true, StartServer: s.startServer, In: strings.NewReader(""), Out: &out})
	if code != usageExitCode || !strings.Contains(out.String(), "no session to continue") {
		t.Fatalf("attached continue empty: exit %d; out %s", code, out.String())
	}
	// Attached --resume with explicit mismatched --working-dir refuses with exit 2.
	s2, code, msg := resolveDoor(t, "--server", path, "--working-dir", emptyDir, "--resume", older)
	if code != 0 || s2.startServer == nil || !s2.verifyResumeDir {
		t.Fatalf("resolveDoor resume mismatch: %d %s", code, msg)
	}
	var out2 strings.Builder
	code = repl.Run(repl.Options{WorkingDir: emptyDir, VerifyResumeDir: s2.verifyResumeDir, Attached: true, ResumeID: s2.resumeID, StartServer: s2.startServer, In: strings.NewReader(""), Out: &out2})
	if code != usageExitCode || !strings.Contains(out2.String(), "works in") {
		t.Fatalf("attached resume wrong dir: exit %d; out %s", code, out2.String())
	}
	// Attached --resume with a nonexistent session ID refuses with exit 2.
	s3, code, msg := resolveDoor(t, "--server", path, "--working-dir", dir, "--resume", "missing-session-id")
	if code != 0 || !s3.attached {
		t.Fatalf("resolveDoor resume missing: %d %s", code, msg)
	}
	var out3 strings.Builder
	code = repl.Run(repl.Options{WorkingDir: dir, Attached: true, ResumeID: s3.resumeID, StartServer: s3.startServer, In: strings.NewReader(""), Out: &out3})
	if code != usageExitCode {
		t.Fatalf("attached resume missing: exit %d; out %s", code, out3.String())
	}
}

func TestAutoAttachRefusesProcessFlagWhenServerRunning(t *testing.T) {
	path, _ := startTestServer(t)
	dir := socketDir(t)
	t.Chdir(dir)
	settings := filepath.Join(dir, "settings.yaml")
	t.Setenv("POO_SETTINGS", settings)
	t.Setenv(client.EnvServer, "")
	if err := os.WriteFile(settings, []byte(fmt.Sprintf("version: 1\nserver: {auto_attach: true, socket: %q}\n", path)), 0600); err != nil {
		t.Fatal(err)
	}
	_, code, msg := resolveDoor(t, "--executor", "local")
	if code != usageExitCode || !strings.Contains(msg, "cannot configure a running server") {
		t.Fatalf("auto_attach + --executor: code=%d msg=%s", code, msg)
	}
}

func TestAttachmentFlags(t *testing.T) {
	t.Setenv(client.EnvServer, "")
	for _, door := range []string{"repl", "tui"} {
		for _, flags := range [][]string{{"--attach", "--standalone"}, {"--server", "/x", "--standalone"}, {"--attach", "--executor", "local"}, {"--attach", "--settings", "absent"}, {"--attach", "--context-limit", "42"}} {
			code, msg := runCLI(t, append([]string{door}, flags...)...)
			if code != 2 || !strings.Contains(msg, "--standalone") {
				t.Errorf("%s %v: %d %s", door, flags, code, msg)
			}
		}
	}
}

func resolveDoor(t *testing.T, args ...string) (doorSession, int, string) {
	t.Helper()
	inv, err := clicontract.Parse(pooApp(io.Discard), append([]string{"repl"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	o := replOptions{door: doorRepl}
	o.bind(inv)
	var stderr strings.Builder
	s, code, _ := o.resolve(inv, "poo repl", &stderr)
	return s, code.code, stderr.String()
}

func TestTransportPrecedence(t *testing.T) {
	dir := socketDir(t)
	t.Chdir(dir)
	settings := filepath.Join(dir, "settings.yaml")
	t.Setenv("POO_SETTINGS", settings)
	path := filepath.Join(dir, "absent")
	if err := os.WriteFile(settings, []byte(fmt.Sprintf("version: 1\nserver: {auto_attach: true, socket: %q}\n", path)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		env  string
		args []string
		code int
		msg  string
	}{
		{path, []string{"--standalone"}, 0, ""},
		{path, nil, 1, "--standalone"},
		{"", []string{"--attach"}, 1, "--standalone"},
		{"", []string{"--server", path}, 1, "--standalone"},
		{"", nil, 0, "poo: server not running; starting standalone"},
		{"relative", nil, 1, "--standalone"},
	} {
		t.Setenv(client.EnvServer, tt.env)
		s, code, msg := resolveDoor(t, tt.args...)
		if code != tt.code || s.startServer != nil || !strings.Contains(msg, tt.msg) || tt.msg == "" && msg != "" {
			t.Errorf("%+v: %d %s", tt, code, msg)
		}
	}
}

func TestAttachedCreateUsesRepoProfile(t *testing.T) {
	path, _ := startTestServer(t)
	settings := filepath.Join(filepath.Dir(path), "settings.yaml")
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	// The daemon initialized with code. Without an interactive profile key,
	// CreateParams.Profile stays empty so the server resolves the repo's
	// profile: base rather than masking it with the handshake default.
	if err := os.WriteFile(settings, append(body, []byte("profile: base\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POO_SETTINGS", settings)
	t.Setenv(client.EnvServer, "relative")
	dir := t.TempDir()
	s, code, msg := resolveDoor(t, "--server", path, "--working-dir", dir, "--model", "test")
	if code != 0 || s.startServer == nil {
		t.Fatal(code, msg)
	}
	var out strings.Builder
	code = repl.Run(repl.Options{WorkingDir: s.workingDir, Attached: true, ReconnectServer: s.reconnectServer, Profile: s.profile, Model: s.model, StartServer: s.startServer, In: strings.NewReader("/detach\n"), Out: &out})
	if code != 0 || !strings.Contains(out.String(), "poo --server "+path+" --resume ") {
		t.Fatal(out.String())
	}
	t.Setenv(client.EnvServer, "")
	rows := serverRows(t, path)
	if len(rows) != 1 || rows[0].WorkingDir != dir {
		t.Fatalf("sessions %+v", rows)
	}
	meta, err := session.MetadataOf(filepath.Join(filepath.Dir(path), "sessions"), rows[0].SessionID)
	if err != nil || meta.Profile != "base" {
		t.Fatalf("profile %s: %v", meta.Profile, err)
	}
	// When repl_profile is configured, attached mode honors it just like standalone.
	if err := os.WriteFile(settings, append(body, []byte("profile: base\nrepl_profile: search\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	s2, code, msg := resolveDoor(t, "--server", path, "--working-dir", dir, "--model", "test")
	if code != 0 || s2.startServer == nil || s2.profile != "search" {
		t.Fatalf("repl_profile on attach: profile=%q code=%d msg=%s", s2.profile, code, msg)
	}
	var out2 strings.Builder
	code = repl.Run(repl.Options{WorkingDir: s2.workingDir, Attached: true, ReconnectServer: s2.reconnectServer, Profile: s2.profile, Model: s2.model, StartServer: s2.startServer, In: strings.NewReader("/kill\n"), Out: &out2})
	if code != 0 {
		t.Fatalf("repl_profile run: code=%d out=%s", code, out2.String())
	}
}

func TestAttachedReopen(t *testing.T) {
	path, _ := startTestServer(t)
	dir := filepath.Dir(path)
	t.Setenv(client.EnvServer, path)
	t.Setenv("POO_SETTINGS", filepath.Join(dir, "settings.yaml"))
	owner, _ := dialTestServer(t, path)
	for _, mode := range []string{"logged", "ephemeral"} {
		var info protocol.SessionInfo
		serverCall(t, owner, protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: dir, Mode: mode}, &info)
		for _, flags := range [][]string{{"--continue"}, {"--resume", info.SessionID}} {
			if _, code, msg := resolveDoor(t, append([]string{"--working-dir", dir, "--ephemeral"}, flags...)...); code != usageExitCode || !strings.Contains(msg, "without one") {
				t.Fatalf("ephemeral + %v: %d %s", flags, code, msg)
			}
			s, code, msg := resolveDoor(t, append([]string{"--working-dir", dir}, flags...)...)
			if code != 0 || !s.attached {
				t.Fatalf("%v: %d %s", flags, code, msg)
			}
			var out strings.Builder
			code = repl.Run(repl.Options{WorkingDir: dir, Attached: true, Continue: s.cont, ResumeID: s.resumeID, StartServer: s.startServer, In: strings.NewReader("/quit\nd\n"), Out: &out})
			if code != 0 || !strings.Contains(out.String(), "poo --attach --resume "+info.SessionID) {
				t.Fatalf("%v %s: %d %s", flags, mode, code, out.String())
			}
		}
		var page protocol.ListResult
		serverCall(t, owner, protocol.MethodSessionList, protocol.ListParams{LiveOnly: true}, &page)
		if len(page.Sessions) != 1 || page.Sessions[0].SessionID != info.SessionID || page.Sessions[0].Attachments != 1 {
			t.Fatalf("after detach: %+v", page)
		}
		serverCall(t, owner, protocol.MethodSessionClose, protocol.CloseParams{SessionID: info.SessionID}, nil)
	}
}

func TestAttachRepresentedFlagsParity(t *testing.T) {
	specNames := map[string]bool{}
	for _, flag := range serverFlagSpecs() {
		specNames[flag.Name] = true
	}
	createType := reflect.TypeFor[protocol.CreateParams]()
	representedFields := map[string]bool{}
	for flagName, fieldName := range attachRepresentedFlags {
		if !specNames[flagName] {
			t.Errorf("attachRepresentedFlags[%q] is not in serverFlagSpecs", flagName)
		}
		if _, ok := createType.FieldByName(fieldName); !ok {
			t.Errorf("attachRepresentedFlags[%q] references unknown CreateParams field %q", flagName, fieldName)
		}
		representedFields[fieldName] = true
	}
	// Fields on CreateParams that intentionally stay server-side / unforwarded
	// from interactive CLI flags when attaching.
	unforwardedFields := map[string]bool{
		"Name":            true,
		"PromptOverrides": true,
		"SessionDir":      true,
	}
	for i := range createType.NumField() {
		name := createType.Field(i).Name
		if !representedFields[name] && !unforwardedFields[name] {
			t.Errorf("CreateParams.%s is neither mapped in attachRepresentedFlags nor listed as unforwarded", name)
		}
	}
}
