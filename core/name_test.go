package core_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// nameRecords returns the session.named records a sink kept, in order.
func nameRecords(t *testing.T, sink *recordingSink) []*core.SessionNamedRecord {
	t.Helper()
	var out []*core.SessionNamedRecord
	for _, rec := range namedRecords(sink.allRecords(), "session.named") {
		named, ok := rec.(*core.SessionNamedRecord)
		if !ok {
			t.Fatalf("the record %q decodes to %T, want a session name", rec.Meta().Record, rec)
		}
		out = append(out, named)
	}
	return out
}

// TestASessionNameIsRecordedAndPublished covers the name's three readers:
// the record in the log, the live state, and the event.
func TestASessionNameIsRecordedAndPublished(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, sink))

	if got := s.Name(); got != "" {
		t.Errorf("a new session is named %q, want no name", got)
	}
	if err := s.SetName(context.Background(), "  first look  "); err != nil {
		t.Fatalf("naming the session: %v", err)
	}
	if got := s.Name(); got != "first look" {
		t.Errorf("the session is named %q, want the trimmed %q", got, "first look")
	}
	if got := s.LiveState().Session.Name; got != "first look" {
		t.Errorf("the live state names the session %q, want %q", got, "first look")
	}
	records := nameRecords(t, sink)
	if len(records) != 1 || records[0].Name != "first look" {
		t.Fatalf("the sink holds %d name records, want one naming first look", len(records))
	}
	if records[0].NamedAt == "" {
		t.Error("the name record carries no time")
	}
	var renamed []core.Event
	for _, ev := range s.Events() {
		if ev.Name == core.EventSessionRenamed {
			renamed = append(renamed, ev)
		}
	}
	if len(renamed) != 1 || renamed[0].Payload["name"] != "first look" {
		t.Fatalf("the session emitted %d rename events, want one naming first look", len(renamed))
	}

	// A second name replaces the first, and the empty name clears it.
	if err := s.SetName(context.Background(), "second look"); err != nil {
		t.Fatalf("renaming the session: %v", err)
	}
	if err := s.SetName(context.Background(), ""); err != nil {
		t.Fatalf("clearing the session name: %v", err)
	}
	if got := s.Name(); got != "" {
		t.Errorf("the cleared session is named %q, want no name", got)
	}
	if got := s.LiveState().Session.Name; got != "" {
		t.Errorf("the live state still names the session %q after a clear", got)
	}
	if records := nameRecords(t, sink); len(records) != 3 {
		t.Errorf("the sink holds %d name records, want three", len(records))
	}
}

// TestASessionNameSurvivesAReload covers the restore: the latest record
// wins, and a cleared name stays cleared.
func TestASessionNameSurvivesAReload(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, sink))
	for _, name := range []string{"kept", "latest"} {
		if err := s.SetName(context.Background(), name); err != nil {
			t.Fatalf("naming the session %q: %v", name, err)
		}
	}
	restore := func() *core.Session {
		t.Helper()
		records := append([]core.Record{header("s1")}, sink.allRecords()...)
		restored, _, err := core.Restore(restoreOptions(t, pootest.NewTransport(), &recordingSink{}), records)
		if err != nil {
			t.Fatalf("restoring the session: %v", err)
		}
		t.Cleanup(func() { restored.Close() })
		return restored
	}

	restored := restore()
	if got := restored.Name(); got != "latest" {
		t.Errorf("the restored session is named %q, want the latest record's %q", got, "latest")
	}
	if got := restored.LiveState().Session.Name; got != "latest" {
		t.Errorf("the restored live state names the session %q, want %q", got, "latest")
	}

	if err := s.SetName(context.Background(), ""); err != nil {
		t.Fatalf("clearing the name: %v", err)
	}
	cleared := restore()
	if got := cleared.Name(); got != "" {
		t.Errorf("the restored session is named %q after a clear, want no name", got)
	}
	if got := cleared.LiveState().Session.Name; got != "" {
		t.Errorf("the restored live state names the session %q after a clear, want no name", got)
	}
}

// TestASessionNameRefusesBadText covers the validation: a bounded length,
// no control character, and valid UTF-8.
func TestASessionNameRefusesBadText(t *testing.T) {
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, &recordingSink{}))
	long := strings.Repeat("é", core.MaxSessionNameLen+1)
	for _, name := range []string{
		long,
		"two\nlines",
		"a\x00b",
		"bell\x07",
		"sep\u2028arator",
		string([]byte{0xff, 0xfe}),
	} {
		err := s.SetName(context.Background(), name)
		if err == nil {
			t.Errorf("the name %q was accepted", name)
			continue
		}
		var invalid *core.ErrInvalidInput
		if !errors.As(err, &invalid) {
			t.Errorf("the name %q failed with %T, want the invalid-input failure", name, err)
		}
	}
	if got := s.Name(); got != "" {
		t.Errorf("a refused name left the session named %q", got)
	}
	// The bound counts runes, so a name of the maximum length is accepted.
	if err := s.SetName(context.Background(), strings.Repeat("é", core.MaxSessionNameLen)); err != nil {
		t.Errorf("a name of the maximum length was refused: %v", err)
	}
}

// TestASessionIsNamedDuringARun covers the rename's admission: the name is
// not part of the model's context, so a run under way does not refuse it.
func TestASessionIsNamedDuringARun(t *testing.T) {
	tr := newGatedTransport(t, pootest.Turn{Text: "the answer"})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	done := make(chan struct{}, 1)
	go func() {
		defer func() { done <- struct{}{} }()
		if _, err := s.Prompt(context.Background(), "a prompt"); err != nil {
			t.Errorf("starting the run: %v", err)
			return
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Errorf("waiting for the run: %v", err)
		}
	}()
	awaitSignal(t, tr.entered, "the run to reach the model")
	if err := s.SetName(context.Background(), "mid-run"); err != nil {
		t.Fatalf("naming a running session: %v", err)
	}
	close(tr.release)
	awaitSignal(t, done, "the run to settle")
	if got := s.Name(); got != "mid-run" {
		t.Errorf("the settled session is named %q, want mid-run", got)
	}
}
