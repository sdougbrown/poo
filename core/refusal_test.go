package core_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestARefusalSettlesAsARefusalWithoutRetrying covers the provider's refusal:
// the endpoint declined the request, so the run records that reason and does
// not ask the same prompt again.
func TestARefusalSettlesAsARefusalWithoutRetrying(t *testing.T) {
	tr := scripted([]fakeResponse{{
		text:   "I can't help with that.",
		finish: core.FinishRefusal,
	}})
	s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{}))

	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	if res.Reason != core.ReasonRefusal {
		t.Errorf("the run settled %q, want %q", res.Reason, core.ReasonRefusal)
	}
	if res.Detail.Source != "refusal" {
		t.Errorf("the settle source is %q, want refusal", res.Detail.Source)
	}
	if got := len(tr.Requests()); got != 1 {
		t.Errorf("the run made %d requests, want 1: a refusal is not retried", got)
	}
	if got := core.ExitCode(res.Reason); got != 16 {
		t.Errorf("the exit code is %d, want 16", got)
	}
}
