package wire

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestLiveStateOfMatchesCoreJSON(t *testing.T) {
	inputTokens := 1234
	lastReqInput := 900
	lastReqCache := 300
	src := poo.LiveState{
		Session: poo.LiveSession{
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
		Focus: &poo.LiveFocus{Root: "/work/_wt/feature", Linked: true},
		Run: &poo.LiveRun{
			ID:    "r1",
			Phase: "tool",
		},
		Asks: map[string]poo.LiveAsk{
			"ask-1": {
				Tool:     "bash",
				Summary:  "run ls",
				Class:    "write",
				Deadline: "2026-01-01T00:00:10Z",
			},
		},
		Calls: map[string]poo.LiveCall{
			"c1": {
				Tool:     "bash",
				Eligible: true,
				Live:     true,
			},
		},
		Jobs: map[string]poo.LiveJob{
			"j1": {
				Tool:      "bash",
				Handle:    "c1",
				RunID:     "r1",
				StartedAt: "2026-01-01T00:00:01Z",
				Status:    "running",
			},
		},
		Results: map[string]poo.LiveResult{
			"res-1": {
				OriginKind: "job",
				Origin:     "j1",
				State:      "pending",
			},
		},
		ResultsTruncated: 2,
		Feeds: map[string]poo.LiveFeed{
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
		Model: poo.LiveModel{
			Chat:            "chat-model",
			Reasoning:       "high",
			ReasoningMode:   "effort",
			ReasoningLevels: []string{"low", "high"},
			ContextLimit:    32000,
			InputLimit:      24000,
			MaxOutput:       4000,
		},
		Context: poo.LiveContext{
			InputTokens: &inputTokens,
			Limit:       24000,
			Estimated:   true,
		},
		Usage: poo.LiveUsage{
			Input:     1500,
			Output:    400,
			CacheRead: 350,
		},
		LastRequest: &poo.LiveLastRequest{
			Input:     &lastReqInput,
			CacheRead: &lastReqCache,
		},
		Compaction: &poo.LiveCompaction{
			At:           "2026-01-01T00:00:02Z",
			Strategy:     "summary",
			TokensBefore: 10000,
			TokensAfter:  2000,
		},
		Asides: []poo.LiveAside{{}},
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
