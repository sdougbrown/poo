package patch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// shadowTargets returns the prepared call's targets.
func shadowTargets(t *testing.T, p core.Prepared) []string {
	t.Helper()
	lister, ok := p.(core.TargetLister)
	if !ok {
		t.Fatal("prepared call has no targets")
	}
	return lister.Targets()
}

// shadowPaths returns the patch's paths in the model's own spelling.
func shadowPaths(t *testing.T, p core.Prepared) []string {
	t.Helper()
	lister, ok := p.(core.PathLister)
	if !ok {
		t.Fatal("prepared call has no paths")
	}
	return lister.Paths()
}

// shadowPatchText returns the patch document from the arguments a
// decision model sees, or from the canonical key.
func shadowPatchText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var args struct {
		Patch string `json:"patch"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatalf("patch arguments: %v", err)
	}
	return args.Patch
}

func shadowRaw(t *testing.T, doc string) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(map[string]any{"patch": doc})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func shadowUpdate(path string) string {
	return "*** Begin Patch\n*** Update File: " + path + "\n@@\n-x\n+y\n*** End Patch\n"
}

// TestShadowPrepareUsesNoLocalFS covers the remote shadow path: every parsed
// target joins the host root lexically, with no local filesystem access,
// home expansion or symlink resolution.
func TestShadowPrepareUsesNoLocalFS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	hostRoot := filepath.Join(t.TempDir(), "missing", "host-root")
	env := core.PrepareEnv{WorkingDir: hostRoot, Remote: true}
	doc := "*** Begin Patch\n*** Update File: a.txt\n@@\n-x\n+y\n*** Update File: b.txt\n*** Move to: sub/moved.txt\n@@\n-x\n+y\n*** End Patch\n"
	prep, err := New().Prepare(shadowRaw(t, doc), env)
	if err != nil {
		t.Fatalf("Prepare on a nonexistent client root: %v", err)
	}
	want := []string{filepath.Join(hostRoot, "a.txt"), filepath.Join(hostRoot, "b.txt"), filepath.Join(hostRoot, "sub", "moved.txt")}
	targets := shadowTargets(t, prep)
	if len(targets) != len(want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Errorf("targets[%d] = %q, want %q", i, targets[i], want[i])
		}
	}
	paths := shadowPaths(t, prep)
	wantPaths := []string{"a.txt", "b.txt", "sub/moved.txt"}
	if strings.Join(paths, ",") != strings.Join(wantPaths, ",") {
		t.Errorf("paths = %v, want the model's spelling %v", paths, wantPaths)
	}
	if got := prep.Summary(); got != "update a.txt; update b.txt" || strings.Contains(got, hostRoot) {
		t.Errorf("summary = %q, want the model's spelling without the host root", got)
	}
	keyer, ok := prep.(core.CanonicalKeyer)
	if !ok {
		t.Fatal("prepared call has no canonical key")
	}
	if got := shadowPatchText(t, keyer.CanonicalKey()); got != doc {
		t.Errorf("canonical patch = %q, want the patch document", got)
	}
	evidencer, ok := prep.(core.EvidenceArgumenter)
	if !ok {
		t.Fatal("prepared call has no evidence arguments")
	}
	if got := shadowPatchText(t, evidencer.EvidenceArguments()); got != doc {
		t.Errorf("evidence patch = %q, want the patch document", got)
	}
	tildeDoc := shadowUpdate("~/note.txt")
	prep, err = New().Prepare(shadowRaw(t, tildeDoc), env)
	if err != nil {
		t.Fatalf("Prepare with ~: %v", err)
	}
	if got := shadowTargets(t, prep); len(got) != 1 || got[0] != filepath.Join(hostRoot, "~", "note.txt") {
		t.Errorf("~ targets = %v, want the literal tilde under the host root", got)
	}
	if got := shadowPaths(t, prep); len(got) != 1 || got[0] != "~/note.txt" {
		t.Errorf("~ paths = %v, want the literal model spelling", got)
	}
	if got := prep.Summary(); got != "update ~/note.txt" || strings.Contains(got, hostRoot) {
		t.Errorf("~ summary = %q, want the literal model spelling", got)
	}

	clientRoot := t.TempDir()
	secret := filepath.Join(clientRoot, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(clientRoot, "link.txt")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(clientRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	shadow := core.PrepareEnv{WorkingDir: clientRoot, Remote: true, ProtectedPaths: []string{secret}, RestrictPatch: true}
	for _, tc := range []struct{ arg, want string }{
		{"link.txt", filepath.Join(clientRoot, "link.txt")},
		{"escape/file.txt", filepath.Join(clientRoot, "escape", "file.txt")},
	} {
		prep, err := New().Prepare(shadowRaw(t, shadowUpdate(tc.arg)), shadow)
		if err != nil {
			t.Fatalf("shadow Prepare(%q) resolved or protected the local symlink: %v", tc.arg, err)
		}
		if got := shadowTargets(t, prep); len(got) != 1 || got[0] != tc.want {
			t.Errorf("shadow Prepare(%q) targets = %v, want [%q]", tc.arg, got, tc.want)
		}
		if got := shadowPaths(t, prep); len(got) != 1 || got[0] != tc.arg {
			t.Errorf("shadow Prepare(%q) paths = %v, want the model spelling [%q]", tc.arg, got, tc.arg)
		}
		if got := prep.Summary(); got != "update "+tc.arg || strings.Contains(got, clientRoot) {
			t.Errorf("shadow Prepare(%q) summary = %q, want the model spelling", tc.arg, got)
		}
	}

	// Every target, including a move target, is checked lexically, and the
	// error keeps the model's spelling. A home glob is left to the host.
	guarded := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "secret", "key.txt")}}
	protectedDoc := "*** Begin Patch\n*** Update File: a.txt\n@@\n-x\n+y\n*** Update File: b.txt\n*** Move to: secret/key.txt\n@@\n-x\n+y\n*** End Patch\n"
	if _, err := New().Prepare(shadowRaw(t, protectedDoc), guarded); err == nil || !strings.Contains(err.Error(), "protected by configuration: secret/key.txt") {
		t.Errorf("protected error = %v, want the given target spelling", err)
	}
	if _, err := New().Prepare(shadowRaw(t, shadowUpdate(".ssh/id_rsa")), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{"~/.ssh/**"}}); err != nil {
		t.Errorf("home glob expanded on the client: %v", err)
	}
	if _, err := New().Prepare(shadowRaw(t, shadowUpdate("../outside.txt")), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, RestrictPatch: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory: ../outside.txt") {
		t.Errorf("restrict error = %v, want the given spelling", err)
	}
}
