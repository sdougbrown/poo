package remote

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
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
