package catalog_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/provider/catalog"
)

// Ollama cuts a prompt to the window it loads a model with, which can be far
// below the window the model advertises, and says nothing to the client.
func TestOllamaContextLimitIsTheServedWindow(t *testing.T) {
	local := map[string]any{"format": "gguf"}
	cases := []struct {
		name string
		id   string
		show map[string]any
		// ps lists the loaded models; nil refuses the request.
		ps       []map[string]any
		want     int
		wantWarn bool
		// list serves the OpenAI-compatible model list beside the show.
		list bool
		// limit is the model's configured context_limit.
		limit int
	}{
		{
			name: "an explicit window",
			show: map[string]any{"details": local, "serving_context_length": 8192},
			ps:   []map[string]any{},
			want: 8192,
		},
		{
			name: "a loaded model",
			show: map[string]any{"details": local},
			ps:   []map[string]any{{"name": "qwen3:latest", "context_length": 4096}},
			want: 4096,
		},
		{
			name: "what is loaded wins over what is configured",
			show: map[string]any{"details": local, "serving_context_length": 8192},
			ps:   []map[string]any{{"name": "qwen3:latest", "context_length": 2048}},
			want: 2048,
		},
		{
			name: "a registry-qualified id",
			id:   "registry.ollama.ai/library/Qwen3",
			show: map[string]any{"details": local},
			ps:   []map[string]any{{"name": "qwen3:latest", "context_length": 4096}},
			want: 4096,
		},
		{
			name: "the model list advertises a window too",
			list: true,
			show: map[string]any{"details": local},
			ps:   []map[string]any{{"name": "qwen3:latest", "context_length": 4096}},
			want: 4096,
		},
		{
			name:  "a configured window needs no warning",
			limit: 16384,
			show:  map[string]any{"details": local},
			ps:    []map[string]any{},
			want:  16384,
		},
		{
			name: "a loaded model that reports no window",
			show: map[string]any{"details": local},
			ps:   []map[string]any{{"name": "qwen3:latest"}},
			want: 40960, wantWarn: true,
		},
		{
			name: "another tag is loaded",
			show: map[string]any{"details": local},
			ps:   []map[string]any{{"name": "qwen3:30b", "context_length": 4096}},
			want: 40960, wantWarn: true,
		},
		{
			name: "a remote model the local server forwards",
			show: map[string]any{"details": local, "remote_host": "https://ollama.com"},
			ps:   []map[string]any{},
			want: 40960,
		},
		{
			name: "a server that keeps its loaded models to itself",
			show: map[string]any{"details": map[string]any{"format": ""}},
			want: 40960,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/api/show", func(w http.ResponseWriter, r *http.Request) {
				tc.show["model_info"] = map[string]any{"qwen3.context_length": 40960}
				_ = json.NewEncoder(w).Encode(tc.show)
			})
			mux.HandleFunc("/api/ps", func(w http.ResponseWriter, r *http.Request) {
				if tc.ps == nil {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"models": tc.ps})
			})
			if tc.list {
				mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "qwen3", "context_length": 40960}}})
				})
			}
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			id := cmp.Or(tc.id, "qwen3")
			var logged bytes.Buffer
			c := catalog.New(catalog.Options{
				Settings: catalog.Settings{
					Endpoints: map[string]catalog.EndpointSettings{"local": {Endpoint: server.URL}},
					Models:    map[string]catalog.ModelSettings{"qwen": {Endpoint: "local", ModelID: id, ContextLimit: tc.limit}},
				},
				StateDir: t.TempDir(),
				Logger:   slog.New(slog.NewTextHandler(&logged, nil)),
			})
			if err := c.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			info, err := c.Resolve("qwen")
			if err != nil {
				t.Fatal(err)
			}
			if info.ContextLimit != tc.want {
				t.Errorf("context limit = %d, want %d", info.ContextLimit, tc.want)
			}
			if warned := strings.Contains(logged.String(), "reports no loaded window"); warned != tc.wantWarn {
				t.Errorf("warned = %v, want %v: %s", warned, tc.wantWarn, logged.String())
			}
		})
	}
}

// A probe shows only so many models, and /api/ps reports every loaded one.
func TestOllamaLoadedWindowReachesModelsPastTheShowLimit(t *testing.T) {
	var listed, loaded []map[string]any
	for i := range 70 {
		id := fmt.Sprintf("m%02d", i)
		listed = append(listed, map[string]any{"id": id})
		loaded = append(loaded, map[string]any{"name": id + ":latest", "context_length": 4096})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": listed})
	})
	mux.HandleFunc("/api/show", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"model_info": map[string]any{"qwen3.context_length": 40960}})
	})
	mux.HandleFunc("/api/ps", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"models": loaded})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	c := catalog.New(catalog.Options{
		Settings: catalog.Settings{Endpoints: map[string]catalog.EndpointSettings{"local": {Endpoint: server.URL}}},
		StateDir: t.TempDir(),
	})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, model := range listed {
		info, err := c.Resolve("local/" + model["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if info.ContextLimit != 4096 {
			t.Errorf("%s: context limit = %d, want 4096", info.Name, info.ContextLimit)
		}
	}
}
