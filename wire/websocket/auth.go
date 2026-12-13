package websocket

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	ws "github.com/coder/websocket"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Authenticator checks a scheme and its JSON credentials. The handler passes
// a bearer token as a JSON string with scheme "token".
// Authorization accepts one Bearer credential. The token cannot contain
// commas or whitespace.
//
// Honor cancellation and expect concurrent calls. Admit only clients trusted
// to use the whole wire API.
type Authenticator func(ctx context.Context, scheme string, credentials json.RawMessage) bool

// RequestAuthenticator decides from the HTTP request alone, before the upgrade.
// The request does not include the Authorization header.
//
// Honor cancellation and expect concurrent calls. Admit only clients trusted
// to use the whole wire API.
type RequestAuthenticator func(ctx context.Context, r *http.Request) bool

const authenticateMethod = "poo/authenticate"

func authenticateUpgrade(ctx context.Context, opts Options, r *http.Request) bool {
	authCtx, cancel := context.WithTimeout(r.Context(), opts.AuthTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	var ok bool
	if opts.RequestAuthenticator != nil {
		request := r.Clone(authCtx)
		for name := range request.Header {
			if strings.EqualFold(name, "Authorization") {
				delete(request.Header, name)
			}
		}
		ok = opts.RequestAuthenticator(authCtx, request)
	} else {
		ok = authenticateHeader(authCtx, opts.Authenticator, r.Header.Values("Authorization"))
	}
	return ok && authCtx.Err() == nil
}

func authenticateHeader(ctx context.Context, auth Authenticator, headers []string) bool {
	if len(headers) != 1 {
		return false
	}
	parts := strings.Fields(headers[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.Contains(parts[1], ",") {
		return false
	}
	token, _ := json.Marshal(parts[1])
	return auth(ctx, "token", token)
}

func authenticateMessage(ctx context.Context, auth Authenticator, c *ws.Conn) bool {
	msg, err := readMessage(ctx, c)
	if err != nil {
		return false
	}
	var req protocol.Request
	var params struct {
		Scheme      string          `json:"scheme"`
		Credentials json.RawMessage `json:"credentials"`
	}
	decoded := json.Unmarshal(msg, &req) == nil
	id := json.RawMessage("null")
	if decoded && len(req.ID) != 0 && strings.ContainsRune(`"-0123456789`, rune(req.ID[0])) {
		id = req.ID
	}
	ok := decoded && req.JSONRPC == "2.0" && req.Method == authenticateMethod && string(id) != "null" &&
		protocol.DecodeParams(req.Params, &params) == nil && params.Scheme != "" && len(params.Credentials) != 0 &&
		auth(ctx, params.Scheme, params.Credentials) && ctx.Err() == nil
	reply, _ := json.Marshal(authResponse(id, ok))
	return c.Write(ctx, ws.MessageText, reply) == nil && ok
}

func authResponse(id json.RawMessage, ok bool) protocol.Response {
	response := protocol.Response{JSONRPC: "2.0", ID: id}
	if ok {
		response.Result = json.RawMessage("{}")
	} else {
		response.Error = protocol.Errorf(protocol.CodeServerError, "unauthenticated", "authentication required")
	}
	return response
}
