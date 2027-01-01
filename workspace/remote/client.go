package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// Client is an authenticated connection to one remote workspace host.
type Client struct {
	name          string
	address       string
	addr          protocol.Address
	credential    string
	credentialEnv string
	info          core.WorkspaceInfo
	httpClient    *http.Client
}

const bashToolName = "bash"

// Info returns the handshake's effective root and linked tools.
func (c *Client) Info() core.WorkspaceInfo {
	tools := make([]string, len(c.info.Tools))
	copy(tools, c.info.Tools)
	return core.WorkspaceInfo{Root: c.info.Root, Tools: tools}
}

// Call sends one tool call to the host and returns its result.
func (c *Client) Call(ctx context.Context, req core.WorkspaceRequest) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, err)
	}
	callID, err := newCallID()
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	env, err := c.callEnv(req)
	if err != nil {
		return core.ToolResult{}, err
	}
	inputs := make([]string, len(req.Inputs))
	copy(inputs, req.Inputs)
	payload := protocol.CallRequest{
		Version:      protocol.Version,
		CallID:       callID,
		Workspace:    req.Workspace,
		Tool:         req.Tool,
		Arguments:    req.Arguments,
		Path:         req.BindingPath,
		ExpectedRoot: req.Root,
		Policy:       policyFrom(req.Policy),
		Env:          env,
		Settings:     settingsFrom(req.Settings),
		Call: protocol.Call{
			SessionID: req.SessionID,
			RunID:     req.RunID,
			Handle:    req.Handle,
			JobID:     req.JobID,
			Service:   req.Service,
			Inputs:    inputs,
		},
	}
	body, err := protocol.Encode(payload, protocol.MaxRequestBytes)
	if err != nil {
		if errors.Is(err, protocol.ErrTooLarge) {
			return core.ToolResult{}, fmt.Errorf("remote workspace %q: request exceeds the size limit", c.name)
		}
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL(c.addr, protocol.RouteCall), bytes.NewReader(body))
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	// A side-effecting call is sent once: no replay body and no redirect.
	httpReq.GetBody = nil
	httpReq.Header.Set(protocol.HeaderAuthorization, protocol.AuthorizationHeader(c.credential))
	httpReq.Header.Set("Content-Type", protocol.ContentTypeJSON)
	httpReq.Header.Set("Accept", protocol.ContentTypeJSON)
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return core.ToolResult{}, mapTransportError(c.name, err)
	}
	defer resp.Body.Close()
	data, err := readLimited(resp, protocol.MaxResponseBytes)
	if err != nil {
		if errors.Is(err, protocol.ErrTooLarge) {
			return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrTooLarge)
		}
		return core.ToolResult{}, mapTransportError(c.name, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return core.ToolResult{}, responseError(c.name, req.Workspace, req.Tool, resp, data)
	}
	var answer protocol.CallResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	containsCredential, err := resultContainsCredential(answer.Result, c.credential)
	if err != nil || containsCredential {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	return resultFrom(answer.Result), nil
}

// Close releases the client's idle connections.
func (c *Client) Close() error {
	c.httpClient.CloseIdleConnections()
	return nil
}

func newCallID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (c *Client) callEnv(req core.WorkspaceRequest) ([]string, error) {
	if req.Tool != bashToolName {
		return []string{}, nil
	}
	env := make([]string, len(req.Env))
	copy(env, req.Env)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == c.credentialEnv || (c.credential != "" && strings.Contains(entry, c.credential)) {
			return nil, fmt.Errorf("remote workspace %q: bash environment must not carry the workspace credential", c.name)
		}
	}
	return env, nil
}

func policyFrom(env core.PrepareEnv) protocol.Policy {
	return protocol.Policy{
		ProtectedPaths:             append([]string{}, env.ProtectedPaths...),
		ReadRoots:                  append([]string{}, env.ReadRoots...),
		RestrictRead:               env.RestrictRead,
		RestrictGrep:               env.RestrictGrep,
		RestrictEdit:               env.RestrictEdit,
		RestrictWrite:              env.RestrictWrite,
		RestrictPatch:              env.RestrictPatch,
		Background:                 env.Background,
		JobsDisabled:               env.JobsDisabled,
		DisableBackgroundShorthand: env.DisableBackgroundShorthand,
		SleepWaitThresholdMS:       env.SleepWaitThreshold.Milliseconds(),
		RunningJobs:                append([]string{}, env.RunningJobs...),
	}
}

func settingsFrom(s core.ToolSettings) protocol.Settings {
	return protocol.Settings{
		BashTimeoutS:        s.BashTimeoutS,
		BashTimeoutNS:       s.BashTimeoutNS,
		ObservationCapChars: s.ObservationCapChars,
		ReadOutputCapChars:  s.ReadOutputCapChars,
	}
}

func resultFrom(r protocol.Result) core.ToolResult {
	out := core.ToolResult{
		Text:       r.Text,
		Structured: r.Structured,
		IsError:    r.IsError,
	}
	if len(r.Attachments) > 0 {
		out.Attachments = make([]core.Attachment, len(r.Attachments))
		for i, a := range r.Attachments {
			out.Attachments[i] = core.Attachment{
				Modality:  core.Modality(a.Modality),
				MediaType: a.MediaType,
				Data:      a.Data,
			}
		}
	}
	return out
}
