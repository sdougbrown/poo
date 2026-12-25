package session

import (
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

func runWaiting(runID string, turn int, deadline time.Time, duration string) *core.RunWaitingRecord {
	return &core.RunWaitingRecord{
		RecordMeta: core.NewRecordMetaFrom("run.waiting", core.OriginSystem),
		RunID:      runID,
		Turn:       turn,
		Deadline:   deadline.UTC().Format(time.RFC3339Nano),
		Duration:   duration,
	}
}

func TestNeedsSyncRunWaitingRecord(t *testing.T) {
	rec := runWaiting("r1", 1, planNow.Add(time.Minute), "1m0s")
	if !NeedsSync(rec, nil) {
		t.Fatal("run.waiting must be synced before waiting begins")
	}
}

func TestDurablePlanRestoresTimedYieldDeadline(t *testing.T) {
	future := planNow.Add(10 * time.Minute)
	past := planNow.Add(-2 * time.Minute)

	tests := []struct {
		name         string
		recs         []core.Record
		wantPhase    core.State
		wantDeadline time.Time
		wantDuration string
	}{
		{
			name: "jobless unexpired timed yield stays waiting with deadline",
			recs: []core.Record{
				durableHeader("s1"), runStarted("r1"),
				runWaiting("r1", 1, future, "10m0s"),
			},
			wantPhase:    core.StateWaiting,
			wantDeadline: future,
			wantDuration: "10m0s",
		},
		{
			name: "jobless expired timed yield keeps deadline for immediate wake",
			recs: []core.Record{
				durableHeader("s1"), runStarted("r1"),
				runWaiting("r1", 1, past, "5m0s"),
			},
			wantPhase:    core.StateWaiting,
			wantDeadline: past,
			wantDuration: "5m0s",
		},
		{
			name: "timed yield with open job preserves deadline across crash",
			recs: []core.Record{
				durableHeader("s1"), runStarted("r1"),
				jobStarted("j1", "r1", "bash", "r1"),
				runWaiting("r1", 1, future, "10m0s"),
			},
			wantPhase:    core.StateWaiting,
			wantDeadline: future,
			wantDuration: "10m0s",
		},
		{
			name: "second crash after run.resumed keeps deadline",
			recs: []core.Record{
				durableHeader("s1"), runStarted("r1"),
				runWaiting("r1", 1, future, "10m0s"),
				runResumed("r1", 1, core.StateWaiting, 1),
			},
			wantPhase:    core.StateWaiting,
			wantDeadline: future,
			wantDuration: "10m0s",
		},
		{
			name: "subsequent activity clears timed yield deadline",
			recs: []core.Record{
				durableHeader("s1"), runStarted("r1"),
				runWaiting("r1", 1, future, "10m0s"),
				&core.MessageRecord{
					RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
					RunID:      "r1",
					Turn:       2,
					Role:       core.RoleUser,
					Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "wake"}},
				},
			},
			wantPhase: core.StateRequesting,
		},
		{
			name: "timeout zero with open job restores waiting without deadline",
			recs: []core.Record{
				durableHeader("s1"), runStarted("r1"),
				jobStarted("j1", "r1", "bash", "r1"),
			},
			wantPhase: core.StateWaiting,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan, _ := planOf(t, tc.recs, planOptions())
			if plan == nil {
				t.Fatal("plan is nil, want continuation")
			}
			if plan.Phase != tc.wantPhase {
				t.Errorf("Phase = %q, want %q", plan.Phase, tc.wantPhase)
			}
			if !plan.WaitDeadline.Equal(tc.wantDeadline) {
				t.Errorf("WaitDeadline = %v, want %v", plan.WaitDeadline, tc.wantDeadline)
			}
			if plan.WaitDuration != tc.wantDuration {
				t.Errorf("WaitDuration = %q, want %q", plan.WaitDuration, tc.wantDuration)
			}
		})
	}
}
