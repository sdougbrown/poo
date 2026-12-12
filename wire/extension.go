package wire

import (
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Extension adds to the wire protocol without forking it.
//
// A custom binary links an extension to serve methods of its own, announce
// capability keys the contract does not have, and send notifications and
// events of its own. The built-in methods stay the server's: an extension
// never shadows one, and Serve refuses an extension that names one.
//
// The optional interfaces below add the rest of the seam. An extension that
// implements none of them still serves its methods and announces nothing.
type Extension interface {
	// Methods names the methods the extension serves. The server reads it
	// once, when Serve starts, so a set that changes later is not seen. A
	// name the built-in protocol has, or a view method, is refused by
	// Serve.
	Methods() []string
	// Capabilities returns the keys the extension adds to the capability
	// object of the poo/initialize result. The values marshal as JSON.
	Capabilities() map[string]any
	// Dispatch runs one of the extension's methods. The server calls it off
	// the reader goroutine, the way it calls a built-in method, and answers
	// with the result or the failure Dispatch returns.
	//
	// The params are the request's raw params object: decoding them strictly
	// is the extension's business, and protocol.DecodeParams is the helper a
	// built-in method uses. notify sends the extension's notifications and
	// events to the client.
	Dispatch(method string, params json.RawMessage, notify Notifier) (any, *protocol.Error)
}

// ResultFields is the optional half of an Extension that adds result fields.
//
// The fields are spread into the result object, so a client reads one flat
// shape. A field belongs under a capability the extension announces, per the
// protocol's forward-compatibility rule: a client ignores a field its
// capability tells it about and does not understand. A field whose key the
// result already has is refused rather than overwriting the contract's. A
// method the extension leaves alone returns nil.
type ResultFields interface {
	ResultFields(method string) map[string]any
}

// SessionCloser is the optional half of an Extension that hears a session
// close.
//
// It runs on the goroutine that closes the session, after the session's own
// events are sent and before the session's waiters are released. The session
// is closing, so its methods are refused. An event the extension sends here
// is queued before the close returns, but the close does not wait for the
// client to read it: a stalled client can still lose it.
type SessionCloser interface {
	SessionClosed(sessionID string, notify Notifier)
}

// Notifier sends what the server sends without being asked.
//
// The server gives an extension one Notifier for its dispatch and one for the
// close of each session. A send that the output queue refuses is a transport
// failure: the queue is full because the client stopped reading.
type Notifier interface {
	// Notify sends a notification with a method and its params. The method
	// is the extension's own name: the protocol's notifications and
	// requests are the server's, and a send of one is refused.
	Notify(method string, params any) error
	// NotifyEvent records an event in a session's log and sends it as the
	// event notification. The server fills in the session id. A sequence
	// number the wire has already passed is replaced by the next one, so
	// the event reads in order with the session's own; an empty timestamp
	// takes the current time.
	//
	// An unknown session is refused, and so is an event whose type is one
	// the wire reads for a run's outcome: an extension cannot settle a run.
	NotifyEvent(sessionID string, evt protocol.Event) error
}

// notifier is the extension's view of the server's sends.
type notifier struct {
	// srv is the server the extension is talking for.
	srv *server
}

// Notify sends a notification for the extension.
func (n notifier) Notify(method string, params any) error {
	if reservedMethod(method) {
		// The protocol's own notifications and requests have their own
		// senders: an event goes through NotifyEvent, so it lands in the
		// session's log with its sequence number.
		return fmt.Errorf("wire: the extension cannot send the reserved method %q", method)
	}
	return n.srv.sendNotification(method, params)
}

// NotifyEvent records an event in a session's log and sends it.
func (n notifier) NotifyEvent(sessionID string, evt protocol.Event) error {
	s := n.srv
	s.mu.Lock()
	entry := s.sessions[sessionID]
	if entry == nil && s.hub != nil {
		entry, _ = s.hub.sessionByID(sessionID)
	}
	s.mu.Unlock()
	if entry == nil {
		return fmt.Errorf("wire: the extension sent an event for the unknown session %q", sessionID)
	}
	if forgedEventType(evt.Type) {
		// A run's outcome is the core's to report. An event of one of these
		// types from an extension could settle a run the core did not,
		// and the log and the waiters would then disagree with the session.
		return fmt.Errorf("wire: the extension cannot send the reserved event type %q", evt.Type)
	}
	// An empty timestamp is the server's to fill, so an extension need not
	// carry a clock just to send an event.
	if evt.At == "" {
		evt.At = time.Now().UTC().Format(time.RFC3339Nano)
	}
	// recordExtension numbers the event with the wire's counter and keeps
	// it out of the settle state, so an extension cannot forge a run's
	// outcome. It returns the event as the log holds it: the session's id
	// and the number the wire assigned, beside the servers the
	// notification reaches.
	servers, evt := entry.recordExtension(evt)
	if servers == nil {
		return s.notifyEvent(entry, evt)
	}
	for _, s := range servers {
		// One connection's full queue fails that connection alone: the
		// fan-out goes on, so no other attachment misses the event.
		_ = s.notifyEvent(entry, evt)
	}
	return nil
}

// extensionMethodsOf returns the methods an extension serves, or nil when
// there is no extension.
func extensionMethodsOf(ext Extension) []string {
	if ext == nil {
		return nil
	}
	return ext.Methods()
}

// validateExtension refuses an extension that would shadow the protocol.
//
// The check is at Serve, not at dispatch: a name that collides is a mistake in
// the binary's composition, and the binary should hear about it when it starts
// rather than when a client calls the method.
//
// A nil extension is the stock server. A typed nil, such as a nil pointer in
// an interface, is refused: the extension's methods would be called on it.
func validateExtension(ext Extension) error {
	if ext == nil {
		return nil
	}
	value := reflect.ValueOf(ext)
	switch value.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice, reflect.Interface:
		if value.IsNil() {
			return fmt.Errorf("wire: the extension is a nil %s", value.Kind())
		}
	}
	seen := map[string]bool{}
	for _, method := range extensionMethodsOf(ext) {
		switch {
		case method == "":
			return fmt.Errorf("wire: the extension names an empty method")
		case reservedMethod(method):
			return fmt.Errorf("wire: the extension names the built-in method %q", method)
		case seen[method]:
			return fmt.Errorf("wire: the extension names the method %q twice", method)
		}
		seen[method] = true
	}
	return nil
}

// reservedMethod reports that the protocol already answers or sends the
// method: a request the server dispatches, a view method, or one the server
// sends on its own.
//
// The methods below are the ones outside the dispatch table, whether the
// server answers or sends them. Keep them in step with their sites:
//
//   - event: server.notifyEvent (wire/session.go)
//   - permission/ask: wireClient.AskWithMessage (wire/ask.go)
//   - session/live_state_changed: liveStateHint (wire/livestate.go)
//   - view/update: ViewConn.SendView (wire/view.go)
//   - poo/initialize: the handshake answer (wire/methods.go)
func reservedMethod(method string) bool {
	if builtinMethod(method) {
		return true
	}
	switch method {
	case protocol.MethodInitialize,
		protocol.MethodEvent,
		protocol.MethodPermissionAsk,
		protocol.MethodSessionLiveStateChanged,
		protocol.MethodViewUpdate:
		return true
	}
	return false
}

// forgedEventType reports that the wire reads the event type for a run's
// outcome, so only the core may send it.
func forgedEventType(name string) bool {
	switch name {
	case string(core.EventRunSettling), string(core.EventRunSettled):
		return true
	}
	return false
}

// extensionServes reports that the extension names the method.
func (s *server) extensionServes(method string) bool {
	_, ok := s.extensionMethods[method]
	return ok
}

// extensionResult is a result with the extension's own fields beside the
// contract's. For the handshake it also carries the extension's capability
// keys, which belong inside the capabilities object rather than beside it.
type extensionResult struct {
	// Result is the result the contract describes.
	Result any
	// Capabilities are the keys the extension adds to the capabilities
	// object. It is nil for every method but the handshake.
	Capabilities map[string]any
	// Fields are the fields the extension spreads into the result object.
	Fields map[string]any
}

// MarshalJSON writes the result with the extension's fields and keys.
func (r extensionResult) MarshalJSON() ([]byte, error) {
	encoded, err := json.Marshal(r.Result)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if string(encoded) != "null" {
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return nil, fmt.Errorf("wire: the extension decorated a result that is not an object: %w", err)
		}
	}
	if fields == nil {
		// A result that encodes as null has no object to spread the
		// extension's fields into, so the fields make the object.
		fields = map[string]json.RawMessage{}
	}
	if len(r.Capabilities) > 0 {
		capabilities := map[string]json.RawMessage{}
		if raw, ok := fields["capabilities"]; ok {
			if err := json.Unmarshal(raw, &capabilities); err != nil {
				return nil, fmt.Errorf("wire: the capabilities are not an object: %w", err)
			}
		}
		for key, value := range r.Capabilities {
			if _, exists := capabilities[key]; exists {
				// A capability key the protocol already has is the contract's:
				// an extension announcing it would shadow the rule the
				// handshake announces, the way a shadowed method would. The
				// result fails to encode.
				return nil, fmt.Errorf("wire: the extension capability %q collides with the protocol's", key)
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("wire: encoding the capability %q: %w", key, err)
			}
			capabilities[key] = raw
		}
		merged, err := json.Marshal(capabilities)
		if err != nil {
			return nil, err
		}
		fields["capabilities"] = merged
	}
	for key, value := range r.Fields {
		if _, exists := fields[key]; exists {
			// A field the result already has is the contract's: an extension
			// cannot overwrite it. The result fails to encode, and the request
			// is answered with internal_error.
			return nil, fmt.Errorf("wire: the extension field %q collides with the result", key)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("wire: encoding the field %q: %w", key, err)
		}
		fields[key] = raw
	}
	return json.Marshal(fields)
}

// extendResult adds the extension's capability keys and result fields.
//
// A server without an extension returns the result as it is, so the stock
// wire encodes exactly what it encoded before the seam existed.
func (s *server) extendResult(method string, result any) any {
	if s.extension == nil {
		return result
	}
	var capabilities map[string]any
	if method == protocol.MethodInitialize {
		capabilities = s.extension.Capabilities()
	}
	var fields map[string]any
	if extender, ok := s.extension.(ResultFields); ok {
		fields = extender.ResultFields(method)
	}
	if len(capabilities) == 0 && len(fields) == 0 {
		return result
	}
	return extensionResult{Result: result, Capabilities: capabilities, Fields: fields}
}
