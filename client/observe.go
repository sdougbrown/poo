package client

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/sdougbrown/poo/wire/protocol"
)

// Observer reads replacement snapshots without a request stream.
type Observer struct {
	decoder *json.Decoder
}

// NewObserver starts at the current fleet. Close the reader to stop waiting.
func NewObserver(r io.Reader) *Observer {
	return &Observer{decoder: json.NewDecoder(r)}
}

func (o *Observer) Next() ([]protocol.Activity, error) {
	var msg protocol.Notification
	if err := o.decoder.Decode(&msg); err != nil {
		return nil, err
	}
	if msg.JSONRPC != "2.0" || msg.Method != protocol.MethodObserveUpdate {
		return nil, fmt.Errorf("unexpected observer notification: jsonrpc=%q method=%q", msg.JSONRPC, msg.Method)
	}
	var update protocol.ObserveUpdate
	if err := json.Unmarshal(msg.Params, &update); err != nil {
		return nil, err
	}
	return update.Sessions, nil
}
