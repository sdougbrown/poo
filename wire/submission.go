package wire

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

const (
	maxSubmissionIDBytes = 128
	submissionHistory    = 256
	submissionInFlight   = 16
	submissionWait       = 5 * time.Second
)

// submissionWindow belongs to an opening, not to one connection.
type submissionWindow struct {
	mu      sync.Mutex
	entries map[string]*submission
	order   []string
	pending int
}

type submission struct {
	fingerprint [sha256.Size]byte
	done        chan struct{}
	outcome     submissionOutcome
}

type submissionOutcome struct {
	result   any
	err      *protocol.Error
	terminal bool
}

func validSubmissionID(id string) bool {
	return strings.TrimSpace(id) != "" && len(id) <= maxSubmissionIDBytes
}

func (s *server) submit(entry *session, id, method string, params any, attachments []protocol.Attachment, admit func() submissionOutcome) (any, *protocol.Error) {
	if id == "" {
		out := admit()
		return out.result, out.err
	}
	if !validSubmissionID(id) {
		return nil, invalidParams("submission_id must be nonblank and at most %d bytes", maxSubmissionIDBytes)
	}
	// Encode decoded params so JSON spelling does not affect identity. The
	// method distinguishes a new run from input to an existing one.
	data, err := json.Marshal(params)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "could not encode the submission")
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte(method + "\x00"))
	_, _ = hash.Write(data)
	var fingerprint [sha256.Size]byte
	hash.Sum(fingerprint[:0])
	window := &entry.submissions
	window.mu.Lock()
	if previous := window.entries[id]; previous != nil {
		window.mu.Unlock()
		if previous.fingerprint != fingerprint {
			return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSubmissionConflict, "the submission ID names different input")
		}
		if !s.waitSubmission(previous) {
			return nil, submissionBusy()
		}
		return previous.outcome.result, previous.outcome.err
	}
	if window.pending >= submissionInFlight {
		window.mu.Unlock()
		return nil, submissionBusy()
	}
	if window.entries == nil {
		window.entries = make(map[string]*submission)
	}
	current := &submission{fingerprint: fingerprint, done: make(chan struct{})}
	window.entries[id] = current
	window.pending++
	window.mu.Unlock()

	out := admit()
	window.finish(id, current, out)
	if out.err == nil && s.opts.OnSubmissionAccepted != nil {
		acceptance := SubmissionAcceptance{SessionID: entry.id, SubmissionID: id}
		switch result := out.result.(type) {
		case protocol.PromptResult:
			acceptance.RunID = result.RunID
		case protocol.MessageResult:
			acceptance.InputID = result.InputID
		}
		for _, attachment := range attachments {
			if attachment.BlobID != "" {
				acceptance.BlobIDs = append(acceptance.BlobIDs, attachment.BlobID)
			}
		}
		s.opts.OnSubmissionAccepted(acceptance)
	}
	return out.result, out.err
}

func (w *submissionWindow) finish(id string, current *submission, out submissionOutcome) {
	w.mu.Lock()
	defer w.mu.Unlock()
	current.outcome = out
	w.pending--
	if out.err != nil && !out.terminal {
		delete(w.entries, id)
	} else {
		if len(w.order) == submissionHistory {
			delete(w.entries, w.order[0])
			copy(w.order, w.order[1:])
			w.order = w.order[:len(w.order)-1]
		}
		w.order = append(w.order, id)
	}
	close(current.done)
}

func (s *server) waitSubmission(current *submission) bool {
	select {
	case <-current.done:
		return true
	default:
	}
	timer := time.NewTimer(submissionWait)
	defer timer.Stop()
	select {
	case <-current.done:
		return true
	case <-s.lookupCtx.Done():
	case <-timer.C:
	}
	return false
}

func submissionBusy() *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataBusy, "submission admission is still in progress or at capacity")
}

func (s *server) sessionSubmission(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.SubmissionParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if !validSubmissionID(params.SubmissionID) {
		return nil, invalidParams("submission_id must be nonblank and at most %d bytes", maxSubmissionIDBytes)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	window := &entry.submissions
	window.mu.Lock()
	current := window.entries[params.SubmissionID]
	window.mu.Unlock()
	if current != nil && s.waitSubmission(current) {
		out := current.outcome
		if out.terminal && out.err != nil {
			return protocol.SubmissionResult{Status: "refused", ErrorCode: out.err.Data.Code}, nil
		}
		switch result := out.result.(type) {
		case protocol.PromptResult:
			return protocol.SubmissionResult{Status: "accepted", RunID: result.RunID}, nil
		case protocol.MessageResult:
			return protocol.SubmissionResult{Status: "accepted", InputID: result.InputID}, nil
		}
	}
	return protocol.SubmissionResult{Status: "unknown"}, nil
}
