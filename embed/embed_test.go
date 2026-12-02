package embed_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/embed"
)

func TestClientEmbedsAndOrdersByIndex(t *testing.T) {
	var gotPath, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`))
	}))
	defer server.Close()

	client := embed.New(poo.ModelInfo{Endpoint: server.URL, ModelID: "embed-1"}, "key-1")
	vectors, err := client.Embed(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/embeddings" {
		t.Errorf("path = %q, want /v1/embeddings", gotPath)
	}
	if gotAuth != "Bearer key-1" {
		t.Errorf("auth = %q, want the bearer key", gotAuth)
	}
	if len(vectors) != 2 || vectors[0][0] != 1 || vectors[1][0] != 0 {
		t.Errorf("vectors not ordered by input: %v", vectors)
	}
}

func TestClientSurfacesEndpointErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no model here", http.StatusNotFound)
	}))
	defer server.Close()
	client := embed.New(poo.ModelInfo{Endpoint: server.URL, ModelID: "embed-1"}, "")
	if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("a 404 must be an error, not empty vectors")
	}
}

func TestCosineScoresAngles(t *testing.T) {
	if got := embed.Cosine([]float32{1, 0}, []float32{1, 0}); got < 0.99 {
		t.Errorf("identical vectors score %v, want 1", got)
	}
	if got := embed.Cosine([]float32{1, 0}, []float32{0, 1}); got != 0 {
		t.Errorf("orthogonal vectors score %v, want 0", got)
	}
	if got := embed.Cosine([]float32{1, 0}, []float32{-1, 0}); got > -0.99 {
		t.Errorf("opposite vectors score %v, want -1", got)
	}
	if got := embed.Cosine(nil, []float32{1, 0}); got != 0 {
		t.Errorf("empty vector scores %v, want 0", got)
	}
}
