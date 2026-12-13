package wire

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"

	"github.com/sdougbrown/poo/wire/protocol"
)

// requestKey is the logical identity within a method, not an ID on the wire.
type requestKey struct {
	sessionID string
	id        string
}

type pendingRequest struct {
	method string
	key    requestKey
	att    *attachment
	// respond runs under server.mu and must not block. A nil callback
	// keeps the delivery recorded for retirement but ignores later answers.
	respond func(*protocol.Response)
}

// reserveRequestLocked assigns a connection-wide ID and installs the route
// before the caller queues the request.
func (s *server) reserveRequestLocked(req *protocol.Request, key requestKey, att *attachment, respond func(*protocol.Response)) (string, error) {
	if s.nextRequest == math.MaxUint64 {
		return "", errors.New("wire: server request ids exhausted")
	}
	s.nextRequest++
	id := "srv-" + strconv.FormatUint(s.nextRequest, 10)
	req.JSONRPC = "2.0"
	req.ID = json.RawMessage(strconv.Quote(id))
	s.pending[id] = pendingRequest{method: req.Method, key: key, att: att, respond: respond}
	return id, nil
}

// requestIDLocked finds a delivery for retirement or deduplication. Client
// responses never use logical keys for routing.
func (s *server) requestIDLocked(method string, key requestKey, att *attachment) string {
	for id, pending := range s.pending {
		if pending.method == method && pending.key == key && pending.att == att {
			return id
		}
	}
	return ""
}

func (s *server) forgetRequest(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, id)
}

// deliverResponse routes an answer solely by the echoed transport ID.
func (s *server) deliverResponse(id json.RawMessage, result json.RawMessage, rerr *protocol.Error) {
	var key string
	if json.Unmarshal(id, &key) != nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.pending[key]
	if respond := pending.respond; respond != nil {
		pending.respond = nil
		s.pending[key] = pending
		respond(&protocol.Response{ID: id, Result: result, Error: rerr})
	}
}
