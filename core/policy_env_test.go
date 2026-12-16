package core_test

import (
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestTheSessionHandsItsPolicyToToolEnv covers the seam tools use to
// consult a policy decision without an ask: the session puts its policy
// slot on the ToolEnv every tool call receives.
func TestTheSessionHandsItsPolicyToToolEnv(t *testing.T) {
	tool := &echoTool{result: "ok"}
	policy := &recordingBeforeTool{name: "policy", decision: core.Allow()}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "done"},
	})
	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Policy = policy
	s := newTestSession(t, opts)

	runSession(t, s, "start")

	envs := tool.Envs()
	if len(envs) != 1 {
		t.Fatalf("the tool ran %d time(s), want 1", len(envs))
	}
	if envs[0].Policy == nil {
		t.Fatal("the tool environment carries no policy slot")
	}
	if _, ok := envs[0].Policy.(*recordingBeforeTool); !ok {
		t.Errorf("the tool environment policy is %T, want the session's policy", envs[0].Policy)
	}
}
