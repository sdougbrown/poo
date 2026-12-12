package conformance

import (
	"strings"
	"testing"
)

// TestDecodeEventJudgesThePayloadByItsStruct covers the typed decode:
// a payload of the right shape decodes, a value of the wrong type and
// a field the contract does not own fail, and an event type the
// contract does not know is tolerated the way the forward-compatibility
// rule says.
func TestDecodeEventJudgesThePayloadByItsStruct(t *testing.T) {
	cases := []struct {
		name    string
		line    string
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
			name: "an event type the contract does not know",
			line: `{"session_id":"s1","seq":1,"type":"session.extension","note":"hello"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := decodeEvent([]byte(testCase.line))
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
