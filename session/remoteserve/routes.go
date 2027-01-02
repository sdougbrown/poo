package remoteserve

import (
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// routes returns the service's mux with a JSON envelope handler for
// every endpoint, wrong method and unknown path.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc(remotewire.MethodCreate+" "+remotewire.SessionsPath, s.handleCreate)
	mux.HandleFunc(remotewire.MethodList+" "+remotewire.SessionsPath, s.handleList)
	mux.HandleFunc(remotewire.SessionsPath, s.methodNotAllowed(remotewire.MethodList+", "+remotewire.MethodCreate))
	mux.HandleFunc(remotewire.MethodPrune+" "+remotewire.PrunePath, s.handlePrune)
	mux.HandleFunc(remotewire.PrunePath, s.methodNotAllowed(remotewire.MethodPrune))

	sessionPath := remotewire.SessionsPath + "/{id}"
	mux.HandleFunc(remotewire.MethodMetadata+" "+sessionPath, s.handleMetadata)
	mux.HandleFunc(sessionPath, s.methodNotAllowed(remotewire.MethodMetadata))

	mux.HandleFunc(remotewire.MethodRecords+" "+sessionPath+remotewire.RecordsSuffix, s.handleRecords)
	mux.HandleFunc(sessionPath+remotewire.RecordsSuffix, s.methodNotAllowed(remotewire.MethodRecords))

	for _, op := range []struct {
		method string
		suffix string
		handle http.HandlerFunc
	}{
		{remotewire.MethodAcquire, remotewire.LeaseSuffix, s.handleAcquire},
		{remotewire.MethodRenew, remotewire.RenewSuffix, s.handleRenew},
		{remotewire.MethodRelease, remotewire.ReleaseSuffix, s.handleRelease},
		{remotewire.MethodAppend, remotewire.AppendSuffix, s.handleAppend},
		{remotewire.MethodFork, remotewire.ForkSuffix, s.handleFork},
		{remotewire.MethodDiscard, remotewire.DiscardSuffix, s.handleDiscard},
	} {
		mux.HandleFunc(op.method+" "+sessionPath+op.suffix, op.handle)
		mux.HandleFunc(sessionPath+op.suffix, s.methodNotAllowed(op.method))
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, remotewire.CodeNotFound, "no such endpoint")
	})
	return mux
}

// methodNotAllowed answers a wrong method on a known path with the
// envelope and the Allow header.
func (s *Server) methodNotAllowed(allowed string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allowed)
		writeError(w, remotewire.CodeMethodNotAllowed, "the method is not allowed for this path")
	}
}

// guardPath refuses a path the mux would clean or redirect before the
// mux can answer with a redirect or dispatch another operation.
func (s *Server) guardPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escaped := r.URL.EscapedPath()
		emptySessionID := escaped == remotewire.SessionsPath+"/"
		if emptySessionID || cleanPath(escaped) != escaped {
			if strings.HasPrefix(escaped, remotewire.SessionsPath+"/") {
				writeError(w, session.CodeInvalidSessionID, session.ErrInvalidSessionID.Message)
				return
			}
			writeError(w, remotewire.CodeNotFound, "no such endpoint")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// cleanPath returns the canonical path the mux would match, eliminating
// dot segments and repeated separators.
func cleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		if len(p) == len(np)+1 && strings.HasPrefix(p, np) {
			return p
		}
		np += "/"
	}
	return np
}

// sessionID returns the decoded session id of a session route, refusing
// a malformed id before the backend is called.
func (s *Server) sessionID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if err := session.ValidateID(id); err != nil {
		writeError(w, session.CodeInvalidSessionID, session.ErrInvalidSessionID.Message)
		return "", false
	}
	return id, true
}

// leaseGrant builds the answer to a create or acquire from the backend
// grant.
func leaseGrant(token string, expiresAt time.Time, requested time.Duration, warning string) remotewire.LeaseGrant {
	grant := remotewire.LeaseGrant{Token: token, ExpiresAt: expiresAt, Warning: warning}
	grant.SetTTL(remotewire.ClampLeaseTTL(requested))
	return grant
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req remotewire.CreateRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if len(req.Header) == 0 {
		writeError(w, remotewire.CodeInvalidRequest, "the create request has no session header")
		return
	}
	token, expiresAt, warning, err := s.backend.Create(r.Context(), req.Header, req.OwnerID, req.PID, req.Host, req.TTL())
	if err != nil {
		s.writeBackendError(w, "create", err)
		return
	}
	s.writeResult(w, leaseGrant(token, expiresAt, req.TTL(), warning))
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	if !s.limitBody(w, r) {
		return
	}
	listings, err := s.backend.List(r.Context())
	if err != nil {
		s.writeBackendError(w, "list", err)
		return
	}
	s.writeResult(w, remotewire.ListResponse{Sessions: listings})
}

func (s *Server) handleMetadata(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	if !s.limitBody(w, r) {
		return
	}
	meta, err := s.backend.Metadata(r.Context(), id)
	if err != nil {
		s.writeBackendError(w, "metadata", err)
		return
	}
	s.writeResult(w, remotewire.MetadataResponse{Metadata: meta})
}

func (s *Server) handleRecords(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	if !s.limitBody(w, r) {
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, remotewire.CodeInvalidRequest, "the query string is malformed")
		return
	}
	fromSeq := int64(1)
	if values.Has("from_seq") {
		n, err := strconv.ParseInt(values.Get("from_seq"), 10, 64)
		if err != nil || n < 1 {
			writeError(w, remotewire.CodeInvalidRequest, "from_seq must be a positive integer")
			return
		}
		fromSeq = n
	}
	records, err := s.backend.ReadRecordsFrom(r.Context(), id, fromSeq)
	if err != nil {
		s.writeBackendError(w, "records", err)
		return
	}
	s.writeResult(w, remotewire.RecordsResponse{Records: records})
}

func (s *Server) handleAcquire(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req remotewire.AcquireRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	token, expiresAt, warning, err := s.backend.Acquire(r.Context(), id, req.OwnerID, req.PID, req.Host, req.TTL())
	if err != nil {
		s.writeBackendError(w, "acquire", err)
		return
	}
	s.writeResult(w, leaseGrant(token, expiresAt, req.TTL(), warning))
}

func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req remotewire.RenewRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	expiresAt, err := s.backend.Renew(r.Context(), id, req.Token, req.TTL())
	if err != nil {
		s.writeBackendError(w, "renew", err, req.Token)
		return
	}
	resp := remotewire.RenewResponse{ExpiresAt: expiresAt}
	resp.SetTTL(remotewire.ClampLeaseTTL(req.TTL()))
	s.writeResult(w, resp)
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req remotewire.ReleaseRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if err := s.backend.Release(r.Context(), id, req.Token); err != nil {
		s.writeBackendError(w, "release", err, req.Token)
		return
	}
	s.writeResult(w, struct{}{})
}

func (s *Server) handleAppend(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req remotewire.AppendRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if req.BatchID == "" || len(req.Records) == 0 || req.FirstSeq < 1 {
		writeError(w, remotewire.CodeInvalidRequest, "the append request is incomplete")
		return
	}
	nextSeq, err := s.backend.AppendBatch(r.Context(), id, req.Token, req.BatchID, req.FirstSeq, req.Records)
	if err != nil {
		s.writeBackendError(w, "append", err, req.Token)
		return
	}
	s.writeResult(w, remotewire.AppendResponse{NextSeq: nextSeq})
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req remotewire.ForkRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	meta, err := s.backend.Fork(r.Context(), id, req.AtSeq, req.Build)
	if err != nil {
		s.writeBackendError(w, "fork", err)
		return
	}
	s.writeResult(w, remotewire.ForkResponse{Metadata: meta})
}

func (s *Server) handleDiscard(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	if !s.decodeEmptyBody(w, r) {
		return
	}
	if err := s.backend.Discard(r.Context(), id); err != nil {
		s.writeBackendError(w, "discard", err)
		return
	}
	s.writeResult(w, struct{}{})
}

func (s *Server) handlePrune(w http.ResponseWriter, r *http.Request) {
	var req remotewire.PruneRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	policy, err := req.Policy()
	if err != nil {
		writeError(w, remotewire.CodeInvalidRequest, "max_age_ms is out of range")
		return
	}
	result, err := s.backend.Prune(r.Context(), policy)
	if err != nil {
		s.writeBackendError(w, "prune", err)
		return
	}
	if result == nil {
		result = &session.PruneResult{}
	}
	s.writeResult(w, remotewire.PruneResponse{
		Deleted: result.Deleted,
		Skipped: result.Skipped,
		Removed: result.Removed,
	})
}
