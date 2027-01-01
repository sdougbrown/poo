package standard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/safety/exec"

	lspmanifest "github.com/sdougbrown/poo/ext/lsp/manifest"
	mcpmanifest "github.com/sdougbrown/poo/ext/mcp/manifest"
)

func launcherTemplate(t *testing.T, source string) mcpmanifest.Template {
	t.Helper()
	parsed, err := mcpmanifest.ParseTemplate(source)
	if err != nil {
		t.Fatalf("parsing the template %q: %v", source, err)
	}
	return parsed
}

func launcherSentinelScript(t *testing.T, sentinel string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "started.sh")
	body := "#!/bin/sh\nprintf ran > '" + sentinel + "'\n"
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("writing the sentinel script: %v", err)
	}
	return path
}

// TestLinkedLaunchersKeepMandatoryCredentialsOutOfTemplates covers the
// launcher boundary: an MCP command, argument or aliased environment value
// and an LSP command or argument that names a workspace credential never
// resolves. A workspace credential name is in the deny set even when the
// operator listed it among ordinary scrubbed names.
func TestLinkedLaunchersKeepMandatoryCredentialsOutOfTemplates(t *testing.T) {
	const name = "POO_WS_SECRET"
	const secret = "workspace-secret-value"
	t.Setenv(name, secret)
	scrub := exec.Scrub{Names: []string{name}, Deny: []string{name}}

	t.Run("mcp command", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "mcp-command-started")
		script := launcherSentinelScript(t, sentinel)
		t.Setenv(name, script)
		launcher := linkedMCPLauncher("test")
		running, err := launcher(context.Background(), config.MCPLaunchSelection{
			SessionID:  "s1",
			WorkingDir: t.TempDir(),
			Scrub:      scrub,
			Servers: []mcpmanifest.Server{{
				Name:    "srv",
				Command: launcherTemplate(t, "${"+name+"}"),
			}},
		})
		if err == nil {
			_ = running.Close()
			t.Fatal("the MCP server launched with a workspace credential as its command")
		}
		if !strings.Contains(err.Error(), `environment variable "`+name+`" is not set`) {
			t.Errorf("launch error = %v, want the denied variable named as unset", err)
		}
		if strings.Contains(err.Error(), script) {
			t.Errorf("launch error leaked the credential path %q: %v", script, err)
		}
		if _, statErr := os.Stat(sentinel); statErr == nil {
			t.Error("the MCP command credential started a process")
		}
	})

	t.Run("mcp argument", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "mcp-argument-started")
		launcher := linkedMCPLauncher("test")
		running, err := launcher(context.Background(), config.MCPLaunchSelection{
			SessionID:  "s1",
			WorkingDir: t.TempDir(),
			Scrub:      scrub,
			Servers: []mcpmanifest.Server{{
				Name:    "srv",
				Command: launcherTemplate(t, "/bin/sh"),
				Args: []mcpmanifest.Template{
					launcherTemplate(t, "-c"),
					launcherTemplate(t, "printf ran > '"+sentinel+"'"),
					launcherTemplate(t, "${"+name+"}"),
				},
			}},
		})
		if err == nil {
			_ = running.Close()
			t.Fatal("the MCP server launched with a workspace credential as an argument")
		}
		if !strings.Contains(err.Error(), `environment variable "`+name+`" is not set`) {
			t.Errorf("launch error = %v, want the denied variable named as unset", err)
		}
		if _, statErr := os.Stat(sentinel); statErr == nil {
			t.Error("the MCP argument credential started a process")
		}
	})

	t.Run("mcp aliased environment value", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "mcp-env-started")
		launcher := linkedMCPLauncher("test")
		running, err := launcher(context.Background(), config.MCPLaunchSelection{
			SessionID:  "s1",
			WorkingDir: t.TempDir(),
			Scrub:      scrub,
			Servers: []mcpmanifest.Server{{
				Name:    "srv",
				Command: launcherTemplate(t, "/bin/sh"),
				Args: []mcpmanifest.Template{
					launcherTemplate(t, "-c"),
					launcherTemplate(t, "printf %s \"$ALIAS\" > '"+sentinel+"'"),
				},
				Env: map[string]mcpmanifest.Template{"ALIAS": launcherTemplate(t, "${"+name+"}")},
			}},
		})
		if err == nil {
			_ = running.Close()
			t.Fatal("the MCP server launched with a workspace credential in an aliased environment value")
		}
		if !strings.Contains(err.Error(), `environment variable "`+name+`" is not set`) {
			t.Errorf("launch error = %v, want the denied variable named as unset", err)
		}
		if _, statErr := os.Stat(sentinel); statErr == nil {
			t.Error("the aliased MCP environment value started a process")
		}
	})

	lspSet := func(t *testing.T, server map[string]any) *lspmanifest.Set {
		t.Helper()
		body, err := json.Marshal(map[string]any{"servers": map[string]any{"py": server}})
		if err != nil {
			t.Fatalf("encoding the lsp manifest: %v", err)
		}
		path := filepath.Join(t.TempDir(), "lsp.json")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatalf("writing the lsp manifest: %v", err)
		}
		set, err := lspmanifest.Load(path)
		if err != nil {
			t.Fatalf("loading the lsp manifest: %v", err)
		}
		return set
	}
	startLocator := func(t *testing.T, set *lspmanifest.Set) config.LSPLocator {
		t.Helper()
		locator, err := linkedLSPLauncher()(context.Background(), config.LSPLaunchSelection{
			SessionID:  "s1",
			WorkingDir: t.TempDir(),
			Scrub:      scrub,
			Set:        set,
		})
		if err != nil {
			t.Fatalf("building the lsp locator: %v", err)
		}
		return locator
	}

	t.Run("lsp command", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "lsp-command-started")
		script := launcherSentinelScript(t, sentinel)
		t.Setenv(name, script)
		set := lspSet(t, map[string]any{"command": "${" + name + "}", "extensions": []any{".py"}})
		locator := startLocator(t, set)
		defer locator.Stop()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("x"), 0o600); err != nil {
			t.Fatalf("writing the fixture file: %v", err)
		}
		_, _, note := locator.SymbolAnswers(context.Background(), "defs", "Thing", filepath.Join(dir, "app.py"), dir, "s1")
		if !strings.Contains(note, `environment variable "`+name+`" is not set`) {
			t.Errorf("lsp note = %q, want the denied variable named as unset", note)
		}
		if strings.Contains(note, script) {
			t.Errorf("lsp note leaked the credential path %q: %q", script, note)
		}
		if _, statErr := os.Stat(sentinel); statErr == nil {
			t.Error("the LSP command credential started a process")
		}
	})

	t.Run("lsp argument", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "lsp-argument-started")
		set := lspSet(t, map[string]any{
			"command":    "/bin/sh",
			"args":       []any{"-c", "printf ran > '" + sentinel + "'", "--", "${" + name + "}"},
			"extensions": []any{".py"},
		})
		locator := startLocator(t, set)
		defer locator.Stop()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("x"), 0o600); err != nil {
			t.Fatalf("writing the fixture file: %v", err)
		}
		_, _, note := locator.SymbolAnswers(context.Background(), "defs", "Thing", filepath.Join(dir, "app.py"), dir, "s1")
		if !strings.Contains(note, `environment variable "`+name+`" is not set`) {
			t.Errorf("lsp note = %q, want the denied variable named as unset", note)
		}
		if _, statErr := os.Stat(sentinel); statErr == nil {
			t.Error("the LSP argument credential started a process")
		}
	})
}
