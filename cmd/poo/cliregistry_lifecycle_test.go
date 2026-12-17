//go:build linux || darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestARunReapsTheCLIsChildren covers the end-to-end lifetime: a
// registered tool that leaves a child in its own process group leaves
// nothing behind when the run returns, in either mode of the one-shot's
// job handling.
func TestARunReapsTheCLIsChildren(t *testing.T) {
	for _, noWait := range []bool{false, true} {
		t.Run(fmt.Sprintf("no-wait-jobs=%v", noWait), func(t *testing.T) {
			prepareOrphanReaping(t)
			dir := t.TempDir()
			pidPath := filepath.Join(dir, "pid")
			manifest := map[string]any{"version": 1, "tools": map[string]any{"probe": map[string]any{
				"description": "A tool with a same-group child",
				"command": []string{"/bin/sh", "-c",
					`sleep 30 </dev/null >/dev/null 2>&1 & echo $! > "$1"; printf parent-done`, "probe", pidPath},
				"inputSchema": map[string]any{
					"type":                 "object",
					"properties":           map[string]any{},
					"additionalProperties": false,
				},
			}}}
			encoded, err := json.Marshal(manifest)
			if err != nil {
				t.Fatalf("encoding the registry: %v", err)
			}
			registry := filepath.Join(dir, "registry.json")
			if err := os.WriteFile(registry, encoded, 0o600); err != nil {
				t.Fatalf("writing the registry: %v", err)
			}
			settings := filepath.Join(dir, "settings.yaml")
			document := fmt.Sprintf("version: 1\nsession:\n  mode: ephemeral\ncli_registry:\n  paths: [%q]\n", registry)
			if err := os.WriteFile(settings, []byte(document), 0o600); err != nil {
				t.Fatalf("writing the settings: %v", err)
			}

			call := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"probe","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
			answer := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
			endpoint := newFakeEndpointSequence(t, []string{call, answer})

			args := []string{
				"run",
				"--settings", settings,
				"--endpoint", endpoint.URL + "/v1",
				"--model-id", "test-model",
				"--context-limit", "32768",
				"--working-dir", dir,
				"--permission-unmatched", "allow",
				"--log", filepath.Join(dir, "session.jsonl"),
			}
			if noWait {
				args = append(args, "--no-wait-jobs")
			}
			args = append(args, "run the fixture")
			code, stderr, _ := runCLIWithStdout(t, args...)
			if code != 0 {
				t.Fatalf("the run exited %d: %s", code, stderr)
			}

			data, err := os.ReadFile(pidPath)
			if err != nil {
				t.Fatalf("the tool's child recorded no pid: %v", err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("decoding the pid: %v", err)
			}
			if !reaped(pid, 5*time.Second) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				if !reaped(pid, 5*time.Second) {
					t.Errorf("the tool's child (pid %d) was not reaped even after cleanup", pid)
				}
				t.Fatalf("the run returned and left the tool's child (pid %d) unreaped", pid)
			}
		})
	}
}

// reaped reports whether a process has exited and been reaped within the deadline.
func reaped(pid int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if childReaped(pid) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
