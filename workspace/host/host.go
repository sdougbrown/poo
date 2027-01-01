// Package host serves a remote workspace over the workspace protocol.
//
// It listens on a Unix socket or TCP address, authenticates every request
// with a bearer credential, and reports the effective workspace root and
// linked tools. It owns the immutable root and policy it was started with.
package host

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	safeexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// Config describes the listener, root, host-owned policy and linked tools
// of one host.
type Config struct {
	Listen        string
	Root          string
	CredentialEnv string
	// ProtectedPaths are the host's mandatory protected-path globs.
	ProtectedPaths []string
	// RestrictRead, RestrictGrep, RestrictEdit, RestrictWrite and
	// RestrictPatch are the host's mandatory per-tool working-directory
	// restrictions. The selected workspace boundary is always enforced.
	RestrictRead  bool
	RestrictGrep  bool
	RestrictEdit  bool
	RestrictWrite bool
	RestrictPatch bool
	LookupEnv     func(string) (string, bool)
	// Tools are the linked tools. A nil map links the standard tool set,
	// including Bash under the host's validated containment executor. A
	// supplied "bash" entry must be a *bash.Tool whose executor guarantees
	// whole-tree teardown; the host serves a snapshot of its configuration,
	// never the caller's mutable value. An empty non-nil map links no tools.
	Tools  map[string]core.Tool
	Logger *slog.Logger
}

// Host is one running workspace host.
type Host struct {
	addr           string
	listener       net.Listener
	server         *http.Server
	root           string
	tools          []string
	linked         map[string]core.Tool
	credentialEnv  string
	credentialHash [sha256.Size]byte
	policy         hostPolicy
	executor       safeexec.Executor
	socketPath     string
	socketInfo     os.FileInfo
	closeTimeout   time.Duration
	// mergePolicyHook is an optional test seam run at the start of each
	// request policy merge.
	mergePolicyHook func()
	// prepareEnvHook is an optional test seam run while each request
	// preparation environment is built.
	prepareEnvHook func()

	baseCtx    context.Context
	baseCancel context.CancelFunc

	callMu               sync.Mutex
	admissionStopped     bool
	activeByID           map[[sha256.Size]byte]*activeCall
	activeCalls          int
	activeZero           chan struct{}
	unresolved           int
	admissionSeq         uint64
	admissionLostThrough uint64
	admissionLatest      map[[sha256.Size]byte]uint64

	closeMu   sync.Mutex
	closing   bool
	closeDone chan struct{}
	closeErr  error
}

const (
	authRequiredMessage = "workspace host: authentication required"
	defaultCloseTimeout = 10 * time.Second
	// callAdmissionDigestCap bounds how many fixed-size call-id digests
	// the host remembers for cancellations that arrive while admissions
	// are still unresolved. Once the budget is exceeded the oldest digest
	// is evicted and admissions whose tickets predate that sequence fail
	// closed.
	callAdmissionDigestCap = 1024
)

var (
	errPathInvalid      = errors.New("workspace host: requested path is invalid")
	errPathMissing      = errors.New("workspace host: requested path is not an existing directory")
	errPathOutside      = errors.New("workspace host: requested path is outside the host root")
	errCallIDActive     = errors.New("workspace host: call id is already active")
	errHostShuttingDown = errors.New("workspace host: host is shutting down")
)

// activeCall is one registered call's cancellation owner.
type activeCall struct {
	cancel context.CancelCauseFunc
}

// admissionTicket tracks one call request still decoding its body before
// it can be promoted to an active call. Tickets are anonymous: cancellation
// evidence is recorded against the call id digest and applies only to
// admissions that started before the cancellation sequence.
type admissionTicket struct {
	host     *Host
	startSeq uint64
	released bool
}

// New validates the configuration, binds the listener and returns a host
// ready to serve.
func New(cfg Config) (*Host, error) {
	addr, err := protocol.ParseAddress(cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("workspace host: %w", err)
	}
	if cfg.Root == "" || !filepath.IsAbs(cfg.Root) {
		return nil, errors.New("workspace host: root must be an absolute directory")
	}
	resolvedRoot, err := filepath.EvalSymlinks(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("workspace host: resolving root: %w", err)
	}
	if info, err := os.Stat(resolvedRoot); err != nil || !info.IsDir() {
		return nil, errors.New("workspace host: root must be an existing directory")
	}
	policy, err := hostPolicyFrom(cfg)
	if err != nil {
		return nil, fmt.Errorf("workspace host: %w", err)
	}
	if cfg.CredentialEnv == "" {
		return nil, errors.New("workspace host: credential environment variable name is required")
	}
	lookup := cfg.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	credential, ok := lookup(cfg.CredentialEnv)
	if !ok || credential == "" {
		return nil, fmt.Errorf("workspace host: credential environment variable %q is unset or empty", cfg.CredentialEnv)
	}
	var executor safeexec.Executor
	tools := cfg.Tools
	if tools == nil {
		executor, err = defaultContainment(policy.protected)
		if err != nil {
			return nil, err
		}
		if err := validateContainment(executor); err != nil {
			return nil, err
		}
		tools = standardTools(executor)
	} else {
		supplied := make(map[string]core.Tool, len(tools))
		for name, tool := range tools {
			bashTool, isBash := tool.(*bash.Tool)
			if name == "bash" && (!isBash || bashTool == nil) {
				return nil, fmt.Errorf("workspace host: tool %q: %w: only a host-validated bash tool can guarantee descendant teardown", name, ErrContainmentUnavailable)
			}
			if isBash {
				if bashTool == nil {
					return nil, fmt.Errorf("workspace host: tool %q: %w: only a host-validated bash tool can guarantee descendant teardown", name, ErrContainmentUnavailable)
				}
				toolExecutor := bashTool.Executor
				if err := validateContainment(toolExecutor); err != nil {
					return nil, fmt.Errorf("tool %q: %w", name, err)
				}
				snapshot := bashTool.Snapshot(toolExecutor)
				supplied[name] = snapshot
				if name == "bash" || executor == nil {
					executor = snapshot.Executor
				}
				continue
			}
			supplied[name] = tool
		}
		if executor == nil {
			selected, selectErr := defaultContainment(policy.protected)
			if selectErr != nil {
				return nil, selectErr
			}
			if err := validateContainment(selected); err != nil {
				return nil, err
			}
			executor = selected
		}
		tools = supplied
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	h := &Host{
		root:          resolvedRoot,
		credentialEnv: cfg.CredentialEnv,
		policy:        policy,
		executor:      executor,
		baseCtx:       baseCtx,
		baseCancel:    baseCancel,
		tools:         make([]string, 0, len(tools)),
		linked:        make(map[string]core.Tool, len(tools)),
		closeTimeout:  defaultCloseTimeout,
	}
	h.credentialHash = sha256.Sum256([]byte(credential))
	for name, tool := range tools {
		if tool == nil {
			return nil, fmt.Errorf("workspace host: linked tool %q is nil", name)
		}
		h.tools = append(h.tools, name)
		h.linked[name] = tool
	}
	sort.Strings(h.tools)

	switch addr.Scheme {
	case "unix":
		if _, err := os.Lstat(addr.Target); err == nil {
			return nil, fmt.Errorf("workspace host: unix socket %q already exists", addr.Target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("workspace host: checking unix socket: %w", err)
		}
		listener, err := net.Listen("unix", addr.Target)
		if err != nil {
			return nil, fmt.Errorf("workspace host: listening on unix socket: %w", err)
		}
		if unixListener, ok := listener.(*net.UnixListener); ok {
			unixListener.SetUnlinkOnClose(false)
		}
		info, err := os.Lstat(addr.Target)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			_ = listener.Close()
			return nil, fmt.Errorf("workspace host: unix socket was not created at %q", addr.Target)
		}
		h.listener = listener
		h.socketPath = addr.Target
		h.socketInfo = info
	case "tcp":
		listener, err := net.Listen("tcp", addr.Target)
		if err != nil {
			return nil, fmt.Errorf("workspace host: listening on tcp address: %w", err)
		}
		h.listener = listener
	}
	if addr.Scheme == "unix" {
		h.addr = (&url.URL{Scheme: "unix", Path: h.socketPath}).String()
	} else {
		h.addr = (&url.URL{Scheme: "tcp", Host: h.listener.Addr().String()}).String()
	}

	errorLog := log.New(io.Discard, "", 0)
	if cfg.Logger != nil {
		errorLog = slog.NewLogLogger(cfg.Logger.Handler(), slog.LevelWarn)
	}
	h.server = &http.Server{
		Handler:           http.HandlerFunc(h.handle),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          errorLog,
	}
	return h, nil
}

// Addr returns the address a client dials for this host.
func (h *Host) Addr() string { return h.addr }

// Serve runs the HTTP server until ctx is cancelled or Close is called.
func (h *Host) Serve(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.server.Serve(h.listener)
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		closeCtx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
		defer cancel()
		closeErr := h.Close(closeCtx)
		<-errCh
		return closeErr
	}
}

// Close stops accepting requests and shuts the server down within ctx's
// deadline. At the deadline it closes remaining connections and removes only
// the socket this host created.
func (h *Host) Close(ctx context.Context) error {
	h.closeMu.Lock()
	if h.closing {
		done := h.closeDone
		h.closeMu.Unlock()
		select {
		case <-done:
			h.closeMu.Lock()
			defer h.closeMu.Unlock()
			return h.closeErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.closing = true
	h.closeDone = make(chan struct{})
	h.closeMu.Unlock()

	err := h.shutdown(ctx)
	h.closeMu.Lock()
	h.closeErr = err
	close(h.closeDone)
	h.closeMu.Unlock()
	return err
}

func (h *Host) shutdown(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		timeout := h.closeTimeout
		if timeout <= 0 {
			timeout = defaultCloseTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	// Stop admission and cancel every active call before draining: the
	// containment teardown runs under that cancellation.
	h.stopAdmissionAndCancel()
	h.baseCancel()
	var shutdownErr error
	if waitErr := h.waitActiveCalls(ctx); waitErr != nil {
		shutdownErr = waitErr
	}
	// Shutdown drains the handlers and closes idle connections; at the
	// deadline force-close whatever is left.
	if err := h.server.Shutdown(ctx); err != nil {
		if shutdownErr == nil {
			shutdownErr = err
		}
		_ = h.server.Close()
	}
	if err := h.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) && shutdownErr == nil {
		shutdownErr = err
	}
	h.removeSocket()
	return shutdownErr
}

// stopAdmissionAndCancel stops new calls from starting and cancels every
// call already registered.
func (h *Host) stopAdmissionAndCancel() {
	h.callMu.Lock()
	h.admissionStopped = true
	cancels := make([]context.CancelCauseFunc, 0, len(h.activeByID))
	for _, entry := range h.activeByID {
		cancels = append(cancels, entry.cancel)
	}
	h.callMu.Unlock()
	for _, cancel := range cancels {
		cancel(context.Canceled)
	}
}

func (h *Host) removeSocket() {
	if h.socketPath == "" || h.socketInfo == nil {
		return
	}
	current, err := os.Lstat(h.socketPath)
	if err != nil || current.Mode()&os.ModeSocket == 0 || !os.SameFile(current, h.socketInfo) {
		return
	}
	_ = os.Remove(h.socketPath)
}

func (h *Host) handle(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeError(w, http.StatusUnauthorized, authRequiredMessage)
		return
	}
	switch r.URL.Path {
	case protocol.RouteInfo:
		h.handleInfo(w, r)
	case protocol.RouteCall:
		h.handleCall(w, r)
	case protocol.RouteCancel:
		h.handleCancel(w, r)
	default:
		writeError(w, http.StatusNotFound, "workspace host: route not found")
	}
}

func (h *Host) authorized(r *http.Request) bool {
	values := r.Header.Values(protocol.HeaderAuthorization)
	if len(values) != 1 {
		return false
	}
	credential, ok := protocol.BearerCredential(values[0])
	if !ok {
		return false
	}
	sum := sha256.Sum256([]byte(credential))
	return subtle.ConstantTimeCompare(sum[:], h.credentialHash[:]) == 1
}

func (h *Host) handleInfo(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	var req protocol.InfoRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Version != protocol.Version {
		writeError(w, http.StatusBadRequest, "workspace host: unsupported protocol version")
		return
	}
	root, err := h.effectiveRoot(req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tools := make([]string, len(h.tools))
	copy(tools, h.tools)
	writeJSON(w, http.StatusOK, protocol.InfoResponse{
		Version: protocol.Version,
		Root:    root,
		Tools:   tools,
	})
}

func (h *Host) handleCall(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	// The ticket exists before the first body read: for an Expect:
	// 100-continue request the host publishes 100 only from that read, so
	// every call body the client sends has an unresolved admission.
	ticket := h.beginAdmission()
	defer ticket.release()
	var req protocol.CallRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Version != protocol.Version {
		writeError(w, http.StatusBadRequest, "workspace host: unsupported protocol version")
		return
	}
	if req.CallID == "" {
		writeError(w, http.StatusBadRequest, "workspace host: call id is required")
		return
	}
	if req.Workspace == "" {
		writeError(w, http.StatusBadRequest, "workspace host: workspace name is required")
		return
	}
	if req.Tool == "" {
		writeError(w, http.StatusBadRequest, "workspace host: tool name is required")
		return
	}
	tool, ok := h.linked[req.Tool]
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("workspace %q does not link tool %q", boundedLabel(req.Workspace), boundedLabel(req.Tool)))
		return
	}
	root, err := h.effectiveRoot(req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("workspace %q: %s", boundedLabel(req.Workspace), callRootRefusal(err)))
		return
	}
	if req.ExpectedRoot == "" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("workspace %q: the expected effective root is required", boundedLabel(req.Workspace)))
		return
	}
	if root != req.ExpectedRoot {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("workspace %q: the effective root changed since the handshake", boundedLabel(req.Workspace)))
		return
	}
	h.serveCall(w, r, req, tool, root, ticket)
}

func callRootRefusal(err error) string {
	switch {
	case errors.Is(err, errPathInvalid):
		return "requested path is invalid"
	case errors.Is(err, errPathMissing):
		return "requested path is not an existing directory"
	case errors.Is(err, errPathOutside):
		return "requested path is outside the host root"
	default:
		return "requested path is invalid"
	}
}

func (h *Host) handleCancel(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req protocol.CancelRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.CallID == "" {
		writeError(w, http.StatusBadRequest, "workspace host: call id is required")
		return
	}
	digest := sha256.Sum256([]byte(req.CallID))
	h.callMu.Lock()
	entry := h.activeByID[digest]
	if entry == nil {
		h.recordCancelledAdmissionLocked(digest)
		h.callMu.Unlock()
		writeError(w, http.StatusNotFound, "workspace host: call not found")
		return
	}
	h.callMu.Unlock()
	entry.cancel(context.Canceled)
	writeJSON(w, http.StatusOK, struct{}{})
}

// beginAdmission starts an unresolved admission before the request body is
// read. Its start sequence scopes cancellation evidence to this admission.
func (h *Host) beginAdmission() *admissionTicket {
	h.callMu.Lock()
	defer h.callMu.Unlock()
	ticket := &admissionTicket{host: h, startSeq: h.admissionSeq}
	h.unresolved++
	return ticket
}

func (t *admissionTicket) release() {
	h := t.host
	h.callMu.Lock()
	t.releaseLocked(h)
	h.callMu.Unlock()
}

func (t *admissionTicket) releaseLocked(h *Host) {
	if t.released {
		return
	}
	t.released = true
	h.unresolved--
	if h.unresolved == 0 {
		h.admissionLatest = nil
		h.admissionLostThrough = 0
	}
}

// recordCancelledAdmissionLocked records a 404 cancel while at least one
// admission is unresolved. Only the call-id digest is kept. Refreshing an
// existing digest never evicts another; a new digest at capacity evicts the
// oldest sequence and advances the failure boundary.
func (h *Host) recordCancelledAdmissionLocked(digest [sha256.Size]byte) {
	if h.unresolved == 0 {
		return
	}
	if h.admissionLatest == nil {
		h.admissionLatest = make(map[[sha256.Size]byte]uint64)
	}
	h.admissionSeq++
	if _, ok := h.admissionLatest[digest]; ok {
		h.admissionLatest[digest] = h.admissionSeq
		return
	}
	if len(h.admissionLatest) >= callAdmissionDigestCap {
		var evictKey [sha256.Size]byte
		var evictSeq uint64
		first := true
		for key, seq := range h.admissionLatest {
			if first || seq < evictSeq {
				evictKey, evictSeq, first = key, seq, false
			}
		}
		delete(h.admissionLatest, evictKey)
		if evictSeq > h.admissionLostThrough {
			h.admissionLostThrough = evictSeq
		}
	}
	h.admissionLatest[digest] = h.admissionSeq
}

// admissionCancelledLocked reports whether cancellation evidence recorded
// after the admission started applies to it. Evicting a digest advances
// lostThrough to the evicted sequence, so only tickets with
// startSeq < lostThrough fail closed: the host cannot tell whether their
// cancellation was the evicted one. A ticket whose startSeq is at or past
// lostThrough survives even if it was open at eviction. Eviction never
// affects an unrelated active owner or a future admission.
func (h *Host) admissionCancelledLocked(digest [sha256.Size]byte, startSeq uint64) bool {
	if h.admissionLostThrough > startSeq {
		return true
	}
	seq, ok := h.admissionLatest[digest]
	return ok && seq > startSeq
}

func (h *Host) effectiveRoot(bindingPath string) (string, error) {
	if strings.ContainsAny(bindingPath, "\x00\r\n") {
		return "", errPathInvalid
	}
	candidate := h.root
	if bindingPath != "" {
		if filepath.IsAbs(bindingPath) {
			candidate = filepath.Clean(bindingPath)
		} else {
			candidate = filepath.Join(h.root, bindingPath)
		}
	}
	if !protect.Within(h.root, candidate) {
		return "", errPathOutside
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", errPathMissing
	}
	if !protect.Within(h.root, resolved) {
		return "", errPathOutside
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errPathMissing
	}
	return resolved, nil
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "workspace host: method not allowed")
	return false
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	body := http.MaxBytesReader(w, r.Body, protocol.MaxRequestBytes)
	err := protocol.Decode(body, protocol.MaxRequestBytes, v)
	if err == nil {
		return true
	}
	var maxErr *http.MaxBytesError
	if errors.Is(err, protocol.ErrTooLarge) || errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "workspace host: request body too large")
		return false
	}
	writeError(w, http.StatusBadRequest, "workspace host: invalid request body")
	return false
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, protocol.ErrorResponse{Message: message})
}

const maxLabelRunes = 128

func boundedLabel(name string) string {
	if utf8.RuneCountInString(name) <= maxLabelRunes {
		return name
	}
	runes := []rune(name)
	return string(runes[:maxLabelRunes]) + "…"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := protocol.Encode(v, protocol.MaxResponseBytes)
	if err != nil {
		http.Error(w, "workspace host: encoding response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", protocol.ContentTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
