package poo_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/contexttrim"
	"github.com/sdougbrown/poo/tool/read"
)

func TestContextTrimWidensOnlyStandaloneReadsWithRoom(t *testing.T) {
	dir := t.TempDir()
	const tail = "TAIL_PAST_NORMAL_CAP"
	text := strings.Repeat(strings.Repeat("x", 100)+"\n", 400) + tail + "\n"
	if err := os.WriteFile(filepath.Join(dir, "large.txt"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                              string
		enabled, batched, tight, wantTail bool
	}{
		{name: "standalone", enabled: true, wantTail: true},
		{name: "disabled"},
		{name: "batched", enabled: true, batched: true},
		{name: "limited room", enabled: true, tight: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			call := pootest.Call{Name: "read", Arguments: json.RawMessage(`{"path":"large.txt"}`)}
			calls := []pootest.Call{call}
			if tc.batched {
				calls = append(calls, call)
			}
			tr := pootest.NewTransport(pootest.Turn{Calls: calls}, pootest.Turn{Text: "done"})
			opts := poo.Options{WorkingDir: dir, Transport: tr, Tools: map[string]poo.Tool{"read": read.New()}, ToolOrder: []string{"read"}, Sink: pootest.NewSink(), Model: poo.ModelInfo{ModelID: "test", ContextLimit: 65536, MaxOutput: 8192}, Settings: poo.ToolSettings{ReadOutputCapChars: 22937}}
			if tc.tight {
				opts.SystemPrompt = strings.Repeat("s", 178000)
			}
			if tc.enabled {
				opts.Tools["context_trim"] = contexttrim.Tool{}
				opts.ToolOrder = append(opts.ToolOrder, "context_trim")
			}
			s, err := poo.New(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err = s.Prompt(ctx, "Read the file"); err != nil {
				t.Fatal(err)
			}
			if _, err = s.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			req := tr.Requests()
			if len(req) != 2 {
				t.Fatalf("got %d requests, want 2", len(req))
			}
			got := 0
			for _, m := range req[1].Messages {
				for _, b := range m.Content {
					if b.Kind != poo.ContentToolResult {
						continue
					}
					got++
					if b.IsError || strings.Contains(b.Text, tail) != tc.wantTail || strings.Contains(b.Text, " · capped]") == tc.wantTail {
						_, body, _ := strings.Cut(b.Text, "\n")
						header, _, _ := strings.Cut(body, "\n")
						t.Errorf("unexpected read result: %q (%d bytes)", header, len(b.Text))
					}
				}
			}
			if got != len(calls) {
				t.Fatalf("got %d results, want %d", got, len(calls))
			}
		})
	}
}
