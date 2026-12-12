package wire_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestSessionToolInputOverWireAndAfterReload(t *testing.T) {
	full := `{"text":"` + strings.Repeat("界", 12000) + `"}`
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(full)}}}, pootest.Turn{Text: "done", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	sessionID := createSession(t, h)
	raw, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "hi"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	var prompted protocol.PromptResult
	if err := json.Unmarshal(raw, &prompted); err != nil {
		t.Fatal(err)
	}
	h.event("run.settled")
	h.awaitState(t, sessionID, "settled")
	evt := h.event("tool.call")
	omitted := len([]rune(full)) - core.SummaryCapChars
	if evt.Fields["arguments"] != core.CapSummary(full) || evt.Fields["elided_chars"] != float64(omitted) {
		t.Fatal("live preview changed")
	}
	handle, _ := evt.Fields["handle"].(string)
	params := protocol.ToolInputParams{SessionID: sessionID, RunID: prompted.RunID, Handle: handle}
	check := func() {
		t.Helper()
		raw, rerr := h.call(protocol.MethodSessionToolInput, params)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var result protocol.ToolInputResult
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result.Arguments != full {
			t.Fatalf("full arguments differ: got %d bytes, want %d", len(result.Arguments), len(full))
		}
		raw, rerr = h.call(protocol.MethodSessionHistory, protocol.HistoryParams{SessionID: sessionID})
		if rerr != nil {
			t.Fatal(rerr)
		}
		var history protocol.HistoryResult
		if err := json.Unmarshal(raw, &history); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range history.Items {
			if item.Type == "tool_call" && item.RunID == params.RunID && item.Handle == params.Handle {
				found = true
				if item.Text != core.CapSummary(full) || item.ElidedChars != omitted {
					t.Fatal("history preview changed")
				}
			}
		}
		if !found {
			t.Fatal("history did not include the tool call")
		}
	}
	check()
	if _, rerr := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: sessionID}); rerr != nil {
		t.Fatal(rerr)
	}
	if _, rerr := h.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: sessionID}); rerr != nil {
		t.Fatal(rerr)
	}
	check()
}

func TestSessionToolInputOversizeDoesNotCloseConnection(t *testing.T) {
	full := "{" + strings.Repeat(" ", 6000) + "}"
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(full)}}}, pootest.Turn{Text: "done", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{QueueBytes: 8192})
	h.initialize()
	sessionID := createSession(t, h)
	raw, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "hi"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	var prompted protocol.PromptResult
	if err := json.Unmarshal(raw, &prompted); err != nil {
		t.Fatal(err)
	}
	h.event("run.settled")
	call := h.event("tool.call")
	handle, _ := call.Fields["handle"].(string)
	_, rerr = h.call(protocol.MethodSessionToolInput, protocol.ToolInputParams{SessionID: sessionID, RunID: prompted.RunID, Handle: handle})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataInternalError {
		t.Fatalf("oversize error = %v", rerr)
	}
	if _, rerr := h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("connection failed after oversize input: %v", rerr)
	}
}
