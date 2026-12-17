package codegraph_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func TestFrozenCodegraphReusesParsesAcrossQueries(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "main.go", `package test
func First() {}
func Second() { First(); First(); _ = "First" }
`)
	source(t, dir, "main.py", `def first(): pass
first()
def second():
    first(); first()
    return first
`)
	env := core.PrepareEnv{WorkingDir: dir}
	frozen := codegraph.New().WithFrozen(true)
	calls := []string{
		`{"verb":"defs","symbol":"First"}`,
		`{"verb":"defs","symbol":"second"}`,
		`{"verb":"refs","symbol":"first"}`,
	}
	later := []string{
		`{"verb":"defs","symbol":"Second","path":"main.go"}`,
		`{"verb":"defs","path":"main.py"}`,
		`{"verb":"refs","symbol":"First"}`,
		`{"verb":"callers","symbol":"first","path":"main.py"}`,
	}
	for _, call := range calls {
		if got, want := queryWith(t, frozen, env, call), query(t, env, call); got.Text != want.Text || got.IsError || strings.Contains(got.Text, " · 0 rows") {
			t.Fatalf("%s: frozen = %q; fresh = %q", call, got.Text, want.Text)
		}
	}
	want := make([]string, len(later))
	for i, call := range later {
		want[i] = query(t, env, call).Text
	}
	// Change the fixture after warming to distinguish parse reuse from
	// accidentally rereading or caching only the individual query results.
	source(t, dir, "main.go", "package test\nfunc Changed() {}\n")
	source(t, dir, "main.py", "def changed(): pass\n")
	for i, call := range later {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			if got := queryWith(t, frozen, env, call); got.IsError || got.Text != want[i] {
				t.Errorf("frozen = %q; original fresh = %q", got.Text, want[i])
			}
			if fresh := query(t, env, call); fresh.IsError || fresh.Text == want[i] {
				t.Errorf("fresh did not reflect the change: %q", fresh.Text)
			}
		})
	}
}

func TestFrozenCodegraphRechecksPathGates(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	source(t, dir, "in.go", "package test\nfunc Inside() {}\n")
	source(t, outside, "out.go", "package test\nfunc Outside() {}\n")
	if err := os.Symlink(filepath.Join(outside, "out.go"), filepath.Join(dir, "link.go")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithFrozen(true)
	const in = `{"verb":"defs","symbol":"Inside"}`
	const out = `{"verb":"defs","symbol":"Outside"}`
	for _, call := range []string{in, out} {
		if got := queryWith(t, tool, env, call); got.IsError || !strings.Contains(got.Text, " · 1 rows") {
			t.Fatalf("%s did not see its initial declaration: %q", call, got.Text)
		}
	}
	protected := env
	protected.ProtectedPaths = []string{filepath.Join(dir, "in.go")}
	if got := queryWith(t, tool, protected, in); got.IsError || !strings.Contains(got.Text, " · 0 rows") || !strings.Contains(got.Text, "1 protected file skipped") {
		t.Errorf("a cached file must still pass protected-path checks: %q", got.Text)
	}
	restricted := env
	restricted.RestrictRead = true
	if got := queryWith(t, tool, restricted, out); got.IsError || !strings.Contains(got.Text, " · 0 rows") {
		t.Errorf("an external symlink must still pass read-root checks: %q", got.Text)
	}
	source(t, outside, "out.go", "package test\nfunc Changed() {}\n")
	if got := queryWith(t, tool, env, `{"verb":"defs","symbol":"Changed"}`); got.IsError || !strings.Contains(got.Text, " · 1 rows") {
		t.Errorf("external sources should still be read fresh: %q", got.Text)
	}
}

func TestFrozenCodegraphRetriesFailedParse(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "broken.go", "package test\nfunc Before() {}\nfunc Broken( {\n")
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithFrozen(true)
	const call = `{"verb":"defs","path":"broken.go"}`
	if got := queryWith(t, tool, env, call); !strings.Contains(got.Text, "failed to parse") || !strings.Contains(got.Text, "func Before") {
		t.Fatalf("expected partial results and a parse note: %q", got.Text)
	}
	source(t, dir, "broken.go", "package test\nfunc After() {}\n")
	if got := queryWith(t, tool, env, call); strings.Contains(got.Text, "failed to parse") || !strings.Contains(got.Text, "func After") {
		t.Errorf("expected a retry after the failed parse: %q", got.Text)
	}
}

func TestFrozenCodegraphStillAnswersWhenIndexFills(t *testing.T) {
	dir := t.TempDir()
	padding := strings.Repeat("p", 900_000)
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		source(t, dir, name, "package test\n// "+padding+"\nfunc Before() {}\n")
	}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithFrozen(true)
	if got := queryWith(t, tool, env, `{"verb":"defs","symbol":"Before"}`); got.IsError || !strings.Contains(got.Text, " · 4 rows · 4 files scanned") {
		t.Fatalf("filling the index must not drop results: %q", got.Text)
	}
	for _, name := range []string{"a.go", "c.go", "d.go"} {
		source(t, dir, name, "package test\nfunc After() {}\n")
	}
	for file, want := range map[string]string{"a.go": "Before", "c.go": "After", "d.go": "After"} {
		got := queryWith(t, tool, env, fmt.Sprintf(`{"verb":"defs","path":%q}`, file))
		if got.IsError || !strings.Contains(got.Text, "func "+want) {
			t.Errorf("%s: want func %s, got %q", file, want, got.Text)
		}
	}
}

func BenchmarkCodegraphRepeatedQueries(b *testing.B) {
	dir := b.TempDir()
	for i := range 64 {
		source(b, dir, fmt.Sprintf("%d.go", i), fmt.Sprintf("package test\nfunc Target%d() {}\nfunc Call%d() { Target%d() }\n", i, i, i))
		source(b, dir, fmt.Sprintf("%d.py", i), fmt.Sprintf("def target%d(): pass\ndef call%d(): return target%d()\n", i, i, i))
	}
	env := core.PrepareEnv{WorkingDir: dir}
	var calls []string
	for i := range 64 {
		calls = append(calls,
			fmt.Sprintf(`{"verb":"defs","symbol":"Target%d"}`, i),
			fmt.Sprintf(`{"verb":"refs","symbol":"target%d"}`, i),
			fmt.Sprintf(`{"verb":"callers","symbol":"Target%d"}`, i),
		)
	}
	for _, mode := range []string{"fresh", "frozen"} {
		b.Run(mode, func(b *testing.B) {
			tool := codegraph.New().WithFrozen(mode == "frozen")
			call := func(i int) {
				got := queryWith(b, tool, env, calls[i%len(calls)])
				if got.IsError || !strings.Contains(got.Text, " · 1 rows · 128 files scanned") {
					b.Fatalf("invalid result: %q", got.Text)
				}
			}
			call(0)
			call(1)
			for i := 0; b.Loop(); i++ {
				call(i)
			}
		})
	}
}
