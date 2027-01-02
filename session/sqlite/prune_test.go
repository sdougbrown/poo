package sqlite

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/sdougbrown/poo/session"
)

func TestPruneSkipsASessionRecreatedOrChangedAfterSelection(t *testing.T) {
	ctx := context.Background()

	t.Run("discarded and recreated", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		clk := serviceClock()
		svc := newTestService(t, path, clk)
		token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "creator", 1, "host", 10*time.Second)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := svc.Release(ctx, "s1", token); err != nil {
			t.Fatalf("release: %v", err)
		}
		clk.Advance(2 * time.Hour)
		recreatedHeader := serviceHeader(t, "s1", clk.Now())

		var hookErr error
		hookCalls := 0
		beforePruneDelete = func(id string) {
			hookCalls++
			if id != "s1" {
				hookErr = fmt.Errorf("prune selected %q, want s1", id)
				return
			}
			if err := svc.Discard(ctx, id); err != nil {
				hookErr = err
				return
			}
			tokenB, _, _, err := svc.Create(ctx, recreatedHeader, "recreator", 2, "host", time.Minute)
			if err != nil {
				hookErr = err
				return
			}
			hookErr = svc.Release(ctx, "s1", tokenB)
		}
		t.Cleanup(func() { beforePruneDelete = nil })

		result, err := svc.Prune(ctx, session.Policy{MaxAge: time.Hour})
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("hook: %v", hookErr)
		}
		if hookCalls != 1 {
			t.Fatalf("hook calls = %d, want 1", hookCalls)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("prune deleted %+v, want none", result.Deleted)
		}
		if len(result.Skipped) != 1 || result.Skipped[0].ID != "s1" {
			t.Errorf("prune skipped %+v, want s1", result.Skipped)
		}
		records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
		if err != nil {
			t.Fatalf("reading the recreated session: %v", err)
		}
		if len(records) != 1 || !bytes.Equal(records[0], recreatedHeader) {
			t.Errorf("the recreated session holds %q, want its header %q", records, recreatedHeader)
		}
	})

	t.Run("gained activity", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		clk := serviceClock()
		svc := newTestService(t, path, clk)
		token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "creator", 1, "host", 10*time.Second)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := svc.Release(ctx, "s1", token); err != nil {
			t.Fatalf("release: %v", err)
		}
		clk.Advance(2 * time.Hour)
		line := encodeLine(t, session.NewCodec(), runStarted("r1"), 2, clk.Now())

		var hookErr error
		hookCalls := 0
		beforePruneDelete = func(id string) {
			hookCalls++
			if id != "s1" {
				hookErr = fmt.Errorf("prune selected %q, want s1", id)
				return
			}
			tokenB, _, _, err := svc.Acquire(ctx, id, "racer", 2, "host", time.Minute)
			if err != nil {
				hookErr = err
				return
			}
			if _, err := svc.AppendBatch(ctx, id, tokenB, "racer-batch", 2, [][]byte{line}); err != nil {
				hookErr = err
				return
			}
			hookErr = svc.Release(ctx, id, tokenB)
		}
		t.Cleanup(func() { beforePruneDelete = nil })

		result, err := svc.Prune(ctx, session.Policy{MaxAge: time.Hour})
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("hook: %v", hookErr)
		}
		if hookCalls != 1 {
			t.Fatalf("hook calls = %d, want 1", hookCalls)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("prune deleted %+v, want none", result.Deleted)
		}
		if len(result.Skipped) != 1 || result.Skipped[0].ID != "s1" {
			t.Errorf("prune skipped %+v, want s1", result.Skipped)
		}
		records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
		if err != nil || len(records) != 2 {
			t.Fatalf("records after the skipped prune = %d, %v; want the header and the activity", len(records), err)
		}
		if !bytes.Equal(records[1], line) {
			t.Errorf("the activity record = %q, want %q", records[1], line)
		}
	})
}
