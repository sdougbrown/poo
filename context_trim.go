package poo

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// ContextTrimToolName names the foreground tool that trims visible results.
const ContextTrimToolName = "context_trim"

const contextTrimHintMinTokens = 2000
const contextTrimHintPrefix = " [poo: This result adds ~"

func (s *Session) offersContextTrim() bool {
	_, linked := s.opts.Tools[ContextTrimToolName]
	return linked && s.opts.Sink != nil && slices.Contains(s.opts.ToolOrder, ContextTrimToolName)
}

func (s *Session) contextTrimReadCap(normal int) int {
	if normal <= 0 || !s.offersContextTrim() {
		return normal
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	budget := s.budgetLocked()
	room := budget.PromptLimit() - budget.EstimatedInput - OutputReserve
	if budget.ContextLimit > 0 {
		room = min(room, budget.ContextLimit-budget.EstimatedInput-budget.OutputLimit-OutputReserve)
	}
	// Leave room for the result header and trim hint.
	tokens := min(budget.PromptLimit()/4, room-MinOutputTokens)
	return max(normal, min(250_000, int(float64(tokens)*s.est.ratio())))
}

func (s *Session) hintContextTrim(text string, result ToolResult) string {
	if len(result.Attachments) != 0 || !s.offersContextTrim() {
		return text
	}
	s.mu.Lock()
	tokens := int(float64(len(result.Text)) / s.est.ratio())
	s.mu.Unlock()
	if tokens < contextTrimHintMinTokens {
		return text
	}
	header, body, _ := strings.Cut(text, "\n")
	return fmt.Sprintf("%s%s%d tokens to subsequent requests. If you have what you need and more work remains, use context_trim on your next call. Retain what you will need to inform future turns.]\n%s", header, contextTrimHintPrefix, (tokens+50)/100*100, body)
}

func (s *Session) trimResult(ctx context.Context, run *runState, handle string, keep [][2]int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.opts.Sink == nil {
		return fmt.Errorf("trimming requires a session record store")
	}
	claim, release, ok := s.beginRunWrite(run)
	if !ok {
		return errRunWindingDown
	}
	defer release()

	compaction, view, before, err := s.trimResultView(run, handle, keep)
	if err != nil {
		return err
	}
	rec := &CompactionRecord{
		RecordMeta: NewRecordMeta("compaction"),
		RunID:      run.id, Strategy: compaction.Strategy, Form: compactionForm(compaction),
		TokensBefore: before, TokensAfter: int(float64(estimateHistoryChars(view.history)) / CharsPerToken),
		Compaction: compaction,
	}
	if err := s.appendRecord(claim, rec, run, nil); err != nil {
		if !s.runWindingDown(&run.callOwner) {
			s.noteStoreError(&run.callOwner, err)
		}
		return err
	}
	if !s.commitCompactionView(run, view, rec) {
		return errRunWindingDown
	}
	return nil
}

func (s *Session) trimResultView(run *runState, handle string, keep [][2]int) (Compaction, compactionView, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.resultTrimLocked(run, handle, keep)
	if err != nil {
		return Compaction{}, compactionView{}, 0, err
	}
	view, err := s.rewriteViewLocked(c.Rewrite)
	return c, view, s.estimatedInputLocked(), err
}

func (s *Session) resultTrimLocked(run *runState, handle string, keep [][2]int) (Compaction, error) {
	meta, ok := s.resultMeta[handle]
	if !ok || run.turn < 2 || meta.turn != run.globalTurn-1 || meta.parent != "" {
		return Compaction{}, fmt.Errorf("result %q is not from the previous model turn of this run", handle)
	}
	idx := s.resultMessageIndexLocked(handle)
	if idx < 0 || len(s.history[idx].Content) != 1 || s.history[idx].Content[0].Kind != ContentToolResult {
		return Compaction{}, fmt.Errorf("result %q is not a visible text-only result", handle)
	}
	text := s.history[idx].Content[0].Text
	header, body, _ := strings.Cut(text, "\n")
	header, _, _ = strings.Cut(header, contextTrimHintPrefix)
	if header != HandleLine(handle, meta.tool) || body == "" {
		return Compaction{}, fmt.Errorf("result %q has no untrimmed text", handle)
	}
	lines := strings.Split(body, "\n")
	var b strings.Builder
	b.WriteString(CompactedHandleLine(handle, meta.tool))
	if s.offersHistoryToolLocked() {
		fmt.Fprintf(&b, "\n[Trimmed; recall original with history(handle: %q)]", handle)
	} else {
		b.WriteString("\n[Trimmed; original retained in the session log]")
	}
	last := 0
	for _, span := range keep {
		first, end := span[0], span[1]
		if first <= last || end < first || end > len(lines) {
			return Compaction{}, fmt.Errorf("keep_lines must be ordered non-overlapping ranges within 1..%d", len(lines))
		}
		fmt.Fprintf(&b, "\n[lines %d–%d]\n", first, end)
		b.WriteString(strings.Join(lines[first-1:end], "\n"))
		last = end
	}
	if b.Len() >= len(text) {
		return Compaction{}, fmt.Errorf("trim would not shorten result %q", handle)
	}
	return Compaction{Strategy: ContextTrimToolName, Rewrite: []ToolResultRewrite{{Handle: handle, Content: b.String()}}}, nil
}
