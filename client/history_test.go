package client

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

type historyRequest struct {
	ID     json.RawMessage        `json:"id"`
	Method string                 `json:"method"`
	Params protocol.HistoryParams `json:"params"`
}

// TestPageHistoryFallbackWithoutThinking covers an older server: the first
// page asks for thinking and, refused with unknown_field, retries without it.
func TestPageHistoryFallbackWithoutThinking(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	requests := make(chan []historyRequest, 1)
	go func() {
		var got []historyRequest
		line := h.taken()
		var first historyRequest
		if err := json.Unmarshal([]byte(line), &first); err != nil {
			t.Errorf("decode first: %v", err)
			return
		}
		got = append(got, first)
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"json: unknown field \"include_thinking\"","data":{"code":"unknown_field","detail":"json: unknown field \"include_thinking\""}}}`, first.ID))
		line = h.taken()
		var second historyRequest
		if err := json.Unmarshal([]byte(line), &second); err != nil {
			t.Errorf("decode second: %v", err)
			return
		}
		got = append(got, second)
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"items":[{"seq":2,"type":"message","role":"assistant","text":"answer"}],"has_more":false}}`, second.ID))
		requests <- got
	}()
	items, truncated, err := PageHistoryWithOptions(conn, "s1", 0, 10, 10, HistoryOptions{IncludeThinking: true})
	if err != nil || truncated || len(items) != 1 || items[0].Text != "answer" {
		t.Fatalf("items=%+v truncated=%t err=%v", items, truncated, err)
	}
	got := <-requests
	if len(got) != 2 || got[0].Method != protocol.MethodSessionHistory || got[1].Method != protocol.MethodSessionHistory {
		t.Fatalf("requests=%+v", got)
	}
	if !got[0].Params.IncludeThinking || got[1].Params.IncludeThinking {
		t.Fatalf("include_thinking requests=%+v", got)
	}
}

// TestPageHistoryKeepsThinkingWhenSupported covers the new server: one request
// asks for thinking and returns it on the assistant item.
func TestPageHistoryKeepsThinkingWhenSupported(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	go func() {
		line := h.taken()
		var req historyRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Errorf("decode: %v", err)
			return
		}
		if !req.Params.IncludeThinking {
			t.Errorf("include_thinking = false, want true")
		}
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"items":[{"seq":2,"type":"message","role":"assistant","thinking":"weighing","text":"answer"}],"has_more":false}}`, req.ID))
	}()
	items, _, err := PageHistoryWithOptions(conn, "s1", 0, 10, 10, HistoryOptions{IncludeThinking: true})
	if err != nil || len(items) != 1 || items[0].Thinking != "weighing" || items[0].Text != "answer" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
}
