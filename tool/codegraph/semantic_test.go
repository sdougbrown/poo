package codegraph_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/codegraph"
)

// fakeEmbedder returns vectors that score two written files against a query
// deterministically: the file whose text contains "needle" scores high.
type fakeEmbedder struct {
	high string // the candidate text that should win
}

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if i == 0 {
			out[i] = []float32{1, 0} // the query
			continue
		}
		if strings.Contains(t, f.high) {
			out[i] = []float32{0.9, 0.1}
		} else {
			out[i] = []float32{0.1, 0.9}
		}
	}
	return out, nil
}

func TestCodegraphSemanticReranksByEmbedding(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"a.go": "package app\n\n// rate limits the requests\nfunc RateLimit() {}\n",
		"b.go": "package app\n\n// retries a failed upload\nfunc Retry() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(&fakeEmbedder{high: "rate limits"})
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"how do we rate limit requests"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(context.Background(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(r.Text, "\n")
	if !strings.HasPrefix(lines[1], "0.9") || !strings.Contains(lines[1], "a.go") {
		t.Fatalf("the matching candidate should rank first: %q", r.Text)
	}
	if !strings.Contains(r.Text, "rerank-only") {
		t.Fatalf("the header must disclose the rerank-only contract: %q", r.Text)
	}
}

func TestCodegraphSemanticSkipsDotDirectories(t *testing.T) {
	dir := t.TempDir()
	hidden := filepath.Join(dir, ".cache")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, dir, "visible.go", "package app\n// rate limits the requests\n")
	source(t, hidden, "cached.go", "package app\n// rate limits the requests\n")
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(&fakeEmbedder{high: "rate limits"})
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"rate limits"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError || !strings.Contains(r.Text, "visible.go") || strings.Contains(r.Text, "cached.go") {
		t.Fatalf("semantic search should exclude dot-directories: %q, %v", r.Text, err)
	}
}

func TestCodegraphSemanticWithoutEmbedderRefuses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := core.PrepareEnv{WorkingDir: dir}
	got := query(t, env, `{"verb":"semantic","symbol":"anything"}`)
	if !got.IsError || !strings.Contains(got.Text, "embed role") {
		t.Fatalf("missing embedder must refuse with the reason: %q", got.Text)
	}
}

func jsonArgs(raw string) json.RawMessage { return json.RawMessage(raw) }
