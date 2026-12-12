package conformance

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestDecodeEventJudgesThePayloadByItsStruct covers the typed decode:
// a payload of the right shape decodes, a value of the wrong type and
// a field the contract does not own fail, and an event type the
// registry does not own fails unless an announced capability covers
// it.
func TestDecodeEventJudgesThePayloadByItsStruct(t *testing.T) {
	cases := []struct {
		name    string
		line    string
		covered bool
		wantErr string
	}{
		{
			name: "a payload the contract owns",
			line: `{"session_id":"s1","seq":1,"type":"turn.started","run_id":"r1","turn":2}`,
		},
		{
			name:    "a value of the wrong type",
			line:    `{"session_id":"s1","seq":1,"type":"turn.started","run_id":"r1","turn":"two"}`,
			wantErr: "turn.started",
		},
		{
			name:    "a payload field the contract does not own",
			line:    `{"session_id":"s1","seq":1,"type":"turn.started","run_id":"r1","turn":2,"fresh_field":42}`,
			wantErr: "fresh_field",
		},
		{
			name:    "an event type no capability names",
			line:    `{"session_id":"s1","seq":1,"type":"session.extension","note":"hello"}`,
			wantErr: "session.extension",
		},
		{
			name:    "an event type an announced capability covers",
			line:    `{"session_id":"s1","seq":1,"type":"session.extension","note":"hello"}`,
			covered: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := decodeEvent([]byte(testCase.line), func(string) bool { return testCase.covered })
			switch {
			case testCase.wantErr == "" && err != nil:
				t.Errorf("decoding %s: %v", testCase.line, err)
			case testCase.wantErr != "" && err == nil:
				t.Errorf("decoding %s: no failure, want one naming %q", testCase.line, testCase.wantErr)
			case testCase.wantErr != "" && !strings.Contains(err.Error(), testCase.wantErr):
				t.Errorf("decoding %s: %v, want the failure to name %q", testCase.line, err, testCase.wantErr)
			}
		})
	}
}

// TestTheCapabilityCoversItsEventTypes holds the capability-cover rule
// for event types: a type one of whose dotted names belongs to an
// announced capability is covered, the name and the name-prefixed
// segment match, and a type no segment of which belongs to an
// announced capability is not.
func TestTheCapabilityCoversItsEventTypes(t *testing.T) {
	c := &client{capabilities: map[string]json.RawMessage{
		"extension": json.RawMessage(`true`),
	}}
	cases := []struct {
		eventType string
		covered   bool
	}{
		{"session.extension", true},
		{"extension", true},
		{"extension_thing.started", true},
		{"session.extension_note.paged", true},
		{"session.extensions", false},
		{"session.extensional", false},
		{"session.run", false},
		{"session", false},
	}
	for _, testCase := range cases {
		if got := c.coveredEvent(testCase.eventType); got != testCase.covered {
			t.Errorf("coveredEvent(%q) = %v, want %v", testCase.eventType, got, testCase.covered)
		}
	}
}
