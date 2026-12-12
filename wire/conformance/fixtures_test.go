package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// fixturePath is the checked-in fixture file, from this directory.
const fixturePath = "../../docs/public/schema/fixtures/conformance.ndjson"

// TestTheFixtureLinesSpeakTheProtocol reads the recorded exchanges the
// published schema ships beside and decodes every line the way the
// suite decodes live traffic: a response that carries neither a result
// nor an error, a request the method table does not name, an event
// whose payload the contract's struct does not own, and a params
// object the shape does not read all fail here. The file is recorded
// with POO_RECORD_FIXTURES set and checked in, so a client in another
// language tests its decoding against lines a real run produced.
func TestTheFixtureLinesSpeakTheProtocol(t *testing.T) {
	lines, err := os.ReadFile(filepath.Join(fixturePath))
	if err != nil {
		t.Fatalf("reading the fixture file: %v", err)
	}
	var sawRequest, sawResponse, sawEvent bool
	for n, line := range strings.Split(string(lines), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		where := fmt.Sprintf("fixture line %d", n)
		var msg message
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Errorf("%s is not JSON: %v", where, err)
			continue
		}
		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			// A request. The client's requests and the server's ask
			// both travel with an id; the method each names must be one
			// the contract serves, and the ask's params must be the
			// ones the contract reads.
			sawRequest = true
			if _, ok := protocol.Methods[msg.Method]; !ok {
				t.Errorf("%s names the method %q, which the contract does not serve", where, msg.Method)
				continue
			}
			if msg.Method != protocol.MethodPermissionAsk {
				continue
			}
			var params protocol.AskParams
			if err := json.Unmarshal(msg.Params, &params); err != nil {
				t.Errorf("%s carries ask params the contract does not read: %v", where, err)
			}
		case msg.Method != "":
			// A notification. The event's own data is decoded through
			// the payload struct the contract gives its type.
			sawEvent = sawEvent || msg.Method == protocol.MethodEvent
			if _, ok := protocol.Methods[msg.Method]; !ok {
				t.Errorf("%s names the method %q, which the contract does not serve", where, msg.Method)
				continue
			}
			switch msg.Method {
			case protocol.MethodEvent:
				if _, err := decodeEvent(msg.Params); err != nil {
					t.Errorf("%s carries an event the contract does not read: %v", where, err)
				}
			case protocol.MethodSessionLiveStateChanged:
				var params protocol.LiveStateChangedParams
				if err := json.Unmarshal(msg.Params, &params); err != nil {
					t.Errorf("%s carries params the contract does not read: %v", where, err)
				}
			case protocol.MethodViewUpdate:
				var params protocol.ViewUpdate
				if err := json.Unmarshal(msg.Params, &params); err != nil {
					t.Errorf("%s carries params the contract does not read: %v", where, err)
				}
			}
		default:
			// A response: exactly one of a result and an error.
			sawResponse = true
			if len(msg.Result) == 0 && len(msg.Error) == 0 {
				t.Errorf("%s carries neither a result nor an error", where)
			}
			if len(msg.Result) > 0 && len(msg.Error) > 0 {
				t.Errorf("%s carries both a result and an error", where)
			}
			if len(msg.Error) > 0 {
				var failure protocol.Error
				if err := json.Unmarshal(msg.Error, &failure); err != nil {
					t.Errorf("%s carries an error the contract does not read: %v", where, err)
				}
			}
		}
	}
	if !sawRequest {
		t.Error("the fixtures hold no request")
	}
	if !sawResponse {
		t.Error("the fixtures hold no response")
	}
	if !sawEvent {
		t.Error("the fixtures hold no event")
	}
}

// TestEveryCoreEventNameHasAPayload holds the event registry against
// the core's event names. The core's set is closed, and a name it
// emits that the registry does not own would silently lose its schema
// and its typed decode. The one exception is the record-only
// diagnostic, which never reaches the wire as an event.
func TestEveryCoreEventNameHasAPayload(t *testing.T) {
	names := []core.EventName{
		core.EventRunStarted,
		core.EventRunSettling,
		core.EventRunSettled,
		core.EventInputQueued,
		core.EventInputDelivered,
		core.EventInputDropped,
		core.EventInputHeld,
		core.EventTurnInterrupted,
		core.EventTurnStarted,
		core.EventTurnEnded,
		core.EventJobStarted,
		core.EventJobEnded,
		core.EventFeedStarted,
		core.EventFeedEnded,
		core.EventMessageDelta,
		core.EventProviderRetry,
		core.EventToolCall,
		core.EventToolResult,
		core.EventPermissionAsked,
		core.EventPermissionAnswered,
		core.EventDecision,
		core.EventUsage,
		core.EventCompactionStarted,
		core.EventCompactionEnded,
		core.EventModelOutputLimit,
		core.EventModelsChanged,
		core.EventSessionRenamed,
	}
	for _, name := range names {
		if _, ok := protocol.EventPayloads[string(name)]; !ok {
			t.Errorf("the core emits the event %q, which the registry does not own", name)
		}
	}
	for name := range protocol.EventPayloads {
		known := false
		for _, event := range names {
			if string(event) == name {
				known = true
				break
			}
		}
		if !known {
			t.Errorf("the registry owns the event %q, which the core does not emit", name)
		}
	}
}
