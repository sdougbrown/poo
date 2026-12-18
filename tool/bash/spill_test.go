package bash_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestElidedStreamsSaveSeparatePrivateRawFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	tool := &bash.Tool{ObservationCap: 14}
	obs := structured(t, call(t, tool, `printf 'old\routput-123\r\n'; printf 'diagnostic\n' >&2`, core.ToolEnv{}))
	for key, want := range map[string]string{"output_file": "old\routput-123\r\n", "stderr_file": "diagnostic\n"} {
		path := text(obs, key)
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("%s: got %q, want %q: %v", key, data, want, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("%s is not private: %v %v", key, info, err)
		}
	}
	if hint := text(obs, "hint"); !strings.Contains(hint, "grep/read/sed") || strings.Contains(hint, "Redirect") {
		t.Errorf("unexpected hint: %q", hint)
	}
}

func TestWholeStreamsLeaveNoFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	tool := &bash.Tool{ObservationCap: 12}
	for _, cmd := range []string{`printf 'complete\n'`, `printf 'long progress message\rcomplete\r\n'`, `head -c 1100000 /dev/zero; printf '\rcomplete\n'`} {
		obs := structured(t, call(t, tool, cmd, core.ToolEnv{}))
		if obs["output"] != "complete\n" || obs["truncated"] != nil || obs["output_file"] != nil {
			t.Errorf("%q: %v", cmd, obs)
		}
	}
	tool.ObservationCap = core.NestedOutputCapChars
	obs := structured(t, call(t, tool, `printf '%40000s' x`, core.ToolEnv{}))
	if len(text(obs, "output")) != 40000 || obs["output_file"] != nil {
		t.Error("nested call elided output that fit")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Errorf("unexpected files: %v %v", entries, err)
	}
}

type sandbox struct{ *bash.Local }

func (sandbox) Name() string { return "bwrap" }

func TestUnreachableSpillsFallBackToRedirection(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []string{"sandbox", "restricted", "unwritable"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", dir)
			tool := &bash.Tool{ObservationCap: 4}
			env := core.ToolEnv{}
			switch mode {
			case "sandbox":
				tool.Executor = sandbox{bash.NewLocal()}
			case "restricted":
				env.RestrictRead = true
			case "unwritable":
				t.Setenv("TMPDIR", filepath.Join(dir, "missing"))
			}
			res := call(t, tool, `printf '123456789'; printf 'abcdefghi' >&2`, env)
			obs := structured(t, res)
			if res.IsError || obs["output_file"] != nil || obs["stderr_file"] != nil || !strings.Contains(text(obs, "hint"), "Redirect") {
				t.Errorf("unexpected fallback: %s", res.Text)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
				t.Errorf("unreachable files: %v %v", entries, err)
			}
		})
	}
}
