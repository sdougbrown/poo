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
	"net/url"
	"strings"
	"time"

	"github.com/sdougbrown/poo"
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
	version string
	model   string
	apiKey  string
	http    *http.Client
}

// New returns a client for one model's endpoint.
func New(model poo.ModelInfo, apiKey string) *OpenAI {
	// The settings hold the endpoint's base URL; the version is the base's
	// own word when its path ends in one, and the request names the
	// version itself when it does not — the same rule the catalog's
	// probes read, so chat and embeddings spell the base the same way.
	root := strings.TrimRight(model.Endpoint, "/")
	version := "/v1"
	if parsed, err := url.Parse(root); err == nil && parsed.Path != "" {
		segment := parsed.Path[strings.LastIndexByte(parsed.Path, '/')+1:]
		if poo.IsVersionSegment(segment) {
			version = "/" + segment
			root = strings.TrimSuffix(root, segment)
			root = strings.TrimSuffix(root, "/")
		}
	}
	return &OpenAI{
		endpoint: root,
		version:  version,
		model:    model.ModelID,
		apiKey:   apiKey,
		http:     &http.Client{Timeout: 60 * time.Second},
	}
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
