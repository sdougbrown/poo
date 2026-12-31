package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type cachePrepared struct{}

func (cachePrepared) Summary() string { return "read" }

type cacheTool struct {
	mu       sync.Mutex
	prepares int
	calls    int
}

func (t *cacheTool) Spec() ToolSpec {
	return ToolSpec{Name: "read", Class: ClassReadOnly, PrimaryArg: "path"}
}

func (t *cacheTool) Prepare(json.RawMessage, PrepareEnv) (Prepared, error) {
	t.mu.Lock()
	t.prepares++
	t.mu.Unlock()
	return cachePrepared{}, nil
}

func (t *cacheTool) Call(context.Context, Prepared, ToolEnv) (ToolResult, error) {
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	return ToolResult{Text: "local"}, nil
}

func (t *cacheTool) counts() (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.prepares, t.calls
}

type cacheClient struct {
	mu        sync.Mutex
	info      WorkspaceInfo
	calls     int
	closed    int
	closeOnce sync.Once
	closeCh   chan struct{}
	callFn    func(context.Context, WorkspaceRequest) (ToolResult, error)
}

func (c *cacheClient) Info() WorkspaceInfo { return c.info }

func (c *cacheClient) Call(ctx context.Context, req WorkspaceRequest) (ToolResult, error) {
	c.mu.Lock()
	c.calls++
	fn := c.callFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ToolResult{Text: "remote:" + req.Tool}, nil
}

func (c *cacheClient) Close() error {
	c.mu.Lock()
	c.closed++
	ch := c.closeCh
	c.mu.Unlock()
	if ch != nil {
		c.closeOnce.Do(func() { close(ch) })
	}
	return nil
}

func (c *cacheClient) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.closed
}

type cacheDialer struct {
	mu      sync.Mutex
	targets []WorkspaceTarget
	dials   int
	entered chan struct{}
	once    sync.Once
	dialFn  func(context.Context, WorkspaceTarget) (WorkspaceClient, error)
}

func (d *cacheDialer) Dial(ctx context.Context, target WorkspaceTarget) (WorkspaceClient, error) {
	d.mu.Lock()
	d.targets = append(d.targets, target)
	d.dials++
	entered := d.entered
	d.mu.Unlock()
	if entered != nil {
		d.once.Do(func() { close(entered) })
	}
	if d.dialFn != nil {
		return d.dialFn(ctx, target)
	}
	return &cacheClient{info: WorkspaceInfo{Root: "/srv/" + target.Name}}, nil
}

func (d *cacheDialer) stats() (int, []WorkspaceTarget) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials, append([]WorkspaceTarget(nil), d.targets...)
}

func newCacheSession(dialer WorkspaceDialer, options *WorkspaceOptions) *Session {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Session{
		opts:              Options{WorkspaceDialer: dialer, Workspaces: options, Model: ModelInfo{ContextLimit: 32768}},
		jobCtx:            ctx,
		jobCancel:         cancel,
		recordWriteBudget: time.Second,
		events:            newEventBus(nil),
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestConcurrentFirstUse(t *testing.T) {
	t.Run("one dial and shared client", func(t *testing.T) {
		gate := make(chan struct{})
		entered := make(chan struct{})
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			<-gate
			return client, nil
		}}
		s := newCacheSession(d.Dial, &WorkspaceOptions{Remotes: map[string]RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}}})
		target := WorkspaceTarget{Name: "ws", Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}
		const n = 8
		results := make(chan WorkspaceClient, n)
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() {
				c, err := s.workspaceClientFor(context.Background(), target)
				results <- c
				errs <- err
			}()
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dialer was not entered")
		}
		close(gate)
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("waiter error: %v", err)
			}
			if got := <-results; got != client {
				t.Fatalf("waiter got %p, want the shared client %p", got, client)
			}
		}
		if dials, targets := d.stats(); dials != 1 || len(targets) != 1 {
			t.Fatalf("dialer called %d times for %d targets, want once", dials, len(targets))
		}
		if errs := s.closeWorkspaceClients(); len(errs) != 0 {
			t.Fatalf("close errors: %v", errs)
		}
		waitClosed(t, client.closeCh, "cached client close")
	})

	t.Run("cancelled waiter leaves the dial for the others", func(t *testing.T) {
		gate := make(chan struct{})
		entered := make(chan struct{})
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			<-gate
			return client, nil
		}}
		s := newCacheSession(d.Dial, &WorkspaceOptions{Remotes: map[string]RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}}})
		target := WorkspaceTarget{Name: "ws", Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}
		type result struct {
			client WorkspaceClient
			err    error
		}
		waiting := make(chan result, 1)
		go func() {
			c, err := s.workspaceClientFor(context.Background(), target)
			waiting <- result{c, err}
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dialer was not entered")
		}
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelled := make(chan error, 1)
		go func() {
			_, err := s.workspaceClientFor(cancelCtx, target)
			cancelled <- err
		}()
		cancel()
		select {
		case err := <-cancelled:
			if err == nil || !strings.Contains(err.Error(), `remote workspace "ws"`) {
				t.Fatalf("cancelled waiter error = %v, want workspace-named cancellation", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled waiter did not return")
		}
		close(gate)
		select {
		case got := <-waiting:
			if got.err != nil || got.client != client {
				t.Fatalf("waiting caller = %v, %v; want the shared client", got.client, got.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("waiting caller did not finish")
		}
		if dials, _ := d.stats(); dials != 1 {
			t.Fatalf("dialer called %d times, want once", dials)
		}
		_ = s.closeWorkspaceClients()
		waitClosed(t, client.closeCh, "cached client close")
	})
}

func TestPendingInterruptBeforeBatchPlanningSkipsWithoutHandshakeWait(t *testing.T) {
	for _, replay := range []bool{false, true} {
		name := "regular"
		if replay {
			name = "replay"
		}
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			entered := make(chan struct{})
			release := func() {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}
			t.Cleanup(release)
			client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
			d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
				<-gate
				return client, nil
			}}
			sink := &classSink{}
			s, run := askTestSession(sink)
			t.Cleanup(s.events.stop)
			s.results = map[string]ToolResult{}
			s.opts.Workspaces = &WorkspaceOptions{
				Remotes: map[string]RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}},
				Default: "ws",
			}
			s.opts.WorkspaceDialer = d.Dial
			tool := &cacheTool{}
			s.opts.Tools = map[string]Tool{"read": tool}
			run.callOwner.run = run
			s.mu.Lock()
			s.raiseInterruptLocked(&run.callOwner, "in1")
			s.mu.Unlock()
			done := make(chan struct{})
			go func() {
				if replay {
					s.replayBatch(run, &ContinuationPlan{
						Turn: 1,
						ReplayCalls: []PlannedCall{{
							Handle: "r1", CallID: "c1", Tool: "read",
							Arguments: json.RawMessage(`{"workspace":"ws","path":"f"}`),
						}},
					})
				} else {
					s.executeBatch(run, 1, []ToolCall{{
						CallID: "c1", Name: "read",
						Arguments: json.RawMessage(`{"workspace":"ws","path":"f"}`),
					}}, false)
				}
				close(done)
			}()
			completed := false
			select {
			case <-done:
				completed = true
			case <-time.After(time.Second):
			}
			if !completed {
				release()
				<-done
				t.Fatal("the batch waited on the gated dial despite a pending interrupt")
			}
			select {
			case <-entered:
				t.Fatal("dialer entered for an already-interrupted batch")
			default:
			}
			if dials, _ := d.stats(); dials != 0 {
				t.Fatalf("dialer called %d times, want none for an already-interrupted batch", dials)
			}
			if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
				t.Fatalf("tool ran for an already-interrupted batch: prepares=%d calls=%d", prepares, calls)
			}
			var skipped bool
			for _, r := range sink.results {
				if r.Tool == "read" && r.Outcome == OutcomeSkipped && strings.Contains(r.Text, "interrupted") {
					skipped = true
				}
			}
			if !skipped {
				t.Fatalf("no skipped-interrupted result was recorded: %+v", sink.results)
			}
		})
	}
}

func TestReplayHandshakeWaitEndsOnInterruptWithoutReleasingSharedDial(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{})
	release := func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}
	t.Cleanup(release)
	client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
	d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
		<-gate
		return client, nil
	}}
	s, run := askTestSession(nil)
	t.Cleanup(s.events.stop)
	s.opts.Workspaces = &WorkspaceOptions{
		Remotes: map[string]RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}},
		Default: "ws",
	}
	s.opts.WorkspaceDialer = d.Dial
	tool := &cacheTool{}
	s.opts.Tools = map[string]Tool{"read": tool}
	s.results = map[string]ToolResult{}
	run.callOwner.run = run
	plan := &ContinuationPlan{
		Turn: 1,
		ReplayCalls: []PlannedCall{{
			Handle: "r1", CallID: "c1", Tool: "read",
			Arguments: json.RawMessage(`{"workspace":"ws","path":"f"}`),
		}},
	}
	done := make(chan struct{})
	go func() {
		s.replayBatch(run, plan)
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the replay dialer was not entered")
	}
	s.mu.Lock()
	s.raiseInterruptLocked(&run.callOwner, "in1")
	s.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the replay handshake waiter did not end on interrupt while the shared dial stayed open")
	}
	if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
		t.Fatalf("tool ran after the interrupted replay handshake: prepares=%d calls=%d", prepares, calls)
	}
	if dials, _ := d.stats(); dials != 1 {
		t.Fatalf("dialer called %d times, want one shared dial", dials)
	}
	release()
	_ = s.closeWorkspaceClients()
	waitClosed(t, client.closeCh, "late replay client close")
}

func TestRemoteWorkspaceCacheValidatesRootAndClosesFailedClients(t *testing.T) {
	binding := func() *WorkspaceOptions {
		return &WorkspaceOptions{
			Remotes: map[string]RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}},
			Default: "ws",
		}
	}
	target := WorkspaceTarget{Name: "ws", Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}

	t.Run("invalid root is not published", func(t *testing.T) {
		for _, badRoot := range []string{"", "relative/root"} {
			t.Run("root "+badRoot, func(t *testing.T) {
				invalid := &cacheClient{info: WorkspaceInfo{Root: badRoot}, closeCh: make(chan struct{})}
				valid := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
				var mu sync.Mutex
				attempts := 0
				d := &cacheDialer{dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
					mu.Lock()
					defer mu.Unlock()
					attempts++
					if attempts == 1 {
						return invalid, nil
					}
					return valid, nil
				}}
				s := newCacheSession(d.Dial, binding())
				if _, err := s.workspaceClientFor(context.Background(), target); err == nil || !strings.Contains(err.Error(), `remote workspace "ws"`) || !strings.Contains(err.Error(), "invalid workspace root") {
					t.Fatalf("first client error = %v, want a workspace-named invalid root error", err)
				}
				waitClosed(t, invalid.closeCh, "invalid-root client close")
				s.mu.Lock()
				cached := len(s.workspaceClients)
				s.mu.Unlock()
				if cached != 0 {
					t.Fatalf("invalid-root client stayed cached: %d entries", cached)
				}
				got, err := s.workspaceClientFor(context.Background(), target)
				if err != nil || got != valid {
					t.Fatalf("second client = %v, %v; want the valid client", got, err)
				}
				if dials, _ := d.stats(); dials != 2 {
					t.Fatalf("dialer called %d times, want a fresh dial after the invalid root", dials)
				}
				_ = s.closeWorkspaceClients()
				waitClosed(t, valid.closeCh, "valid client close")
			})
		}
	})

	t.Run("client returned with an error is closed", func(t *testing.T) {
		failed := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		valid := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		var mu sync.Mutex
		attempts := 0
		d := &cacheDialer{dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			mu.Lock()
			defer mu.Unlock()
			attempts++
			if attempts == 1 {
				return failed, errors.New("handshake broke")
			}
			return valid, nil
		}}
		s := newCacheSession(d.Dial, binding())
		if _, err := s.workspaceClientFor(context.Background(), target); err == nil || !strings.Contains(err.Error(), `remote workspace "ws"`) {
			t.Fatalf("first client error = %v, want a workspace-named failure", err)
		}
		waitClosed(t, failed.closeCh, "client returned with an error close")
		s.mu.Lock()
		cached := len(s.workspaceClients)
		s.mu.Unlock()
		if cached != 0 {
			t.Fatalf("failed client stayed cached: %d entries", cached)
		}
		got, err := s.workspaceClientFor(context.Background(), target)
		if err != nil || got != valid {
			t.Fatalf("second client = %v, %v; want the valid client", got, err)
		}
		if dials, _ := d.stats(); dials != 2 {
			t.Fatalf("dialer called %d times, want a fresh dial after the failure", dials)
		}
		_ = s.closeWorkspaceClients()
		waitClosed(t, valid.closeCh, "valid client close")
	})
}

func TestRemoteWorkspaceCacheCancelAndRecovery(t *testing.T) {
	binding := func() *WorkspaceOptions {
		return &WorkspaceOptions{
			Remotes: map[string]RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}},
			Default: "ws",
		}
	}

	t.Run("cancelled probe handshake starts no tool", func(t *testing.T) {
		gate := make(chan struct{})
		entered := make(chan struct{})
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			<-gate
			return client, nil
		}}
		s, _ := askTestSession(nil)
		t.Cleanup(s.events.stop)
		tool := &cacheTool{}
		s.opts.Workspaces = binding()
		s.opts.WorkspaceDialer = d.Dial
		s.opts.Tools = map[string]Tool{"read": tool}
		ctx, cancel := context.WithCancel(context.Background())
		probe := &readOnlyToolCaller{session: s, runID: "run", parentCtx: context.Background()}
		done := make(chan error, 1)
		go func() {
			_, err := probe.CallReadOnly(ctx, "read", json.RawMessage(`{"workspace":"ws","path":"f"}`))
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dialer was not entered")
		}
		cancel()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), `remote workspace "ws"`) {
				t.Fatalf("probe error = %v, want workspace-named cancellation", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("probe did not return after cancellation")
		}
		if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
			t.Fatalf("tool ran after a cancelled handshake: prepares=%d calls=%d", prepares, calls)
		}
		close(gate)
		_ = s.closeWorkspaceClients()
		waitClosed(t, client.closeCh, "late client close")
	})

	t.Run("cancelled nested handshake starts no tool", func(t *testing.T) {
		gate := make(chan struct{})
		entered := make(chan struct{})
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			<-gate
			return client, nil
		}}
		s, run := askTestSession(nil)
		t.Cleanup(s.events.stop)
		tool := &cacheTool{}
		s.opts.Workspaces = binding()
		s.opts.WorkspaceDialer = d.Dial
		s.opts.Tools = map[string]Tool{"read": tool}
		caller := &nestedCaller{session: s, owner: &run.callOwner, turn: 0, parent: "parent"}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := caller.Call(ctx, []NestedCall{{Tool: "read", Arguments: json.RawMessage(`{"workspace":"ws","path":"f"}`)}})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dialer was not entered")
		}
		cancel()
		select {
		case err := <-done:
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("nested call error = %v, want the cancellation", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("nested call did not return after cancellation")
		}
		if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
			t.Fatalf("nested tool ran after a cancelled handshake: prepares=%d calls=%d", prepares, calls)
		}
		close(gate)
		_ = s.closeWorkspaceClients()
		waitClosed(t, client.closeCh, "late client close")
	})

	t.Run("replay with a changed binding dials the new target", func(t *testing.T) {
		d := &cacheDialer{}
		var n int
		var mu sync.Mutex
		d.dialFn = func(_ context.Context, target WorkspaceTarget) (WorkspaceClient, error) {
			mu.Lock()
			n++
			root := "/srv/one"
			if n > 1 {
				root = "/srv/two"
			}
			mu.Unlock()
			return &cacheClient{info: WorkspaceInfo{Root: root}, closeCh: make(chan struct{})}, nil
		}
		s := newCacheSession(d.Dial, binding())
		tool := &cacheTool{}
		s.opts.Tools = map[string]Tool{"read": tool}
		call := PlannedCall{Handle: "r1", CallID: "c1", Tool: "read", Arguments: json.RawMessage(`{"workspace":"ws","path":"f"}`)}
		first := s.planReplay(context.Background(), call, "", 0, nil)
		if first.remote == nil || first.remote.Root != "/srv/one" {
			t.Fatalf("first replay remote = %+v, want root /srv/one", first.remote)
		}
		s.opts.Workspaces.Remotes["ws"] = RemoteWorkspace{Address: "unix:///tmp/b.sock", CredentialEnv: "KEY"}
		second := s.planReplay(context.Background(), call, "", 1, nil)
		if second.remote == nil || second.remote.Root != "/srv/two" {
			t.Fatalf("second replay remote = %+v, want root /srv/two", second.remote)
		}
		if first.remote.Client == second.remote.Client {
			t.Fatal("changed binding reused the old client")
		}
		dials, targets := d.stats()
		if dials != 2 || len(targets) != 2 || targets[0].Address == targets[1].Address {
			t.Fatalf("dials=%d targets=%+v, want one dial per binding", dials, targets)
		}
		_ = s.closeWorkspaceClients()
	})

	t.Run("close racing a dial closes the late client", func(t *testing.T) {
		gate := make(chan struct{})
		entered := make(chan struct{})
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		d := &cacheDialer{entered: entered, dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			<-gate
			return client, nil
		}}
		s := newCacheSession(d.Dial, binding())
		target := WorkspaceTarget{Name: "ws", Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}
		done := make(chan error, 1)
		go func() {
			_, err := s.workspaceClientFor(context.Background(), target)
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dialer was not entered")
		}
		closed := make(chan []error, 1)
		go func() { closed <- s.closeWorkspaceClients() }()
		select {
		case errs := <-closed:
			if len(errs) != 0 {
				t.Fatalf("close errors: %v", errs)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("close waited for the in-flight dial")
		}
		close(gate)
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), `remote workspace "ws"`) {
				t.Fatalf("dial caller error = %v, want workspace-named close error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("dial caller did not return")
		}
		waitClosed(t, client.closeCh, "late client close")
		s.mu.Lock()
		cached := len(s.workspaceClients)
		s.mu.Unlock()
		if cached != 0 {
			t.Fatalf("closed session cached %d clients, want none", cached)
		}
	})

	t.Run("successful use after a failed handshake", func(t *testing.T) {
		var attempts int
		var mu sync.Mutex
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{}), callFn: func(context.Context, WorkspaceRequest) (ToolResult, error) {
			return ToolResult{Text: "remote-ok"}, nil
		}}
		d := &cacheDialer{dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) {
			mu.Lock()
			attempts++
			attempt := attempts
			mu.Unlock()
			if attempt == 1 {
				return nil, errors.New("first handshake failed")
			}
			return client, nil
		}}
		s, _ := askTestSession(nil)
		t.Cleanup(s.events.stop)
		tool := &cacheTool{}
		s.opts.Workspaces = binding()
		s.opts.WorkspaceDialer = d.Dial
		s.opts.Tools = map[string]Tool{"read": tool}
		probe := &readOnlyToolCaller{session: s, runID: "run", parentCtx: context.Background()}
		if _, err := probe.CallReadOnly(context.Background(), "read", json.RawMessage(`{"workspace":"ws","path":"f"}`)); err == nil || !strings.Contains(err.Error(), `remote workspace "ws"`) {
			t.Fatalf("first probe error = %v, want workspace-named failure", err)
		}
		obs, err := probe.CallReadOnly(context.Background(), "read", json.RawMessage(`{"workspace":"ws","path":"f"}`))
		if err != nil || obs.Text != "remote-ok" {
			t.Fatalf("second probe = %+v, %v; want remote-ok", obs, err)
		}
		if dials, _ := d.stats(); dials != 2 {
			t.Fatalf("dialer called %d times, want a fresh dial after the failure", dials)
		}
		if calls, _ := client.counts(); calls != 1 {
			t.Fatalf("remote client calls = %d, want 1", calls)
		}
		_ = s.closeWorkspaceClients()
		waitClosed(t, client.closeCh, "cached client close")
	})

	t.Run("construction abort closes cached clients", func(t *testing.T) {
		client := &cacheClient{info: WorkspaceInfo{Root: "/srv/ws"}, closeCh: make(chan struct{})}
		d := &cacheDialer{dialFn: func(context.Context, WorkspaceTarget) (WorkspaceClient, error) { return client, nil }}
		s := newCacheSession(d.Dial, binding())
		target := WorkspaceTarget{Name: "ws", Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"}
		if _, err := s.workspaceClientFor(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		s.rollbackConstruction()
		waitClosed(t, client.closeCh, "client close on construction abort")
	})
}
