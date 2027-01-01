// Package protocol holds the vocabulary a remote workspace host and its
// client speak.
//
// It imports the standard library only. A reader of the messages names them
// without linking the host that serves them or the client that calls them.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Version is the protocol version every request and response carries.
const Version = 1

// Size limits for one request or response body, in bytes.
const (
	MaxRequestBytes  = 16 << 20
	MaxResponseBytes = 64 << 20
)

// Header and route names shared by the host and the client.
const (
	HeaderAuthorization = "Authorization"
	BearerPrefix        = "Bearer "
	ContentTypeJSON     = "application/json"

	RouteInfo   = "/v1/info"
	RouteCall   = "/v1/call"
	RouteCancel = "/v1/cancel"
)

// ErrTooLarge reports a message beyond the protocol's size limit.
var ErrTooLarge = errors.New("workspace protocol: message exceeds size limit")

// Address is a parsed workspace host address.
type Address struct {
	// Scheme is "unix" or "tcp".
	Scheme string
	// Target is the absolute socket path for unix, or host:port for tcp.
	Target string
}

// ParseAddress parses a workspace host address: unix:///absolute/path or
// tcp://host:port. Userinfo, query strings, fragments and relative or empty
// targets are refused.
func ParseAddress(raw string) (Address, error) {
	if hasControl(raw) {
		return Address{}, errors.New("workspace address: contains control characters")
	}
	if strings.ContainsAny(raw, "?#") {
		return Address{}, errors.New("workspace address: takes no query or fragment")
	}
	switch {
	case strings.HasPrefix(raw, "unix://"):
		u, err := url.Parse(raw)
		if err != nil {
			return Address{}, errors.New("workspace address: malformed unix address")
		}
		if u.User != nil || u.Host != "" || u.Opaque != "" {
			return Address{}, errors.New("workspace address: unix address takes no host, query or fragment")
		}
		if hasControl(u.Path) {
			return Address{}, errors.New("workspace address: contains control characters")
		}
		if u.Path == "" || !strings.HasPrefix(u.Path, "/") {
			return Address{}, errors.New("workspace address: unix address needs an absolute path")
		}
		return Address{Scheme: "unix", Target: u.Path}, nil
	case strings.HasPrefix(raw, "tcp://"):
		u, err := url.Parse(raw)
		if err != nil {
			return Address{}, errors.New("workspace address: malformed tcp address")
		}
		if u.User != nil || u.Path != "" || u.Opaque != "" {
			return Address{}, errors.New("workspace address: tcp address takes no user, path, query or fragment")
		}
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil || host == "" || strings.TrimSpace(host) != host || hasControl(host) || hasControl(port) {
			return Address{}, errors.New("workspace address: tcp address needs host:port")
		}
		number, err := strconv.Atoi(port)
		if err != nil || number < 0 || number > 65535 {
			return Address{}, errors.New("workspace address: tcp address has an invalid port")
		}
		return Address{Scheme: "tcp", Target: net.JoinHostPort(host, port)}, nil
	default:
		return Address{}, errors.New("workspace address: scheme must be unix or tcp")
	}
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// AuthorizationHeader formats a credential for the Authorization header.
func AuthorizationHeader(credential string) string {
	return BearerPrefix + credential
}

// BearerCredential extracts the credential from one Authorization header
// value. It accepts the "Bearer <credential>" form alone.
func BearerCredential(header string) (string, bool) {
	if !strings.HasPrefix(header, BearerPrefix) {
		return "", false
	}
	credential := strings.TrimPrefix(header, BearerPrefix)
	if credential == "" || hasControl(credential) {
		return "", false
	}
	return credential, true
}

// InfoRequest is the authenticated handshake request. Path names an optional
// directory below the host root; the credential never travels here.
type InfoRequest struct {
	Version int    `json:"version"`
	Path    string `json:"path,omitempty"`
}

// InfoResponse is the handshake answer. Root is the canonical effective root
// for the requested binding path.
type InfoResponse struct {
	Version int      `json:"version"`
	Root    string   `json:"root"`
	Tools   []string `json:"tools"`
}

// CallRequest is one tool call sent to the host.
type CallRequest struct {
	Version      int             `json:"version"`
	CallID       string          `json:"call_id"`
	Workspace    string          `json:"workspace"`
	Tool         string          `json:"tool"`
	Arguments    json.RawMessage `json:"arguments,omitempty"`
	Path         string          `json:"path,omitempty"`
	ExpectedRoot string          `json:"expected_root,omitempty"`
	Policy       Policy          `json:"policy"`
	Env          []string        `json:"env"`
	Settings     Settings        `json:"settings"`
	Call         Call            `json:"call"`
}

// Policy is the client-side snapshot of the session's policy. The host's own
// policy stays mandatory and can only be tightened by these fields.
type Policy struct {
	ProtectedPaths             []string `json:"protected_paths,omitempty"`
	ReadRoots                  []string `json:"read_roots,omitempty"`
	RestrictRead               bool     `json:"restrict_read,omitempty"`
	RestrictGrep               bool     `json:"restrict_grep,omitempty"`
	RestrictEdit               bool     `json:"restrict_edit,omitempty"`
	RestrictWrite              bool     `json:"restrict_write,omitempty"`
	RestrictPatch              bool     `json:"restrict_patch,omitempty"`
	Background                 bool     `json:"background,omitempty"`
	JobsDisabled               bool     `json:"jobs_disabled,omitempty"`
	DisableBackgroundShorthand bool     `json:"disable_background_shorthand,omitempty"`
	SleepWaitThresholdMS       int64    `json:"sleep_wait_threshold_ms,omitempty"`
	RunningJobs                []string `json:"running_jobs,omitempty"`
}

// Settings are the tool settings the call runs with.
type Settings struct {
	BashTimeoutS        int   `json:"bash_timeout_s,omitempty"`
	BashTimeoutNS       int64 `json:"bash_timeout_ns,omitempty"`
	ObservationCapChars int   `json:"observation_cap_chars,omitempty"`
	ReadOutputCapChars  int   `json:"read_output_cap_chars,omitempty"`
}

// Call carries the call's session and job identity.
type Call struct {
	SessionID string   `json:"session_id,omitempty"`
	RunID     string   `json:"run_id,omitempty"`
	Handle    string   `json:"handle,omitempty"`
	JobID     string   `json:"job_id,omitempty"`
	Service   bool     `json:"service,omitempty"`
	Inputs    []string `json:"inputs,omitempty"`
}

// Result is a tool call's result as the host returns it.
type Result struct {
	Text        string          `json:"text"`
	Attachments []Attachment    `json:"attachments,omitempty"`
	Structured  json.RawMessage `json:"structured,omitempty"`
	IsError     bool            `json:"is_error,omitempty"`
}

// Attachment is one file a tool returned beside its text.
type Attachment struct {
	Modality  string `json:"modality"`
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// UnmarshalJSON requires a result object with a present text field.
func (r *Result) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("workspace protocol: result is null")
	}
	var wire struct {
		Text        *string         `json:"text"`
		Attachments []Attachment    `json:"attachments,omitempty"`
		Structured  json.RawMessage `json:"structured,omitempty"`
		IsError     bool            `json:"is_error,omitempty"`
	}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	if wire.Text == nil {
		return errors.New("workspace protocol: result text is required")
	}
	r.Text = *wire.Text
	r.Attachments = wire.Attachments
	r.Structured = wire.Structured
	r.IsError = wire.IsError
	return nil
}

// CallResponse wraps the result of a successful call.
type CallResponse struct {
	Result Result `json:"result"`
}

// UnmarshalJSON requires a present non-null result object.
func (c *CallResponse) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("workspace protocol: call response is null")
	}
	var wire struct {
		Result json.RawMessage `json:"result"`
	}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	raw := bytes.TrimSpace(wire.Result)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return errors.New("workspace protocol: call response result is required")
	}
	var result Result
	if err := decodeStrict(raw, &result); err != nil {
		return err
	}
	c.Result = result
	return nil
}

// CancelRequest asks the host to cancel the named active call.
type CancelRequest struct {
	CallID string `json:"call_id"`
}

// ErrorResponse is the host's error answer.
type ErrorResponse struct {
	Message string `json:"message"`
}

// Decode reads one strict JSON value from r, refusing unknown fields,
// trailing data and values larger than limit bytes.
func Decode(r io.Reader, limit int64, v any) error {
	if limit < 0 {
		return fmt.Errorf("workspace protocol: invalid limit %d", limit)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return fmt.Errorf("workspace protocol: reading message: %w", err)
	}
	if int64(len(data)) > limit {
		return ErrTooLarge
	}
	return decodeStrict(data, v)
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("workspace protocol: decoding message: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("workspace protocol: trailing data after message")
		}
		return fmt.Errorf("workspace protocol: decoding message: %w", err)
	}
	return nil
}

// Encode marshals v and refuses a message larger than limit bytes.
func Encode(v any, limit int64) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("workspace protocol: encoding message: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, nil
}
