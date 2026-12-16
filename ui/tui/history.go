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
				// The origin says how the line reads: the person's own
				// prompt, or a line that rode a run.
				switch client.LineKindOf(item.Origin) {
				case client.LineSteer:
					t.steer(item.Text)
				case client.LinePrompt:
					t.user(item.Text)
				}
			case "assistant":
				if item.Thinking != "" {
					t.reasoning(item.Thinking)
				}
				t.delta(item.RunID, fmt.Sprintf("history:%d", item.Seq), item.Text)
			}
		case "tool_call", "tool_result":
			t.toolItem(item)
		case "compaction":
			t.notice("the view was compacted: %s", item.Text)
		}
	}
	t.streaming = ""
}
