//go:build conformanceext

package main

import (
	"bufio"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestTheConformanceExtensionIsLinked proves the conformance build links its
// extension through the wire seam.
//
// The extension is one the binary opts into, so a nil or dropped
// linkedExtension() would compile and pass the stock suite. This drives the
// built binary's handshake and one of the extension's own methods, which only
// the linked extension can answer.
func TestTheConformanceExtensionIsLinked(t *testing.T) {
	binary := build(t, ".", []string{"conformanceext"})
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: " + `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	cmd := exec.Command(binary, "serve",
		"--endpoint", endpoint.URL,
		"--model-id", "test-model",
		"--context-limit", "8192",
		"--session-dir", filepath.Join(t.TempDir(), "sessions"),
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("the input pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("the output pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the binary: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	reader := bufio.NewReader(stdout)
	write := func(msg any) {
		t.Helper()
		line, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("encoding the message: %v", err)
		}
		if _, err := stdin.Write(append(line, '\n')); err != nil {
			t.Fatalf("writing to the binary: %v", err)
		}
	}
	// readAnswer skips the notifications and returns the answer to a
	// request.
	readAnswer := func(id string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				t.Fatalf("reading the answer: %v", err)
			}
			var msg map[string]any
			if err := json.Unmarshal(line, &msg); err != nil {
				t.Fatalf("decoding the answer: %v", err)
			}
			if msg["id"] != id {
				continue
			}
			return msg
		}
		t.Fatalf("the binary did not answer the request %q", id)
		return nil
	}

	write(map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  "poo/initialize",
		"params": map[string]any{
			"protocol_versions": []int{1},
			"client":            map[string]any{"name": "test", "version": "test"},
		},
	})
	answer := readAnswer("1")
	result, ok := answer["result"].(map[string]any)
	if !ok {
		t.Fatalf("the handshake was refused: %+v", answer)
	}
	capabilities, ok := result["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("the handshake announces no capabilities: %+v", result)
	}
	if capabilities[ExtensionCapability] != true {
		t.Errorf("the handshake announces %v, want %s true", capabilities, ExtensionCapability)
	}

	write(map[string]any{
		"jsonrpc": "2.0",
		"id":      "2",
		"method":  ExtensionMethod,
	})
	answer = readAnswer("2")
	if answer["error"] != nil {
		t.Fatalf("the extension's method was refused: %+v", answer)
	}
	methodResult, ok := answer["result"].(map[string]any)
	if !ok {
		t.Fatalf("the extension's method answered without a result: %+v", answer)
	}
	if methodResult["note"] != ExtensionNote {
		t.Errorf("the extension's result is %+v, want note %q", methodResult, ExtensionNote)
	}
}
