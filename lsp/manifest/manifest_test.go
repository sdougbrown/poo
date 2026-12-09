package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSingleFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lsp.json")
	write(t, path, `{"servers": {"pyright": {"command": "pyright-langserver", "args": ["--stdio"], "extensions": [".py", "pyi"]}}}`)
	set, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if names := set.Names(); len(names) != 1 || names[0] != "pyright" {
		t.Fatalf("Names() = %v, want [pyright]", names)
	}
	server, ok := set.Lookup("pyright")
	if !ok {
		t.Fatal("Lookup(pyright) came back empty")
	}
	command, err := server.Command.Resolve(nil, "")
	if err != nil {
		t.Fatalf("command resolve: %v", err)
	}
	if command != "pyright-langserver" || len(server.Args) != 1 {
		t.Fatalf("server command = %q, args = %d", command, len(server.Args))
	}
	arg, err := server.Args[0].Resolve(nil, "")
	if err != nil || arg != "--stdio" {
		t.Fatalf("arg = %q, %v", arg, err)
	}
	// The extension normalizes: claimed as "pyi", answered as ".pyi".
	if _, ok := set.ForExtension(".py"); !ok {
		t.Fatal("ForExtension(.py) found nothing")
	}
	if server, ok := set.ForExtension("pyi"); !ok || server.Name != "pyright" {
		t.Fatalf("ForExtension(pyi) = %v, %v", server, ok)
	}
}

func TestLoadDirectorySortedJSONOnly(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "b.json"), `{"servers": {"b": {"command": "b", "extensions": [".b"]}}}`)
	write(t, filepath.Join(dir, "a.json"), `{"servers": {"a": {"command": "a", "extensions": [".a"]}}}`)
	write(t, filepath.Join(dir, "notes.txt"), "not a manifest")
	set, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if names := set.Names(); len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("Names() = %v, want [a b]", names)
	}
}

func TestLoadRejectsDuplicateNameAndExtension(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "one.json"), `{"servers": {"rust": {"command": "rust-analyzer", "extensions": [".rs"]}}}`)
	write(t, filepath.Join(dir, "two.json"), `{"servers": {"rust": {"command": "other", "extensions": [".go"]}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "both define") {
		t.Fatalf("duplicate name error = %v", err)
	}
	write(t, filepath.Join(dir, "two.json"), `{"servers": {"backup": {"command": "other", "extensions": [".rs"]}}}`)
	if _, err := Load(filepath.Join(dir, "one.json"), filepath.Join(dir, "two.json")); err == nil || !strings.Contains(err.Error(), "both claim") {
		t.Fatalf("duplicate extension error = %v", err)
	}
}

func TestLoadRejectsUnknownKeysAndBadEntries(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "lsp.json"), `{"servers": {}, "extra": 1}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown top-level key error = %v", err)
	}
	write(t, filepath.Join(dir, "lsp.json"), `{"servers": {"py": {"command": "py", "extensions": [".py"], "color": "red"}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "servers.py.color") {
		t.Fatalf("unknown entry key error = %v", err)
	}
	write(t, filepath.Join(dir, "lsp.json"), `{"servers": {"py": {"extensions": [".py"]}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "names no command") {
		t.Fatalf("no command error = %v", err)
	}
	write(t, filepath.Join(dir, "lsp.json"), `{"servers": {"py": {"command": "py", "extensions": []}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "claims no extensions") {
		t.Fatalf("no extensions error = %v", err)
	}
	write(t, filepath.Join(dir, "lsp.json"), `{"servers": {}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "names no servers") {
		t.Fatalf("empty servers error = %v", err)
	}
	// A manifest with no servers key at all names no servers, the way
	// an empty one does.
	write(t, filepath.Join(dir, "lsp.json"), `{}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "names no servers") {
		t.Fatalf("no servers key error = %v", err)
	}
}

// TestLoadRejectsDuplicateKeys pins the reference page's rejection: a
// key two objects name — the top level's or a server's — fails the
// load, because a decode would silently keep the last one.
func TestLoadRejectsDuplicateKeys(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "lsp.json"),
		`{"servers": {"py": {"command": "py", "extensions": [".py"]}}, "servers": {"rs": {"command": "py", "extensions": [".go"]}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), `"servers"`) {
		t.Fatalf("duplicate top-level key error = %v", err)
	}
	write(t, filepath.Join(dir, "lsp.json"),
		`{"servers": {"py": {"command": "py", "extensions": [".py"]}, "py": {"command": "other", "extensions": [".go"]}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate server key error = %v", err)
	}
}

func TestForExtensionMissing(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "lsp.json"), `{"servers": {"py": {"command": "py", "extensions": [".py"]}}}`)
	set, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := set.ForExtension(".rs"); ok {
		t.Fatal("ForExtension(.rs) found a server that claims nothing")
	}
}

// TestLoadDiscoveryMatchesTheScanner proves the discovery is the shared
// scanner's: a `.JSON`-suffixed manifest loads the way a lowercase one
// does, a non-manifest file in the directory is skipped, and a named
// path that is not a .json file fails the load instead of reaching the
// decoder.
func TestLoadDiscoveryMatchesTheScanner(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "one.JSON"), `{"servers": {"py": {"command": "py", "extensions": [".py"]}}}`)
	write(t, filepath.Join(dir, "notes.txt"), "not a manifest")
	set, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if names := set.Names(); len(names) != 1 || names[0] != "py" {
		t.Fatalf("Names() = %v, want [py]", names)
	}
	if _, err := Load(filepath.Join(dir, "notes.txt")); err == nil || !strings.Contains(err.Error(), "not a .json file") {
		t.Fatalf("named non-json error = %v", err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}
