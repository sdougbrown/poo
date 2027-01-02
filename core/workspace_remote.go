package core

import (
	"context"
	"encoding/json"
)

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
