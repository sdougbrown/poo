package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sdougbrown/poo/core"
)

// Fork copies a session's records up to a cut into a new session.
//
// The source is read without taking its authority. Its log is read as it
// is committed, so a session another process holds can be forked. A torn
// tail is not a record and is left alone: the source is never truncated or
// written.
//
// The cut is a record's sequence number, and every record up to it is
// copied. Zero is the last settled turn. A cut that leaves a run, a job, a
// feed attempt or an input open is refused with CodeForkCut. A fork never
// starts from a session in the middle of something.
//
// The new session lives beside the source, in dir, and its id is the
// returned metadata's. Its header names the source session and the cut in
// its lineage. It also names build, the binary that forks: the fork is that
// binary's session. A load then does not warn that another one made it.
// Every copied record keeps its sequence number and timestamp, so the
// fork's history is the source's.
//
// A failure leaves no new session behind.
func Fork(ctx context.Context, dir, id string, atSeq int64, build core.BuildInfo) (Metadata, error) {
	if err := ValidateID(id); err != nil {
		return Metadata{}, err
	}
	lines, recs, err := readForkSource(dir, id)
	if err != nil {
		return Metadata{}, err
	}
	header, cut, err := PrepareFork(id, recs, atSeq, build)
	if err != nil {
		return Metadata{}, err
	}
	store, err := NewStore(dir)
	if err != nil {
		return Metadata{}, err
	}
	target, err := store.Create(ctx, header)
	if err != nil {
		_ = store.Close()
		return Metadata{}, err
	}
	// The new session is either written whole or not there at all. The
	// close is a step that writes, so its failure removes the file too.
	copied := CopyPrefix(recs, cut)
	write := func() error {
		for i, rec := range copied {
			if i < cut-1 && rec == recs[i+1] {
				if err := store.appendLine(ctx, lines[i+1], rec.Meta().Seq); err != nil {
					return err
				}
				continue
			}
			line, err := store.codec.Encode(rec)
			if err != nil {
				return err
			}
			if err := store.appendLine(ctx, line, rec.Meta().Seq); err != nil {
				return err
			}
		}
		return store.Close()
	}
	if err := write(); err != nil {
		// A close that failed left the store shut, so this one only
		// makes sure of it.
		_ = store.Close()
		_ = os.Remove(store.path(target))
		return Metadata{}, err
	}
	return MetadataOfRecord(header), nil
}

// PrepareFork checks the cut and returns the new header and the number of
// source records to keep, including the header it replaces.
func PrepareFork(id string, recs []core.Record, atSeq int64, build core.BuildInfo) (*core.SessionCreatedRecord, int, error) {
	if len(recs) == 0 {
		return nil, 0, &Error{Code: CodeCorruptLog, Message: "the log holds no session"}
	}
	created, ok := recs[0].(*core.SessionCreatedRecord)
	if !ok {
		return nil, 0, &Error{Code: CodeCorruptLog, Message: "the log does not start with a session"}
	}
	cut, err := forkCut(recs, atSeq)
	if err != nil {
		return nil, 0, err
	}
	// The cut keeps the records up to one of them, and that record is
	// where the fork's history ends.
	last := recs[cut-1].Meta().Seq
	if pending := PendingOf(id, recs[:cut]); !pending.IsEmpty() {
		return nil, 0, &Error{
			Code:    CodeForkCut,
			Message: fmt.Sprintf("the cut at %d is not a settled point: %s", last, pendingSummary(pending)),
		}
	}

	// The header is the source's, rewritten for the session it makes:
	// its own id and the lineage that names where it came from. The
	// created record's time is left to the store's clock, as for any new
	// session.
	header := *created
	header.SessionID = NewID()
	header.CreatedAt = ""
	header.Build = build
	header.Lineage = &core.SessionLineage{SessionID: id, Seq: last}

	return &header, cut, nil
}

// Discard deletes a session's file from a directory.
//
// A caller that made a session and could not open it discards it. No client
// knows the id, so the records the copy wrote are all that goes.
func Discard(dir, id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, id+".jsonl")); err != nil {
		return &Error{Code: CodeStoreError, Message: "removing " + id, Err: err}
	}
	// A removal is durable only once the directory that held the entry is
	// synced.
	if err := syncDir(dir); err != nil {
		return &Error{Code: CodeStoreError, Message: "syncing " + dir, Err: err}
	}
	return nil
}

// readForkSource reads a session's records without taking its authority.
//
// The lines are the record's own bytes, and the records are what they
// decode to: a fork writes the lines, and checks the records. A torn tail
// is not a record, so it is left out and the file is not touched. A log in
// another format is migrated, the way a load migrates it.
func readForkSource(dir, id string) ([][]byte, []core.Record, error) {
	path := filepath.Join(dir, id+".jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, ErrSessionNotFound
		}
		return nil, nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	var lines [][]byte
	for _, line := range bytesLines(data) {
		if len(bytes.TrimSpace(line)) > 0 {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return nil, nil, &Error{Code: CodeCorruptLog, Message: "the log holds no session"}
	}
	codec := NewCodec()
	lines, err = migratedLines(codec, lines)
	if err != nil {
		return nil, nil, err
	}
	recs := make([]core.Record, 0, len(lines))
	for _, line := range lines {
		rec, err := codec.Decode(line)
		if err != nil {
			return nil, nil, err
		}
		recs = append(recs, rec)
	}
	return lines, recs, nil
}

// forkCut returns how many records a cut keeps.
//
// A cut of zero keeps the records up to the last settled turn, which is
// the last record of a run that settled. A named cut keeps every record
// whose sequence number is at most the cut.
func forkCut(recs []core.Record, atSeq int64) (int, error) {
	if atSeq < 0 {
		return 0, &Error{Code: CodeForkCut, Message: "the cut is not a sequence number"}
	}
	if atSeq == 0 {
		for i := len(recs) - 1; i >= 0; i-- {
			if _, ok := recs[i].(*core.RunSettledRecord); ok {
				return i + 1, nil
			}
		}
		return 0, &Error{Code: CodeForkCut, Message: "the session has no settled run to fork at"}
	}
	cut := 0
	for cut < len(recs) && recs[cut].Meta().Seq <= atSeq {
		cut++
	}
	if cut < 2 {
		// The header alone is not a fork: a session with no record after
		// it holds nothing the cut asked for.
		return 0, &Error{Code: CodeForkCut, Message: fmt.Sprintf("the cut at %d holds no record after the session's header", atSeq)}
	}
	return cut, nil
}

// CopyPrefix returns the records a fork copies from the source.
//
// recs is the source's records with its header first, and cut is the
// number of records the fork keeps including the header it replaces. The
// copied records are recs[1:cut], normalized for a new live session: a
// copied session.hibernated or session.closed record keeps its sequence
// number, timestamp and at but becomes a schedule-free session.restored
// record, so a fork inherits neither a dormant wake schedule nor a
// terminal marker. A copied timer feed subscription keeps its sequence
// number, timestamp and origin but becomes a historical
// feed.unsubscribed record, so the source's timer is not recoverable in
// the child while the child's own later subscriptions are. A copied
// session.reopened record stays a recovery generation boundary, so
// historical killed work never reappears as pending in the child.
//
// When the original accepted prefix's latest lifecycle record is
// session.closed, its undelivered results are recorded as historical
// input.dropped records after the copied records, one per affected
// input, with the next dense sequence numbers and the cut's timestamp.
// The prefix is read before normalization, so the child's history keeps
// the killed generation's original results without inheriting them as
// pending work. A prefix whose latest lifecycle record is not
// session.closed keeps its undelivered results live: they stay pending
// for a load and a restore.
func CopyPrefix(recs []core.Record, cut int) []core.Record {
	out := make([]core.Record, 0, cut-1)
	for i := 1; i < cut; i++ {
		out = append(out, normalizeForkRecord(recs[i]))
	}
	return append(out, forkPendingDrops(recs, cut)...)
}

// forkPendingDrops returns the historical input.dropped records for the
// undelivered results a closed accepted prefix holds. The results come
// from the original source records before normalization, scoped like
// the restore scanner to the latest copied reopen boundary. A prefix
// whose latest lifecycle record is not session.closed holds live work,
// so it has no dropped dispositions.
func forkPendingDrops(recs []core.Record, cut int) []core.Record {
	if LifecycleOf(recs[:cut]) != LifecycleClosed {
		return nil
	}
	results := core.PendingJobResults(recs[:cut])
	if len(results) == 0 {
		return nil
	}
	type sourceInput struct {
		sessionID string
		runID     string
		mode      core.InputMode
	}
	sources := map[string]sourceInput{}
	for _, rec := range recs[:cut] {
		switch r := rec.(type) {
		case *core.InputQueuedRecord:
			sources[r.InputID] = sourceInput{sessionID: r.SessionID, runID: r.RunID, mode: r.Mode}
		case *core.JobEndedRecord:
			if r.InputID != "" {
				sources[r.InputID] = sourceInput{sessionID: r.SessionID, runID: r.RunID, mode: core.InputModeJob}
			}
		}
	}
	at := ""
	for i := cut - 1; i >= 0; i-- {
		if ts := recs[i].Meta().TS; ts != "" {
			at = ts
			break
		}
	}
	seq := recs[cut-1].Meta().Seq
	out := make([]core.Record, 0, len(results))
	for _, result := range results {
		if result.InputID == "" {
			continue
		}
		source := sources[result.InputID]
		mode := source.mode
		if mode == "" {
			if result.Tool == core.FeedToolName {
				mode = core.InputModeFeed
			} else {
				mode = core.InputModeJob
			}
		}
		seq++
		out = append(out, &core.InputDroppedRecord{
			RecordMeta: core.RecordMeta{Record: "input.dropped", Seq: seq, TS: at},
			SessionID:  source.sessionID,
			RunID:      source.runID,
			InputID:    result.InputID,
			Mode:       mode,
			Reason:     core.ReasonInterrupted,
			DroppedAt:  at,
		})
	}
	return out
}

// normalizeForkRecord returns the record a fork copies in place of rec.
func normalizeForkRecord(rec core.Record) core.Record {
	switch r := rec.(type) {
	case *core.SessionHibernatedRecord:
		return restoredForkRecord(r.RecordMeta, r.At)
	case *core.SessionClosedRecord:
		return restoredForkRecord(r.RecordMeta, r.At)
	case *core.FeedSubscribedRecord:
		if r.Feed == core.TimerFeedName {
			return historicalTimerSubscription(r.RecordMeta, r.Feed, r.Instance)
		}
	}
	return rec
}

// historicalTimerSubscription replaces a copied timer subscription with
// its historical endpoint: the fork copies that the source once subscribed
// the timer, but the timer is not active in the child.
func historicalTimerSubscription(meta core.RecordMeta, feed, instance string) *core.FeedUnsubscribedRecord {
	meta.Record = "feed.unsubscribed"
	return &core.FeedUnsubscribedRecord{RecordMeta: meta, Feed: feed, Instance: instance}
}

// restoredForkRecord replaces a copied lifecycle record with a
// schedule-free restored record at the same position.
func restoredForkRecord(meta core.RecordMeta, at string) *core.SessionRestoredRecord {
	meta.Record = "session.restored"
	return &core.SessionRestoredRecord{RecordMeta: meta, At: at}
}

// pendingSummary names what a pending set holds, so a refused cut says
// why.
func pendingSummary(p *Pending) string {
	var parts []string
	if len(p.Runs) > 0 {
		run := p.Runs[len(p.Runs)-1]
		parts = append(parts, fmt.Sprintf("%d run(s) without a settle, the last %s", len(p.Runs), run.RunID))
		asks := 0
		for _, one := range p.Runs {
			asks += len(one.Asks)
		}
		if asks > 0 {
			parts = append(parts, fmt.Sprintf("%d ask(s) without an answer", asks))
		}
	}
	if len(p.Jobs) > 0 {
		parts = append(parts, fmt.Sprintf("%d job(s) without an end, the last %s", len(p.Jobs), p.Jobs[len(p.Jobs)-1].JobID))
	}
	if len(p.Feeds) > 0 {
		parts = append(parts, fmt.Sprintf("%d feed attempt(s) without an end", len(p.Feeds)))
	}
	if inputs := len(p.Inputs) + len(p.Delivered); inputs > 0 {
		parts = append(parts, fmt.Sprintf("%d input(s) without a fate", inputs))
	}
	if len(parts) == 0 {
		return "the session has work that has not ended"
	}
	reason := parts[0]
	for _, part := range parts[1:] {
		reason += ", " + part
	}
	return reason
}
