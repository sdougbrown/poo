package remoteserve

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/sdougbrown/poo/session/remotewire"
)

// unauthorizedMessage is the one refusal an authentication failure
// carries, whatever was missing or wrong.
const unauthorizedMessage = "authentication required"

// authorized reports whether the request carries the configured bearer
// token.
//
// Both the presented token and the configured token are hashed with
// SHA-256 and compared in constant time. A missing or repeated
// authorization header, a wrong scheme, an empty token and a wrong token
// are all refused alike.
func (s *Server) authorized(r *http.Request) bool {
	values := r.Header.Values(remotewire.AuthorizationHeader)
	if len(values) != 1 {
		return false
	}
	header := values[0]
	if !strings.HasPrefix(header, remotewire.BearerPrefix) {
		return false
	}
	presented := strings.TrimPrefix(header, remotewire.BearerPrefix)
	if presented == "" {
		return false
	}
	sum := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) == 1
}

// withAuth refuses every request that does not carry the configured
// token before routing or any backend call.
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			writeError(w, remotewire.CodeUnauthorized, unauthorizedMessage)
			return
		}
		next.ServeHTTP(w, r)
	})
}
