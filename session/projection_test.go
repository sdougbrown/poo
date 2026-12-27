package session

import (
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// TestSummarizeNamesTheLastSettledRun covers the record-based
// projection: a session's summary names the run that last settled,
// with its reason and its settle time. The settle time is the
// record's own, not the envelope's append time, and the session's
// last activity stays the envelope's time.
func TestSummarizeNamesTheLastSettledRun(t *testing.T) {
	meta := Metadata{SessionID: "s1", CreatedAt: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)}
	settledAt := time.Date(2026, 10, 20, 12, 0, 2, 0, time.UTC)
	envelopeAt := time.Date(2026, 10, 20, 12, 0, 3, 0, time.UTC)
	rec := &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      "r5",
		Reason:     core.ReasonEndTurn,
		SettledAt:  "2026-10-20T12:00:02Z",
	}
	rec.Meta().TS = "2026-10-20T12:00:03Z"

	sum := Projection{}.Summarize(meta, []core.Record{rec})
	if sum.LastRunID != "r5" {
		t.Errorf("the last run is %q, want r5", sum.LastRunID)
	}
	if sum.LastReason != "end_turn" {
		t.Errorf("the last reason is %q, want end_turn", sum.LastReason)
	}
	if !sum.LastSettledAt.Equal(settledAt) {
		t.Errorf("the last settled at is %s, want %s", sum.LastSettledAt, settledAt)
	}
	if !sum.LastActivity.Equal(envelopeAt) {
		t.Errorf("the last activity is %s, want %s", sum.LastActivity, envelopeAt)
	}
}

// TestSummarizeFallsBackToTheEnvelopeTimeOfASettledRun covers the
// legacy record: a run.settled record with no settle time of its own
// is at the time its envelope stamped.
func TestSummarizeFallsBackToTheEnvelopeTimeOfASettledRun(t *testing.T) {
	meta := Metadata{SessionID: "s1", CreatedAt: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)}
	at := time.Date(2026, 10, 20, 12, 0, 3, 0, time.UTC)
	rec := &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      "r5",
		Reason:     core.ReasonEndTurn,
	}
	rec.Meta().TS = "2026-10-20T12:00:03Z"

	sum := Projection{}.Summarize(meta, []core.Record{rec})
	if !sum.LastSettledAt.Equal(at) {
		t.Errorf("the last settled at is %s, want %s", sum.LastSettledAt, at)
	}
}
