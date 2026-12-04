package tui

import (
	"fmt"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The scrollback a resumed session shows: the page the client asks for, and
// the most items it renders of them. Both are the server's history limits, the
// page a session/history call answers with and the largest one it may ask for.
const (
	historyPage = protocol.DefaultHistoryLimit
	historyCap  = protocol.MaxHistoryLimit
)

// pageHistory pages a resumed session's history, oldest first, below the
// sequence the load stopped at.
//
// The bound is the load's: a live-state client pages below history_before_seq,
// so no record the new opening writes is replayed twice. A server that does not
// send the bound pages from the newest item, which is what a client that did
// not declare live_state has always done.
func pageHistory(conn *client.Conn, sessionID string, beforeSeq int64) ([]protocol.HistoryItem, bool, error) {
	var items []protocol.HistoryItem
	truncated := false
	for {
		params := protocol.HistoryParams{SessionID: sessionID, Limit: historyPage, BeforeSeq: beforeSeq}
		if len(items) > 0 {
			params.BeforeSeq = items[0].Seq
		}
		var page protocol.HistoryResult
		if err := conn.Call(protocol.MethodSessionHistory, params, &page); err != nil {
			return nil, false, fmt.Errorf("reading the session's history: %w", err)
		}
		if len(page.Items) == 0 {
			break
		}
		items = append(page.Items, items...)
		if !page.HasMore {
			break
		}
		if len(items) >= historyCap {
			truncated = true
			break
		}
	}
	if len(items) > historyCap {
		items = items[len(items)-historyCap:]
		truncated = true
	}
	return items, truncated, nil
}

// replay renders a resumed session's history into the transcript.
//
// An item the transcript has no place for — a run's boundary, a permission
// decision, a job's — is skipped: the transcript shows the conversation, and a
// compaction is the one structural change worth a line.
func (t *transcript) replay(items []protocol.HistoryItem) {
	for _, item := range items {
		switch item.Type {
		case "message":
			switch item.Role {
			case "user":
				// A line that rode a run — a steer, an interrupt, a
				// follow-up — is still a line the person wrote, and it reads
				// as one. A line with no origin is a record older than the
				// origin field, and it reads as the prompt it always did.
				if item.Origin == "" || item.Origin == "user" || item.Origin == "steer" || item.Origin == "interrupt" || item.Origin == "follow_up" {
					t.user(item.Text)
				}
			case "assistant":
				t.delta(fmt.Sprintf("history:%d", item.Seq), item.Text)
			}
		case "tool_call":
			t.toolCall(item.RunID, item.Handle, item.Tool, item.Summary)
		case "tool_result":
			t.toolResult(item.RunID, item.Handle, item.Tool, item.Outcome, item.Text)
		case "compaction":
			t.notice("the view was compacted: %s", item.Text)
		}
	}
	t.streaming = ""
}
