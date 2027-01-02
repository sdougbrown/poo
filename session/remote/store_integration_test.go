package remote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
)

// handlerTransport is an HTTP transport that runs a handler in-process,
// without a socket. A synctest bubble can run it without leaving
// goroutines blocked on network I/O.
type handlerTransport struct {
	handler http.Handler
}

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = data
	}
	in := req.Clone(req.Context())
	in.Body = io.NopCloser(bytes.NewReader(body))
	in.ContentLength = int64(len(body))
	rec := httptest.NewRecorder()
	t.handler.ServeHTTP(rec, in)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// integrationTool is a scripted tool the integration tests drive. A tool
// with yield set returns a prepared call that yields the run, with the
// configured timeout.
type integrationTool struct {
	name         string
	class        core.ToolKind
	idempotent   bool
	yield        bool
	yieldTimeout time.Duration
	call         func(context.Context) (core.ToolResult, error)

	mu    sync.Mutex
	calls int
}

func (t *integrationTool) Spec() core.ToolSpec {
	class := t.class
	if class == "" {
		class = core.ClassReadOnly
	}
	return core.ToolSpec{
		Name:        t.name,
		Description: "a tool the remote integration tests drive",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"additionalProperties":false}`),
		Class:       class,
		Idempotent:  t.idempotent,
	}
}

func (t *integrationTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	if t.yield {
		return integrationYieldPrepared{tool: t}, nil
	}
	return integrationPrepared{tool: t}, nil
}

func (t *integrationTool) Call(ctx context.Context, _ core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	t.mu.Lock()
	t.calls++
	fn := t.call
	t.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return core.ToolResult{Text: "done"}, nil
}

func (t *integrationTool) Calls() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

type integrationPrepared struct{ tool *integrationTool }

func (p integrationPrepared) Summary() string { return p.tool.name }

type integrationYieldPrepared struct{ tool *integrationTool }

func (p integrationYieldPrepared) Summary() string { return p.tool.name }

func (p integrationYieldPrepared) YieldTimeout() time.Duration { return p.tool.yieldTimeout }

// integrationHeader returns a durable session header the integration
// tests create through the remote store.
func integrationHeader(id string, tool core.ToolInfo) *core.SessionCreatedRecord {
	model := integrationModel()
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         string(session.ModeDurable),
			CreatedAt:    "2026-01-01T00:00:00Z",
			WorkingDir:   "/tmp",
			Profile:      "code",
			Roles:        core.ModelRoles{Chat: &model},
			Tools:        []core.ToolInfo{tool},
			SettingsHash: "settings-1",
			Build:        core.BuildInfo{Name: "poo", Version: "test"},
		},
	}
}

func integrationModel() core.ModelInfo {
	return core.ModelInfo{
		Name:         "fast",
		ModelID:      "test-model",
		ContextLimit: 32768,
		Ops:          []core.Op{core.OpChat, core.OpCompact},
	}
}

// integrationOptions returns the core options a restored session needs to
// match the header integrationHeader writes.
func integrationOptions(id string, tr core.ChatTransport, sink core.RecordSink, tool core.Tool) core.Options {
	model := integrationModel()
	opts := core.Options{
		Transport:    tr,
		Sink:         sink,
		SessionID:    id,
		Tools:        map[string]core.Tool{tool.Spec().Name: tool},
		ToolOrder:    []string{tool.Spec().Name},
		Model:        model,
		Models:       map[string]core.ModelInfo{model.Name: model},
		Profiles:     []core.Profile{{Name: "code"}},
		SettingsHash: "settings-1",
		Build:        core.BuildInfo{Name: "poo", Version: "test"},
		SystemPrompt: "the system prompt",
		WorkingDir:   os.TempDir(),
	}
	return opts
}

func integrationToolInfo(tool *integrationTool) core.ToolInfo {
	spec := tool.Spec()
	return core.ToolInfo{Name: spec.Name, Class: spec.Class, Idempotent: spec.Idempotent}
}

// waitingSignalSink forwards records to the remote store and closes ready
// once the service has committed a run.waiting record. Closing happens
// after Append returns, so readiness means the boundary is durable.
type waitingSignalSink struct {
	session.Store
	ready chan struct{}
	once  sync.Once
}

func (s *waitingSignalSink) Append(ctx context.Context, rec core.Record) error {
	if err := s.Store.Append(ctx, rec); err != nil {
		return err
	}
	if rec.Meta().Record == "run.waiting" {
		s.once.Do(func() { close(s.ready) })
	}
	return nil
}

func (s *waitingSignalSink) Flush(ctx context.Context) error { return s.Store.Flush(ctx) }

const (
	workerHelperEnv     = "POO_REMOTE_WORKER_HELPER"
	workerHelperURL     = "POO_REMOTE_WORKER_URL"
	workerHelperToken   = "POO_REMOTE_WORKER_TOKEN"
	workerHelperSession = "POO_REMOTE_WORKER_SESSION"
	workerHelperReady   = "ready"
)

// TestWorkerHelperProcess is the entry point of the worker A helper
// process. The parent starts the test binary with workerHelperEnv set and
// reads the helper's readiness line.
func TestWorkerHelperProcess(t *testing.T) {
	if os.Getenv(workerHelperEnv) == "" {
		return
	}
	// The helper runs its session in a synctest bubble too. Its recorded
	// wait deadline then sits ten minutes after the bubble epoch
	// (2000-01-01), and the replacement worker can drive the same clock.
	// The signal channels are created outside the bubble. The helper
	// parks on one without letting fake time advance past the boundary.
	ready := make(chan struct{})
	hold := make(chan struct{})
	synctest.Test(t, func(t *testing.T) {
		url := os.Getenv(workerHelperURL)
		token := os.Getenv(workerHelperToken)
		id := os.Getenv(workerHelperSession)
		store, err := New(url, token,
			WithLeaseOptions(session.LeaseOptions{
				OwnerID:           "worker-a",
				TTL:               5 * time.Minute,
				HeartbeatInterval: time.Hour,
			}),
		)
		if err != nil {
			fmt.Fprintln(os.Stderr, "remote worker helper:", err)
			os.Exit(1)
		}
		ctx := context.Background()
		tool := &integrationTool{name: "pause", class: core.ClassSideEffecting, yield: true, yieldTimeout: 10 * time.Minute}
		if _, err := store.Create(ctx, integrationHeader(id, integrationToolInfo(tool))); err != nil {
			fmt.Fprintln(os.Stderr, "remote worker helper:", err)
			os.Exit(1)
		}
		sink := &waitingSignalSink{Store: store, ready: ready}
		tr := pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "pause", Arguments: json.RawMessage(`{}`), ID: "call-pause"}}},
			pootest.Turn{Text: "awake", Finish: "stop"},
		)
		sess, err := core.New(integrationOptions(id, tr, sink, tool))
		if err != nil {
			fmt.Fprintln(os.Stderr, "remote worker helper:", err)
			os.Exit(1)
		}
		if _, err := sess.Prompt(ctx, "wait"); err != nil {
			fmt.Fprintln(os.Stderr, "remote worker helper:", err)
			os.Exit(1)
		}
		<-ready
		fmt.Println(workerHelperReady)
		<-hold
	})
}

// TestDurableRecoveryThroughTheRemoteStore covers durable recovery
// through the remote store. The synthetic timed-wait and started-effect
// fixture asserts the exact persisted records. A partitioned live owner
// is then fenced after a takeover.
func TestDurableRecoveryThroughTheRemoteStore(t *testing.T) {
	t.Run("synthetic timed wait with a started side-effecting call", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, env.clock)))
		serviceStart := env.clock.Now()
		header := createdRecord("s1")
		header.Mode = string(session.ModeDurable)
		header.Tools = append(header.Tools, core.ToolInfo{Name: "bash", Class: core.ClassSideEffecting})
		if _, err := a.Create(ctx, header); err != nil {
			t.Fatalf("Create: %v", err)
		}
		deadline := env.clock.Now().Add(10 * time.Minute)
		records := []core.Record{
			runStarted("r1"),
			&core.MessageRecord{
				RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
				RunID:      "r1",
				Turn:       0,
				Role:       core.RoleUser,
				Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "wait"}},
			},
			recoveryAssistantMessage("r1", 1, recoveryCallBlock("call-1", "bash")),
			recoveryToolCall("r1", 1, "h1", "bash", "call-1"),
			recoveryToolStarted("r1", 1, "h1", "bash", "call-1"),
			runWaiting("r1", deadline.UTC().Format(time.RFC3339Nano)),
		}
		for _, rec := range records {
			if err := a.Append(ctx, rec); err != nil {
				t.Fatalf("Append(%s): %v", rec.Meta().Record, err)
			}
		}
		// A stops without a graceful lease release; the service clock
		// advances past its lease.
		env.clock.Advance(60 * time.Millisecond)

		b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		wantWarning := session.LeaseTakeoverWarning("owner-a", serviceStart.Add(50*time.Millisecond))
		if !hasWarning(loaded.Warnings, wantWarning) {
			t.Errorf("warnings = %q, want the takeover warning %q", loaded.Warnings, wantWarning)
		}
		if loaded.Continuation == nil {
			t.Fatal("the durable load returned no continuation")
		}
		if loaded.Continuation.Phase != core.StateWaiting {
			t.Errorf("continuation phase = %q, want %q", loaded.Continuation.Phase, core.StateWaiting)
		}
		if !loaded.Continuation.WaitDeadline.Equal(deadline) {
			t.Errorf("continuation wait deadline = %s, want %s", loaded.Continuation.WaitDeadline, deadline)
		}
		if got := len(loaded.Continuation.ReplayCalls); got != 0 {
			t.Errorf("the plan replays %d calls (%+v), want none: the started side-effecting call is interrupted", got, loaded.Continuation.ReplayCalls)
		}

		wantEvidence := recoveryEvidence{results: 1, interruptedResults: 1, answers: 1}
		if got := recoveryEvidenceOf(loaded.Records); got != wantEvidence {
			t.Errorf("the loaded records hold %+v, want %+v", got, wantEvidence)
		}
		stored := serviceRecords(t, env.svc, "s1")
		if len(stored) != len(loaded.Records) {
			t.Fatalf("the service holds %d records, the load returned %d", len(stored), len(loaded.Records))
		}
		wantNames := []string{
			"session.created", "run.started", "message", "message", "tool.call",
			"tool.started", "run.waiting", "tool.result", "message",
		}
		persisted := decodedStoredRecords(t, stored)
		if got := recordNames(persisted); strings.Join(got, ",") != strings.Join(wantNames, ",") {
			t.Errorf("the service holds records %v, want %v", got, wantNames)
		}
		seqs := recordSeqs(t, stored)
		for i, seq := range seqs {
			if want := int64(i + 1); seq != want {
				t.Fatalf("stored sequences = %v, want contiguous 1..%d", seqs, len(seqs))
			}
		}
		if got := recoveryEvidenceOf(persisted); got != wantEvidence {
			t.Errorf("the persisted records hold %+v, want %+v", got, wantEvidence)
		}

		// The previous owner is fenced and cannot append.
		before := len(serviceRecords(t, env.svc, "s1"))
		if err := a.Append(ctx, note("late")); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("fenced Append error = %v, want lease lost", err)
		}
		if after := len(serviceRecords(t, env.svc, "s1")); after != before {
			t.Fatalf("the fenced owner wrote %d records, want none", after-before)
		}
		waitClosed(t, a.LeaseLost(), "the previous owner's lease loss")
		if err := b.Close(); err != nil {
			t.Fatalf("Close of the new owner: %v", err)
		}

		// A fresh load adds no second interrupted result.
		c := env.newStore(t)
		again, err := c.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("second Load: %v", err)
		}
		if got := recoveryEvidenceOf(again.Records); got != wantEvidence {
			t.Errorf("the second load holds %+v, want %+v", got, wantEvidence)
		}
		if got := len(serviceRecords(t, env.svc, "s1")); got != before {
			t.Errorf("the second load wrote %d records, want none", got-before)
		}
	})

	t.Run("partitioned live owner is fenced after takeover", func(t *testing.T) {
		serviceClock := newTestClock()
		leaseClock := newTestClock()
		svc := newTestService(t, serviceClock)
		transport := newFaultTransport()
		ctx := context.Background()
		open := func(owner string) *Store {
			return openStore(t, svc.url, leaseClock,
				WithClock(leaseClock.Now),
				WithHTTPClient(&http.Client{Transport: transport}),
				WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
				WithLeaseOptions(leaseOptions(owner, 50*time.Millisecond, time.Hour, leaseClock)),
			)
		}

		// The stale release of a live, partitioned A leaves B's lease
		// intact.
		a := open("owner-a")
		if _, err := a.Create(ctx, createdRecord("s-release")); err != nil {
			t.Fatalf("Create s-release: %v", err)
		}
		serviceClock.Advance(60 * time.Millisecond)
		b := open("owner-b")
		if _, err := b.Load(ctx, "s-release"); err != nil {
			t.Fatalf("takeover Load s-release: %v", err)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close of the partitioned owner: %v", err)
		}
		if got := transport.CountSuffix("/lease/release"); got != 1 {
			t.Errorf("the partitioned owner sent %d release requests, want 1", got)
		}
		if err := b.Append(ctx, note("after the stale release")); err != nil {
			t.Fatalf("the new owner's Append after the stale release: %v", err)
		}
		c := open("owner-c")
		if _, err := c.Load(ctx, "s-release"); !errors.Is(err, session.ErrSessionLocked) {
			t.Fatalf("Load error = %v, want the new owner's lease still live", err)
		}

		// The stale append of a live, partitioned A is refused without
		// writing, and B keeps writing.
		a2 := open("owner-a")
		if _, err := a2.Create(ctx, createdRecord("s-append")); err != nil {
			t.Fatalf("Create s-append: %v", err)
		}
		serviceClock.Advance(60 * time.Millisecond)
		b2 := open("owner-b")
		if _, err := b2.Load(ctx, "s-append"); err != nil {
			t.Fatalf("takeover Load s-append: %v", err)
		}
		before := len(serviceRecords(t, svc, "s-append"))
		requireLeaseLost(t, a2.Append(ctx, note("late")))
		if after := len(serviceRecords(t, svc, "s-append")); after != before {
			t.Fatalf("the partitioned owner wrote %d records, want none", after-before)
		}
		waitClosed(t, a2.LeaseLost(), "the partitioned owner's lease loss")
		if err := b2.Append(ctx, note("after the stale append")); err != nil {
			t.Fatalf("the new owner's Append after the stale append: %v", err)
		}
	})
}

// hasWarning reports whether warnings holds want.
func hasWarning(warnings []string, want string) bool {
	for _, warning := range warnings {
		if warning == want {
			return true
		}
	}
	return false
}

// TestARemoteSessionResumesCarryingTheOriginalWakeDeadline covers the
// worker boundary. Worker A runs to a committed run.waiting boundary and
// is killed without releasing its lease. After the service lease expires,
// worker B resumes the session through session.Resume. It checks the
// takeover warning and continuation, then drives the injected wake clock.
// It observes one wake at the original deadline and no replayed
// side-effecting call.
func TestARemoteSessionResumesCarryingTheOriginalWakeDeadline(t *testing.T) {
	const id = "s1"
	clock := newTestClock()
	svc := newTestService(t, clock)
	serviceStart := clock.Now()

	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerHelperProcess$")
	cmd.Env = append(os.Environ(),
		workerHelperEnv+"=1",
		workerHelperURL+"="+svc.url,
		workerHelperToken+"="+testToken,
		workerHelperSession+"="+id,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("opening the worker's output: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting worker A: %v", err)
	}
	killed := false
	killWorker := func() {
		if killed || cmd.Process == nil || cmd.ProcessState != nil {
			return
		}
		killed = true
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(killWorker)

	readyLine := make(chan string, 1)
	readErr := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil {
			readErr <- err
			return
		}
		readyLine <- strings.TrimSpace(line)
	}()
	select {
	case line := <-readyLine:
		if line != workerHelperReady {
			killWorker()
			t.Fatalf("worker A said %q, want %q", line, workerHelperReady)
		}
	case err := <-readErr:
		killWorker()
		t.Fatalf("reading worker A's readiness: %v", err)
	case <-time.After(30 * time.Second):
		killWorker()
		t.Fatal("worker A never reported readiness")
	}

	// The committed run.waiting boundary is in the service before the
	// worker stops.
	lines, err := svc.service.ReadRecordsFrom(context.Background(), id, 1)
	if err != nil {
		t.Fatalf("reading the service records: %v", err)
	}
	var deadline time.Time
	waiting := 0
	for _, rec := range decodedStoredRecords(t, lines) {
		if wr, ok := rec.(*core.RunWaitingRecord); ok {
			waiting++
			parsed, err := time.Parse(time.RFC3339Nano, wr.Deadline)
			if err != nil {
				t.Fatalf("parsing the recorded wait deadline: %v", err)
			}
			deadline = parsed
		}
	}
	if waiting != 1 {
		t.Fatalf("the service holds %d run.waiting records, want 1", waiting)
	}
	killWorker()

	// Worker A is gone without releasing its lease; the service clock
	// advances past the expiry.
	clock.Advance(6 * time.Minute)
	wantWarning := session.LeaseTakeoverWarning("worker-a", serviceStart.Add(5*time.Minute))

	handler, err := remoteserve.New(svc.service, testToken)
	if err != nil {
		t.Fatalf("building the in-process service handler: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		store, err := New("http://127.0.0.1:1", testToken,
			WithHTTPClient(&http.Client{Transport: handlerTransport{handler: handler.Handler()}}),
			WithClock(clock.Now),
			WithLeaseOptions(leaseOptions("worker-b", 50*time.Millisecond, time.Hour, clock)),
			WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		)
		if err != nil {
			t.Fatalf("opening worker B's store: %v", err)
		}
		store.newTicker = clock.NewTicker
		store.newTimer = clock.ArmTimer

		tool := &integrationTool{name: "pause", class: core.ClassSideEffecting, yield: true, yieldTimeout: 10 * time.Minute}
		tr := pootest.NewTransport(pootest.Turn{Text: "awake", Finish: "stop"})
		resumed, err := session.Resume(ctx, store, id, integrationOptions(id, tr, nil, tool))
		if err != nil {
			t.Fatalf("worker B's session.Resume: %v", err)
		}
		if !hasWarning(resumed.Restored.Warnings, wantWarning) {
			t.Errorf("restored warnings = %q, want the takeover warning %q", resumed.Restored.Warnings, wantWarning)
		}
		if resumed.Loaded.Continuation == nil {
			t.Fatal("worker B's load returned no continuation")
		}
		if resumed.Loaded.Continuation.Phase != core.StateWaiting {
			t.Errorf("continuation phase = %q, want %q", resumed.Loaded.Continuation.Phase, core.StateWaiting)
		}
		if !resumed.Loaded.Continuation.WaitDeadline.Equal(deadline) {
			t.Errorf("continuation wait deadline = %s, want the recorded %s", resumed.Loaded.Continuation.WaitDeadline, deadline)
		}
		if got := len(resumed.Loaded.Continuation.ReplayCalls); got != 0 {
			t.Errorf("the continuation replays %d calls (%+v), want none", got, resumed.Loaded.Continuation.ReplayCalls)
		}

		if _, err := resumed.Session.ResumeRun(ctx); err != nil {
			t.Fatalf("worker B's ResumeRun: %v", err)
		}
		synctest.Wait()
		if got := resumed.Session.State(); got != core.StateWaiting {
			t.Fatalf("state after ResumeRun = %s, want waiting", got)
		}
		if got := len(tr.Requests()); got != 0 {
			t.Fatalf("requests before the deadline = %d, want 0", got)
		}

		remaining := time.Until(deadline)
		if remaining <= time.Nanosecond {
			t.Fatalf("the recorded deadline has already passed: %s", remaining)
		}
		time.Sleep(remaining - time.Nanosecond)
		synctest.Wait()
		if got := resumed.Session.State(); got != core.StateWaiting {
			t.Fatalf("state at the deadline minus one nanosecond = %s, want waiting", got)
		}
		if got := len(tr.Requests()); got != 0 {
			t.Fatalf("early requests at the deadline minus one nanosecond = %d, want 0", got)
		}
		if got := tool.Calls(); got != 0 {
			t.Fatalf("the side-effecting call ran %d time(s) before the deadline, want 0", got)
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := resumed.Session.State(); got != core.StateSettled {
			t.Fatalf("state at the deadline = %s, want settled", got)
		}
		if got := len(tr.Requests()); got != 1 {
			t.Fatalf("requests at the deadline = %d, want exactly 1 wake", got)
		}
		if got := tool.Calls(); got != 0 {
			t.Fatalf("the side-effecting call ran %d time(s) on resume, want 0: it was not replayed", got)
		}

		if err := resumed.Session.Close(); err != nil {
			t.Errorf("closing worker B's session: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Errorf("closing worker B's store: %v", err)
		}
		synctest.Wait()
	})

	// The wake and resumption are persisted once, and the side-effecting
	// call was never repeated.
	after, err := svc.service.ReadRecordsFrom(context.Background(), id, 1)
	if err != nil {
		t.Fatalf("reading the service records after worker B: %v", err)
	}
	recs := decodedStoredRecords(t, after)
	resumedCount, startedCount, resultCount := 0, 0, 0
	for _, rec := range recs {
		switch r := rec.(type) {
		case *core.RunResumedRecord:
			resumedCount++
		case *core.ToolStartedRecord:
			if r.Tool == "pause" {
				startedCount++
			}
		case *core.ToolResultRecord:
			if r.Tool == "pause" {
				resultCount++
			}
		}
	}
	if resumedCount != 1 {
		t.Errorf("the service holds %d run.resumed records, want 1", resumedCount)
	}
	if startedCount != 1 {
		t.Errorf("the service holds %d tool.started records for pause, want the single one worker A wrote", startedCount)
	}
	if resultCount != 1 {
		t.Errorf("the service holds %d tool.result records for pause, want the single one worker A wrote", resultCount)
	}
}

// TestASideEffectingCallSeesItsWriteAheadRecordBeforeItRuns covers the
// remote durability contract at the runtime boundary. The tool body reads
// the committed tool.started record through an independent SQLite
// connection before it runs.
func TestASideEffectingCallSeesItsWriteAheadRecordBeforeItRuns(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	db, err := sqlite.Open(env.svc.path)
	if err != nil {
		t.Fatalf("opening the database independently: %v", err)
	}
	defer db.Close()

	var seen int
	tool := &integrationTool{
		name:  "echo",
		class: core.ClassSideEffecting,
		call: func(ctx context.Context) (core.ToolResult, error) {
			rows, err := db.QueryContext(ctx, `SELECT COUNT(*) FROM records WHERE session_id = ? AND type = 'tool.started'`, "s1")
			if err != nil {
				return core.ToolResult{}, err
			}
			defer rows.Close()
			if rows.Next() {
				if err := rows.Scan(&seen); err != nil {
					return core.ToolResult{}, err
				}
			}
			return core.ToolResult{Text: "the effect"}, rows.Err()
		},
	}
	store := env.newStore(t)
	if _, err := store.Create(ctx, integrationHeader("s1", integrationToolInfo(tool))); err != nil {
		t.Fatalf("Create: %v", err)
	}
	tr := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`), ID: "call-1"}}},
		pootest.Turn{Text: "done", Finish: "stop"},
	)
	sess, err := core.New(integrationOptions("s1", tr, store, tool))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer sess.Close()
	if _, err := sess.Prompt(ctx, "start"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if _, err := sess.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if seen != 1 {
		t.Errorf("the tool body saw %d committed tool.started records, want 1", seen)
	}
	if got := tool.Calls(); got != 1 {
		t.Errorf("the tool ran %d time(s), want 1", got)
	}
}

// TestAWithheldAckBlocksTheSideEffect covers the acknowledgement boundary.
// While the HTTP acknowledgement of tool.started is withheld, the tool has
// not run. Releasing the acknowledgement runs it once. When every
// acknowledgement fails through retry exhaustion, the tool never runs.
func TestAWithheldAckBlocksTheSideEffect(t *testing.T) {
	t.Run("a withheld acknowledgement blocks the side effect until released", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		db, err := sqlite.Open(env.svc.path)
		if err != nil {
			t.Fatalf("opening the database independently: %v", err)
		}
		defer db.Close()
		transport := newFaultTransport()
		committed := make(chan struct{}, 1)
		releaseGate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
		defer release()
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if req.URL.EscapedPath() == "/v1/sessions/s1/append" && requestHasRecord(t, req, "tool.started") {
				resp, err := next(req)
				committed <- struct{}{}
				<-releaseGate
				return resp, err
			}
			return next(req)
		})
		store := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		)
		toolEntered := make(chan struct{}, 1)
		tool := &integrationTool{
			name:  "echo",
			class: core.ClassSideEffecting,
			call: func(context.Context) (core.ToolResult, error) {
				toolEntered <- struct{}{}
				return core.ToolResult{Text: "the effect"}, nil
			},
		}
		if _, err := store.Create(ctx, integrationHeader("s1", integrationToolInfo(tool))); err != nil {
			t.Fatalf("Create: %v", err)
		}
		tr := pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`), ID: "call-1"}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
		sess, err := core.New(integrationOptions("s1", tr, store, tool))
		if err != nil {
			t.Fatalf("core.New: %v", err)
		}
		t.Cleanup(func() {
			release()
			_ = sess.Close()
		})
		done := make(chan error, 1)
		go func() {
			if _, err := sess.Prompt(ctx, "start"); err != nil {
				done <- err
				return
			}
			_, err := sess.Wait(ctx)
			done <- err
		}()

		waitValue(t, committed, "the committed tool.started append")
		var stored int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM records WHERE session_id = ? AND type = 'tool.started'`, "s1").Scan(&stored); err != nil {
			t.Fatalf("reading the independent connection: %v", err)
		}
		if stored != 1 {
			t.Fatalf("the independent connection sees %d committed tool.started records, want 1", stored)
		}
		select {
		case <-toolEntered:
			t.Fatal("the tool ran while its acknowledgement was withheld")
		default:
		}
		release()
		if err := waitValue(t, done, "the run after the acknowledgement"); err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		select {
		case <-toolEntered:
		default:
			t.Fatal("the tool did not run after the acknowledgement was released")
		}
		if got := tool.Calls(); got != 1 {
			t.Errorf("the tool ran %d time(s), want 1", got)
		}
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
	})

	t.Run("a failed acknowledgement through retry exhaustion runs no tool", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		db, err := sqlite.Open(env.svc.path)
		if err != nil {
			t.Fatalf("opening the database independently: %v", err)
		}
		defer db.Close()
		transport := newFaultTransport()
		var mu sync.Mutex
		attempts := 0
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if req.URL.EscapedPath() == "/v1/sessions/s1/append" && requestHasRecord(t, req, "tool.started") {
				mu.Lock()
				attempts++
				mu.Unlock()
				// The service commits the batch, and the acknowledgement
				// is lost on every attempt: retries dedupe the same
				// batch id and still fail to acknowledge.
				if resp, _ := next(req); resp != nil && resp.Body != nil {
					resp.Body.Close()
				}
				return nil, errTransport
			}
			return next(req)
		})
		store := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		)
		tool := &integrationTool{name: "echo", class: core.ClassSideEffecting}
		if _, err := store.Create(ctx, integrationHeader("s1", integrationToolInfo(tool))); err != nil {
			t.Fatalf("Create: %v", err)
		}
		tr := pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`), ID: "call-1"}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
		sess, err := core.New(integrationOptions("s1", tr, store, tool))
		if err != nil {
			t.Fatalf("core.New: %v", err)
		}
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "start"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if _, err := sess.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if got := tool.Calls(); got != 0 {
			t.Errorf("the tool ran %d time(s), want 0", got)
		}
		if !sess.Broken() {
			t.Error("the session is not broken after the acknowledgement failed")
		}
		mu.Lock()
		gotAttempts := attempts
		mu.Unlock()
		if gotAttempts != 2 {
			t.Errorf("append attempts = %d, want 2 (the configured retry exhaustion)", gotAttempts)
		}
		var stored int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM records WHERE session_id = ? AND type = 'tool.started'`, "s1").Scan(&stored); err != nil {
			t.Fatalf("reading the independent connection: %v", err)
		}
		if stored != 1 {
			t.Errorf("the service holds %d committed tool.started records, want 1", stored)
		}
	})
}

// requestHasRecord reports whether an append request's records carry a
// record line named name.
func requestHasRecord(t *testing.T, req *http.Request, name string) bool {
	t.Helper()
	body := requestBody(t, req)
	var request struct {
		Records [][]byte `json:"records"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("decoding the append request: %v", err)
	}
	for _, line := range request.Records {
		var envelope struct {
			Record string `json:"record"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			t.Fatalf("decoding a record line: %v", err)
		}
		if envelope.Record == name {
			return true
		}
	}
	return false
}
