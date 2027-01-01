package core_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestRemoteJobsAndServicesBlockHibernation covers the all-running-jobs
// invariant: a remote ordinary job and a remote service stay in the
// session's job list after their initiating run settles, both appear in
// runningJobIDs (exposed as JobsRunning), and both stop counting once
// their terminal teardown completes. The service is what
// blockingJobsRunningFor excludes, so the test fails if eligibility reads
// that helper instead.
func TestRemoteJobsAndServicesBlockHibernation(t *testing.T) {
	ordinaryStarted := make(chan struct{})
	serviceStarted := make(chan struct{})
	ordinaryRelease := make(chan struct{})
	serviceRelease := make(chan struct{})
	var ordinaryOnce, serviceOnce sync.Once

	d := &fakeRemoteDialer{clientInit: func(c *fakeRemoteClient, _ core.WorkspaceTarget) {
		c.callFn = func(ctx context.Context, req core.WorkspaceRequest) (core.ToolResult, error) {
			if req.Service {
				serviceOnce.Do(func() { close(serviceStarted) })
				select {
				case <-serviceRelease:
					return core.ToolResult{Text: "service finished"}, nil
				case <-ctx.Done():
					return core.ToolResult{Text: "service stopped", IsError: true}, ctx.Err()
				}
			}
			ordinaryOnce.Do(func() { close(ordinaryStarted) })
			select {
			case <-ordinaryRelease:
				return core.ToolResult{Text: "ordinary finished"}, nil
			case <-ctx.Done():
				return core.ToolResult{Text: "ordinary stopped", IsError: true}, ctx.Err()
			}
		}
	}}
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"ws": {Address: "unix:///tmp/remote-jobs.sock", CredentialEnv: "WS_TOKEN"},
	}}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "ord", Name: "bash", Arguments: json.RawMessage(`{"workspace":"ws","command":"sleep 100","background":true}`)},
			{CallID: "svc", Name: "bash", Arguments: json.RawMessage(`{"workspace":"ws","command":"nohup sleep 100 &"}`)},
		}},
		{text: "done"},
		{text: "done"},
	})
	sink := &blockingRecordSink{
		kind:    "job.ended",
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)
	var releaseOnce sync.Once
	releaseSink := func() { releaseOnce.Do(func() { close(sink.release) }) }
	t.Cleanup(releaseSink)

	if _, err := s.Prompt(context.Background(), "start real jobs"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	await(ordinaryStarted, "the ordinary remote job to start")
	await(serviceStarted, "the remote service to start")

	// End the initiating run while both jobs keep running.
	s.Cancel("cancel:test")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Fatalf("settle reason = %q, want cancelled", res.Reason)
	}
	if !slices.Equal(res.Detail.JobsRunning, []string{"j1", "j2"}) {
		t.Fatalf("settle detail jobs running = %v, want [j1 j2]", res.Detail.JobsRunning)
	}
	if got := s.JobsRunning(); !slices.Equal(got, []string{"j1", "j2"}) {
		t.Fatalf("running jobs after the turn ended = %v, want [j1 j2]", got)
	}
	running := map[string]bool{}
	for _, job := range s.Jobs() {
		if job.Status == core.JobRunning {
			running[job.JobID] = true
		}
	}
	if !running["j1"] || !running["j2"] {
		t.Fatalf("visible running jobs = %v, want both j1 and j2", running)
	}

	requests := d.client("ws").requests()
	if len(requests) != 2 {
		t.Fatalf("remote calls = %d, want 2", len(requests))
	}
	ordered := map[bool]core.WorkspaceRequest{}
	for _, req := range requests {
		ordered[req.Service] = req
	}
	ordinary, hasOrdinary := ordered[false]
	service, hasService := ordered[true]
	if !hasOrdinary || ordinary.JobID != "j1" {
		t.Errorf("ordinary remote call = %+v, want job j1 with Service false", ordinary)
	}
	if !hasService || service.JobID != "j2" {
		t.Errorf("remote service call = %+v, want job j2 with Service true", service)
	}

	// The ordinary job ends; the service alone still blocks hibernation.
	// Wait for its terminal record to enter the sink first, which is the
	// deterministic gap between the job's ended row and its held result.
	close(ordinaryRelease)
	await(sink.entered, "the ordinary job's terminal record")
	if got := s.JobsRunning(); !slices.Equal(got, []string{"j2"}) {
		t.Fatalf("running jobs after the ordinary job ended = %v, want the service only", got)
	}
	releaseSink()
	waitFor(t, "the ordinary job result to be held", func() bool {
		return slices.Contains(s.HeldJobs(), "j1")
	})

	// The service ends; nothing blocks hibernation any more.
	close(serviceRelease)
	waitFor(t, "the service to finish", func() bool {
		return len(s.JobsRunning()) == 0
	})
	waitFor(t, "the service result to be held", func() bool {
		return slices.Contains(s.HeldJobs(), "j2")
	})
}
