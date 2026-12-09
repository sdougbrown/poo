package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/contexttrim"
	"github.com/sdougbrown/poo/tool/history"
)

type trimLogTool struct{ recordingTool }

func (*trimLogTool) Call(context.Context, poo.Prepared, poo.ToolEnv) (poo.ToolResult, error) {
	return poo.ToolResult{Text: strings.Repeat("OMIT_FROM_VIEW ", 40) + "\nKEEP_THIS\nRECALL_THIS"}, nil
}

func TestContextTrimProjectsTheNextRequestAndRetainsTheResult(t *testing.T) {
	ctx := context.Background()
	tr := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "probe"}}},
		pootest.Turn{Calls: []pootest.Call{{Name: "context_trim", Arguments: json.RawMessage(`{"handle":"r1","keep_lines":[[2,2]]}`)}}},
		pootest.Turn{Calls: []pootest.Call{{Name: "history", Arguments: json.RawMessage(`{"handle":"r1","lines":[3,3]}`)}}},
		pootest.Turn{Calls: []pootest.Call{{Name: "context_trim", Arguments: json.RawMessage(`{"handle":"r1"}`)}}},
		pootest.Turn{Text: "done"},
	)
	sink := readSink{pootest.NewSink()}
	opts := poo.Options{Transport: tr, Tools: map[string]poo.Tool{"probe": &trimLogTool{}, "context_trim": contexttrim.Tool{}, "history": history.New()}, ToolOrder: []string{"probe", "context_trim", "history"}, Sink: sink, Model: poo.ModelInfo{ModelID: "test", ContextLimit: 20000}}
	s, err := poo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Prompt(ctx, "trim a log"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	req := tr.Requests()
	if len(req) != 5 {
		t.Fatalf("got %d requests, want 5", len(req))
	}
	flatten := func(r poo.ChatRequest) string {
		var b strings.Builder
		for _, m := range r.Messages {
			for _, block := range m.Content {
				b.WriteString(block.Text)
			}
		}
		return b.String()
	}
	if !strings.Contains(flatten(req[1]), "OMIT_FROM_VIEW") {
		t.Fatal("the first log observation was missing")
	}
	next := flatten(req[2])
	if strings.Contains(next, "OMIT_FROM_VIEW") || strings.Contains(next, "RECALL_THIS") || !strings.Contains(next, "KEEP_THIS") || !strings.Contains(next, "recall original") {
		t.Fatalf("unexpected projected request: %s", next)
	}
	if !strings.Contains(flatten(req[3]), "RECALL_THIS") {
		t.Fatal("history did not recall the omitted line")
	}
	if !strings.Contains(flatten(req[4]), "not from the previous model turn") {
		t.Fatal("trim accepted a stale result")
	}
	records := sink.Records()
	if len(compactionRecordsFromTrimTest(records)) != 1 {
		t.Fatal("missing durable projection record")
	}
	restoredTr := pootest.NewTransport(pootest.Turn{Text: "still done"})
	opts.Transport = restoredTr
	created := &poo.SessionCreatedRecord{
		RecordMeta:      poo.NewRecordMeta("session.created"),
		SessionMetadata: poo.SessionMetadata{Format: poo.FormatVersion, SessionID: "trim-test"},
	}
	restored, _, err := poo.Restore(opts, append([]poo.Record{created}, records...))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if _, err := restored.Prompt(ctx, "resume"); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	resumed := flatten(restoredTr.Requests()[0])
	if strings.Contains(resumed, "OMIT_FROM_VIEW") || !strings.Contains(resumed, "KEEP_THIS") {
		t.Fatalf("trim did not survive restore: %s", resumed)
	}
}

func compactionRecordsFromTrimTest(records []poo.Record) []*poo.CompactionRecord {
	var out []*poo.CompactionRecord
	for _, rec := range records {
		if r, ok := rec.(*poo.CompactionRecord); ok {
			out = append(out, r)
		}
	}
	return out
}
