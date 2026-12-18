package toolview

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/wire/protocol"
)

func drawn(rows []Row) string {
	var text []string
	for _, row := range rows {
		text = append(text, ansi.Strip(row.Text))
	}
	return strings.Join(text, "\n")
}

func TestCompactHeadDescribesAction(t *testing.T) {
	for _, tc := range []struct{ tool, args, want string }{
		{"bash", `{"command":"go test ./..."}`, "go test ./..."},
		{"read", `{"path":"main.go"}`, "main.go"},
		{"edit", `{"path":"main.go","old":"old","new":"new"}`, "main.go"},
		{"unknown", `{"query":"find a useful answer"}`, "find a useful answer"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			call := &Call{Tool: tc.tool, Arguments: tc.args}
			if got := call.Head(90, "* "); !strings.Contains(got, tc.want) {
				t.Fatalf("head %q missing action %q", got, tc.want)
			}
		})
	}
}

func TestExpandedGenericAndRegistryPrompts(t *testing.T) {
	for _, tc := range []struct{ name, tool, args string }{
		{"generic", "delegate", `{"agent":"horse","prompt":"Investigate the race.\nKeep the evidence."}`},
		{"direct", "avenor_spawn", `{"agent":"horse","prompt":"Investigate the race.\nKeep the evidence."}`},
		{"wrapped", "call_cli", `{"command":"avenor_spawn","args":{"agent":"horse","prompt":"Investigate the race.\nKeep the evidence."}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &Call{Tool: tc.tool, Arguments: tc.args, Text: `{"ok":true}`}
			got := drawn(call.Details(100, "* "))
			for _, want := range []string{"agent:", "horse", "prompt:", "Investigate the race.", "Keep the evidence.", "result:", "ok"} {
				if !strings.Contains(got, want) {
					t.Errorf("expanded rows missing %q:\n%s", want, got)
				}
			}
			if strings.Contains(got, `\n`) {
				t.Errorf("prompt still JSON escaped: %s", got)
			}
		})
	}
}

func TestExpandedSingleEditShowsRemovedAndAddedLines(t *testing.T) {
	call := &Call{Tool: "edit", Arguments: `{"path":"main.go","old":"before","new":"after"}`}
	got := drawn(call.Details(80, "* "))
	if !strings.Contains(got, "- before") || !strings.Contains(got, "+ after") {
		t.Fatalf("missing single edit replacement:\n%s", got)
	}
}

func TestExpandedEditShowsRemovedAndAddedLines(t *testing.T) {
	call := &Call{Tool: "edit", Arguments: `{"path":"main.go","edits":[{"old":"before\nkeep","new":"after\nkeep"},{"old":"x","new":"y","replace_all":true}]}`}
	got := drawn(call.Details(80, "* "))
	for _, want := range []string{"main.go", "edit 1: first match", "- before", "+ after", "edit 2: all matches", "- x", "+ y"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

func TestCodemodeSourceUsesSyntaxRenderer(t *testing.T) {
	var source, language string
	call := &Call{Tool: "codemode", Arguments: `{"script":"const answer = 42;"}`, Text: "42"}
	style := Style{Code: func(s, lang string) string { source, language = s, lang; return "\x1b[32m" + s + "\x1b[0m" }}
	rows := call.Details(80, "* ", style)
	if source != "const answer = 42;" || language != "javascript" {
		t.Fatalf("syntax renderer got (%q,%q)", source, language)
	}
	if got := drawn(rows); !strings.Contains(got, "script:") || !strings.Contains(got, "result:") {
		t.Fatalf("unlabelled source/result: %s", got)
	}
	if !strings.Contains(rows[2].Text, "\x1b[32m") {
		t.Fatal("syntax styling lost")
	}
}

func TestDisplayFieldsCustomizeSummaryAndExpandedLabels(t *testing.T) {
	style := Style{Displays: map[string]protocol.ToolDisplay{"delegate": {Marker: "→ ", Fields: []protocol.ToolField{{Name: "job", Label: "Assignment", Role: "summary"}, {Name: "instructions", Label: "Brief", Role: "prompt"}}}}}
	call := &Call{Tool: "delegate", Summary: "delegate work", Arguments: `{"job":"inspect renderer","instructions":"Trace all callers."}`}
	if got := call.Head(80, "* ", style); !strings.Contains(got, "→ delegate inspect renderer") {
		t.Fatalf("configured head: %s", got)
	}
	got := drawn(call.Details(80, "* ", style))
	if !strings.Contains(got, "Brief:") || !strings.Contains(got, "Trace all callers.") {
		t.Fatalf("configured detail: %s", got)
	}
}

func TestBashCaptureTruncation(t *testing.T) {
	data, err := json.Marshal(map[string]any{bash.EnvelopeReturncode: 0, bash.EnvelopeTruncated: true, bash.EnvelopeOutput: "kept prefix", bash.EnvelopeStderr: "warning"})
	if err != nil {
		t.Fatal(err)
	}
	call := &Call{Tool: "bash", Text: string(data)}
	got := drawn(call.Details(80, "* "))
	if !strings.Contains(got, "exit 0 · output truncated") || !strings.Contains(got, "kept prefix") || !strings.Contains(got, "warning") {
		t.Fatalf("capture limit missing: %s", got)
	}
}

func TestBashResultsKeepStatusStreamsAndElision(t *testing.T) {
	data, err := json.Marshal(map[string]any{
		bash.EnvelopeReturncode: 3, bash.EnvelopeTimedOut: true, bash.EnvelopeSignal: "TERM",
		bash.EnvelopeOutputHead: "first", bash.EnvelopeOutputTail: "last",
		bash.EnvelopeStderrHead: "failure detail", bash.EnvelopeStderrTail: "final error",
		bash.EnvelopeElidedChars: 125, bash.EnvelopeHint: "Read the log.",
	})
	if err != nil {
		t.Fatal(err)
	}
	call := &Call{Tool: "bash", Text: "[r1 · bash]\n" + string(data)}
	got := drawn(call.Details(100, "* "))
	for _, want := range []string{"result:", "exit 3", "timed out", "first", "last", "stderr:", "failure detail", "final error", "125 characters elided", "Read the log.", "TERM"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "returncode") || strings.Contains(got, "output_head") {
		t.Fatalf("JSON envelope shown: %s", got)
	}
}

func TestBashResultsNameSavedFiles(t *testing.T) {
	data, err := json.Marshal(map[string]any{
		bash.EnvelopeReturncode: 0, bash.EnvelopeTruncated: true,
		bash.EnvelopeOutputHead: "kept prefix",
		bash.EnvelopeOutputFile: "/tmp/poo-out.log",
		bash.EnvelopeStderrFile: "/tmp/poo-err.log",
	})
	if err != nil {
		t.Fatal(err)
	}
	call := &Call{Tool: "bash", Text: "[r1 · bash]\n" + string(data)}
	got := drawn(call.Details(100, "* "))
	for _, want := range []string{"output_file", "/tmp/poo-out.log", "stderr_file", "/tmp/poo-err.log"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

func TestPreparedSummaryAndRegistryIdentity(t *testing.T) {
	call := &Call{Tool: "read", Summary: "main.go lines 20–40", Arguments: `{"path":"main.go","offset":20,"limit":20}`}
	if got := call.Head(100, "* "); !strings.Contains(got, "lines 20–40") {
		t.Fatalf("prepared summary lost: %s", got)
	}
	call = &Call{Tool: "plugin", Arguments: `{"command":"spoof","args":{"prompt":"hello"}}`}
	if got := call.Head(100, "* "); !strings.Contains(got, "plugin") {
		t.Fatalf("tool identity spoofed: %s", got)
	}
	call = &Call{Tool: "call_cli", Summary: `delegate { "prompt": "escaped\\ntext" }`, Arguments: `{"command":"delegate","args":{"agent":"horse"}}`}
	if got := call.Head(100, "* "); strings.ContainsAny(got, "{}") || !strings.Contains(got, "delegate horse") {
		t.Fatalf("raw registry summary: %s", got)
	}
}

func TestInputPreservesIntegerPrecisionAndSanitizesLabels(t *testing.T) {
	call := &Call{Tool: "lookup", Arguments: `{"id":9007199254740993,"evil\u001b[2Jlabel":"value"}`}
	got := drawn(call.Details(100, "* "))
	if !strings.Contains(got, "9007199254740993") {
		t.Fatalf("integer changed: %s", got)
	}
	if strings.ContainsAny(got, "\x1b\x00\r") {
		t.Fatalf("unsafe label: %q", got)
	}
}

func TestExpandedInputShowsLoadingAndFailureNotices(t *testing.T) {
	var calls Calls
	call, _ := calls.Add(protocol.HistoryItem{Type: "tool_call", Tool: "delegate", RunID: "run", Handle: "call", Text: `{"prompt":"preview …`, ElidedChars: 200})
	if _, ok := call.BeginInput("session"); !ok {
		t.Fatal("capped input lookup did not start")
	}
	if got := drawn(call.Details(100, "* ")); !strings.Contains(got, "Loading full input…") {
		t.Fatalf("missing loading notice: %s", got)
	}
	call.FinishInput("", errors.New("offline"))
	if got := drawn(call.Details(100, "* ")); !strings.Contains(got, "Full input unavailable. Reopen to retry.") {
		t.Fatalf("missing failure notice: %s", got)
	}
	call.FinishInput(`{"prompt":"complete instructions"}`, nil)
	got := drawn(call.Details(100, "* "))
	if strings.Contains(got, "unavailable") || strings.Contains(got, "Loading") || !strings.Contains(got, "complete instructions") {
		t.Fatalf("full input not rendered: %s", got)
	}
}

func TestSemanticRowsAreSafeAndFitNarrowWidths(t *testing.T) {
	call := &Call{Tool: "bash\x1b[2J", Arguments: `{"command":"echo \u001b[2Junsafe\t界界界界界"}`, Text: "bad\x1b[2J\rresult\x00"}
	for _, width := range []int{1, 2, 4, 9, 20} {
		for _, row := range call.Details(width, "* ") {
			if ansi.StringWidth(row.Text) > width {
				t.Errorf("width %d overflow %q", width, row.Text)
			}
			if strings.ContainsAny(row.Text, "\x1b\r\x00") {
				t.Errorf("unsafe row %q", row.Text)
			}
		}
	}
}
