package edit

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

// TestASyncFailureAfterEditStillReportsTheEdit covers a directory sync
// failing after the rename landed: the edit is reported as done with a
// durability note in both views, not as a failure.
func TestASyncFailureAfterEditStillReportsTheEdit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      map[string]any
		initial   string
		want      string
		withEvent bool
	}{
		{"replace", map[string]any{"path": "a.txt", "old": "old", "new": "new"}, "old", "new", true},
		{"batch", map[string]any{"path": "a.txt", "edits": []map[string]any{{"old": "old", "new": "new"}, {"old": "x", "new": "X"}}}, "old\nx\n", "new\nX\n", true},
		{"create", map[string]any{"path": "b.txt", "old": "", "new": "new"}, "", "new", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.name != "create" {
				if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(tc.initial), 0o644); err != nil {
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
			raw, _ := json.Marshal(tc.args)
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
				t.Fatalf("edit failed after the rename landed: %s", res.Text)
			}
			if !strings.Contains(res.Text, "could not be durably synced") {
				t.Errorf("result %q does not mention the failed sync", res.Text)
			}
			if tc.withEvent && !strings.Contains(res.EventText, "could not be durably synced") {
				t.Errorf("event %q does not mention the failed sync", res.EventText)
			}
			path := filepath.Join(dir, tc.args["path"].(string))
			if data, err := os.ReadFile(path); err != nil || string(data) != tc.want {
				t.Errorf("ReadFile = %q, %v; want %q", data, err, tc.want)
			}
		})
	}
}
