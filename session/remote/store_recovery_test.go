package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

func TestALoadRecoversAPendingLoggedRunBeforeReturning(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := a.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	env.clock.Advance(60 * time.Millisecond)

	b := env.newStore(t)
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Continuation != nil {
		t.Fatalf("a logged session returned continuation %+v, want nil", loaded.Continuation)
	}
	settled := false
	for _, rec := range loaded.Records {
		if r, ok := rec.(*core.RunSettledRecord); ok && r.RunID == "r1" && r.Reason == core.ReasonInterrupted {
			settled = true
		}
	}
	if !settled {
		t.Fatalf("loaded records = %v, want a recovered interrupted run.settled", recordNames(loaded.Records))
	}
	want := session.LeaseTakeoverWarning("owner-a", env.clock.Now().Add(-50*time.Millisecond))
	found := false
	for _, warning := range loaded.Warnings {
		if warning == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %q, want the takeover warning %q", loaded.Warnings, want)
	}
	stored := serviceRecords(t, env.svc, "s1")
	if len(stored) != len(loaded.Records) {
		t.Fatalf("the service holds %d records, the load returned %d", len(stored), len(loaded.Records))
	}
	if err := b.Append(ctx, note("after recovery")); err != nil {
		t.Fatalf("Append after recovery: %v", err)
	}
	if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != len(stored)+1 {
		t.Fatalf("stored sequences after the post-recovery append = %v", got)
	}
}

func TestADurableLoadReturnsTheContinuationThroughTheRemoteStore(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	created := createdRecord("s1")
	created.Mode = string(session.ModeDurable)
	if _, err := a.Create(ctx, created); err != nil {
		t.Fatalf("Create: %v", err)
	}
	const deadline = "2026-12-31T00:05:00Z"
	if err := a.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("Append run.started: %v", err)
	}
	if err := a.Append(ctx, runWaiting("r1", deadline)); err != nil {
		t.Fatalf("Append run.waiting: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b := env.newStore(t)
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Continuation == nil {
		t.Fatal("a durable session loaded without a continuation")
	}
	if loaded.Continuation.RunID != "r1" || loaded.Continuation.Phase != core.StateWaiting {
		t.Fatalf("continuation = %+v, want run r1 waiting", loaded.Continuation)
	}
	want, err := time.Parse(time.RFC3339, deadline)
	if err != nil {
		t.Fatalf("parsing the deadline: %v", err)
	}
	if !loaded.Continuation.WaitDeadline.Equal(want) {
		t.Fatalf("continuation wait deadline = %s, want %s", loaded.Continuation.WaitDeadline, want)
	}
	if err := b.Append(ctx, note("resumed")); err != nil {
		t.Fatalf("Append after the durable load: %v", err)
	}
}

func TestTakingAuthorityDoesNotRecoverTheSession(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	createSession(t, a, "s1")
	if err := a.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("Append run.started: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before := serviceRecords(t, env.svc, "s1")

	s := env.newStore(t)
	auth, err := s.takeAuthority(ctx, "s1")
	if err != nil {
		t.Fatalf("takeAuthority: %v", err)
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != len(before) {
		t.Fatalf("taking authority wrote %d records, want no recovery", got-len(before))
	}
	rec := note("authority write")
	seq := int64(len(before)) + 1
	core.Stamp(rec, seq, env.clock.Now())
	line, err := session.NewCodec().Encode(rec)
	if err != nil {
		t.Fatalf("encoding the record: %v", err)
	}
	next, err := auth.appendLine(ctx, seq, line)
	if err != nil {
		t.Fatalf("authority append: %v", err)
	}
	if next != seq+1 {
		t.Fatalf("authority append next_seq = %d, want %d", next, seq+1)
	}
	lines, err := auth.readLines(ctx, 1)
	if err != nil {
		t.Fatalf("authority read: %v", err)
	}
	if len(lines) != len(before)+1 {
		t.Fatalf("authority read %d records, want %d", len(lines), len(before)+1)
	}
	if err := auth.release(); err != nil {
		t.Fatalf("authority release: %v", err)
	}

	b := env.newStore(t)
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("Load after the authority-only operation: %v", err)
	}
	settled := false
	for _, rec := range loaded.Records {
		if r, ok := rec.(*core.RunSettledRecord); ok && r.RunID == "r1" && r.Reason == core.ReasonInterrupted {
			settled = true
		}
	}
	if !settled {
		t.Fatalf("loaded records = %v, want the pending run recovered by Load", recordNames(loaded.Records))
	}
}

func TestALoadFailureReleasesTheLease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	codec := session.NewCodec()
	created := createdRecord("s1")
	core.Stamp(created, 1, env.clock.Now())
	header, err := codec.Encode(created)
	if err != nil {
		t.Fatalf("encoding the header: %v", err)
	}
	token, _, _, err := env.svc.service.Create(ctx, header, "owner-a", os.Getpid(), "", time.Minute)
	if err != nil {
		t.Fatalf("service Create: %v", err)
	}
	future := []byte(`{"record":"future.event.v9","seq":2,"ts":"2026-12-31T00:00:01Z"}`)
	if _, err := env.svc.service.AppendBatch(ctx, "s1", token, "batch-1", 2, [][]byte{future}); err != nil {
		t.Fatalf("service AppendBatch: %v", err)
	}
	if err := env.svc.service.Release(ctx, "s1", token); err != nil {
		t.Fatalf("service Release: %v", err)
	}
	a := env.newStore(t)
	if _, err := a.Load(ctx, "s1"); err == nil {
		t.Fatal("Load of an unknown record succeeded, want a codec error")
	} else if code, ok := session.CodeOf(err); !ok || code != session.CodeCodecMismatch {
		t.Fatalf("Load error = %v, want codec mismatch", err)
	}
	if _, _, _, err := env.svc.service.Acquire(ctx, "s1", "owner-b", 0, "", time.Minute); err != nil {
		t.Fatalf("the failed load left the lease held: %v", err)
	}
}

// recoveryAssistantMessage returns an assistant message that carries the
// model's tool calls.
func recoveryAssistantMessage(runID string, turn int, calls ...core.ContentBlock) *core.MessageRecord {
	return &core.MessageRecord{
		RecordMeta: core.NewRecordMetaFrom("message", core.OriginModel),
		RunID:      runID,
		Turn:       turn,
		Role:       core.RoleAssistant,
		MessageID:  "m1",
		Content:    calls,
	}
}

// recoveryCallBlock returns a tool call's content block.
func recoveryCallBlock(callID, tool string) core.ContentBlock {
	return core.ContentBlock{
		Kind:       core.ContentToolCall,
		ToolCallID: callID,
		Name:       tool,
		Arguments:  json.RawMessage(`{"text":"one"}`),
	}
}

// recoveryToolCall returns a tool call record paired with its message
// block by the provider's call id.
func recoveryToolCall(runID string, turn int, handle, tool, callID string) *core.ToolCallRecord {
	return &core.ToolCallRecord{
		RecordMeta: core.NewRecordMeta("tool.call"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		CallID:     callID,
		Tool:       tool,
		Arguments:  json.RawMessage(`{"text":"one"}`),
	}
}

// recoveryToolStarted returns the write-ahead start of a call.
func recoveryToolStarted(runID string, turn int, handle, tool, callID string) *core.ToolStartedRecord {
	return &core.ToolStartedRecord{
		RecordMeta: core.NewRecordMeta("tool.started"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		CallID:     callID,
		Tool:       tool,
	}
}

// decodedStoredRecords decodes the record lines the service holds.
func decodedStoredRecords(t *testing.T, lines [][]byte) []core.Record {
	t.Helper()
	codec := session.NewCodec()
	recs := make([]core.Record, 0, len(lines))
	for _, line := range lines {
		rec, err := codec.Decode(line)
		if err != nil {
			t.Fatalf("decoding a stored record line: %v", err)
		}
		recs = append(recs, rec)
	}
	return recs
}

// recoveryEvidence counts the recovery records one sequence holds for
// call-1 and run r1.
type recoveryEvidence struct {
	results            int
	interruptedResults int
	answers            int
	settles            int
	interruptedSettles int
}

// recoveryEvidenceOf counts call-1's results and answers and r1's
// settles in recs.
func recoveryEvidenceOf(recs []core.Record) recoveryEvidence {
	var e recoveryEvidence
	for _, rec := range recs {
		switch r := rec.(type) {
		case *core.ToolResultRecord:
			if r.CallID != "call-1" {
				continue
			}
			e.results++
			if r.Outcome == core.OutcomeInterrupted {
				e.interruptedResults++
			}
		case *core.MessageRecord:
			if r.Role != core.RoleTool {
				continue
			}
			for _, block := range r.Content {
				if block.Kind == core.ContentToolResult && block.ToolCallID == "call-1" {
					e.answers++
				}
			}
		case *core.RunSettledRecord:
			if r.RunID != "r1" {
				continue
			}
			e.settles++
			if r.Reason == core.ReasonInterrupted {
				e.interruptedSettles++
			}
		}
	}
	return e
}

func TestARemoteDurableLoadReplaysOnlyWhatIsSafe(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	header := createdRecord("s1")
	header.Mode = string(session.ModeDurable)
	header.Tools = append(header.Tools,
		core.ToolInfo{Name: "write", Class: core.ClassSideEffecting, Idempotent: true},
		core.ToolInfo{Name: "bash", Class: core.ClassSideEffecting},
	)
	if _, err := a.Create(ctx, header); err != nil {
		t.Fatalf("Create: %v", err)
	}
	records := []core.Record{
		runStarted("r1"),
		recoveryAssistantMessage("r1", 1,
			recoveryCallBlock("call-1", "read"),
			recoveryCallBlock("call-2", "write"),
			recoveryCallBlock("call-3", "bash"),
			recoveryCallBlock("call-4", "bash"),
		),
		recoveryToolCall("r1", 1, "h1", "read", "call-1"),
		recoveryToolCall("r1", 1, "h2", "write", "call-2"),
		recoveryToolCall("r1", 1, "h3", "bash", "call-3"),
		recoveryToolCall("r1", 1, "h4", "bash", "call-4"),
		// The read-only and idempotent calls started, the side-effecting
		// call h3 never did, and the side-effecting call h4 did.
		recoveryToolStarted("r1", 1, "h1", "read", "call-1"),
		recoveryToolStarted("r1", 1, "h2", "write", "call-2"),
		recoveryToolStarted("r1", 1, "h4", "bash", "call-4"),
	}
	for _, rec := range records {
		if err := a.Append(ctx, rec); err != nil {
			t.Fatalf("Append(%s): %v", rec.Meta().Record, err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	b := env.newStore(t)
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Continuation == nil {
		t.Fatal("the durable load returned no continuation")
	}
	want := map[string]struct {
		reason string
		class  core.ToolKind
	}{
		"call-1": {session.PlanReasonReadOnly, core.ClassReadOnly},
		"call-2": {session.PlanReasonIdempotent, core.ClassSideEffecting},
		"call-3": {session.PlanReasonNotStarted, core.ClassSideEffecting},
	}
	if got := len(loaded.Continuation.ReplayCalls); got != len(want) {
		t.Fatalf("the plan replays %d calls (%+v), want exactly %d: calls %v", got, loaded.Continuation.ReplayCalls, len(want), want)
	}
	replayed := make(map[string]session.PlannedCall, len(loaded.Continuation.ReplayCalls))
	for _, call := range loaded.Continuation.ReplayCalls {
		if _, dup := replayed[call.CallID]; dup {
			t.Errorf("the plan replays %s more than once", call.CallID)
			continue
		}
		replayed[call.CallID] = call
	}
	if len(replayed) != len(want) {
		t.Fatalf("the plan replays %+v, want only calls %v", loaded.Continuation.ReplayCalls, want)
	}
	for callID, w := range want {
		call, ok := replayed[callID]
		if !ok {
			t.Errorf("the plan does not replay %s, want a %s replay", callID, w.reason)
			continue
		}
		if call.Reason != w.reason || call.Class != w.class {
			t.Errorf("%s is replayed as (reason %q, class %q), want (%q, %q)", callID, call.Reason, call.Class, w.reason, w.class)
		}
	}
	if _, ok := replayed["call-4"]; ok {
		t.Error("the started side-effecting call call-4 is replayed, want it interrupted")
	}

	stored := serviceRecords(t, env.svc, "s1")
	if len(stored) != len(loaded.Records) {
		t.Errorf("the service holds %d records, the load returned %d", len(stored), len(loaded.Records))
	}
	persisted := decodedStoredRecords(t, stored)
	if got, want := recordNames(persisted), recordNames(loaded.Records); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("the service holds %v, the load returned %v", got, want)
	}
	for _, source := range []struct {
		name string
		recs []core.Record
	}{
		{name: "the loaded records", recs: loaded.Records},
		{name: "the service records", recs: persisted},
	} {
		var interrupted int
		for _, rec := range source.recs {
			result, ok := rec.(*core.ToolResultRecord)
			if !ok || result.CallID != "call-4" {
				continue
			}
			interrupted++
			if result.Outcome != core.OutcomeInterrupted {
				t.Errorf("%s: call-4's outcome is %q, want %q", source.name, result.Outcome, core.OutcomeInterrupted)
			}
		}
		if interrupted != 1 {
			t.Errorf("%s hold %d interrupted results for call-4, want 1", source.name, interrupted)
		}
	}
	if err := b.Append(ctx, note("after the plan")); err != nil {
		t.Fatalf("Append after the durable load: %v", err)
	}
}

func TestARecoveryThatFailsPartwayOverTheRemoteStoreIsFinishedByTheNextLoad(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	createSession(t, a, "s1")
	// A logged run with one call the model saw: the recovery writes the
	// call's interrupted result, its answer, and the run's settle.
	for _, rec := range []core.Record{
		runStarted("r1"),
		recoveryAssistantMessage("r1", 1, recoveryCallBlock("call-1", "bash")),
		recoveryToolCall("r1", 1, "h1", "bash", "call-1"),
	} {
		if err := a.Append(ctx, rec); err != nil {
			t.Fatalf("Append(%s): %v", rec.Meta().Record, err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The second recovery append never reaches the service, so the
	// first load fails after committing the first recovery record.
	transport := newFaultTransport()
	var mu sync.Mutex
	appends := 0
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			mu.Lock()
			appends++
			n := appends
			mu.Unlock()
			if n == 2 {
				return nil, errTransport
			}
		}
		return next(req)
	})
	first := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 1, Delay: 0}),
	)
	if _, err := first.Load(ctx, "s1"); err == nil {
		t.Fatal("the first load succeeded, want the partial recovery to fail")
	} else {
		requireCode(t, err, session.CodeStoreError)
	}
	if got := appends; got != 2 {
		t.Fatalf("append requests = %d, want 2", got)
	}

	// The first recovery record was committed before the failure.
	partial := decodedStoredRecords(t, serviceRecords(t, env.svc, "s1"))
	results := 0
	for _, rec := range partial {
		if result, ok := rec.(*core.ToolResultRecord); ok && result.CallID == "call-1" && result.Outcome == core.OutcomeInterrupted {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("the partial recovery committed %d interrupted results, want 1", results)
	}

	// The failed load released its lease.
	token, _, _, err := env.svc.service.Acquire(ctx, "s1", "probe", os.Getpid(), "", time.Minute)
	if err != nil {
		t.Fatalf("the failed load left the lease held: %v", err)
	}
	if err := env.svc.service.Release(ctx, "s1", token); err != nil {
		t.Fatalf("releasing the probe's lease: %v", err)
	}

	// The next load finishes the recovery without duplicates.
	next := env.newStore(t)
	loaded, err := next.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("the next Load: %v", err)
	}
	stored := serviceRecords(t, env.svc, "s1")
	if len(stored) != len(loaded.Records) {
		t.Fatalf("the service holds %d records, the load returned %d", len(stored), len(loaded.Records))
	}
	seqs := recordSeqs(t, stored)
	for i, seq := range seqs {
		if want := int64(i + 1); seq != want {
			t.Fatalf("stored sequences = %v, want contiguous 1..%d", seqs, len(seqs))
		}
	}
	persisted := decodedStoredRecords(t, stored)
	if got, want := recordNames(persisted), recordNames(loaded.Records); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the service holds %v, the load returned %v", got, want)
	}
	wantEvidence := recoveryEvidence{results: 1, interruptedResults: 1, answers: 1, settles: 1, interruptedSettles: 1}
	if got := recoveryEvidenceOf(persisted); got != wantEvidence {
		t.Errorf("the persisted recovery holds %+v, want %+v", got, wantEvidence)
	}
	if got := recoveryEvidenceOf(loaded.Records); got != wantEvidence {
		t.Errorf("the loaded recovery holds %+v, want %+v", got, wantEvidence)
	}
}
