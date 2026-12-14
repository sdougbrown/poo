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

type requestDeliveryKey struct {
	method string
	key    requestKey
	att    *attachment
}

type pendingRequest struct {
	requestDeliveryKey
	// respond runs under server.mu and must not block. A nil callback
	// keeps the delivery recorded for retirement but ignores later answers.
	// A rejected response leaves the callback installed.
	respond func(*protocol.Response) bool
}

// reserveRequestLocked assigns a connection-wide ID and installs the route
// before the caller queues the request.
func (s *server) reserveRequestLocked(req *protocol.Request, key requestKey, att *attachment, respond func(*protocol.Response) bool) (string, error) {
	delivery := requestDeliveryKey{method: req.Method, key: key, att: att}
	if s.requestIDs[delivery] != "" {
		return "", errors.New("wire: server request already pending")
	}
	if s.nextRequest == math.MaxUint64 {
		return "", errors.New("wire: server request ids exhausted")
	}
	s.nextRequest++
	id := "srv-" + strconv.FormatUint(s.nextRequest, 10)
	req.JSONRPC = "2.0"
	req.ID = json.RawMessage(strconv.Quote(id))
	s.pending[id] = pendingRequest{requestDeliveryKey: delivery, respond: respond}
	s.requestIDs[delivery] = id
	return id, nil
}

// requestIDLocked finds a delivery for retirement or deduplication. Client
// responses never use logical keys for routing.
func (s *server) requestIDLocked(method string, key requestKey, att *attachment) string {
	return s.requestIDs[requestDeliveryKey{method: method, key: key, att: att}]
}

// retireRequest ends a delivery even if its client already answered.
func (s *server) retireRequest(method string, key requestKey, att *attachment) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forgetRequestLocked(s.requestIDLocked(method, key, att))
}

func (s *server) forgetRequest(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetRequestLocked(id)
}

func (s *server) forgetRequestLocked(id string) bool {
	pending, ok := s.pending[id]
	if !ok {
		return false
	}
	delete(s.pending, id)
	delete(s.requestIDs, pending.requestDeliveryKey)
	return true
}

func (s *server) forgetAllRequestsLocked() {
	clear(s.pending)
	clear(s.requestIDs)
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
	if respond := pending.respond; respond != nil && respond(&protocol.Response{ID: id, Result: result, Error: rerr}) {
		pending.respond = nil
		s.pending[key] = pending
	}
}
