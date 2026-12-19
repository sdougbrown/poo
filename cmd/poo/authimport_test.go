package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthImportPiUnknownSettings(t *testing.T) {
	for _, mode := range []string{"strict", "lenient"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			pi := piCredential(t, dir, "an-access-token-from-pi", 4102444800000)
			settings := filepath.Join(dir, "settings.yaml")
			data := "version: 1\nfuture_flag: true\nauth_file: " + filepath.Join(dir, "auth.json") + "\n"
			if err := os.WriteFile(settings, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"auth", "import", "pi", "--settings", settings, "--from", pi}
			if mode == "strict" {
				code, stderr := runCLI(t, append(args, "--strict-settings")...)
				if code != usageExitCode || !strings.Contains(stderr, "unknown_field") || !strings.Contains(stderr, "future_flag") {
					t.Fatalf("want unknown-field usage error, got exit %d: %s", code, stderr)
				}
				return
			}
			code, stderr := runCLI(t, args...)
			if code != 0 || !strings.Contains(stderr, `poo auth import: warning: settings: unknown key "future_flag"`) {
				t.Fatalf("want successful import with warning, got exit %d: %s", code, stderr)
			}
		})
	}
}
