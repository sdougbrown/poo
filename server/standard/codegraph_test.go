package standard_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/server/standard"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func TestCodegraphFrozenSettingIsSessionLocal(t *testing.T) {
	const fixture = `
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
roles:
  chat: test-model
`
	for _, tc := range []struct {
		name, setting  string
		wantAfterWrite string
	}{
		{"default", "", "After"},
		{"frozen", "tools:\n  codegraph:\n    frozen: true\n", "Before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			settings, err := config.Parse([]byte(fixture+tc.setting), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := config.Build(standard.Options(settings, config.Overrides{}, dir, core.BuildInfo{}).BuildOptions())
			if err != nil {
				t.Fatal(err)
			}
			attach := func(id string) core.Tool {
				opts := runtime.Options
				opts.Tools = maps.Clone(opts.Tools)
				runtime.LSPAttachOption()(&opts)
				closeFn, err := opts.SessionAttach(t.Context(), &core.Attach{Options: &opts, SessionID: id, WorkingDir: dir})
				if err != nil {
					t.Fatal(err)
				}
				if closeFn != nil {
					t.Cleanup(func() { _ = closeFn() })
				}
				return opts.Tools[codegraph.Name]
			}
			write := func(name string) {
				if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package fixture\nfunc "+name+"() {}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			check := func(tool core.Tool, want string) {
				t.Helper()
				env := core.PrepareEnv{WorkingDir: dir}
				p, err := tool.Prepare(json.RawMessage(`{"verb":"defs","path":"main.go"}`), env)
				if err != nil {
					t.Fatal(err)
				}
				r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
				if err != nil || r.IsError || !strings.Contains(r.Text, "func "+want) {
					t.Fatalf("want func %s: %q (%v)", want, r.Text, err)
				}
			}
			write("Before")
			template := runtime.Options.Tools[codegraph.Name]
			check(template, "Before")
			first := attach("first")
			check(first, "Before")
			write("After")
			check(template, "After")
			check(first, tc.wantAfterWrite)
			check(attach("second"), "After")
		})
	}
}
