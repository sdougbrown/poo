// Package remote is the client for a remote workspace host.
//
// It dials the host's unix or tcp address, performs the authenticated
// handshake, and sends one request per tool call. The credential is read
// from the process environment only at dial time and travels only in the
// Authorization header.
package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// Errors the client reports for a host-side refusal or transport failure.
var (
	ErrAuthentication = errors.New("authentication required")
	ErrUnreachable    = errors.New("workspace host is unreachable")
	ErrProtocol       = errors.New("workspace host returned an invalid response")
	ErrTooLarge       = errors.New("workspace host response is too large")
)

// ResponseError is a non-success HTTP answer with a sanitized message.
type ResponseError struct {
	Status  int
	Message string
}

func (e *ResponseError) Error() string { return e.Message }

const defaultHandshakeTimeout = 10 * time.Second

// Dialer opens authenticated clients for workspace bindings.
type Dialer struct {
	// LookupEnv reads the credential variable; nil uses os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// HandshakeTimeout bounds the info handshake; zero uses 10s.
	HandshakeTimeout time.Duration
	// Client supplies non-transport HTTP client options. Its transport and
	// redirect policy are always replaced by the dedicated dialect routing.
	Client        *http.Client
	testTransport http.RoundTripper
}

// NewDialer returns a Dialer with the default environment lookup and
// handshake timeout.
func NewDialer() *Dialer { return &Dialer{} }

// Dial reads the target's credential, performs the authenticated handshake
// and returns a client for the host's effective root.
func (d *Dialer) Dial(ctx context.Context, target core.WorkspaceTarget) (core.WorkspaceClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("remote workspace %q: %w", target.Name, err)
	}
	if target.CredentialEnv == "" {
		return nil, fmt.Errorf("remote workspace %q: credential environment variable name is required", target.Name)
	}
	lookup := d.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	credential, ok := lookup(target.CredentialEnv)
	if !ok || credential == "" {
		return nil, fmt.Errorf("remote workspace %q: credential environment variable %q is unset", target.Name, target.CredentialEnv)
	}
	addr, err := protocol.ParseAddress(target.Address)
	if err != nil {
		return nil, fmt.Errorf("remote workspace %q: %w", target.Name, err)
	}
	httpClient := d.httpClient(addr)
	timeout := d.HandshakeTimeout
	if timeout <= 0 {
		timeout = defaultHandshakeTimeout
	}
	handshakeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	info, err := handshake(handshakeCtx, httpClient, addr, target, credential)
	if err != nil {
		httpClient.CloseIdleConnections()
		return nil, err
	}
	return &Client{
		name:          target.Name,
		address:       target.Address,
		addr:          addr,
		credential:    credential,
		credentialEnv: target.CredentialEnv,
		info:          info,
		httpClient:    httpClient,
	}, nil
}

func (d *Dialer) httpClient(addr protocol.Address) *http.Client {
	var transport http.RoundTripper = d.transport(addr)
	if d.testTransport != nil {
		transport = d.testTransport
	}
	client := &http.Client{Transport: transport, CheckRedirect: noRedirect}
	if d.Client != nil {
		copied := *d.Client
		copied.Transport = transport
		copied.CheckRedirect = noRedirect
		client = &copied
	}
	return client
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (d *Dialer) transport(addr protocol.Address) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		// No environment proxy and no second dial path: every request goes
		// to the parsed target address.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if addr.Scheme == "unix" {
				return dialer.DialContext(ctx, "unix", addr.Target)
			}
			return dialer.DialContext(ctx, "tcp", addr.Target)
		},
		DisableCompression:  true,
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	}
}

func endpointURL(addr protocol.Address, route string) string {
	host := addr.Target
	if addr.Scheme == "unix" {
		host = "workspace"
	}
	return (&url.URL{Scheme: "http", Host: host, Path: route}).String()
}

func handshake(ctx context.Context, client *http.Client, addr protocol.Address, target core.WorkspaceTarget, credential string) (core.WorkspaceInfo, error) {
	body, err := protocol.Encode(protocol.InfoRequest{Version: protocol.Version, Path: target.Path}, protocol.MaxRequestBytes)
	if err != nil {
		return core.WorkspaceInfo{}, fmt.Errorf("remote workspace %q: %w", target.Name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL(addr, protocol.RouteInfo), bytes.NewReader(body))
	if err != nil {
		return core.WorkspaceInfo{}, fmt.Errorf("remote workspace %q: %w", target.Name, ErrProtocol)
	}
	req.Header.Set(protocol.HeaderAuthorization, protocol.AuthorizationHeader(credential))
	req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	req.Header.Set("Accept", protocol.ContentTypeJSON)
	resp, err := client.Do(req)
	if err != nil {
		return core.WorkspaceInfo{}, mapTransportError(target.Name, err)
	}
	defer resp.Body.Close()
	data, err := readLimited(resp, protocol.MaxResponseBytes)
	if err != nil {
		if errors.Is(err, protocol.ErrTooLarge) {
			return core.WorkspaceInfo{}, fmt.Errorf("remote workspace %q: %w", target.Name, ErrTooLarge)
		}
		return core.WorkspaceInfo{}, mapTransportError(target.Name, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return core.WorkspaceInfo{}, responseError(target.Name, "", "", resp, data)
	}
	var payload protocol.InfoResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &payload); err != nil {
		return core.WorkspaceInfo{}, fmt.Errorf("remote workspace %q: %w", target.Name, ErrProtocol)
	}
	if payload.Version != protocol.Version || payload.Root == "" || !filepath.IsAbs(payload.Root) {
		return core.WorkspaceInfo{}, fmt.Errorf("remote workspace %q: %w", target.Name, ErrProtocol)
	}
	if infoContainsCredential(payload, credential) {
		return core.WorkspaceInfo{}, fmt.Errorf("remote workspace %q: %w", target.Name, ErrProtocol)
	}
	tools := make([]string, len(payload.Tools))
	copy(tools, payload.Tools)
	return core.WorkspaceInfo{Root: payload.Root, Tools: tools}, nil
}

func readLimited(resp *http.Response, limit int64) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, protocol.ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, protocol.ErrTooLarge
	}
	return data, nil
}

func responseError(name, workspace, tool string, resp *http.Response, data []byte) error {
	status := resp.StatusCode
	if status == http.StatusUnauthorized {
		return fmt.Errorf("remote workspace %q: %w", name, ErrAuthentication)
	}
	if status >= 300 && status < 400 {
		return fmt.Errorf("remote workspace %q: %w", name, ErrProtocol)
	}
	var payload protocol.ErrorResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &payload); err != nil {
		return fmt.Errorf("remote workspace %q: %w", name, ErrProtocol)
	}
	message := mapRefusal(payload.Message, workspace, tool, status)
	return fmt.Errorf("remote workspace %q: %w", name, &ResponseError{Status: status, Message: message})
}

var boundedHostRefusals = map[string]struct{}{
	"workspace host: authentication required":                     {},
	"workspace host: route not found":                             {},
	"workspace host: method not allowed":                          {},
	"workspace host: unsupported protocol version":                {},
	"workspace host: requested path is invalid":                   {},
	"workspace host: requested path is not an existing directory": {},
	"workspace host: requested path is outside the host root":     {},
	"workspace host: workspace name is required":                  {},
	"workspace host: tool name is required":                       {},
	"workspace host: call id is required":                         {},
	"workspace host: request body too large":                      {},
	"workspace host: invalid request body":                        {},
	"workspace host: call not found":                              {},
}

func mapRefusal(message, workspace, tool string, status int) string {
	if _, ok := boundedHostRefusals[message]; ok {
		return message
	}
	if ws, t, ok := parseToolRefusal(message, "does not link", ""); ok {
		if validRefusalName(workspace) && validRefusalName(tool) {
			return fmt.Sprintf("workspace %q does not link tool %q", workspace, tool)
		}
		if validRefusalName(ws) && validRefusalName(t) {
			return fmt.Sprintf("workspace %q does not link tool %q", ws, t)
		}
	}
	if ws, t, ok := parseToolRefusal(message, "cannot run", " on this host"); ok {
		if validRefusalName(workspace) && validRefusalName(tool) {
			return fmt.Sprintf("workspace %q cannot run tool %q on this host", workspace, tool)
		}
		if validRefusalName(ws) && validRefusalName(t) {
			return fmt.Sprintf("workspace %q cannot run tool %q on this host", ws, t)
		}
	}
	return fmt.Sprintf("workspace host returned status %d", status)
}

func parseToolRefusal(message, verb, suffix string) (string, string, bool) {
	rest, ok := strings.CutPrefix(message, `workspace "`)
	if !ok {
		return "", "", false
	}
	workspace, rest, ok := strings.Cut(rest, `" `+verb+` tool "`)
	if !ok {
		return "", "", false
	}
	tool, rest, ok := strings.Cut(rest, `"`)
	if !ok || rest != suffix {
		return "", "", false
	}
	return workspace, tool, true
}

func validRefusalName(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > 128 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func mapTransportError(name string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("remote workspace %q: %w", name, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("remote workspace %q: %w", name, context.DeadlineExceeded)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("remote workspace %q: %w", name, context.DeadlineExceeded)
	}
	return fmt.Errorf("remote workspace %q: %w", name, ErrUnreachable)
}
