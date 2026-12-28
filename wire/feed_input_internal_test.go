package wire

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestSessionFeedInputReturnsOnlyTheRequestedFeedText(t *testing.T) {
	full := `<feed name="inbox" from="alice">` + strings.Repeat("界", 12000) + `</feed>`
	records := []core.Record{
		&core.MessageRecord{
			RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
			InputID:    "user-1", Role: core.RoleUser,
			Content: []core.ContentBlock{{Kind: core.ContentText, Text: "prompt"}},
		},
		&core.MessageRecord{
			RecordMeta: core.NewRecordMetaFrom("message", core.FeedOrigin("inbox")),
			InputID:    "feed-1", Role: core.RoleUser,
			Content: []core.ContentBlock{{Kind: core.ContentText, Text: full}},
		},
	}
	s := &server{sessions: map[string]*session{"s": {id: "s", info: &Info{Records: func() []core.Record { return records }}}}}
	raw, _ := json.Marshal(map[string]string{"session_id": "s", "input_id": "feed-1"})
	result, rerr := s.dispatch(protocol.Request{Method: "session/feed_input", Params: raw})
	if rerr != nil {
		t.Fatalf("feed input refused: %v", rerr)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if got.Text != full {
		t.Fatalf("text differs: got %d bytes, want %d", len(got.Text), len(full))
	}
}

func TestSessionFeedInputRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, params, code string
		closed, noRecords  bool
	}{
		{name: "null", params: `null`, code: "invalid_params"},
		{name: "unknown field", params: `{"session_id":"s","input_id":"i1","extra":true}`, code: "unknown_field"},
		{name: "wrong type", params: `{"session_id":1}`, code: "invalid_params"},
		{name: "missing session", params: `{"input_id":"i1"}`, code: "invalid_params"},
		{name: "missing input", params: `{"session_id":"s"}`, code: "invalid_params"},
		{name: "unknown session", params: `{"session_id":"missing","input_id":"i1"}`, code: "session_not_found"},
		{name: "closed session", params: `{"session_id":"s","input_id":"i1"}`, code: "session_closed", closed: true},
		{name: "unknown input", params: `{"session_id":"s","input_id":"missing"}`, code: "feed_input_not_found"},
		{name: "user prompt", params: `{"session_id":"s","input_id":"user-1"}`, code: "feed_input_not_found"},
		{name: "no recorder", params: `{"session_id":"s","input_id":"i1"}`, code: "feed_input_not_found", noRecords: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := &session{id: "s", closed: tc.closed}
			if !tc.noRecords {
				entry.info = &Info{Records: func() []core.Record {
					return []core.Record{
						&core.MessageRecord{
							RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
							InputID:    "user-1", Role: core.RoleUser,
							Content: []core.ContentBlock{{Kind: core.ContentText, Text: "prompt"}},
						},
						&core.MessageRecord{
							RecordMeta: core.NewRecordMetaFrom("message", core.FeedOrigin("inbox")),
							InputID:    "i1", Role: core.RoleUser,
							Content: []core.ContentBlock{{Kind: core.ContentText, Text: `<feed name="inbox">the message</feed>`}},
						},
					}
				}}
			}
			s := &server{sessions: map[string]*session{"s": entry}}
			_, rerr := s.dispatch(protocol.Request{Method: "session/feed_input", Params: json.RawMessage(tc.params)})
			if rerr == nil || rerr.Data == nil || rerr.Data.Code != tc.code {
				t.Fatalf("error = %v, want %s", rerr, tc.code)
			}
			if rerr.Code != rpcCode(tc.code) {
				t.Fatalf("RPC code = %d, want %d", rerr.Code, rpcCode(tc.code))
			}
		})
	}
}

func TestSessionFeedInputOversizeIsRefused(t *testing.T) {
	records := []core.Record{
		&core.MessageRecord{
			RecordMeta: core.NewRecordMetaFrom("message", core.FeedOrigin("inbox")),
			InputID:    "i1", Role: core.RoleUser,
			Content: []core.ContentBlock{{Kind: core.ContentText, Text: `<feed name="inbox">` + strings.Repeat("x", 6000) + `</feed>`}},
		},
	}
	s := &server{
		bounds:   Bounds{QueueBytes: 8192},
		sessions: map[string]*session{"s": {id: "s", info: &Info{Records: func() []core.Record { return records }}}},
	}
	raw, _ := json.Marshal(map[string]string{"session_id": "s", "input_id": "i1"})
	_, rerr := s.dispatch(protocol.Request{Method: "session/feed_input", Params: raw})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataInternalError {
		t.Fatalf("oversize error = %v", rerr)
	}
}
