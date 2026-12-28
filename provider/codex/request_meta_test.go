package codex_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// TestTheUsageRecordDescribesTheRequest covers what the log keeps about each
// request body, so a request can be checked after the process exits.
func TestTheUsageRecordDescribesTheRequest(t *testing.T) {
	sink := pootest.NewSink()
	srv := newServer(t, reasoningTurn, completedStream)
	session, err := core.New(sessionOptions(t, srv.URL, sink))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	defer session.Close()
	if _, err := session.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	var sent []*core.RequestMeta
	for _, rec := range sink.Records() {
		if usage, ok := rec.(*core.UsageRecord); ok {
			sent = append(sent, usage.Sent)
		}
	}
	if len(sent) != 2 {
		t.Fatalf("the run wrote %d usage records, want 2", len(sent))
	}
	for i, meta := range sent {
		req := srv.request(t, i)
		items := field[[]map[string]any](t, req, "input")
		if meta == nil || meta.Items != len(items) || meta.Bytes != len(req.body) {
			t.Errorf("request %d is recorded as %+v, want %d items in %d bytes", i, meta, len(items), len(req.body))
		}
	}
}
