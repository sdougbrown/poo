package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodegraphListsTSXDeclarationsInBothProfiles(t *testing.T) {
	call := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"codegraph","arguments":"{\"verb\":\"defs\",\"path\":\"schedule.tsx\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	answer := "data: " + `{"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	for _, profile := range []string{"search", "code"} {
		t.Run(profile, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "schedule.tsx"), []byte("export function ReserveSlot() { return <div /> }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			endpoint := newFakeEndpointSequence(t, []string{call, answer})
			code, stderr := runCLI(t, "run",
				"--profile", profile,
				"--ephemeral",
				"--endpoint", endpoint.URL+"/v1",
				"--model-id", "test-model",
				"--context-limit", "32768",
				"--working-dir", dir,
				"Outline schedule.tsx",
			)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			if len(endpoint.requests) != 2 {
				t.Fatalf("got %d requests, want 2", len(endpoint.requests))
			}
			messages, _ := endpoint.requests[1]["messages"].([]any)
			for _, message := range messages {
				msg, _ := message.(map[string]any)
				if msg["role"] != "tool" {
					continue
				}
				text, _ := msg["content"].(string)
				if !strings.Contains(text, "ReserveSlot") {
					t.Fatalf("the file's declarations did not reach the model: %q", text)
				}
				return
			}
			t.Fatal("the model did not receive a tool result")
		})
	}
}
