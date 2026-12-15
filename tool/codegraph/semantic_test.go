package codegraph_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/provider/embed"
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

func TestCodegraphAdvertisesSemanticOnlyWithEmbedder(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		tool := codegraph.New()
		if enabled {
			tool.WithEmbedder(&fakeEmbedder{})
		}
		spec := tool.Spec()
		var schema struct {
			Properties map[string]struct {
				Enum        []string `json:"enum"`
				Description string   `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(spec.Schema, &schema); err != nil {
			t.Fatal(err)
		}
		verb := schema.Properties["verb"]
		hasSemantic := false
		for _, v := range verb.Enum {
			hasSemantic = hasSemantic || v == "semantic"
		}
		if hasSemantic != enabled {
			t.Errorf("embedder=%v: semantic enum presence = %v", enabled, hasSemantic)
		}
		guidance := map[string]string{"description": spec.Description, "verb": verb.Description, "symbol": schema.Properties["symbol"].Description, "prompt": tool.PromptSection(prompt.Env{})}
		for name, text := range guidance {
			if strings.Contains(strings.ToLower(text), "semantic") != (enabled && name != "description") {
				t.Errorf("embedder=%v: unexpected semantic guidance in %s: %s", enabled, name, text)
			}
		}
		if enabled {
			for name, terms := range map[string][]string{
				"verb":   {"scores", "prefilter", "recall"},
				"symbol": {"natural-language query"},
				"prompt": {"natural-language query", "scored", "prefilter", "recall"},
			} {
				for _, term := range terms {
					if !strings.Contains(guidance[name], term) {
						t.Errorf("%s guidance lacks %q: %s", name, term, guidance[name])
					}
				}
			}
		}
	}
}

// TestTheShippedPromptLoadsAsAReplacement covers the prompt directory:
// a tools/codegraph.md that holds the shipped text loads with the data
// a tool section's replacement gets.
func TestTheShippedPromptLoadsAsAReplacement(t *testing.T) {
	text, err := os.ReadFile("prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{"tools/codegraph.md": {Data: text}}
	if _, err := prompt.Load(files, prompt.Sources{prompt.ToolSection(codegraph.Name): nil}); err != nil {
		t.Errorf("loading the shipped prompt as a replacement: %v", err)
	}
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

func TestCodegraphSemanticSendsTaskPrefixes(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "visible.go", "package app\n// rate limits requests\nfunc RateLimit() {}\n")
	var inputs []string
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		inputs = body.Input
		data := make([]map[string]any, len(inputs))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{1}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	client := embed.New(core.ModelInfo{Endpoint: server.URL, EmbeddingPrefixes: core.EmbeddingPrefixes{Query: "query: ", Document: "doc: "}}, "")
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(client)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"rate limits"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Call(context.Background(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || result.IsError {
		t.Fatalf("result %v error %v", result, err)
	}
	if calls != 1 || len(inputs) < 2 || inputs[0] != "query: rate limits" {
		t.Fatalf("calls %d inputs %q", calls, inputs)
	}
	for _, input := range inputs[1:] {
		if !strings.HasPrefix(input, "doc: ") {
			t.Errorf("document missing prefix: %q", input)
		}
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
