package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

var errInvalidWorkspaceRoot = errors.New("host returned an invalid workspace root")

// WorkspaceTarget describes a remote workspace binding to its dialer.
type WorkspaceTarget struct {
	// Name is the workspace name the session refers to it by.
	Name string
	// Address is the host transport address: unix:// or tcp://.
	Address string
	// CredentialEnv is the name of the environment variable holding the
	// bearer credential. It is never the credential value.
	CredentialEnv string
	// Path is an optional directory below the host root to use as the
	// workspace root.
	Path string
	// Preset is the name of the environment preset applied to Bash calls.
	Preset string
	// Description is the binding's human-readable description.
	Description string
}

// WorkspaceInfo is what a remote workspace host reports after the
// authenticated handshake.
type WorkspaceInfo struct {
	// Root is the canonical effective root the host selected for the
	// binding.
	Root string
	// Tools are the linked tool names the host accepts, sorted.
	Tools []string
}

// WorkspaceRequest is one tool call sent to a remote workspace host.
type WorkspaceRequest struct {
	Workspace   string
	BindingPath string
	// Root is the effective root the handshake returned and the host must
	// still resolve to.
	Root      string
	Tool      string
	Arguments json.RawMessage
	// Env is the final permitted child environment for a Bash call. File
	// tools send none.
	Env []string
	// Policy is the client-side policy snapshot. The host's own policy
	// remains mandatory and additive over it.
	Policy   PrepareEnv
	Settings ToolSettings
	// Call metadata.
	SessionID string
	RunID     string
	Handle    string
	JobID     string
	Service   bool
	// Inputs are the model input modalities the call's attachments may use.
	Inputs []string
}

// WorkspaceClient is an authenticated connection to one remote workspace
// host.
type WorkspaceClient interface {
	// Info returns the handshake's effective root and linked tools.
	Info() WorkspaceInfo
	// Call runs one tool call on the host.
	Call(ctx context.Context, req WorkspaceRequest) (ToolResult, error)
	// Close releases the client's idle connections.
	Close() error
}

// WorkspaceDialer opens an authenticated client for one remote workspace
// binding.
type WorkspaceDialer func(ctx context.Context, target WorkspaceTarget) (WorkspaceClient, error)

// WorkspaceFailure is implemented by a dialer error that can report a
// model-safe cause separately from its direct diagnostic. The direct
// diagnostic may name configuration such as the credential environment
// variable; the cause names neither a host address nor a credential
// variable name. The core adds the workspace name.
type WorkspaceFailure interface {
	error
	WorkspaceCause() string
}

// remoteCall carries a resolved remote workspace call: the workspace
// name, the binding path, the expected effective root, the preset and
// the cached client. Projection is the sanitized view for summaries,
// evidence and approval.
type remoteCall struct {
	Workspace   string
	BindingPath string
	Root        string
	Preset      map[string]string
	Projection  WorkspaceProjection
	Client      WorkspaceClient
	// Background and RunningJobs are the preparation-time policy metadata
	// the remote host prepares the call with.
	Background  bool
	RunningJobs []string
}

// workspaceClientDial is one in-flight or finished dial for a target. The
// done channel closes after client and err are written under the session's
// lock.
type workspaceClientDial struct {
	done   chan struct{}
	client WorkspaceClient
	err    error
}

// workspaceClientFor returns the cached client for a remote workspace target,
// dialing it once through the session's dialer. Concurrent first callers wait
// on the same dial; each waits under its own context without cancelling the
// dial for the others. A failed dial is forgotten so a later call can try
// again; a client that finishes after the session closed is closed instead of
// published.
func (s *Session) workspaceClientFor(ctx context.Context, target WorkspaceTarget) (WorkspaceClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, workspaceNamedError(target.Name, err)
	}
	dialer := s.opts.WorkspaceDialer
	if dialer == nil {
		return nil, fmt.Errorf("remote workspace %q: this binary links no remote workspace client", target.Name)
	}
	s.mu.Lock()
	if s.workspacesClosed || s.closed {
		s.mu.Unlock()
		return nil, workspaceNamedError(target.Name, ErrSessionClosed)
	}
	if s.workspaceClients == nil {
		s.workspaceClients = make(map[WorkspaceTarget]*workspaceClientDial)
	}
	if s.workspaceClosedCh == nil {
		s.workspaceClosedCh = make(chan struct{})
	}
	if entry, ok := s.workspaceClients[target]; ok {
		s.mu.Unlock()
		return s.awaitWorkspaceClient(ctx, target, entry)
	}
	entry := &workspaceClientDial{done: make(chan struct{})}
	s.workspaceClients[target] = entry
	dialCtx := s.jobCtx
	if dialCtx == nil {
		dialCtx = context.Background()
	}
	s.mu.Unlock()
	go func() {
		client, err := dialer(dialCtx, target)
		var late WorkspaceClient
		switch {
		case err != nil:
			err = sanitizeWorkspaceError(target.Name, err)
			if client != nil {
				late = client
			}
		case client == nil:
			err = workspaceNamedError(target.Name, errors.New("dialer returned no client"))
		default:
			if root := client.Info().Root; root == "" || !filepath.IsAbs(root) {
				err = workspaceNamedError(target.Name, errInvalidWorkspaceRoot)
				late = client
			}
		}
		s.mu.Lock()
		closed := s.workspacesClosed || s.closed
		switch {
		case err != nil:
			delete(s.workspaceClients, target)
			entry.err = err
		case closed:
			delete(s.workspaceClients, target)
			entry.err = workspaceNamedError(target.Name, ErrSessionClosed)
			late = client
		default:
			entry.client = client
		}
		close(entry.done)
		s.mu.Unlock()
		if late != nil {
			_ = late.Close()
		}
	}()
	return s.awaitWorkspaceClient(ctx, target, entry)
}

func (s *Session) awaitWorkspaceClient(ctx context.Context, target WorkspaceTarget, entry *workspaceClientDial) (WorkspaceClient, error) {
	s.mu.Lock()
	closedCh := s.workspaceClosedCh
	s.mu.Unlock()
	select {
	case <-entry.done:
	case <-ctx.Done():
		return nil, workspaceNamedError(target.Name, ctx.Err())
	case <-closedCh:
		return nil, workspaceNamedError(target.Name, ErrSessionClosed)
	}
	if err := ctx.Err(); err != nil {
		return nil, workspaceNamedError(target.Name, err)
	}
	s.mu.Lock()
	closed := s.workspacesClosed || s.closed
	client, err := entry.client, entry.err
	s.mu.Unlock()
	if closed && err == nil {
		return nil, workspaceNamedError(target.Name, ErrSessionClosed)
	}
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, workspaceNamedError(target.Name, fmt.Errorf("no workspace client"))
	}
	return client, nil
}

// closeWorkspaceClients closes the session's cached workspace clients. It is
// best-effort and bounded, and it also makes a dial that finishes later close
// its client instead of publishing it.
func (s *Session) closeWorkspaceClients() []error {
	s.mu.Lock()
	s.workspacesClosed = true
	if s.workspaceClosedCh != nil {
		select {
		case <-s.workspaceClosedCh:
		default:
			close(s.workspaceClosedCh)
		}
	}
	clients := make([]WorkspaceClient, 0, len(s.workspaceClients))
	for _, entry := range s.workspaceClients {
		if entry.client != nil {
			clients = append(clients, entry.client)
			entry.client = nil
		}
	}
	s.workspaceClients = nil
	s.mu.Unlock()
	budget := s.recordBudget()
	var errs []error
	for _, client := range clients {
		done := make(chan error, 1)
		go func(c WorkspaceClient) { done <- c.Close() }(client)
		timer := time.NewTimer(budget)
		select {
		case err := <-done:
			if err != nil {
				errs = append(errs, err)
			}
		case <-timer.C:
		}
		timer.Stop()
	}
	return errs
}

func workspaceNamedError(name string, err error) error {
	if err == nil {
		return nil
	}
	prefix := fmt.Sprintf("remote workspace %q:", name)
	if strings.HasPrefix(err.Error(), prefix) {
		return err
	}
	return fmt.Errorf("remote workspace %q: %w", name, err)
}

// sanitizeWorkspaceError turns a dialer failure into the model-visible
// boundary: the workspace name and a cause that carries neither an
// address nor a credential variable name. A direct dial diagnostic stays
// on the dialer's error.
func sanitizeWorkspaceError(name string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return workspaceNamedError(name, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return workspaceNamedError(name, context.DeadlineExceeded)
	}
	var failure WorkspaceFailure
	if errors.As(err, &failure) {
		if cause := strings.TrimSpace(failure.WorkspaceCause()); cause != "" {
			return fmt.Errorf("remote workspace %q: %s", name, cause)
		}
	}
	return fmt.Errorf("remote workspace %q: workspace handshake failed", name)
}

func modalityStrings(inputs []Modality) []string {
	if len(inputs) == 0 {
		return nil
	}
	out := make([]string, len(inputs))
	for i, input := range inputs {
		out[i] = string(input)
	}
	return out
}
