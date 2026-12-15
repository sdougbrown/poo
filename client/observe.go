package client

import (
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// Observer reads replacement snapshots without a request stream.
type Observer struct {
	conn    net.Conn
	decoder *json.Decoder
}

// NewObserver owns the connection's read deadline. Close conn to stop waiting.
func NewObserver(conn net.Conn) *Observer {
	return &Observer{conn: conn, decoder: json.NewDecoder(conn)}
}

// Next skips heartbeats. On error, discard this connection's rows and reconnect.
func (o *Observer) Next() ([]protocol.Activity, error) {
	for {
		if err := o.conn.SetReadDeadline(time.Now().Add(protocol.ObserveTimeout)); err != nil {
			return nil, err
		}
		var msg protocol.Notification
		if err := o.decoder.Decode(&msg); err != nil {
			return nil, err
		}
		if msg.JSONRPC == "2.0" && msg.Method == protocol.MethodObserveHeartbeat {
			continue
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
}
