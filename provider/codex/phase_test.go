package codex_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// phasedTurn is the stream of a turn that wrote a preamble and an answer as
// two messages, then called a tool.
func phasedTurn() string {
	return frame(`{"type":"response.output_item.done","output_index":0,"item":`+reasoningItem+`}`) +
		frame(`{"type":"response.output_text.delta","output_index":1,"delta":"looking"}`) +
		frame(`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","phase":"commentary","content":[{"type":"output_text","text":"looking"}]}}`) +
		frame(`{"type":"response.output_item.done","output_index":2,"item":{"type":"message","phase":"final_answer","content":[{"type":"output_text","text":"done – ok"}]}}`) +
		frame(`{"type":"response.output_item.added","output_index":3,"item":{"type":"function_call","call_id":"call_1","name":"echo"}}`) +
		frame(`{"type":"response.function_call_arguments.delta","output_index":3,"delta":"{}"}`) +
		frame(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":30,"output_tokens":5}}}`)
}

const (
	commentaryItem = `{"type":"message","role":"assistant","id":"msg_poo_0","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"looking","annotations":[]}]}`
	answerItem     = `{"type":"message","role":"assistant","id":"msg_poo_1","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"done – ok","annotations":[]}]}`
)

// TestAssistantPhaseSurvivesReplay covers the phase of each assistant
// message, in the run that received it and in a session rebuilt from the
// records.
func TestAssistantPhaseSurvivesReplay(t *testing.T) {
	sink := pootest.NewSink()
	srv := newServer(t, phasedTurn(), completedStream)
	session, err := core.New(sessionOptions(t, srv.URL, sink))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	if _, err := session.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	resumed := newServer(t, completedStream)
	records := append([]core.Record{sessionHeader()}, sink.Records()...)
	restored, _, err := core.Restore(sessionOptions(t, resumed.URL, pootest.NewSink()), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	defer restored.Close()
	if _, err := restored.Prompt(context.Background(), "and then?"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := restored.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	for name, req := range map[string]captured{"live": srv.request(t, 1), "restored": resumed.request(t, 0)} {
		input := field[[]map[string]any](t, req, "input")
		if len(input) < 5 {
			t.Fatalf("%s: the request carries %d items: %s", name, len(input), req.body)
		}
		expectJSON(t, input[2], commentaryItem)
		expectJSON(t, input[3], answerItem)
	}
}

// replayedMessages sends a turn's stream through a session and returns the
// assistant message items the next request carries.
func replayedMessages(t *testing.T, stream string) []map[string]any {
	t.Helper()
	srv := newServer(t, stream, completedStream)
	session, err := core.New(sessionOptions(t, srv.URL, nil))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	for _, prompt := range []string{"do the thing", "and then?"} {
		if _, err := session.Prompt(context.Background(), prompt); err != nil {
			t.Fatalf("starting the run: %v", err)
		}
		if _, err := session.Wait(context.Background()); err != nil {
			t.Fatalf("waiting for the run: %v", err)
		}
	}
	last := srv.request(t, srv.count()-1)
	var out []map[string]any
	for _, item := range field[[]map[string]any](t, last, "input") {
		if item["role"] == "assistant" {
			out = append(out, item)
		}
	}
	return out
}

// TestPhaseStaysWithItsOwnMessage covers a message the stream never finished:
// it goes back with no phase, whether the response ended or broke, and a
// finished message keeps its own.
func TestPhaseStaysWithItsOwnMessage(t *testing.T) {
	delta := func(index, text string) string {
		return frame(`{"type":"response.output_text.delta","output_index":` + index + `,"delta":"` + text + `"}`)
	}
	finished := func(index, phase string) string {
		return frame(`{"type":"response.output_item.done","output_index":` + index + `,"item":{"type":"message","phase":"` + phase + `"}}`)
	}
	for name, tc := range map[string]struct {
		stream string
		phases []any
	}{
		"skipped completion": {
			delta("0", "looking") + delta("1", "done") + finished("1", "final_answer") +
				frame(`{"type":"response.completed","response":{"status":"completed"}}`),
			[]any{nil, "final_answer"},
		},
		"broken stream": {
			delta("0", "looking") + finished("0", "commentary") + delta("1", "done"),
			[]any{"commentary", nil},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := replayedMessages(t, tc.stream)
			if len(got) < len(tc.phases) {
				t.Fatalf("the request replays %v", got)
			}
			for i, want := range tc.phases {
				if got[i]["phase"] != want {
					t.Errorf("message %d replays with phase %v, want %v: %v", i, got[i]["phase"], want, got)
				}
			}
		})
	}
}
