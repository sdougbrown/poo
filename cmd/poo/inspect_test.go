package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	clicontract "github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/poo/core"
)

func TestInspectWatchWaitsForMissingSession(t *testing.T) {
	observerHome(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- inspect(ctx, inspectQuery{}, true, true, &out) }()
		synctest.Wait()
		cancel()
		if err := <-done; err != context.Canceled || out.Len() != 0 {
			t.Fatalf("watch without a session: %v, output %q", err, &out)
		}
	})
}

func TestInspectStalledServe(t *testing.T) {
	root := observerHome(t)
	dir := filepath.Join(t.TempDir(), "daywatch")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const delta = "data: " + `{"choices":[{"index":0,"delta":{"content":"secret-output"}}]}` + "\n\n"
	const comment = ": keepalive secret-comment\n\n"
	heartbeat := make(chan struct{})
	metadata := make(chan struct{})
	stop := make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, delta)
		w.(http.Flusher).Flush()
		select {
		case <-stop:
			return
		case <-heartbeat:
		}
		fmt.Fprint(w, comment)
		w.(http.Flusher).Flush()
		select {
		case <-stop:
			return
		case <-metadata:
		}
		fmt.Fprint(w, "data: {\"choices\":[]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(endpoint.Close)
	c := startServe(t, "--endpoint", endpoint.URL+"/v1", "--model-id", "test-model", "--context-limit", "8192", "--session-dir", filepath.Join(dir, "sessions"))
	t.Cleanup(func() { close(stop) })
	result(t, c.call(t, "poo/initialize", map[string]any{"protocol_versions": []int{1}, "client": map[string]string{"name": "test", "version": "test"}}))
	id := result(t, c.call(t, "session/create", map[string]string{"working_dir": dir}))["session_id"].(string)
	run := result(t, c.call(t, "run/prompt", map[string]string{"session_id": id, "text": "secret-prompt"}))["run_id"].(string)
	cli := func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := clicontract.Run(pooApp(&out), pooAdapter{}, append([]string{"inspect"}, args...), &out, &stderr); code != 0 {
			t.Fatalf("inspect %v: %s", args, stderr.String())
		}
		if strings.Contains(out.String(), "secret-") {
			t.Fatal("inspection exposed a payload")
		}
		return out.String()
	}
	await := func(check func(core.Inspection) bool) core.Inspection {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var rows []processInspection
			body := cli("daywatch", "--json")
			if err := json.Unmarshal([]byte(body), &rows); err != nil || len(rows) != 1 || len(rows[0].Sessions) != 1 || len(rows[0].Goroutines) > 0 {
				t.Fatalf("inspection: %s (%v)", body, err)
			}
			s := rows[0].Sessions[0]
			if check(s) {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("inspection did not advance: %s", body)
			}
		}
	}
	before := await(func(s core.Inspection) bool { return len(s.Requests) == 1 && s.Requests[0].Outputs == 1 })
	if before.SessionID != id || before.RunID != run || before.Wait != "streaming" {
		t.Fatalf("before heartbeat: %+v", before)
	}
	first := before.Requests[0]
	if first.Bytes != int64(len(delta)) || first.Status != 200 || first.Events != 1 || first.IdleTimeout != 2*time.Minute || first.ProgressTimeout != 10*time.Minute || first.LastOutput.IsZero() || first.LastEvent.IsZero() || first.LastByte.IsZero() {
		t.Fatalf("first event: %+v", first)
	}
	close(heartbeat)
	result(t, c.call(t, "run/message", map[string]string{"session_id": id, "mode": "steer", "text": "secret-steer"}))
	after := await(func(s core.Inspection) bool { return s.Requests[0].Bytes == int64(len(delta)+len(comment)) })
	r := after.Requests[0]
	if !r.LastByte.After(first.LastByte) || r.LastOutput != first.LastOutput || r.LastEvent != first.LastEvent || after.PendingInputs[core.Steer] != 1 {
		t.Fatalf("heartbeat or steer: %+v", after)
	}
	close(metadata)
	r = await(func(s core.Inspection) bool { return s.Requests[0].Events == 2 }).Requests[0]
	if !r.LastEvent.After(first.LastEvent) || r.LastOutput != first.LastOutput || r.Outputs != 1 {
		t.Fatalf("metadata changed output: %+v", r)
	}
	if got := cli(id[:12]); !strings.Contains(got, "wait=streaming") || !strings.Contains(got, "HTTP=200") {
		t.Fatal(got)
	}
	if before.Requests[0].Sent != nil {
		t.Fatalf("request items shown without --items: %+v", before.Requests[0].Sent)
	}
	if got := cli("--items", id); !strings.Contains(got, "sent items=2 ") || !strings.Contains(got, `role="user"`) {
		t.Fatal(got)
	}
	if got := cli("--json", id); strings.Contains(got, `"memory":`) {
		t.Fatal(got)
	}
	var snapshots []processInspection
	body := cli("--memory", "--json", id)
	if err := json.Unmarshal([]byte(body), &snapshots); err != nil || len(snapshots) != 1 {
		t.Fatal(body)
	}
	if m := snapshots[0].Memory; m == nil || m.HeapBytes == 0 || m.TotalAllocBytes < m.HeapBytes || m.HeapObjects == 0 {
		t.Fatal(body)
	}
	if got := cli("--memory", id); !strings.Contains(got, "memory pid=") || !strings.Contains(got, "total_alloc=") {
		t.Fatal(got)
	}
	if got := cli("--goroutines", id); !strings.Contains(got, "goroutine:") {
		t.Fatal("no goroutine snapshot")
	}
	if _, err := inspectProcesses(t.Context(), filepath.Join(root, "inspect"), inspectQuery{Selector: "other-project"}); err == nil {
		t.Fatal("unrelated project matched")
	}
	if answer := c.call(t, "run/cancel", map[string]string{"session_id": id, "run_id": run}); answer["error"] != nil {
		t.Fatal(answer)
	}
	end := await(func(s core.Inspection) bool { return s.State == core.StateSettled && len(s.PendingInputs) == 0 })
	if got := end.Requests[0]; got.Outcome != "cancelled" || got.EndedAt.IsZero() || got.LastByte != r.LastByte {
		t.Fatalf("cancelled request: %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out bytes.Buffer
	if err := inspect(ctx, inspectQuery{}, true, true, cancelWriter{&out, cancel}); err != context.Canceled || !json.Valid(out.Bytes()) {
		t.Fatalf("watch: %v, %s", err, &out)
	}
}

type cancelWriter struct {
	buf    *bytes.Buffer
	cancel context.CancelFunc
}

func (w cancelWriter) Write(b []byte) (int, error) { w.cancel(); return w.buf.Write(b) }
