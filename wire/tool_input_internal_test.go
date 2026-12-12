package wire

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestSessionToolInputReturnsOnlyTheRequestedRecordedCall(t *testing.T) {
	full := `{"text":"` + strings.Repeat("界", 12000) + `"}`
	records := []core.Record{
		&core.ToolCallRecord{RunID: "older", Handle: "r1", Arguments: json.RawMessage(`{"wrong":true}`)},
		&core.ToolCallRecord{RunID: "run", Handle: "r1", Arguments: json.RawMessage(full)},
		&core.ToolCallRecord{RunID: "run", Handle: "r2", Parent: "r1", Mode: core.CallModeNested, Arguments: json.RawMessage(`{"nested":true}`)},
		&core.ToolCallRecord{RunID: "run", Handle: "r3", Arguments: json.RawMessage(`"malformed input"`)},
	}
	s := &server{sessions: map[string]*session{"s": {id: "s", info: &Info{Records: func() []core.Record { return records }}}}}
	for _, tc := range []struct{ handle, want string }{{"r1", full}, {"r2", `{"nested":true}`}, {"r3", `"malformed input"`}} {
		t.Run(tc.handle, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"session_id": "s", "run_id": "run", "handle": tc.handle})
			result, rerr := s.dispatch(protocol.Request{Method: "session/tool_input", Params: raw})
			if rerr != nil {
				t.Fatalf("tool input refused: %v", rerr)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Arguments string `json:"arguments"`
			}
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatal(err)
			}
			if got.Arguments != tc.want {
				t.Fatalf("arguments differ: got %d bytes, want %d", len(got.Arguments), len(tc.want))
			}
		})
	}
}

func TestSessionToolInputRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, params, code string
		closed, noRecords  bool
	}{
		{name: "null", params: `null`, code: "invalid_params"},
		{name: "unknown field", params: `{"session_id":"s","run_id":"run","handle":"r1","extra":true}`, code: "unknown_field"},
		{name: "wrong type", params: `{"session_id":1}`, code: "invalid_params"},
		{name: "missing session", params: `{"run_id":"run","handle":"r1"}`, code: "invalid_params"},
		{name: "missing run", params: `{"session_id":"s","handle":"r1"}`, code: "invalid_params"},
		{name: "missing handle", params: `{"session_id":"s","run_id":"run"}`, code: "invalid_params"},
		{name: "unknown session", params: `{"session_id":"missing","run_id":"run","handle":"r1"}`, code: "session_not_found"},
		{name: "closed session", params: `{"session_id":"s","run_id":"run","handle":"r1"}`, code: "session_closed", closed: true},
		{name: "unknown call", params: `{"session_id":"s","run_id":"run","handle":"missing"}`, code: "tool_call_not_found"},
		{name: "unknown run", params: `{"session_id":"s","run_id":"missing","handle":"r1"}`, code: "run_not_found"},
		{name: "no recorder", params: `{"session_id":"s","run_id":"run","handle":"r1"}`, code: "run_not_found", noRecords: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := &session{id: "s", closed: tc.closed}
			if !tc.noRecords {
				entry.info = &Info{Records: func() []core.Record {
					return []core.Record{&core.ToolCallRecord{RunID: "run", Handle: "r1", Arguments: json.RawMessage(`{}`)}}
				}}
			}
			s := &server{sessions: map[string]*session{"s": entry}}
			_, rerr := s.dispatch(protocol.Request{Method: "session/tool_input", Params: json.RawMessage(tc.params)})
			if rerr == nil || rerr.Data == nil || rerr.Data.Code != tc.code {
				t.Fatalf("error = %v, want %s", rerr, tc.code)
			}
			if rerr.Code != rpcCode(tc.code) {
				t.Fatalf("RPC code = %d, want %d", rerr.Code, rpcCode(tc.code))
			}
		})
	}
}
