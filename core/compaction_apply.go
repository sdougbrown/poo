package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// The compaction seam's application.
//
// The core validates a compaction and applies it to the model's view.
// The store keeps every original record: a compaction changes what the
// model sees, not what the session did.

// ErrInvalidCompaction reports a compaction the core rejected.
//
// A rejected compaction is a compactor failure. When the next request can
// still go out, the run continues uncompacted. When it cannot, the run
// settles context_exhausted.
var ErrInvalidCompaction = errors.New("poo: the compaction is invalid")

// CompactionMarkerText is the message the core appends after a
// provider window.
//
// The window is the model's own compacted state, and the marker tells
// the model that its history was compacted.
const CompactionMarkerText = "[context compacted by provider]"

// validateCompaction checks that a compaction is one the core can
// apply.
//
// A compaction carries exactly one form, and the form has to be one the
// core can apply: a replacement over turns that are still in the view,
// a rewrite of results that exist, a window the session's own transport
// produced, or an end with a handoff.
func (s *Session) validateCompaction(c Compaction) error {
	forms := 0
	if c.Replace != nil {
		forms++
	}
	if len(c.Rewrite) > 0 {
		forms++
	}
	if c.Window != nil {
		forms++
	}
	if c.End != nil {
		forms++
	}
	if forms == 0 {
		return fmt.Errorf("%w: it carries no form", ErrInvalidCompaction)
	}
	if forms > 1 {
		return fmt.Errorf("%w: it carries %d forms, and it carries exactly one", ErrInvalidCompaction, forms)
	}
	switch {
	case c.Replace != nil:
		return s.validateReplace(*c.Replace)
	case len(c.Rewrite) > 0:
		return s.validateRewrite(c.Rewrite)
	case c.Window != nil:
		return s.validateWindow(*c.Window)
	default:
		if strings.TrimSpace(c.End.Handoff) == "" {
			return fmt.Errorf("%w: the end carries no handoff", ErrInvalidCompaction)
		}
		return nil
	}
}

// validateReplace checks a replacement over a range of turns.
func (s *Session) validateReplace(r RangeReplacement) error {
	if len(r.Messages) == 0 {
		return fmt.Errorf("%w: the replacement carries no messages", ErrInvalidCompaction)
	}
	for _, m := range r.Messages {
		if strings.TrimSpace(m.Text()) == "" {
			return fmt.Errorf("%w: the replacement carries a message with no visible text", ErrInvalidCompaction)
		}
	}
	if r.Cut.First < 1 {
		return fmt.Errorf("%w: the cut starts at the turn %d", ErrInvalidCompaction, r.Cut.First)
	}
	if r.Cut.Last < r.Cut.First {
		return fmt.Errorf("%w: the cut %d to %d is empty", ErrInvalidCompaction, r.Cut.First, r.Cut.Last)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.cutSpansLocked(r.Cut)
	return err
}

// validateRewrite checks the rewrites of tool results.
//
// A rewrite names a handle the session knows, and the new content keeps
// the handle and carries the compacted marker, so the model can tell
// the result was rewritten.
func (s *Session) validateRewrite(rewrites []ToolResultRewrite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rw := range rewrites {
		meta, ok := s.resultMeta[rw.Handle]
		if !ok {
			return fmt.Errorf("%w: the handle %q is not a call of this session", ErrInvalidCompaction, rw.Handle)
		}
		if _, ok := s.results[rw.Handle]; !ok {
			return fmt.Errorf("%w: the handle %q has no result", ErrInvalidCompaction, rw.Handle)
		}
		if !strings.HasPrefix(rw.Content, CompactedHandleLine(rw.Handle, meta.tool)) {
			return fmt.Errorf("%w: the rewrite of %q does not start with %q",
				ErrInvalidCompaction, rw.Handle, CompactedHandleLine(rw.Handle, meta.tool))
		}
	}
	return nil
}

// validateWindow checks a provider window.
//
// The window is the provider's own compacted state, so the core asks the
// session's own transport for it: the items a strategy hands back are
// never trusted. At least one item is required provider data; the rest
// are optional provider items or non-empty visible text.
func (s *Session) validateWindow(w ProviderWindow) error {
	if len(w.Items) == 0 {
		return fmt.Errorf("%w: the window carries no items", ErrInvalidCompaction)
	}
	required := 0
	for _, item := range w.Items {
		if item.Provider != nil {
			if item.Provider.Required {
				required++
			}
			continue
		}
		// A window may retain the visible part of the conversation: a
		// provider that compacts keeps the text the model must go on
		// reading. Anything else it returns is not a window.
		if item.Kind != ContentText || strings.TrimSpace(item.Text) == "" {
			return fmt.Errorf("%w: the window holds an item that is neither provider data nor visible text", ErrInvalidCompaction)
		}
	}
	if required == 0 {
		return fmt.Errorf("%w: the window holds no required item", ErrInvalidCompaction)
	}
	return nil
}

// nativeWindow asks the session's own transport to compact its state.
//
// The window is the provider's own compacted state, and only the
// core-bound call to the transport's NativeCompactor capability can
// produce one. A strategy's Window is a request for this call, not the
// data that is applied. The result carries what the request cost, so the
// core charges it the way it charges a request a strategy made. A model that
// does not declare the operation, or a transport that cannot compact, is
// refused here. Neither is asked for a window it cannot produce.
func (s *Session) nativeWindow(ctx context.Context) (NativeCompactionResult, error) {
	// The view is the authority: it holds the reply and the results the
	// last request could not carry, and those are what a compaction must
	// not lose. A session that has asked nothing has no view to compact.
	s.mu.Lock()
	model := s.opts.Model
	transport := s.opts.Transport
	sessionID := s.opts.SessionID
	view := s.viewLocked()
	s.mu.Unlock()
	// The model is checked before the transport. A switch to a model without
	// compaction asks no transport for a window, even one that compacted the
	// previous model's state.
	if !model.HasOp(OpCompact) {
		return NativeCompactionResult{}, fmt.Errorf("%w: the model %q does not declare the %q operation, "+
			"so it cannot compact its own state: add compact to its ops, or use the summary strategy",
			ErrInvalidCompaction, modelLabel(model), OpCompact)
	}
	compactor, ok := transport.(NativeCompactor)
	if !ok {
		return NativeCompactionResult{}, fmt.Errorf("%w: the transport for the model %q cannot compact the "+
			"provider's own state: use a provider that serves native compaction (openai-codex), or the summary strategy",
			ErrInvalidCompaction, modelLabel(model))
	}
	result, err := compactor.Compact(ctx, NativeCompaction{
		Model:     model,
		View:      view,
		Budget:    s.budget(),
		SessionID: sessionID,
	})
	if err == nil {
		// A window the transport handed back is the endpoint's answer, so
		// the request was billed even if the transport does not say so.
		// Only a failure needs the transport's own word on whether the
		// request went out.
		result.Billed = true
	}
	return result, err
}

// compactionView is the state a compaction would install.
//
// The core builds it without touching the session: the record is
// written first, and the view is committed only after the record and
// the seal both allow it.
type compactionView struct {
	// history is the model view after the compaction.
	history []Message
	// spans are the turn spans after the compaction.
	spans []turnSpan
	// results are the tool results the compaction changed, by handle.
	results map[string]ToolResult
}

// buildCompactionView computes the view a compaction installs.
//
// The caller has validated the compaction. Nothing is mutated here: a
// failure leaves the view as it was.
func (s *Session) buildCompactionView(c Compaction) (compactionView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case c.Replace != nil:
		return s.replaceViewLocked(*c.Replace)
	case len(c.Rewrite) > 0:
		return s.rewriteViewLocked(c.Rewrite)
	case c.Window != nil:
		return s.windowViewLocked(*c.Window)
	}
	return compactionView{history: append([]Message(nil), s.history...), spans: append([]turnSpan(nil), s.spans...)}, nil
}

// commitCompactionView installs a compaction's view.
//
// The caller has written the compaction record and still holds its
// claim, so the finalization cannot seal the run between the record and
// this commit. A run the seal took in the meantime keeps the view it
// had: a refused or abandoned compaction applies nothing.
//
// Installing the view publishes the compaction row and the estimated context
// gauge in one transaction until the next main-run request reports measured
// input tokens.
func (s *Session) commitCompactionView(run *runState, view compactionView, rec *CompactionRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run != nil {
		if run.sealed {
			return false
		}
	} else if s.closed || s.broken {
		return false
	}
	s.history = view.history
	s.spans = view.spans
	for handle, result := range view.results {
		s.results[handle] = result
	}
	s.est.rebase(s.modelMessagesLocked())
	s.clearLastRenderedLocked(run)
	// A provider window can drop the saved-script notice.
	if rec != nil && rec.Form == "window" {
		s.scriptsNoticeQueued = true
		s.workspaceNotice = s.workspaceCountLocked()
	}
	// The next usage report is the first after this compaction, so it
	// reports what the new view cost the endpoint.
	s.compactedInput = 0
	s.compactedReportPending = true
	tx := s.liveTxLocked()
	s.stageCompactionLocked(tx, rec)
	if rec != nil {
		s.stageContextInputLocked(tx, rec.TokensAfter, true)
	}
	tx.commitLocked()
	return true
}

// cutSpansLocked returns the spans a cut covers.
//
// The cut must name turns that exist and that are still in the view: a
// range that reaches over a turn a compaction removed is not
// contiguous, and the core rejects it.
//
// The caller holds the session's lock.
func (s *Session) cutSpansLocked(cut TurnRange) ([]turnSpan, error) {
	var out []turnSpan
	for turn := cut.First; turn <= cut.Last; turn++ {
		span, ok := s.spanForTurnLocked(turn)
		if !ok {
			return nil, fmt.Errorf("%w: the turn %d is not in the session", ErrInvalidCompaction, turn)
		}
		if span.removed {
			return nil, fmt.Errorf("%w: the turn %d was compacted away", ErrInvalidCompaction, turn)
		}
		out = append(out, span)
	}
	return out, nil
}

// replaceViewLocked computes a replacement's view.
//
// The caller holds the session's lock.
func (s *Session) replaceViewLocked(r RangeReplacement) (compactionView, error) {
	spans, err := s.cutSpansLocked(r.Cut)
	if err != nil {
		return compactionView{}, err
	}
	// The replacement is visible: the model reads it as a user message
	// that says its history was replaced.
	replacement := make([]Message, 0, len(r.Messages))
	for _, m := range r.Messages {
		m.Role = RoleUser
		m.Origin = OriginCompaction
		m.ID = ""
		m.DeliveryNote = nil
		m.Content = withoutTextCompanion(m.Content)
		replacement = append(replacement, m)
	}
	// A replacement whose cut starts at the earliest turn still in the
	// view supersedes the replacement an earlier compaction left there:
	// the model reads one summary of the region, not a stack of them.
	// Every compaction-origin message before the cut is one of those
	// replacements, because a compaction inserts its messages at the
	// first turn it covers.
	//
	// Provider data is never superseded. A window is the model's own
	// compacted state, and nothing but the provider can write it again,
	// so a replacement that reaches over one leaves it in place.
	supersede := false
	for _, span := range s.spans {
		if span.removed {
			continue
		}
		supersede = span.turn == r.Cut.First
		break
	}

	// The cut's messages leave the view. The messages between two cut
	// turns stay: a message that arrived between the turns is not part
	// of either.
	out := make([]Message, 0, len(s.history))
	pos := 0
	removed := 0
	superseded := 0
	for i, span := range spans {
		seg := s.history[pos:span.start]
		if i == 0 && supersede {
			kept := make([]Message, 0, len(seg))
			for _, m := range seg {
				if supersedable(m) {
					continue
				}
				kept = append(kept, m)
			}
			superseded = len(seg) - len(kept)
			seg = kept
		}
		out = append(out, seg...)
		if i == 0 {
			out = append(out, replacement...)
		}
		removed += span.end - span.start
		pos = span.end
	}
	out = append(out, s.history[pos:]...)

	// The spans after the cut move with the view, and the cut's own
	// turns are gone.
	newSpans := append([]turnSpan(nil), s.spans...)
	shift := len(replacement) - removed - superseded
	for i := range newSpans {
		switch {
		case newSpans[i].turn < r.Cut.First:
			continue
		case newSpans[i].turn <= r.Cut.Last:
			newSpans[i].removed = true
			newSpans[i].start = 0
			newSpans[i].end = 0
		default:
			newSpans[i].start += shift
			newSpans[i].end += shift
		}
	}
	return compactionView{history: out, spans: newSpans}, nil
}

// withoutTextCompanion returns a copy of the blocks without the companions
// that describe an assistant reply's text, which a replacement is not.
func withoutTextCompanion(blocks []ContentBlock) []ContentBlock {
	out := append([]ContentBlock(nil), blocks...)
	for i := range out {
		if out[i].Provider != nil && out[i].Provider.Type == ProviderBlockTextCompanion {
			out[i].Provider = nil
		}
	}
	return out
}

// rewriteViewLocked computes a rewrite's view.
//
// The call and the result stay paired: the result's message keeps its
// place and its call id, and only its content changes. Every target is
// resolved before anything is built, so a rewrite whose later handle is
// missing produces no view at all.
//
// The caller holds the session's lock.
func (s *Session) rewriteViewLocked(rewrites []ToolResultRewrite) (compactionView, error) {
	// Every target is resolved before anything changes: a rewrite whose
	// later handle is missing leaves the view as it was.
	type target struct {
		idx     int
		content []ContentBlock
	}
	history := append([]Message(nil), s.history...)
	targets := make([]target, 0, len(rewrites))
	for _, rw := range rewrites {
		idx := s.resultMessageIndexLocked(rw.Handle)
		if idx < 0 {
			return compactionView{}, fmt.Errorf("%w: the result %q is not in the view", ErrInvalidCompaction, rw.Handle)
		}
		// The message's blocks are a copy: the recorded message keeps
		// the slice it was recorded with.
		content := make([]ContentBlock, 0, len(history[idx].Content))
		replaced := false
		for _, block := range history[idx].Content {
			// A rewritten result keeps no attachment: the context it costs
			// is what the rewrite exists to free.
			if _, ok := modalityOf(block.Kind); ok {
				continue
			}
			if block.Kind == ContentToolResult {
				block.Text = rw.Content
				replaced = true
			}
			content = append(content, block)
		}
		if !replaced {
			return compactionView{}, fmt.Errorf("%w: the result %q is not in the view", ErrInvalidCompaction, rw.Handle)
		}
		targets = append(targets, target{idx: idx, content: content})
	}
	results := make(map[string]ToolResult, len(rewrites))
	for i, t := range targets {
		history[t.idx].Content = t.content
		rw := rewrites[i]
		result := s.results[rw.Handle]
		result.Text = rw.Content
		// The message dropped the attachment, so the result the view reads
		// must not keep it.
		result.Attachments = nil
		results[rw.Handle] = result
	}
	return compactionView{
		history: history,
		spans:   append([]turnSpan(nil), s.spans...),
		results: results,
	}, nil
}

// resultMessageIndexLocked returns the index of the message that
// carries a result.
//
// The handle line names the result, so the message is found by the line
// the core put there.
//
// The caller holds the session's lock.
func (s *Session) resultMessageIndexLocked(handle string) int {
	prefix := "[" + handle + " ·"
	for i, m := range s.history {
		for _, c := range m.Content {
			if c.Kind == ContentToolResult && strings.HasPrefix(c.Text, prefix) {
				return i
			}
		}
	}
	return -1
}

// windowViewLocked computes a provider window's view.
//
// The window is the model's own compacted state, so the view becomes its
// items in the provider's order, and the marker message tells the model
// that its history was compacted.
//
// The run's own instructions stay. A window replaces the conversation, and
// the instructions are not part of it: a provider that compacts a
// conversation asks for the base instructions again rather than carrying
// them in the window, so dropping them here would leave the model without
// the contract it is working under.
//
// The caller holds the session's lock.
func (s *Session) windowViewLocked(w ProviderWindow) (compactionView, error) {
	window := Message{Role: RoleUser, Content: w.Items, Origin: OriginCompaction}
	marker := NewTextMessage(RoleUser, CompactionMarkerText)
	marker.Origin = OriginCompaction
	spans := append([]turnSpan(nil), s.spans...)
	for i := range spans {
		if spans[i].end <= spans[i].start {
			// The turn holds no message, so the window has nothing of
			// it to replace. A replay builds the spans of every turn
			// before it applies the records, so the turns recorded
			// after the window are here and still empty: they stay in
			// the view.
			continue
		}
		spans[i].removed = true
		spans[i].start = 0
		spans[i].end = 0
	}
	return compactionView{
		history: []Message{window, marker},
		spans:   spans,
	}, nil
}

// supersedable reports that a replacement may take a compaction-origin
// message out of the view.
//
// A replacement's own text is what a new replacement supersedes.
// Provider data stays, because nothing but the provider can write a
// window again, and the marker the core wrote for a window stays with
// it: a compacted view must never lose the note that says so.
func supersedable(m Message) bool {
	if m.Origin != OriginCompaction || hasProviderBlock(m) {
		return false
	}
	return strings.TrimSpace(m.Text()) != CompactionMarkerText
}

// hasProviderBlock reports that a message carries data the provider
// wrote.
//
// A compaction never rewrites or drops such a message: the payload is the
// provider's own state, and only the provider can write it again.
func hasProviderBlock(m Message) bool {
	for _, c := range m.Content {
		if c.Provider != nil {
			return true
		}
	}
	return false
}
