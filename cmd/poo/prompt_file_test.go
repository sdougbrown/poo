package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPromptFile(t *testing.T) {
	t.Run("reads prompt from file", func(t *testing.T) {
		dir := t.TempDir()
		promptPath := filepath.Join(dir, "prompt.txt")
		if err := os.WriteFile(promptPath, []byte("from prompt file"), 0o644); err != nil {
			t.Fatalf("write prompt: %v", err)
		}
		body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"
		endpoint := newFakeEndpoint(t, body)
		logPath := filepath.Join(dir, "run.jsonl")
		code, stderr, stdout := runCLIWithStdout(t,
			"run",
			"--endpoint", endpoint.URL+"/v1",
			"--model-id", "test-model",
			"--context-limit", "32768",
			"--working-dir", dir,
			"--log", logPath,
			"--prompt-file", promptPath,
		)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
		}
		if !strings.Contains(stdout, "ok") {
			t.Errorf("stdout = %q, want ok", stdout)
		}
		foundUser := false
		for _, rec := range readLog(t, logPath) {
			if rec["record"] == "message" && rec["role"] == "user" {
				if content, ok := rec["content"].([]any); ok && len(content) > 0 {
					if block, ok := content[0].(map[string]any); ok && block["text"] == "from prompt file" {
						foundUser = true
					}
				}
			}
		}
		if !foundUser {
			t.Errorf("log did not record the prompt read from --prompt-file")
		}
	})

	t.Run("expands tilde in prompt-file path", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.WriteFile(filepath.Join(home, "p.txt"), []byte("from home"), 0o644); err != nil {
			t.Fatalf("write prompt: %v", err)
		}
		body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"
		endpoint := newFakeEndpoint(t, body)
		code, stderr, stdout := runCLIWithStdout(t,
			"run",
			"--endpoint", endpoint.URL+"/v1",
			"--model-id", "test-model",
			"--context-limit", "32768",
			"--working-dir", home,
			"--prompt-file", "~/p.txt",
		)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
		}
		if !strings.Contains(stdout, "ok") {
			t.Errorf("stdout = %q, want ok", stdout)
		}
	})

	t.Run("rejects prompt-file combined with positional args", func(t *testing.T) {
		dir := t.TempDir()
		promptPath := filepath.Join(dir, "prompt.txt")
		if err := os.WriteFile(promptPath, []byte("from file"), 0o644); err != nil {
			t.Fatalf("write prompt: %v", err)
		}
		code, stderr := runCLI(t,
			"run",
			"--prompt-file", promptPath,
			"positional",
		)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "cannot be combined") {
			t.Errorf("stderr = %q, want conflict message", stderr)
		}
	})

	t.Run("rejects missing or empty prompt-file", func(t *testing.T) {
		dir := t.TempDir()
		code, stderr := runCLI(t, "run", "--prompt-file", filepath.Join(dir, "missing.txt"))
		if code != 2 {
			t.Fatalf("missing exit code = %d, want 2; stderr: %s", code, stderr)
		}

		emptyPath := filepath.Join(dir, "empty.txt")
		if err := os.WriteFile(emptyPath, []byte("   \n"), 0o644); err != nil {
			t.Fatalf("write empty: %v", err)
		}
		code, stderr = runCLI(t, "run", "--prompt-file", emptyPath)
		if code != 2 {
			t.Fatalf("empty exit code = %d, want 2; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "empty") {
			t.Errorf("stderr = %q, want empty error", stderr)
		}
	})
}
