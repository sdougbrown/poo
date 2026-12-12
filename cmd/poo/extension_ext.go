//go:build conformanceext

package main

import (
	"encoding/json"
	"time"

	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The extension build proves the protocol's forward-compatibility rule
// through the wire extension seam.
//
// The build announces a capability the contract does not have, adds an
// optional field to a result, serves a method of its own, and sends an event
// type the contract does not have. A client that follows the rule ignores the
// unknown capability key, ignores the field the announced capability covers,
// receives method_not_found for a method it does not know, and ignores an
// event type it does not know.

// The names the extension announces.
const (
	// ExtensionCapability is the capability key the extension announces. It
	// covers the extension's result field, per the forward-compatibility
	// rule: a client prefixes the field with the key.
	ExtensionCapability = "extension"
	// ExtensionField is the optional field the extension adds to a result.
	// The announced capability covers it.
	ExtensionField = "extension_note"
	// ExtensionEvent is the event type the extension sends. A client that
	// does not know it ignores it.
	ExtensionEvent = "session.extension"
	// ExtensionNote is what the extension says.
	ExtensionNote = "the extension says hello"
	// ExtensionMethod is the method the extension serves. A client that does
	// not know it is answered method_not_found.
	ExtensionMethod = "extension/hello"
	// ExtensionNotification is the notification the extension sends.
	ExtensionNotification = "extension/noticed"
)

// conformanceExtension is the extension `poo serve` links when the binary is
// built with the conformanceext tag.
type conformanceExtension struct{}

// linkedExtension links the conformance extension.
func linkedExtension() wire.Extension {
	return conformanceExtension{}
}

// Methods names the method the extension serves.
func (conformanceExtension) Methods() []string {
	return []string{ExtensionMethod}
}

// Capabilities announces the extension's key.
func (conformanceExtension) Capabilities() map[string]any {
	return map[string]any{ExtensionCapability: true}
}

// Dispatch answers the extension's method and sends its notification.
func (conformanceExtension) Dispatch(method string, params json.RawMessage, notify wire.Notifier) (any, *protocol.Error) {
	switch method {
	case ExtensionMethod:
		_ = notify.Notify(ExtensionNotification, map[string]any{"note": ExtensionNote})
		return map[string]any{"note": ExtensionNote}, nil
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
		"there is no method %q", method)
}

// ResultFields adds the extension's field to the handshake and the state.
func (conformanceExtension) ResultFields(method string) map[string]any {
	switch method {
	case protocol.MethodInitialize, protocol.MethodSessionGet:
		return map[string]any{ExtensionField: ExtensionNote}
	}
	return nil
}

// SessionClosed says goodbye with an event of the extension's own.
//
// The event takes the session's next sequence number, so the client reads it
// in the order the session's events came.
func (conformanceExtension) SessionClosed(sessionID string, notify wire.Notifier) {
	_ = notify.NotifyEvent(sessionID, protocol.Event{
		Type:    ExtensionEvent,
		At:      time.Now().UTC().Format(time.RFC3339Nano),
		Payload: map[string]any{"note": ExtensionNote},
	})
}
