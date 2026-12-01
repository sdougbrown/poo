package outline_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

// A directory entry early in the listing must not stop the scan for sources beside the header.
func TestSiblingEvidenceLooksPastDirectories(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "api.h", "int slot(int key);\n")
	if err := os.Mkdir(filepath.Join(dir, "aaa"), 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, dir, "zzz.c", "int slot(int key) { return key; }\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"api.h"}`)
	if got.IsError || !strings.Contains(got.Text, "c from the sources beside it") || !strings.Contains(got.Text, "prototype slot(int key)") {
		t.Fatalf("a directory in the listing hid the C source: %q", got.Text)
	}
}
