package wire

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestLiveStateOfMatchesCoreJSON(t *testing.T) {
	inputTokens := 1234
	lastReqInput := 900
	lastReqCache := 300
	src := core.LiveState{
		Session: core.LiveSession{
			ID:         "sess-1",
			Mode:       "durable",
			WorkingDir: "/work",
			RecordsDir: "/records",
		},
		Admission:       "running",
		InterruptedRuns: []string{"r0"},
		// The focus is what the footer's branch is read for, so a state the
		// mirror carries without it would pass the test with the mapper
		// deleted.
		Focus: &core.LiveFocus{Root: "/work/_wt/feature", Linked: true},
		Run: &core.LiveRun{
			ID:    "r1",
			Phase: "tool",
		},
		Asks: map[string]core.LiveAsk{
			"ask-1": {
				Tool:     "bash",
				Action:   "run",
				Summary:  "run ls",
				Class:    "write",
				Deadline: "2026-01-01T00:00:10Z",
			},
		},
		Calls: map[string]core.LiveCall{
			"c1": {
				Tool:     "bash",
				Eligible: true,
				Live:     true,
			},
		},
		Jobs: map[string]core.LiveJob{
			"j1": {
				Tool:      "bash",
				Handle:    "c1",
				RunID:     "r1",
				StartedAt: "2026-01-01T00:00:01Z",
				Status:    "running",
			},
		},
		Results: map[string]core.LiveResult{
			"res-1": {
				OriginKind: "job",
				Origin:     "j1",
				State:      "pending",
			},
		},
		ResultsTruncated: 2,
		Feeds: map[string]core.LiveFeed{
			"feed:inbox": {
				Name:         "inbox",
				Scope:        nil,
				Kind:         "state",
				Target:       nil,
				Status:       "running",
				Attempt:      2,
				RestartAt:    "2026-01-01T00:00:20Z",
				LastError:    "boom",
				ValueRefused: "too_large",
				Value:        json.RawMessage(`{"count":3}`),
				ValueRev:     4,
				ValueAt:      "2026-01-01T00:00:05Z",
			},
			"feed:watch": {
				Name:     "watch",
				Scope:    map[string]string{"k": "v"},
				Kind:     "messages",
				Target:   []string{"model"},
				Status:   "running",
				Attempt:  1,
				ValueRev: 1,
			},
		},
		FeedsTruncated: 2,
		Model: core.LiveModel{
			Chat:            "chat-model",
			Reasoning:       "high",
			ReasoningMode:   "effort",
			ReasoningLevels: []string{"low", "high"},
			ContextLimit:    32000,
			InputLimit:      24000,
			MaxOutput:       4000,
		},
		Context: core.LiveContext{
			InputTokens: &inputTokens,
			Limit:       24000,
			Estimated:   true,
		},
		Usage: core.LiveUsage{
			Input:     1500,
			Output:    400,
			CacheRead: 350,
		},
		LastRequest: &core.LiveLastRequest{
			Input:     &lastReqInput,
			CacheRead: &lastReqCache,
		},
		Compaction: &core.LiveCompaction{
			At:           "2026-01-01T00:00:02Z",
			Strategy:     "summary",
			TokensBefore: 10000,
			TokensAfter:  2000,
		},
		Asides: []core.LiveAside{{}},
		Rev:    7,
	}

	gotBytes, err := json.Marshal(LiveStateOf(src))
	if err != nil {
		t.Fatalf("marshaling LiveStateOf(src): %v", err)
	}
	wantBytes, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("marshaling core LiveState: %v", err)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("LiveStateOf JSON differs from core LiveState JSON:\ngot:  %s\nwant: %s",
			string(gotBytes), string(wantBytes))
	}
}
