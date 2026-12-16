package client

import (
	"errors"
	"strings"

	"github.com/sdougbrown/poo/wire/protocol"
)

// HistoryOptions selects optional fields in a history page.
type HistoryOptions struct {
	// IncludeThinking asks for recorded reasoning in HistoryItem.Thinking.
	// Older servers refuse the parameter; the page retries without it.
	IncludeThinking bool
}

// PageHistory pages a resumed session's history, oldest first, below the
// sequence the load stopped at.
//
// The bound is the load's: a live-state client pages below
// history_before_seq, so no record the new opening writes is replayed
// twice. A server that does not send the bound pages from the newest
// item, which is what a client that did not declare live_state has
// always done.
//
// A page that fails ends the paging with the pages read so far in the
// result and the error named: the session opens with the scrollback it
// read, and the caller warns rather than refuse — the same failure the
// repl and the fullscreen interface treat as operational, since a store
// hiccup is no reason a session is unreachable.
func PageHistory(conn *Conn, sessionID string, beforeSeq int64, page, cap int) ([]protocol.HistoryItem, bool, error) {
	return PageHistoryWithOptions(conn, sessionID, beforeSeq, page, cap, HistoryOptions{})
}

// PageHistoryWithOptions pages a resumed session's history with optional
// response fields. Older servers that refuse include_thinking are retried
// without it for every remaining page.
func PageHistoryWithOptions(conn *Conn, sessionID string, beforeSeq int64, page, cap int, options HistoryOptions) ([]protocol.HistoryItem, bool, error) {
	var items []protocol.HistoryItem
	truncated := false
	includeThinking := options.IncludeThinking
	for {
		params := protocol.HistoryParams{SessionID: sessionID, Limit: page, BeforeSeq: beforeSeq, IncludeThinking: includeThinking}
		if len(items) > 0 {
			params.BeforeSeq = items[0].Seq
		}
		var result protocol.HistoryResult
		if err := conn.Call(protocol.MethodSessionHistory, params, &result); err != nil {
			if includeThinking && historyRefusedThinking(err) {
				includeThinking = false
				continue
			}
			// The caller names the failure its own way; the error here is
			// the store's.
			return items, truncated, err
		}
		if len(result.Items) == 0 {
			break
		}
		items = append(result.Items, items...)
		if !result.HasMore {
			break
		}
		if len(items) >= cap {
			truncated = true
			break
		}
	}
	if len(items) > cap {
		items = items[len(items)-cap:]
		truncated = true
	}
	return items, truncated, nil
}

// historyRefusedThinking reports an older server's refusal of the optional
// include_thinking field.
func historyRefusedThinking(err error) bool {
	var refused *protocol.Error
	return errors.As(err, &refused) && refused.Data != nil &&
		refused.Data.Code == protocol.DataUnknownField &&
		strings.Contains(refused.Data.Detail, "include_thinking")
}
