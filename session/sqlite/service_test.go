package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

func TestServiceJobReopen(t *testing.T) {
	for _, backend := range []string{"file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			open := func() session.Store {
				var store session.Store
				var err error
				if backend == "file" {
					store, err = session.NewStore(dir)
				} else {
					store, err = New(filepath.Join(dir, "test.db"))
				}
				if err != nil {
					t.Fatal(err)
				}
				return store
			}
			ctx := t.Context()
			store := open()
			if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatal(err)
			}
			detached := &core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), SessionID: "s1", RunID: "r1", JobID: "j1", Handle: "h1", Tool: "bash", Cause: core.CauseDetached, Outcome: core.OutcomeOK, Text: "private receipt"}
			if !session.NeedsSync(detached, nil) {
				t.Fatal("detachment must be durable before acknowledgement")
			}
			for _, rec := range []core.Record{
				runStarted("r1"),
				&core.JobStartedRecord{RecordMeta: core.NewRecordMeta("job.started"), SessionID: "s1", RunID: "r1", JobID: "j1", Handle: "h1", Tool: "bash"},
				detached,
				&core.JobStartedRecord{RecordMeta: core.NewRecordMeta("job.started"), SessionID: "s1", RunID: "r1", JobID: "j2", Handle: "h2", Tool: "bash"},
				&core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), SessionID: "s1", RunID: "r1", JobID: "j2", Handle: "h2", Tool: "bash", InputID: "s1-ji1", Outcome: core.OutcomeError, Text: "service crashed"},
			} {
				if err := store.Append(ctx, rec); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = open()
			defer store.Close()
			loaded, err := store.Load(ctx, "s1")
			if err != nil {
				t.Fatal(err)
			}
			if got := loaded.Jobs; len(got) != 1 || got[0].JobID != "j2" || got[0].Text != "service crashed" {
				t.Fatalf("pending results: %+v", got)
			}
		})
	}
}
