package chat

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// parse runs the parser over a text and returns the tool calls and the
// prose it found.
func parse(t *testing.T, mode, text string) (calls []core.ToolCallDelta, prose string) {
	t.Helper()
	p := NewParser(mode, "")
	var events []core.StreamItem
	events = append(events, p.Feed(text)...)
	events = append(events, p.Flush()...)
	for _, ev := range events {
		switch ev.Kind {
		case "tool_call":
			calls = append(calls, *ev.ToolCall)
		case "delta":
			prose += ev.Delta.Text
		}
	}
	return calls, prose
}

// wantCall is the expected shape of a parsed call.
type wantCall struct {
	name string
	args string
}

func checkCalls(t *testing.T, got []core.ToolCallDelta, want []wantCall) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("the parser found %d calls, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Name != w.name {
			t.Errorf("call %d is %q, want %q", i, got[i].Name, w.name)
		}
		// The arguments keep the model's own formatting, so they are
		// compared as JSON rather than as text.
		var gotArgs, wantArgs any
		if err := json.Unmarshal(got[i].Arguments, &gotArgs); err != nil {
			t.Errorf("call %d has unparseable arguments %s: %v", i, got[i].Arguments, err)
			continue
		}
		if err := json.Unmarshal([]byte(w.args), &wantArgs); err != nil {
			t.Fatalf("the expected arguments are not valid JSON: %v", err)
		}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Errorf("call %d has arguments %s, want %s", i, got[i].Arguments, w.args)
		}
		if !got[i].Complete {
			t.Errorf("call %d is not marked complete", i)
		}
	}
}

func TestTheHermesFormatIsParsed(t *testing.T) {
	text := `I will list the files.
<tool_call>{"name": "bash", "arguments": {"command": "ls -la"}}</tool_call>
That shows everything.`

	calls, prose := parse(t, "text", text)
	checkCalls(t, calls, []wantCall{{name: "bash", args: `{"command":"ls -la"}`}})
	// The newlines around the call belong to the prose.
	if prose != "I will list the files.\n\nThat shows everything." {
		t.Errorf("the prose is %q, want the text around the call", prose)
	}
}

func TestTheQwenXMLFormatIsParsed(t *testing.T) {
	text := `<tool_call>
<name>read</name>
<arguments>{"path": "main.go", "offset": 10}</arguments>
</tool_call>`

	calls, prose := parse(t, "text", text)
	checkCalls(t, calls, []wantCall{{name: "read", args: `{"path":"main.go","offset":10}`}})
	if prose != "" {
		t.Errorf("the prose is %q, want none", prose)
	}
}

func TestTheBareJSONFormatIsParsed(t *testing.T) {
	text := `{"name": "bash", "arguments": {"command": "pwd"}}`

	calls, prose := parse(t, "text", text)
	checkCalls(t, calls, []wantCall{{name: "bash", args: `{"command":"pwd"}`}})
	if prose != "" {
		t.Errorf("the prose is %q, want none", prose)
	}
}

func TestTheFencedJSONFormatIsParsed(t *testing.T) {
	text := "Here is the call:\n```json\n{\"name\": \"read\", \"arguments\": {\"path\": \"a.txt\"}}\n```\nDone."

	calls, prose := parse(t, "text", text)
	checkCalls(t, calls, []wantCall{{name: "read", args: `{"path":"a.txt"}`}})
	if prose != "Here is the call:\n\nDone." {
		t.Errorf("the prose is %q, want the text around the fence", prose)
	}
}

func TestAMalformedCallIsLeftAsProse(t *testing.T) {
	// The body is not valid JSON, so the block is not a call.
	text := `<tool_call>{"name": "bash", "arguments": }</tool_call>`

	calls, prose := parse(t, "text", text)
	if len(calls) != 0 {
		t.Errorf("the parser found %d calls, want none", len(calls))
	}
	if prose == "" {
		t.Error("the malformed call was dropped instead of shown as prose")
	}
}

func TestACallWithoutANameIsNotACall(t *testing.T) {
	text := `<tool_call>{"arguments": {"command": "ls"}}</tool_call>`

	calls, _ := parse(t, "text", text)
	if len(calls) != 0 {
		t.Errorf("the parser found %d calls, want none", len(calls))
	}
}

// A parser whose mode does not read text stays silent, and the reader emits the
// raw content itself.
func TestTheNativeModeEmitsNothing(t *testing.T) {
	text := `<tool_call>{"name": "bash", "arguments": {"command": "ls"}}</tool_call>`

	calls, prose := parse(t, "native", text)
	if len(calls) != 0 {
		t.Errorf("the native mode found %d calls, want none", len(calls))
	}
	if prose != "" {
		t.Errorf("the native mode emitted %q, want nothing", prose)
	}
}

func TestACallSplitAcrossChunksIsStillFound(t *testing.T) {
	p := NewParser("text", "")

	var events []core.StreamItem
	events = append(events, p.Feed("<tool_call>{\"name\": \"bash\", ")...)
	events = append(events, p.Feed("\"arguments\": {\"command\": \"ls\"}}</tool_call>")...)
	events = append(events, p.Flush()...)

	var calls []core.ToolCallDelta
	for _, ev := range events {
		if ev.Kind == "tool_call" {
			calls = append(calls, *ev.ToolCall)
		}
	}
	checkCalls(t, calls, []wantCall{{name: "bash", args: `{"command":"ls"}`}})
}

// A call whose text arrives in many small chunks is still one call. The
// closing marker can straddle two chunks, and the body is accumulated
// across all of them.
func TestACallSplitAcrossManySmallChunksIsStillFound(t *testing.T) {
	text := `Here is the plan.
<tool_call>{"name": "bash", "arguments": {"command": "ls -R"}}</tool_call>
That is all.`

	for _, size := range []int{1, 2, 3, 5, 7, 11, 13} {
		p := NewParser("text", "")
		var calls []core.ToolCallDelta
		for i := 0; i < len(text); i += size {
			end := i + size
			if end > len(text) {
				end = len(text)
			}
			for _, ev := range p.Feed(text[i:end]) {
				if ev.Kind == "tool_call" {
					calls = append(calls, *ev.ToolCall)
				}
			}
		}
		for _, ev := range p.Flush() {
			if ev.Kind == "tool_call" {
				calls = append(calls, *ev.ToolCall)
			}
		}
		checkCalls(t, calls, []wantCall{{name: "bash", args: `{"command":"ls -R"}`}})
	}
}

// A bare JSON call whose text arrives in chunks is still one call.
func TestABareJSONCallSplitAcrossChunksIsStillFound(t *testing.T) {
	text := "Thinking about it.\n{\"name\": \"read\", \"arguments\": {\"path\": \"a.txt\"}}\nDone."

	for _, size := range []int{1, 3, 7, 11} {
		p := NewParser("text", "")
		var calls []core.ToolCallDelta
		for i := 0; i < len(text); i += size {
			end := i + size
			if end > len(text) {
				end = len(text)
			}
			for _, ev := range p.Feed(text[i:end]) {
				if ev.Kind == "tool_call" {
					calls = append(calls, *ev.ToolCall)
				}
			}
		}
		for _, ev := range p.Flush() {
			if ev.Kind == "tool_call" {
				calls = append(calls, *ev.ToolCall)
			}
		}
		checkCalls(t, calls, []wantCall{{name: "read", args: `{"path":"a.txt"}`}})
	}
}

// The prose around a call survives the chunking, and the call's own text
// does not end up in it.
func TestTheProseSurvivesTheChunking(t *testing.T) {
	text := "Before the call.\n<tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"ls\"}}</tool_call>\nAfter the call."

	p := NewParser("text", "")
	prose := ""
	for i := 0; i < len(text); i += 5 {
		end := i + 5
		if end > len(text) {
			end = len(text)
		}
		for _, ev := range p.Feed(text[i:end]) {
			if ev.Kind == "delta" {
				prose += ev.Delta.Text
			}
		}
	}
	for _, ev := range p.Flush() {
		if ev.Kind == "delta" {
			prose += ev.Delta.Text
		}
	}
	if strings.Contains(prose, "tool_call") {
		t.Errorf("the prose holds the call's markup: %q", prose)
	}
	if !strings.Contains(prose, "Before the call.") || !strings.Contains(prose, "After the call.") {
		t.Errorf("the prose is %q, want the text around the call", prose)
	}
}

func TestACallWithoutAClosingTagIsStillFound(t *testing.T) {
	p := NewParser("text", "")

	var events []core.StreamItem
	events = append(events, p.Feed(`<tool_call>{"name": "bash", "arguments": {"command": "ls"}}`)...)
	events = append(events, p.Flush()...)

	var calls []core.ToolCallDelta
	for _, ev := range events {
		if ev.Kind == "tool_call" {
			calls = append(calls, *ev.ToolCall)
		}
	}
	checkCalls(t, calls, []wantCall{{name: "bash", args: `{"command":"ls"}`}})
}

func TestSeveralCallsAreFoundInOrder(t *testing.T) {
	text := `<tool_call>{"name": "bash", "arguments": {"command": "one"}}</tool_call>
<tool_call>{"name": "read", "arguments": {"path": "a.txt"}}</tool_call>`

	calls, _ := parse(t, "text", text)
	checkCalls(t, calls, []wantCall{
		{name: "bash", args: `{"command":"one"}`},
		{name: "read", args: `{"path":"a.txt"}`},
	})
}

func TestProseWithABraceIsNotACall(t *testing.T) {
	text := "The value is {not json} and it stays prose."

	calls, prose := parse(t, "text", text)
	if len(calls) != 0 {
		t.Errorf("the parser found %d calls, want none", len(calls))
	}
	if prose != text {
		t.Errorf("the prose is %q, want the whole text", prose)
	}
}

func TestAnInlineObjectSplitAcrossChunksStaysProse(t *testing.T) {
	// The prose before the object does not end in a newline, so the
	// object does not start a line, wherever the chunk boundary falls.
	p := NewParser("text", "")
	var events []core.StreamItem
	events = append(events, p.Feed("use ")...)
	events = append(events, p.Feed(`{"name":"bash","arguments":{"command":"ls"}} now`)...)
	events = append(events, p.Flush()...)
	var prose string
	for _, ev := range events {
		switch ev.Kind {
		case "tool_call":
			t.Errorf("an inline object was parsed as a call: %+v", ev.ToolCall)
		case "delta":
			prose += ev.Delta.Text
		}
	}
	if want := `use {"name":"bash","arguments":{"command":"ls"}} now`; prose != want {
		t.Errorf("the prose is %q, want %q", prose, want)
	}
}

func TestAnObjectAfterANewlineInAnEarlierChunkIsStillACall(t *testing.T) {
	p := NewParser("text", "")
	var calls int
	for _, chunk := range []string{"ok\n", `{"name":"bash","arguments":{"command":"ls"}}` + "\n"} {
		for _, ev := range p.Feed(chunk) {
			if ev.Kind == "tool_call" {
				calls++
			}
		}
	}
	for _, ev := range p.Flush() {
		if ev.Kind == "tool_call" {
			calls++
		}
	}
	if calls != 1 {
		t.Errorf("found %d calls, want 1", calls)
	}
}
