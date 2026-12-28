package session

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestCodecRoundTripsTheDurableSessionRecords covers the codec's
// promise for the records a durable session adds: every field of a
// record survives the encode and the decode.
func TestCodecRoundTripsTheDurableSessionRecords(t *testing.T) {
	records := []core.Record{
		&core.ToolStartedRecord{
			RecordMeta: core.NewRecordMeta("tool.started"),
			RunID:      "r1",
			Turn:       2,
			Handle:     "r3",
			CallID:     "call_1",
			Tool:       "bash",
		},
		&core.RunResumedRecord{
			RecordMeta:        core.NewRecordMeta("run.resumed"),
			RunID:             "r1",
			ResumptionAttempt: 1,
			FromPhase:         core.StateExecuting,
			Turn:              2,
		},
		&core.RunWaitingRecord{
			RecordMeta: core.NewRecordMetaFrom("run.waiting", core.OriginSystem),
			RunID:      "r1",
			Turn:       2,
			Deadline:   "2026-01-01T00:10:00.000000001Z",
			Duration:   "10m0s",
		},
		&core.TurnHookRecord{
			RecordMeta:  core.NewRecordMeta("turn.hook"),
			RunID:       "r1",
			Turn:        2,
			Phase:       "after_turn",
			Status:      "ended",
			HookIndex:   1,
			Interrupted: true,
		},
		&core.FeedSubscribedRecord{
			RecordMeta: core.NewRecordMeta("feed.subscribed"),
			Feed:       "inbox",
			Instance:   "i1",
			Scope:      "all",
			Prompt:     "watch the inbox",
		},
		&core.FeedUnsubscribedRecord{
			RecordMeta: core.NewRecordMeta("feed.unsubscribed"),
			Feed:       "inbox",
			Instance:   "i1",
		},
		&core.PermissionAskedRecord{
			RecordMeta: core.NewRecordMeta("permission.asked"),
			RunID:      "r1",
			AskID:      "a1",
			Tool:       "bash",
			Summary:    "the command",
			Class:      core.ClassSideEffecting,
			Reason:     core.AskReasonPolicy,
			Deadline:   "2026-01-01T00:00:00.000000001Z",
			Fallback:   "deny",
		},
		&core.CodemodeStoreRecord{
			RecordMeta: core.NewRecordMeta("codemode.store"),
			Set:        map[string]json.RawMessage{"cursor": json.RawMessage(`3`)},
			Delete:     []string{"old"},
		},
	}
	for _, want := range records {
		line, err := JSONLCodec{}.Encode(want)
		if err != nil {
			t.Fatalf("encoding the %s record: %v", want.Meta().Record, err)
		}
		got, err := JSONLCodec{}.Decode(line)
		if err != nil {
			t.Fatalf("decoding the %s record: %v", want.Meta().Record, err)
		}
		if !reflect.DeepEqual(want, got) {
			t.Errorf("the %s record did not round-trip:\nwant %+v\ngot  %+v", want.Meta().Record, want, got)
		}
	}
}
