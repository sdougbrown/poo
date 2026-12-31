package session

import (
	"encoding/json"
	"fmt"

	"github.com/sdougbrown/poo/core"
)

// Codec reads and writes the records of a session log.
//
// The codec is versioned: it names the format it writes, and it can
// migrate a log that was written in an older format. A log in a format
// the codec does not know is a typed failure, not a guess: a reader that
// guesses loses the records it does not understand.
type Codec interface {
	// Version is the format the codec writes, e.g. "poo-session-v0".
	Version() string
	// Encode returns a record's line, without the newline.
	Encode(rec core.Record) ([]byte, error)
	// Decode returns the record a line holds.
	Decode(line []byte) (core.Record, error)
	// Migrate returns the lines of a log written in another format, in
	// the codec's own format. It returns ErrCodecMismatch when the
	// codec cannot read that format.
	//
	// The migration works on the log's lines, because a log in an
	// older format may hold records this codec does not know.
	Migrate(from string, lines [][]byte) ([][]byte, error)
}

// JSONLCodec is the codec of the append-only JSONL session log.
//
// The codec writes one record per line and reads the record names it
// knows. The names are the log's vocabulary, and the vocabulary grows:
// a log that carries a record the codec does not know is a failure, so
// a reader stops instead of dropping what it does not understand.
type JSONLCodec struct{}

// NewCodec returns the codec of the current session log format.
func NewCodec() Codec { return JSONLCodec{} }

// Version returns the format the codec writes.
func (JSONLCodec) Version() string { return core.FormatVersion }

// Encode returns a record's line, without the newline.
func (JSONLCodec) Encode(rec core.Record) ([]byte, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "encoding " + rec.Meta().Record, Err: err}
	}
	return b, nil
}

// Decode returns the record a line holds.
func (JSONLCodec) Decode(line []byte) (core.Record, error) {
	var envelope struct {
		Record string `json:"record"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return nil, &Error{Code: CodeCorruptLog, Message: "the line is not a record", Err: err}
	}
	newRecord, ok := recordTypes[envelope.Record]
	if !ok {
		return nil, &Error{Code: CodeCodecMismatch, Message: "the log holds an unknown record: " + envelope.Record}
	}
	rec := newRecord()
	if err := json.Unmarshal(line, rec); err != nil {
		return nil, &Error{Code: CodeCorruptLog, Message: "the line is not a " + envelope.Record, Err: err}
	}
	return rec, nil
}

// Migrate returns the records of a log written in another format.
//
// The current format is the first one, so there is nothing to migrate
// from: a log in another format is a mismatch.
func (JSONLCodec) Migrate(from string, lines [][]byte) ([][]byte, error) {
	return nil, &Error{Code: CodeCodecMismatch, Message: "the codec cannot read " + from}
}

// recordTypes are the records a session log holds, by name.
//
// The names are the log's vocabulary. A record type that is added to the
// core is added here too, so a log that carries it can be read.
var recordTypes = map[string]func() core.Record{
	"session.created":        func() core.Record { return &core.SessionCreatedRecord{} },
	"run.started":            func() core.Record { return &core.RunStartedRecord{} },
	"run.settled":            func() core.Record { return &core.RunSettledRecord{} },
	"system_prompt":          func() core.Record { return &core.SystemPromptRecord{} },
	"message":                func() core.Record { return &core.MessageRecord{} },
	"tool.call":              func() core.Record { return &core.ToolCallRecord{} },
	"tool.result":            func() core.Record { return &core.ToolResultRecord{} },
	"permission.asked":       func() core.Record { return &core.PermissionAskedRecord{} },
	"permission.answered":    func() core.Record { return &core.PermissionAnsweredRecord{} },
	"observer.dropped":       func() core.Record { return &core.ObserverDroppedRecord{} },
	"usage":                  func() core.Record { return &core.UsageRecord{} },
	"provider.attempt":       func() core.Record { return &core.ProviderAttemptRecord{} },
	"compaction":             func() core.Record { return &core.CompactionRecord{} },
	"handoff":                func() core.Record { return &core.HandoffRecord{} },
	"session.models_changed": func() core.Record { return &core.ModelsChangedRecord{} },
	"session.named":          func() core.Record { return &core.SessionNamedRecord{} },
	"session.hibernated":     func() core.Record { return &core.SessionHibernatedRecord{} },
	"session.restored":       func() core.Record { return &core.SessionRestoredRecord{} },
	"session.closed":         func() core.Record { return &core.SessionClosedRecord{} },
	"session.reopened":       func() core.Record { return &core.SessionReopenedRecord{} },
	"model.output_limit":     func() core.Record { return &core.OutputLimitLearnedRecord{} },
	"decision":               func() core.Record { return &core.DecisionRecord{} },
	"input.queued":           func() core.Record { return &core.InputQueuedRecord{} },
	"input.delivered":        func() core.Record { return &core.InputDeliveredRecord{} },
	"input.dropped":          func() core.Record { return &core.InputDroppedRecord{} },
	"input.held":             func() core.Record { return &core.InputHeldRecord{} },
	"turn.interrupted":       func() core.Record { return &core.TurnInterruptedRecord{} },
	"job.started":            func() core.Record { return &core.JobStartedRecord{} },
	"job.ended":              func() core.Record { return &core.JobEndedRecord{} },
	"feed.started":           func() core.Record { return &core.FeedStartedRecord{} },
	"feed.ended":             func() core.Record { return &core.FeedEndedRecord{} },
	"tool.started":           func() core.Record { return &core.ToolStartedRecord{} },
	"run.resumed":            func() core.Record { return &core.RunResumedRecord{} },
	"run.waiting":            func() core.Record { return &core.RunWaitingRecord{} },
	"turn.hook":              func() core.Record { return &core.TurnHookRecord{} },
	"feed.subscribed":        func() core.Record { return &core.FeedSubscribedRecord{} },
	"feed.unsubscribed":      func() core.Record { return &core.FeedUnsubscribedRecord{} },
	"workspace.saved":        func() core.Record { return &core.WorkspaceSavedRecord{} },
	"workspace.removed":      func() core.Record { return &core.WorkspaceRemovedRecord{} },
	"script.saved":           func() core.Record { return &core.ScriptSavedRecord{} },
	"script.removed":         func() core.Record { return &core.ScriptRemovedRecord{} },
	"codemode.store":         func() core.Record { return &core.CodemodeStoreRecord{} },
}

// String returns the codec's format.
func (c JSONLCodec) String() string { return fmt.Sprintf("JSONLCodec(%s)", c.Version()) }
