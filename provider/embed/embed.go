// Package embed turns text into vectors through an OpenAI-compatible
// embeddings endpoint. A session earns a client only when its settings name
// an embed role; a nil client means no caller may embed.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/sdougbrown/poo/core"
)

// Client embeds texts through one endpoint.
type Client interface {
	// Embed returns one vector per input, in input order.
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// OpenAI is the OpenAI-compatible /v1/embeddings client.
type OpenAI struct {
	// endpoint is the request path's root: the base with its version
	// segment gone, when the base named one.
	endpoint string
	// version is the segment the request spells after the root — the
	// base's own word when it carried one, /v1 otherwise.
	version  string
	model    string
	prefixes core.EmbeddingPrefixes
	apiKey   string
	http     *http.Client
	// contextLimit is the model's declared window in tokens, or zero.
	contextLimit int
}

// ContextLimit returns the model's declared window in tokens, or zero
// when the model declares none.
func (c *OpenAI) ContextLimit() int { return c.contextLimit }

// New returns a client for one model's endpoint.
func New(model core.ModelInfo, apiKey string) *OpenAI {
	// The base splits once, the way the catalog's probes split theirs:
	// the version is the base's own word when it named one, /v1 when it
	// did not, so chat and embeddings spell the base the same way.
	root, version := core.SplitEndpointBase(model.Endpoint)
	return &OpenAI{
		endpoint:     root,
		version:      version,
		model:        model.ModelID,
		prefixes:     model.EmbeddingPrefixes,
		apiKey:       apiKey,
		http:         &http.Client{Timeout: 60 * time.Second},
		contextLimit: model.ContextLimit,
	}
}

// EmbedSearch embeds a query and its documents in one batch.
func EmbedSearch(ctx context.Context, client Client, query string, documents []string) ([][]float32, error) {
	if search, ok := client.(interface {
		EmbedSearch(context.Context, string, []string) ([][]float32, error)
	}); ok {
		return search.EmbedSearch(ctx, query, documents)
	}
	return client.Embed(ctx, append([]string{query}, documents...))
}

// EmbedSearch embeds a query and its documents using the model's task prefixes.
func (c *OpenAI) EmbedSearch(ctx context.Context, query string, documents []string) ([][]float32, error) {
	texts := make([]string, 1, len(documents)+1)
	texts[0] = c.prefixes.Query + query
	for _, document := range documents {
		texts = append(texts, c.prefixes.Document+document)
	}
	return c.Embed(ctx, texts)
}

// Embed calls the endpoint once per batch of inputs.
func (c *OpenAI) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(map[string]any{"model": c.model, "input": texts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+c.version+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("embeddings: status %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, fmt.Errorf("embeddings: index %d out of range", d.Index)
		}
		out[d.Index] = d.Embedding
	}
	for i, v := range out {
		if v == nil {
			return nil, fmt.Errorf("embeddings: no vector for input %d", i)
		}
	}
	return out, nil
}

// Cosine scores two vectors. Either empty vector scores 0.
func Cosine(a, b []float32) float32 {
	var dot, na, nb float64
	for i := range a {
		if i >= len(b) {
			break
		}
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return float32(dot / math.Sqrt(na*nb))
}
