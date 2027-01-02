package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
	"github.com/sdougbrown/poo/session/sqlite"
)

func toolStarted(runID string, turn int, handle, callID, tool string) *core.ToolStartedRecord {
	return &core.ToolStartedRecord{
		RecordMeta: core.NewRecordMeta("tool.started"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		CallID:     callID,
		Tool:       tool,
	}
}

func TestASyncRecordIsDurableBeforeAppendReturns(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	createSession(t, a, "s1")
	records := []core.Record{
		runStarted("r1"),
		toolCall("r1", 1, "h1", "bash"),
		toolStarted("r1", 1, "h1", "call-1", "bash"),
		toolResult("r1", 1, "h1", "bash", core.OutcomeOK),
		note("r1"),
	}
	for _, rec := range records {
		if err := a.Append(ctx, rec); err != nil {
			t.Fatalf("Append(%s): %v", rec.Meta().Record, err)
		}
	}
	db, err := sqlite.Open(env.svc.path)
	if err != nil {
		t.Fatalf("opening the database independently: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT session_seq, type FROM records WHERE session_id = ? ORDER BY session_seq`, "s1")
	if err != nil {
		t.Fatalf("querying the independent connection: %v", err)
	}
	defer rows.Close()
	var seqs []int64
	var types []string
	for rows.Next() {
		var seq int64
		var typ string
		if err := rows.Scan(&seq, &typ); err != nil {
			t.Fatalf("scanning a committed row: %v", err)
		}
		seqs = append(seqs, seq)
		types = append(types, typ)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the committed rows: %v", err)
	}
	if len(seqs) != len(records)+1 {
		t.Fatalf("the independent connection sees %d records (%v %v), want %d", len(seqs), seqs, types, len(records)+1)
	}
	for i := range seqs {
		if seqs[i] != int64(i+1) {
			t.Fatalf("stored sequences = %v, want contiguous 1..%d", seqs, len(seqs))
		}
	}
}

func TestFlushHonorsContextAndReportsLeaseLoss(t *testing.T) {
	t.Run("a cancelled context returns promptly while an append holds the lock", func(t *testing.T) {
		env := newTestEnv(t)
		transport := newFaultTransport()
		appendEntered := make(chan struct{}, 1)
		gate := make(chan struct{})
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				appendEntered <- struct{}{}
				<-gate
			}
			return next(req)
		})
		a := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
		createSession(t, a, "s1")
		appendErr := make(chan error, 1)
		go func() { appendErr <- a.Append(context.Background(), note("r1")) }()
		waitValue(t, appendEntered, "the gated append")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		flushErr := make(chan error, 1)
		go func() { flushErr <- a.Flush(ctx) }()
		if err := waitValue(t, flushErr, "the cancelled Flush"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Flush error = %v, want context.Canceled", err)
		}
		close(gate)
		if err := waitValue(t, appendErr, "the gated append"); err != nil {
			t.Fatalf("Append: %v", err)
		}
	})

	t.Run("a fenced store reports lease loss", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		a := env.newStore(t)
		createSession(t, a, "s1")
		lost := a.LeaseLost()
		env.clock.Advance(60 * time.Millisecond)
		waitClosed(t, lost, "the lease loss")
		if err := a.Flush(ctx); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("Flush error = %v, want lease lost", err)
		}
	})

	t.Run("an unresolved commit reports the error", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				resp, err := next(req)
				if err != nil {
					return nil, err
				}
				resp.Body.Close()
				return nil, errTransport
			}
			return next(req)
		})
		a := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
		createSession(t, a, "s1")
		appendErr := a.Append(ctx, note("r1"))
		requireCode(t, appendErr, session.CodeStoreError)
		if err := a.Flush(ctx); err == nil || err.Error() != appendErr.Error() {
			t.Fatalf("Flush error = %v, want %v", err, appendErr)
		}
	})

	t.Run("concurrent append and flush are race clean", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		a := env.newStore(t)
		createSession(t, a, "s1")
		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers*2)
		for i := 0; i < workers; i++ {
			wg.Add(2)
			go func(n int) {
				defer wg.Done()
				errs <- a.Append(ctx, note(fmt.Sprintf("r%d", n)))
			}(i)
			go func() {
				defer wg.Done()
				errs <- a.Flush(ctx)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent Append/Flush: %v", err)
			}
		}
		lines := serviceRecords(t, env.svc, "s1")
		got := recordSeqs(t, lines)
		if len(got) != workers+1 {
			t.Fatalf("stored sequences = %v, want 1..%d", got, workers+1)
		}
		for i, seq := range got {
			if seq != int64(i+1) {
				t.Fatalf("stored sequences = %v, want contiguous 1..%d", got, workers+1)
			}
		}
	})
}
