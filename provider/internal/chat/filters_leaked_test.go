package chat

import (
	"strings"
	"testing"
)

// feedLeaked runs a text through a filter, as a stream with the given
// split points, and returns the text and the errors it produced.
func feedLeaked(t *testing.T, f TextFilter, pieces []string) (string, []string) {
	t.Helper()
	var text strings.Builder
	var errs []string
	for _, piece := range pieces {
		for _, ev := range f.Feed(piece) {
			switch {
			case ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "text":
				text.WriteString(ev.Delta.Text)
			case ev.Kind == "error" && ev.Error != nil:
				errs = append(errs, ev.Error.Message)
			default:
				t.Fatalf("the filter produced %+v, want text or an error", ev)
			}
		}
	}
	for _, ev := range f.Flush() {
		switch {
		case ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "text":
			text.WriteString(ev.Delta.Text)
		case ev.Kind == "error" && ev.Error != nil:
			errs = append(errs, ev.Error.Message)
		default:
			t.Fatalf("the flush produced %+v, want text or an error", ev)
		}
	}
	return text.String(), errs
}

// TestALeakedCallKeepsItsProse covers the prose around the markup: the
// words the model wrote outside its serializer's tokens survive, and the
// tokens and their payload go.
func TestALeakedCallKeepsItsProse(t *testing.T) {
	f := NewLeakedMarkupFilter()
	text, errs := feedLeaked(t, f, []string{
		"Re-run the test. <|SQML| invoke>name=\"bash\"</|SQML| invoke> Done.",
	})
	if text != "Re-run the test.  Done." {
		t.Errorf("the text is %q, want the prose alone", text)
	}
	if len(errs) != 1 {
		t.Fatalf("the filter noted %d errors, want one", len(errs))
	}
}

// TestALeakedCallSurvivesSplitDeltas covers a marker that arrives split
// over deltas: the tokens still go, the prose before the token stays,
// and no token debris reaches the prose.
func TestALeakedCallSurvivesSplitDeltas(t *testing.T) {
	for _, pieces := range [][]string{
		{"<|", "SQML| invoke>x</|SQML", "| invoke>after"},
		{"a <|SQML| param", `eter name="command">ls</|SQML| param`, "eter> b"},
	} {
		f := NewLeakedMarkupFilter()
		text, errs := feedLeaked(t, f, pieces)
		if strings.Contains(text, "SQML") || strings.Contains(text, "eter") {
			t.Errorf("the text %q holds token debris", text)
		}
		if len(errs) != 1 {
			t.Errorf("the filter noted %d errors, want one", len(errs))
		}
	}
}

// TestALeakedCallKeepsProseWithABracket covers prose that compares with
// a less-than: the stray bracket is the model's own, and the token is
// read from the bracket before its marker.
func TestALeakedCallKeepsProseWithABracket(t *testing.T) {
	f := NewLeakedMarkupFilter()
	text, errs := feedLeaked(t, f, []string{
		"if n < m then <|SQML| invoke>name=\"bash\"</|SQML| invoke> done",
	})
	if text != "if n < m then  done" {
		t.Errorf("the text is %q, want the prose with its bracket kept", text)
	}
	if len(errs) != 1 {
		t.Fatalf("the filter noted %d errors, want one", len(errs))
	}
}

// TestALeakedCallPayloadIsDropped covers the text an open token holds:
// it is the call's payload rather than the model's prose, so it goes
// with the tokens.
func TestALeakedCallPayloadIsDropped(t *testing.T) {
	f := NewLeakedMarkupFilter()
	text, _ := feedLeaked(t, f, []string{
		`<|SQML| parameter name="description">Vet the tree</|SQML| parameter> `,
		`<|SQML| parameter name="timeout">300000</|SQML| parameter>`,
	})
	if strings.Contains(text, "Vet") || strings.Contains(text, "300000") {
		t.Errorf("the text %q holds the call's payload", text)
	}
}

// TestALeakedCallWithoutItsCloseIsDropped covers a token whose close
// never arrives: at the flush it and what follow it are markup all the
// same.
func TestALeakedCallWithoutItsCloseIsDropped(t *testing.T) {
	f := NewLeakedMarkupFilter()
	text, errs := feedLeaked(t, f, []string{"prose <|SQML| invoke>trailing"})
	if text != "prose " && strings.TrimSpace(text) != "prose" {
		t.Errorf("the text is %q, want the prose alone", text)
	}
	if len(errs) != 1 {
		t.Fatalf("the filter noted %d errors, want one", len(errs))
	}
}

// TestALeakedCallIsNotedOnce covers a stream that leaks twice: the note
// is the one fact the model reads, so it is sent once.
func TestALeakedCallIsNotedOnce(t *testing.T) {
	f := NewLeakedMarkupFilter()
	_, errs := feedLeaked(t, f, []string{
		"<|SQML| invoke>a</|SQML| invoke>",
		"<|SQML| invoke>b</|SQML| invoke>",
	})
	if len(errs) != 1 {
		t.Fatalf("the filter noted %d errors, want one", len(errs))
	}
}
