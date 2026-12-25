package core_test

import (
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The v1 exit-code table: the codes the poo run CLI reports, one per
// settle reason, with 1 for anything unheard of so a bug never reports
// success.
func TestExitCodeMapsTheV1Table(t *testing.T) {
	cases := []struct {
		reason core.Reason
		want   int
	}{
		{core.ReasonEndTurn, 0},
		{core.ReasonMaxTurns, 11},
		{core.ReasonContextExhausted, 13},
		{core.ReasonProviderError, 20},
		{core.ReasonCancelled, 130},
		{core.Reason("unheard_of"), 1},
	}
	for _, c := range cases {
		if got := core.ExitCode(c.reason); got != c.want {
			t.Errorf("ExitCode(%q) is %d, want %d", c.reason, got, c.want)
		}
	}
}

// TestTheProtocolSettleReasonMatchesTheCore pins the truncation reason's
// two copies to each other: the client shows the warning under a settle
// it reads from the wire, so a core reason the wire spells differently is
// a warning that never appears.
//
// The core may not import wire/protocol, which the dependency rules hold
// the core to, so the two literals are kept apart and this test is what
// keeps them together.
func TestTheProtocolSettleReasonMatchesTheCore(t *testing.T) {
	for _, pair := range []struct {
		core     core.Reason
		protocol string
	}{
		{core.ReasonOutputTruncated, protocol.ReasonOutputTruncated},
		{core.ReasonStoreError, protocol.ReasonStoreError},
		{core.ReasonHookError, protocol.ReasonHookError},
		{core.ReasonToolFatal, protocol.ReasonToolFatal},
	} {
		if string(pair.core) != pair.protocol {
			t.Errorf("the core's reason is %q, the protocol's is %q",
				pair.core, pair.protocol)
		}
	}
}
