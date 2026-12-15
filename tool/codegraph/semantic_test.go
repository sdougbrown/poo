package codegraph_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	high  string // the candidate text that should win
	texts []string
}

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	f.texts = append(f.texts, texts...)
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
		"a.go": "package app\n\nfunc RateLimit() { /* rate limits the requests */ }\n",
		"b.go": "package app\n\nfunc Retry() { /* retries a failed upload */ }\n",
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

func TestCodegraphSemanticRealClientContextLimit(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "large.go", "package app\nfunc Needle() { /* "+strings.Repeat("a", 3000)+" */ }\n")
	var inputs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	client := embed.New(core.ModelInfo{Endpoint: server.URL, ModelID: "m", ContextLimit: 600}, "")
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(client)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || result.IsError || !strings.Contains(result.Text, "Needle") || len(inputs) != 2 {
		t.Fatalf("result %q error %v inputs %d", result.Text, err, len(inputs))
	}
	var cost float64
	for _, ch := range inputs[1] {
		switch {
		case ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9':
			cost += .5
		case ch == ' ' || ch == '\n' || ch == '\t':
			cost += .25
		default:
			cost++
		}
	}
	if cost > 536 {
		t.Errorf("candidate estimated cost %v exceeds 536", cost)
	}
}

func TestCodegraphSemanticSkipsDotDirectories(t *testing.T) {
	dir := t.TempDir()
	hidden := filepath.Join(dir, ".cache")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, dir, "visible.go", "package app\nfunc RateLimits() { /* rate limits the requests */ }\n")
	source(t, hidden, "cached.go", "package app\nfunc RateLimits() { /* rate limits the requests */ }\n")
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

func TestCodegraphSemanticReadGates(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	source(t, dir, "visible.go", "package app\nfunc Visible() { /* needle visible */ }\n")
	source(t, dir, "secret.go", "package app\nfunc Secret() { /* needle protectedsecret */ }\n")
	source(t, outside, "outside.go", "package app\nfunc Outside() { /* needle outsidesecret */ }\n")
	for name, target := range map[string]string{
		"protected-link.go": filepath.Join(dir, "secret.go"),
		"outside-link.go":   filepath.Join(outside, "outside.go"),
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictRead: true, ProtectedPaths: []string{filepath.Join(dir, "secret.go")}}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError {
		t.Fatalf("semantic search: %q, %v", r.Text, err)
	}
	texts := strings.Join(embedder.texts, "\n")
	if !strings.Contains(texts, "needle visible") || strings.Contains(texts, "protectedsecret") || strings.Contains(texts, "outsidesecret") {
		t.Errorf("embedder received unexpected texts: %q", texts)
	}
	if !strings.Contains(r.Text, "2 protected files skipped") || strings.Contains(r.Text, "secret.go") || strings.Contains(r.Text, "outside-link.go") {
		t.Errorf("unexpected result: %q", r.Text)
	}
	env.ReadRoots = []string{outside}
	embedder.texts = nil
	r, err = tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError || !strings.Contains(strings.Join(embedder.texts, "\n"), "outsidesecret") {
		t.Errorf("allowed read root not searched: %q, texts %q, error %v", r.Text, embedder.texts, err)
	}
	// The row names the file the gates judged, not the link to it.
	if strings.Contains(r.Text, "outside-link.go") || !strings.Contains(r.Text, "outside.go") {
		t.Errorf("the row does not report the resolved target: %q", r.Text)
	}
}

// TestCodegraphSemanticReadsAFileOnce covers a file the walk reaches
// directly and through a link: its text is embedded once.
func TestCodegraphSemanticReadsAFileOnce(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "real.go", "package app\n// needle onlyonce\nfunc Once() {}\n")
	if err := os.Symlink(filepath.Join(dir, "real.go"), filepath.Join(dir, "alias.go")); err != nil {
		t.Fatal(err)
	}
	env := core.PrepareEnv{WorkingDir: dir}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env}); err != nil || r.IsError {
		t.Fatalf("semantic search: %q, %v", r.Text, err)
	}
	if got := strings.Count(strings.Join(embedder.texts, "\n"), "onlyonce"); got != 1 {
		t.Errorf("the file's text was embedded %d times, want once", got)
	}
}

// TestCodegraphSemanticReadsTheLanguagesTheOtherVerbsRead covers the
// source extensions: a file defs would scan is one semantic reads.
func TestCodegraphSemanticReadsTheLanguagesTheOtherVerbsRead(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "widget.cpp", "// needle cppsource\nint size() { return 3; }\n")
	source(t, dir, "view.jsx", "// needle jsxsource\nfunction View() { return null; }\n")
	env := core.PrepareEnv{WorkingDir: dir}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env}); err != nil || r.IsError {
		t.Fatalf("semantic search: %q, %v", r.Text, err)
	}
	texts := strings.Join(embedder.texts, "\n")
	if !strings.Contains(texts, "cppsource") || !strings.Contains(texts, "jsxsource") {
		t.Errorf("embedder received unexpected texts: %q", texts)
	}
}

// TestCodegraphSemanticEmbedsOnlyTheFileNamed covers a path that names
// one file: no sibling's text reaches the embedder.
func TestCodegraphSemanticEmbedsOnlyTheFileNamed(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "named.go", "package app\nfunc Named() { /* needle named */ }\n")
	source(t, dir, "sibling.go", "package app\nfunc Sibling() { /* needle sibling */ }\n")
	env := core.PrepareEnv{WorkingDir: dir}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle","path":"named.go"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env}); err != nil || r.IsError {
		t.Fatalf("semantic search: %q, %v", r.Text, err)
	}
	texts := strings.Join(embedder.texts, "\n")
	if !strings.Contains(texts, "needle named") || strings.Contains(texts, "needle sibling") {
		t.Errorf("embedder received unexpected texts: %q", texts)
	}
}

// TestCodegraphSemanticJudgesALinkByItsTarget covers a link whose name
// has a source extension and whose target does not: the target's text
// stays out of the embedder.
func TestCodegraphSemanticJudgesALinkByItsTarget(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "visible.go", "package app\nfunc Visible() { /* needle visible */ }\n")
	source(t, dir, "data.bin", "needle binarydata\n")
	if err := os.Symlink(filepath.Join(dir, "data.bin"), filepath.Join(dir, "alias.go")); err != nil {
		t.Fatal(err)
	}
	env := core.PrepareEnv{WorkingDir: dir}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env}); err != nil || r.IsError {
		t.Fatalf("semantic search: %q, %v", r.Text, err)
	}
	texts := strings.Join(embedder.texts, "\n")
	if !strings.Contains(texts, "needle visible") || strings.Contains(texts, "binarydata") {
		t.Errorf("embedder received unexpected texts: %q", texts)
	}
}

func TestCodegraphSemanticProtectedCountWithoutCandidates(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "secret.go", "package app\n// needle secret\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(dir, "secret.go")}}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError || !strings.Contains(r.Text, "0 candidates") || !strings.Contains(r.Text, "1 protected file skipped") || len(embedder.texts) != 0 {
		t.Fatalf("unexpected result %q, embedder texts %q, error %v", r.Text, embedder.texts, err)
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

func TestSemanticDeclarationsAndIdentifierParts(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\nfunc OneLine() {\n println(\"line one\")\n}\n")
	source(t, dir, "b.cpp", "void one_line() {\n // line one\n}\n")
	e := &fakeEmbedder{high: "OneLine"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"the one line"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "a.go:2-4 func OneLine") || !strings.Contains(r.Text, "b.cpp:1-3") || len(e.texts) != 3 {
		t.Fatalf("rows %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticPrefilterRanksBeforeCap(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString("package app\n")
	for i := 0; i < 110; i++ {
		fmt.Fprintf(&b, "func Weak%d() { println(\"alpha\") }\n", i)
	}
	source(t, dir, "a.go", b.String())
	source(t, dir, "z.go", "package app\nfunc AlphaBeta() {}\n")
	e := &fakeEmbedder{high: "AlphaBeta"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"alpha beta"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "z.go:2 func AlphaBeta") || len(e.texts) != 101 || len(strings.Split(r.Text, "\n")) > 21 {
		t.Fatalf("rows %q, text count %d, error %v", r.Text, len(e.texts), err)
	}
}

func TestSemanticMatchesBeyondEmbeddingBound(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "large.go", "package app\nfunc Large() {\n/* "+strings.Repeat("filler ", 1300)+" needle */\n}\n")
	e := &fakeEmbedder{high: "filler"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "0 candidates") || len(e.texts) != 0 {
		t.Fatalf("rows %q, texts %d, error %v", r.Text, len(e.texts), err)
	}
}

// limitedEmbedder is a fake embedder whose model declares a context limit.
type limitedEmbedder struct {
	fakeEmbedder
	limit int
}

func (l *limitedEmbedder) ContextLimit() int { return l.limit }

// TestSemanticSizesTextToTheModelsWindow covers the embedded text's
// bound: a model that declares a context limit gets texts sized to it,
// and one that declares none gets the default.
func TestSemanticSizesTextToTheModelsWindow(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "ascii.go", "package app\nfunc NeedleASCII() {\n/* "+strings.Repeat("a", 2000)+" */\n}\n")
	source(t, dir, "cjk.go", "package app\nfunc NeedleCJK() {\n/* "+strings.Repeat("界", 2000)+" */\n}\n")
	env := core.PrepareEnv{WorkingDir: dir}
	declared := &limitedEmbedder{limit: 500}
	undeclared := &fakeEmbedder{}
	for _, tc := range []struct {
		name   string
		client embed.Client
		texts  *[]string
		budget float64
	}{
		{"declared limit", declared, &declared.texts, 436},
		{"no limit", undeclared, &undeclared.texts, 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := codegraph.New().WithEmbedder(tc.client)
			p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
			if err != nil {
				t.Fatal(err)
			}
			r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
			if err != nil || r.IsError {
				t.Fatalf("semantic search: %q, %v", r.Text, err)
			}
			if len(*tc.texts) != 3 || !strings.Contains(r.Text, "NeedleASCII") || !strings.Contains(r.Text, "NeedleCJK") {
				t.Fatalf("rows %q, texts %q", r.Text, *tc.texts)
			}
			for _, text := range (*tc.texts)[1:] {
				var cost float64
				for _, ch := range text {
					switch {
					case ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9':
						cost += .5
					case ch == ' ' || ch == '\n' || ch == '\t':
						cost += .25
					default:
						cost++
					}
				}
				if cost > tc.budget {
					t.Errorf("estimated cost %v exceeds %v", cost, tc.budget)
				}
			}
			if len([]rune((*tc.texts)[1])) <= len([]rune((*tc.texts)[2])) {
				t.Errorf("ASCII text should be longer than CJK text: %d, %d", len([]rune((*tc.texts)[1])), len([]rune((*tc.texts)[2])))
			}
		})
	}
}

func TestSemanticCommentsAndParseFailures(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n// requests are throttled\nfunc RateLimit() {}\nfunc Broken(\n")
	e := &fakeEmbedder{high: "throttled"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"throttled"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "a.go:3 func RateLimit") || !strings.Contains(r.Text, "1 file failed to parse") || len(e.texts) != 2 || !strings.Contains(e.texts[1], "// requests are throttled") {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticUnusableQuery(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\nfunc Alpha() {}\n")
	e := &fakeEmbedder{}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"the an"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "no usable words") || !strings.Contains(r.Text, "more specific") || len(e.texts) != 0 {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticFencedHeadings(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.md", "# Guide\n```sh\n# needle fake\n```\n~~~\n# needle fake two\n~~~\n# End\n")
	e := &fakeEmbedder{high: "needle"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "a.md:1-7 chunk Guide") || len(e.texts) != 2 || !strings.Contains(e.texts[1], "fake two") {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticNonOverlappingDeclarations(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.py", "class Widget:\n    field = 'needle fieldonly'\n    def first(self):\n        return 'needle firstonly'\n    def second(self):\n        return 'needle secondonly'\n")
	e := &fakeEmbedder{high: "needle"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "a.py:1-6 class Widget") || len(e.texts) != 4 || !strings.Contains(r.Text, "first") || !strings.Contains(r.Text, "second") {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
	for _, marker := range []string{"fieldonly", "firstonly", "secondonly"} {
		if strings.Count(strings.Join(e.texts[1:], "\n"), marker) != 1 {
			t.Errorf("%s must occur in exactly one candidate: %q", marker, e.texts)
		}
	}
	e.texts = nil
	p, err = tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"fieldonly"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err = tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "class Widget") || len(e.texts) != 2 || !strings.Contains(e.texts[1], "fieldonly") {
		t.Fatalf("field-only query: result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticMembersFoldIntoContainers(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.cpp", "class Widget {\n int needle_field;\n void needle_method() {}\n};\nstruct Holder {\n int needle_value;\n};\n")
	e := &fakeEmbedder{high: "needle"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || strings.Contains(r.Text, "needle_field") || strings.Contains(r.Text, "needle_value") || !strings.Contains(r.Text, "needle_method") || !strings.Contains(r.Text, "Holder") || !strings.Contains(r.Text, "Widget") || len(e.texts) != 4 {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticNestedFunctionsAndDecoratedComments(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.py", "class Widget:\n    # throttles requests\n    @staticmethod\n    def outer():\n        outermarker = 'needle "+strings.Repeat("x", 5000)+"'\n        def inner():\n            return 'needle innermarker'\n        return inner\n")
	e := &fakeEmbedder{high: "needle"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	for _, query := range []string{"needle", "throttles", "innermarker"} {
		e.texts = nil
		p, err := tool.Prepare(jsonArgs(fmt.Sprintf(`{"verb":"semantic","symbol":%q}`, query)), env)
		if err != nil {
			t.Fatal(err)
		}
		r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
		if err != nil || r.IsError {
			t.Fatalf("%s: %q, %v", query, r.Text, err)
		}
		if query == "needle" && (!strings.Contains(r.Text, "a.py:4-8") || !strings.Contains(r.Text, "a.py:6-7") || strings.Count(strings.Join(e.texts[1:], "\n"), "innermarker") != 1) {
			t.Errorf("%s: rows %q, texts %q", query, r.Text, e.texts)
		}
		if query == "throttles" && (!strings.Contains(r.Text, "outer") || len(e.texts) != 2 || !strings.Contains(e.texts[1], "@staticmethod")) {
			t.Errorf("%s: rows %q, texts %q", query, r.Text, e.texts)
		}
		if query == "innermarker" && (!strings.Contains(r.Text, "inner") || len(e.texts) != 2 || !strings.Contains(e.texts[1], "innermarker")) {
			t.Errorf("%s: rows %q, texts %q", query, r.Text, e.texts)
		}
	}
}

func TestSemanticTreePartialParse(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.py", "def needle():\n    return 1\ndef broken(:\n")
	e := &fakeEmbedder{}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "1 file failed to parse") || !strings.Contains(r.Text, "needle") || len(e.texts) != 2 {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

type cancelDuringWalk struct {
	context.Context
	cancel context.CancelFunc
	calls  int
}

func (c *cancelDuringWalk) Err() error {
	c.calls++
	if c.calls > 1 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestSemanticCancelled(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\nfunc Needle() {}\n")
	e := &fakeEmbedder{}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &cancelDuringWalk{Context: base, cancel: cancel}
	r, err := tool.Call(ctx, p, core.ToolEnv{PrepareEnv: env})
	if (err == nil && (!r.IsError || !strings.Contains(r.Text, "context canceled"))) || len(e.texts) != 0 {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticMarkdownSectionsAndStopwords(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "notes.md", "# Alpha\nalpha text\nalpha again\n\n# Beta\nbeta text\n")
	source(t, dir, "other.md", "# Other\nthe text\n")
	e := &fakeEmbedder{high: "alpha"}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"the alpha"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || !strings.Contains(r.Text, "notes.md:1-4 chunk Alpha") || len(e.texts) != 2 || strings.Contains(r.Text, "Beta") {
		t.Fatalf("rows %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func jsonArgs(raw string) json.RawMessage { return json.RawMessage(raw) }

// TestCodegraphSemanticProtectsADescendantThroughALinkedRoot covers the
// semantic tier on a search rooted at a link: a glob naming a file
// through the link keeps that file's text out of the embedder.
func TestCodegraphSemanticProtectsADescendantThroughALinkedRoot(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, target, "secret.go", "package app\n// needle hiddensecret\nfunc Hidden() {}\n")
	source(t, target, "open.go", "package app\n// needle openvisible\nfunc Open() {}\n")
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	env := core.PrepareEnv{WorkingDir: parent, RestrictRead: true, ProtectedPaths: []string{filepath.Join(link, "secret.go")}}
	embedder := &fakeEmbedder{}
	tool := codegraph.New().WithEmbedder(embedder)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle","path":"link"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError {
		t.Fatalf("semantic search: %q, %v", r.Text, err)
	}
	texts := strings.Join(embedder.texts, "\n")
	if strings.Contains(texts, "hiddensecret") || !strings.Contains(texts, "openvisible") {
		t.Errorf("embedder received unexpected texts: %q", texts)
	}
	if !strings.Contains(r.Text, "1 protected file skipped") {
		t.Errorf("the protected skip is not reported: %q", r.Text)
	}
}
