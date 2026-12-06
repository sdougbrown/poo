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
				// A line that rode a run — a steer, an interrupt, a
				// follow-up — is still a line the person wrote, and it reads
				// as one. A line with no origin is a record older than the
				// origin field, and it reads as the prompt it always did.
				switch item.Origin {
				case "", client.OriginUser:
					t.user(item.Text)
				case client.OriginSteer, client.OriginInterrupt, client.OriginFollowUp:
					t.steer(item.Text)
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
