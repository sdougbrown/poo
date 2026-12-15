package embed_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/embed"
)

func TestClientContextLimit(t *testing.T) {
	for _, limit := range []int{500, 0} {
		client := embed.New(core.ModelInfo{ModelID: "m", ContextLimit: limit}, "")
		if got := client.ContextLimit(); got != limit {
			t.Errorf("ContextLimit() = %d, want %d", got, limit)
		}
	}
}

func TestClientEmbedsAndOrdersByIndex(t *testing.T) {
	var gotPath, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`))
	}))
	defer server.Close()

	client := embed.New(core.ModelInfo{Endpoint: server.URL, ModelID: "embed-1"}, "key-1")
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

func TestSearchPrefixesInOneRequest(t *testing.T) {
	for _, tc := range []struct{ name, queryPrefix, documentPrefix string }{
		{"none", "", ""}, {"both", "search_query: ", "search_document: "}, {"query only", "instruction: ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]},{"index":2,"embedding":[3]}]}`))
			}))
			defer server.Close()
			client := embed.New(core.ModelInfo{Endpoint: server.URL, EmbeddingPrefixes: core.EmbeddingPrefixes{Query: tc.queryPrefix, Document: tc.documentPrefix}}, "")
			_, err := embed.EmbedSearch(context.Background(), client, "find", []string{"one", "two"})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{tc.queryPrefix + "find", tc.documentPrefix + "one", tc.documentPrefix + "two"}
			if calls != 1 || !reflect.DeepEqual(inputs, want) {
				t.Fatalf("calls %d inputs %q, want one call %q", calls, inputs, want)
			}
		})
	}
}

func TestClientSurfacesEndpointErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no model here", http.StatusNotFound)
	}))
	defer server.Close()
	client := embed.New(core.ModelInfo{Endpoint: server.URL, ModelID: "embed-1"}, "")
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

// TestTheEndpointMayCarryTheVersion covers a base URL that already names
// /v1, the shape the settings hold for an OpenAI-compatible gateway: the
// request goes to /v1/embeddings, and the version is not said twice.
func TestTheEndpointMayCarryTheVersion(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()
	c := embed.New(core.ModelInfo{Endpoint: srv.URL + "/v1", ModelID: "nomic-embed"}, "k")
	if _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("the embed call failed: %v", err)
	}
	if len(got) != 1 || got[0] != "/v1/embeddings" {
		t.Errorf("the request went to %v, want /v1/embeddings once", got)
	}
}

// TestTheEndpointMayCarryTheVersionAndASlash covers a base URL that ends
// in "/v1/": the slash goes, then the version, and the path is not
// doubled to /v1//v1/embeddings.
func TestTheEndpointMayCarryTheVersionAndASlash(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()
	c := embed.New(core.ModelInfo{Endpoint: srv.URL + "/v1/", ModelID: "nomic-embed"}, "k")
	if _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("the embed call failed: %v", err)
	}
	if len(got) != 1 || got[0] != "/v1/embeddings" {
		t.Errorf("the request went to %v, want /v1/embeddings once", got)
	}
}

// TestTheEndpointMayCarryItsOwnVersion covers a base whose path ends in
// a version beside /v1, the way Z.ai's coding plan ends in /v4: the
// base's own word is the request's version, and the embeddings path
// hangs from the root it names — a /v1 beside it would name a path the
// endpoint does not serve.
func TestTheEndpointMayCarryItsOwnVersion(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()
	c := embed.New(core.ModelInfo{Endpoint: srv.URL + "/v4", ModelID: "nomic-embed"}, "k")
	if _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("the embed call failed: %v", err)
	}
	if len(got) != 1 || got[0] != "/v4/embeddings" {
		t.Errorf("the request went to %v, want /v4/embeddings once", got)
	}
}
