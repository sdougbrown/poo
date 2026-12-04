package client

import (
	"github.com/sdougbrown/poo/wire/protocol"
)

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
	var items []protocol.HistoryItem
	truncated := false
	for {
		params := protocol.HistoryParams{SessionID: sessionID, Limit: page, BeforeSeq: beforeSeq}
		if len(items) > 0 {
			params.BeforeSeq = items[0].Seq
		}
		var result protocol.HistoryResult
		if err := conn.Call(protocol.MethodSessionHistory, params, &result); err != nil {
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
