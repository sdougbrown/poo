package write

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/fileio"
)

// TestASyncFailureAfterWriteStillReportsTheWrite covers a directory sync
// failing after the rename landed: the write is reported as done with a
// durability note, not as a failure.
func TestASyncFailureAfterWriteStillReportsTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		exist bool
	}{{"overwrite", true}, {"create", false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.txt")
			if tc.exist {
				if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			orig := writeAtomic
			t.Cleanup(func() { writeAtomic = orig })
			writeAtomic = func(target *fileio.Target, content string, mode os.FileMode) error {
				if err := orig(target, content, mode); err != nil {
					return err
				}
				return fmt.Errorf("%w: injected", fileio.ErrDirSync)
			}
			tool := New()
			raw, _ := json.Marshal(map[string]any{"path": "a.txt", "content": "new"})
			env := core.PrepareEnv{WorkingDir: dir}
			prepared, err := tool.Prepare(raw, env)
			if err != nil {
				t.Fatalf("preparing: %v", err)
			}
			res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
			if err != nil {
				t.Fatalf("calling: %v", err)
			}
			if res.IsError {
				t.Fatalf("write failed after the rename landed: %s", res.Text)
			}
			if !strings.Contains(res.Text, "could not be durably synced") {
				t.Errorf("result %q does not mention the failed sync", res.Text)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
				t.Errorf("ReadFile = %q, %v; want new", data, err)
			}
		})
	}
}
