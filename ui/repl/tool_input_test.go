package repl

import (
	"fmt"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
	"strings"
	"testing"

	"github.com/chubin/vt10x"
)

func TestInspectionLoadsFullInputOnDemandLiveAndReplay(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%t", replay), func(t *testing.T) {
			item := protocol.HistoryItem{Type: "tool_call", RunID: "old-run", Handle: "h1", Tool: "custom", Summary: "delegate", ElidedChars: 200, Text: "{\"prompt\":\"preview… 200 more characters"}
			server := &fakeServer{t: t, toolInput: `{"prompt":"complete delegation input"}`, history: []protocol.HistoryItem{item}}
			stdin, stdout := pipeUp(t, server)
			conn := client.Start(stdout, stdin)
			defer stdin.Close()
			defer stdout.Close()
			scr, r := aScreen(t, 80)
			m := &machine{r: r, conn: conn, sessionID: "s1", toolInputs: make(chan toolInputResult, 1)}
			if replay {
				m.replay()
			} else {
				r.toolItem(item, true)
			}
			for _, method := range server.methodsSoFar() {
				if method == protocol.MethodSessionToolInput {
					t.Fatal("input fetched before inspection")
				}
			}
			r.toggleInspection()
			stop := make(chan struct{})
			defer close(stop)
			m.loadToolInput(r.inspected, stop)
			m.loadToolInput(r.inspected, stop)
			select {
			case result := <-m.toolInputs:
				result.call.FinishInput(result.arguments, result.err)
				r.paintInspection()
			case <-time.After(5 * time.Second):
				t.Fatal("full input request did not finish")
			}
			if !strings.Contains(scr.text(), "complete delegation input") {
				t.Fatalf("full input not visible:\n%s", scr.text())
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			want := protocol.ToolInputParams{SessionID: "s1", RunID: "old-run", Handle: "h1"}
			if len(server.toolInputRequests) != 1 || server.toolInputRequests[0] != want {
				t.Fatalf("lookup identity/dedup = %+v", server.toolInputRequests)
			}
		})
	}
}

func TestInspectionPagesReachTheEndWithoutChangingTheDraft(t *testing.T) {
	vt := vt10x.New(vt10x.WithSize(80, 24))
	l := aLayout(t, vt, 80, 24)
	showPrompt(l, promptMark+"draft")
	var lines []string
	for i := 0; i < 40; i++ {
		lines = append(lines, fmt.Sprintf("input line %02d", i))
	}
	l.setInspection(lines)
	for i := 0; i < 8; i++ {
		l.scrollInspection(1)
	}
	if !strings.Contains(vt.String(), "input line 39") || !strings.Contains(vt.String(), "draft") {
		t.Fatalf("last input or draft missing:\n%s", vt.String())
	}
	for i := 0; i < 8; i++ {
		l.scrollInspection(-1)
	}
	if !strings.Contains(vt.String(), "input line 00") {
		t.Fatalf("first input missing after paging back:\n%s", vt.String())
	}
	l.scrollInspection(1)
	l.setInspection(append([]string{"next tool"}, lines...))
	if !strings.Contains(vt.String(), "next tool") {
		t.Fatalf("replacement input did not start at top:\n%s", vt.String())
	}
	l.setInspection(nil)
	l.setInspection(lines)
	if !strings.Contains(vt.String(), "input line 00") {
		t.Fatalf("reopened input did not start at top:\n%s", vt.String())
	}
}
