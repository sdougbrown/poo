package toolview

import (
	"strings"

	"github.com/sdougbrown/poo/wire/protocol"
)

type inputState struct {
	id              key
	loading, failed bool
}

// BeginInput claims a capped preview for one asynchronous lookup. The
// elision note follows the JSON, so a string inside it cannot match.
func (c *Call) BeginInput(sessionID string) (protocol.ToolInputParams, bool) {
	if c.loading || sessionID == "" || c.id.run == "" || c.id.handle == "" || !strings.HasSuffix(c.Arguments, " more characters") {
		return protocol.ToolInputParams{}, false
	}
	c.loading, c.failed = true, false
	c.changed()
	return protocol.ToolInputParams{SessionID: sessionID, RunID: c.id.run, Handle: c.id.handle}, true
}

// FinishInput runs on the same UI loop as Add. A failed lookup leaves
// the preview in place so the next expansion can retry it.
func (c *Call) FinishInput(arguments string, err error) {
	c.loading, c.failed = false, err != nil
	if err == nil {
		c.Arguments = arguments
	}
	c.changed()
}

func (c *Call) inputNotice() string {
	switch {
	case c.loading:
		return "Loading full input…"
	case c.failed:
		return "Full input unavailable. Reopen to retry."
	}
	return ""
}
