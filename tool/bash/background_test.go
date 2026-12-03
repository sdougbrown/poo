package bash_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestTheToolMayRunInTheBackground covers the job rule: the
// bash tool declares that the model may ask for a background call.
//
// The tool's own schema must not define the reserved argument: the core
// would not know whether the model meant the tool's argument or its
// own.
func TestTheToolMayRunInTheBackground(t *testing.T) {
	tool := bash.New()
	spec := tool.Spec()
	if spec.Background != poo.BackgroundAllowed {
		t.Errorf("the background mode is %q, want %q", spec.Background, poo.BackgroundAllowed)
	}
	if strings.Contains(string(spec.Schema), `"background"`) {
		t.Errorf("the schema defines the reserved argument: %s", spec.Schema)
	}
}

// TestEndsInBackground covers the shared detection the wake tool calls:
// the last statement's background flag, with a syntax error treated as
// not backgrounded.
func TestEndsInBackground(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    bool
	}{
		{"echo hi", false},
		{"echo hi &", true},
		{"echo hi && echo bye", false},
		{"sleep 1 ; echo done &", true},
		{"echo 'unterminated", false},
	} {
		if got := bash.EndsInBackground(tt.command); got != tt.want {
			t.Errorf("EndsInBackground(%q) = %v, want %v", tt.command, got, tt.want)
		}
	}
}
