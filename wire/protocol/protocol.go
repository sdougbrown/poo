// Package protocol holds poo's public wire contract.
//
// The contract is JSON-RPC 2.0 over a byte stream, one JSON object per
// line. The types in this package are the contract: a client depends on
// them, and a server that speaks them is a poo server.
//
// The package imports the standard library only, so a client can depend
// on the contract without pulling the rest of poo in.
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// The methods a client calls and the server announces.
//
// The names are namespaced by what they act on: "poo/" is the binary
// itself, "session/" is a session, "run/" is a run and "job/" is a
// background tool call.
const (
	// MethodInitialize is the handshake. It is the only method a client
	// may call before the handshake is done.
	MethodInitialize = "poo/initialize"
	// MethodSessionCreate starts a session.
	MethodSessionCreate = "session/create"
	// MethodSessionLoad opens a recorded session.
	MethodSessionLoad = "session/load"
	// MethodSessionFork copies a session up to a cut into a new one.
	MethodSessionFork = "session/fork"
	// MethodSessionResumeRun resumes the run a durable session holds.
	MethodSessionResumeRun = "session/resume_run"
	// MethodSessionGet reports a session's state.
	MethodSessionGet = "session/get"
	// MethodSessionRename sets or clears a session's name. The name is a
	// session-log fact, so a rename is allowed while a run is active.
	MethodSessionRename = "session/rename"
	// MethodSessionList pages the sessions a store holds.
	MethodSessionList = "session/list"
	// MethodSessionConfigure changes a session between its runs.
	MethodSessionConfigure = "session/configure"
	// MethodSessionCompact compacts an idle session on demand.
	MethodSessionCompact = "session/compact"
	// MethodSessionFocus sets the repository the session is working in.
	MethodSessionFocus = "session/focus"
	// MethodSessionClose closes a session.
	MethodSessionClose = "session/close"
	// MethodSessionAttach replays a session's opening to the calling
	// connection and streams its events to it live.
	//
	// It is served only by a server whose hub is shared: a private-hub
	// server answers it with method_not_found, the way a build without
	// the view host answers view/*.
	MethodSessionAttach = "session/attach"
	// MethodSessionDetach ends the calling connection's attachment to a
	// session. The session itself keeps running.
	MethodSessionDetach = "session/detach"
	// MethodSessionHistory pages a session's history.
	MethodSessionHistory = "session/history"
	// MethodSessionEventAttachments pages one retained event’s attachment metadata.
	MethodSessionEventAttachments = "session/event_attachments"
	// MethodSessionSubmission looks up a submission in the session window.
	MethodSessionSubmission = "session/submission"
	// MethodSessionToolInput returns one recorded tool call's full arguments.
	MethodSessionToolInput = "session/tool_input"
	// MethodSessionFeedInput returns one recorded feed input's full rendered
	// text.
	MethodSessionFeedInput = "session/feed_input"
	// MethodSessionLiveState returns a session's live state snapshot.
	MethodSessionLiveState = "session/live_state"
	// MethodSessionLiveStateChanged is the server's invalidation hint
	// telling a live_state client that a newer revision exists.
	MethodSessionLiveStateChanged = "session/live_state_changed"
	// MethodModelsList returns the effective model catalog.
	MethodModelsList = "models/list"
	// MethodModelsChanged tells clients to reread models/list without refreshing.
	MethodModelsChanged = "models/changed"
	// MethodRunPrompt starts a run.
	MethodRunPrompt = "run/prompt"
	// MethodRunMessage sends a message to the active run.
	MethodRunMessage = "run/message"
	// MethodRunInspect reports a session's state and events.
	MethodRunInspect = "run/inspect"
	// MethodRunCancel ends the active run.
	MethodRunCancel = "run/cancel"
	// MethodRunBackground moves a running call to a job.
	MethodRunBackground = "run/background"
	// MethodJobCancel stops one background job.
	MethodJobCancel = "job/cancel"
	// MethodSettingsGet returns the effective settings.
	MethodSettingsGet = "settings/get"
	// MethodPermissionAsk is the server's ask to the client. The client
	// echoes the request's opaque transport ID, not params.ask_id.
	//
	// Only a client that declared the permission_answers capability in
	// poo/initialize receives asks. A client that did not is never
	// asked: every ask falls back, and the session's create and load
	// results say so in their warnings.
	MethodPermissionAsk = "permission/ask"
	// MethodPermissionResolved is the notification that retires a
	// prompt the client is showing: another attachment answered the
	// ask first, or the ask fell back. The attachment whose answer won
	// does not receive it — its own answer is the decision, and the
	// ask's own result acknowledges that — but every other attachment
	// that received the ask does, so no client is left holding a prompt
	// that is already resolved.
	MethodPermissionResolved = "permission/resolved"
	// MethodEvent is the notification the server sends for every
	// session event.
	MethodEvent = "event"
	// MethodViewOpen opens a view on a session, retiring any open one.
	MethodViewOpen = "view/open"
	// MethodViewResize tells the view the client's new size.
	MethodViewResize = "view/resize"
	// MethodViewIntent runs an intent through the view.
	MethodViewIntent = "view/intent"
	// MethodViewForm returns a form to render.
	MethodViewForm = "view/form"
	// MethodViewFormSubmit submits a form.
	MethodViewFormSubmit = "view/form_submit"
	// MethodViewClose closes the view.
	MethodViewClose = "view/close"
	// MethodViewUpdate is the server's notification of a view's change.
	MethodViewUpdate = "view/update"
)

// The JSON-RPC codes the server uses.
//
// The first five are the ones JSON-RPC 2.0 defines. The last three are
// in the implementation-defined range: they say what the server refused
// and why, and the data code carries the detail.
const (
	// CodeParseError means the line was not JSON.
	CodeParseError = -32700
	// CodeInvalidRequest means the line was JSON but not a request.
	CodeInvalidRequest = -32600
	// CodeMethodNotFound means the server has no such method.
	CodeMethodNotFound = -32601
	// CodeInvalidParams means the params were not what the method
	// takes.
	CodeInvalidParams = -32602
	// CodeInternalError means the server failed in a way the client
	// cannot act on.
	CodeInternalError = -32603
	// CodeServerError is the implementation-defined code for the
	// server's own refusals: a session that is not there, a session
	// that is busy, a model the settings do not name.
	CodeServerError = -32000
	// CodeVersionUnsupported means the client and the server speak no
	// common protocol version.
	CodeVersionUnsupported = -32001
	// CodeNotInitialized means the client called a method before the
	// handshake.
	CodeNotInitialized = -32002
)

// The codes the error's data carries.
//
// The data code is what a client branches on: the JSON-RPC code says
// what kind of failure it was, and the data code says which one.
const (
	// DataParseError means the line was not JSON.
	DataParseError = "parse_error"
	// DataInvalidRequest means the line was not a request.
	DataInvalidRequest = "invalid_request"
	// DataMethodNotFound means the server has no such method.
	DataMethodNotFound = "method_not_found"
	// DataInvalidParams means the params were wrong.
	DataInvalidParams = "invalid_params"
	// DataInvalidSettings means the settings a session was asked for
	// describe no session this binary can build: a prompt file that does
	// not render, for instance.
	DataInvalidSettings = "invalid_settings"
	// DataUnknownField means the params held a field the method does
	// not know.
	DataUnknownField = "unknown_field"
	// DataNotInitialized means the handshake has not happened.
	DataNotInitialized = "not_initialized"
	// DataProtocolVersionUnsupported means no version is common to the
	// client and the server.
	DataProtocolVersionUnsupported = "protocol_version_unsupported"
	// DataSessionNotFound means the store holds no such session.
	DataSessionNotFound = "session_not_found"
	// DataSessionLocked means another process holds the session's lock.
	DataSessionLocked = "session_locked"
	// DataLeaseLost means another owner took over the session's lease.
	DataLeaseLost = "lease_lost"
	// DataSessionExists means the store already holds that session.
	DataSessionExists = "session_exists"
	// DataSessionBroken means the session's store failed.
	DataSessionBroken = "session_broken"
	// DataSessionClosed means the session is closing or closed.
	DataSessionClosed = "session_closed"
	// DataSessionIncompatible means the session does not fit this
	// build.
	DataSessionIncompatible = "session_incompatible"
	// DataBusy means the session already has a run.
	DataBusy = "busy"
	// DataCompactionUnavailable means compaction is disabled or unavailable
	// for the session.
	DataCompactionUnavailable = "compaction_unavailable"
	// DataCompactionFailed means a compaction produced an invalid result or
	// could not run for the active model or transport.
	DataCompactionFailed = "compaction_failed"
	// DataSessionBusy means a conditional close would disrupt another client or active work.
	DataSessionBusy = "session_busy"
	// DataSubmissionConflict means the ID is bound to different input.
	DataSubmissionConflict = "submission_conflict"
	// DataNoPendingRun means the session has no run to continue.
	DataNoPendingRun = "no_pending_run"
	// DataNotRunning means the session has no run that could take the
	// request.
	DataNotRunning = "not_running"
	// DataCallNotBackgroundable means the call cannot move to a job.
	DataCallNotBackgroundable = "call_not_backgroundable"
	// DataRunNotFound means the session has no such run.
	DataRunNotFound = "run_not_found"
	// DataToolCallNotFound means the run has no call with that handle.
	DataToolCallNotFound = "tool_call_not_found"
	// DataFeedInputNotFound means the session has no feed input with that id.
	DataFeedInputNotFound = "feed_input_not_found"
	// DataEventNotFound means the session does not retain the requested input event.
	DataEventNotFound = "event_not_found"
	// DataUnknownModel means the settings do not name that model.
	DataUnknownModel = "unknown_model"
	// DataUnknownProfile means the binary does not offer that profile.
	DataUnknownProfile = "unknown_profile"
	// DataUnsupportedMode means the persistence mode is not supported.
	DataUnsupportedMode = "unsupported_mode"
	// DataCodecMismatch means the log was written in a format the codec
	// does not know.
	DataCodecMismatch = "codec_mismatch"
	// DataNoPolicy means the prune had no policy.
	DataNoPolicy = "no_policy"
	// DataCorruptLog means the log does not hold a session.
	DataCorruptLog = "corrupt_log"
	// DataForkCut means a fork's cut is not a turn boundary: the records
	// before it leave a run, an ask, a job, a feed attempt or an input
	// open.
	DataForkCut = "fork_cut"
	// DataUnansweredCall means the session holds a tool call with no
	// result.
	DataUnansweredCall = "unanswered_call"
	// DataStoreError means the store could not read or write a
	// session.
	DataStoreError = "store_error"
	// DataLiveStateTooLarge means even the minimal live-state form does
	// not fit the response frame budget.
	DataLiveStateTooLarge = "live_state_too_large"
	// DataAttachReset means the sequence number an attach or an inspect
	// named falls below the oldest event the hub still holds. The client
	// rebuilds its view instead: it pages session/history for the
	// records and pulls session/live_state for the present.
	DataAttachReset = "attach_reset"
	// DataNotAttached means the connection holds no attachment to the
	// session it named, so there is nothing to detach.
	DataNotAttached = "not_attached"
	// DataInternalError means the server failed in a way the client
	// cannot act on.
	DataInternalError = "internal_error"
	// DataUnsupportedAttachment means the binary cannot resolve references
	// or the session's model does not read an attachment's modality.
	DataUnsupportedAttachment = "unsupported_attachment"
	// DataViewNotNegotiated means the client called a view method without
	// the view surface negotiated: it declared no view, or declared it
	// without live_state.
	DataViewNotNegotiated = "view_not_negotiated"
	// DataViewNotOpen means the session has no open view.
	DataViewNotOpen = "view_not_open"
	// DataUnknownIntent means the view has no such intent.
	DataUnknownIntent = "unknown_intent"
	// DataIntentUnavailable means the intent cannot run now; the detail
	// says why.
	DataIntentUnavailable = "intent_unavailable"
	// DataProtectedIntent means the intent answers a permission ask, which
	// only the client's own ask UI may do.
	DataProtectedIntent = "protected_intent"
	// DataViewArgsInvalid means an intent's arguments were not the ones it
	// takes.
	DataViewArgsInvalid = "view_args_invalid"
	// DataUnknownForm means the view has no such form.
	DataUnknownForm = "unknown_form"
	// DataFormInvalid means the submitted values break the form's rules.
	DataFormInvalid = "form_invalid"
)

// Version is the protocol version this build speaks.
//
// A version is bumped when a shape changes or goes away. Within a
// version the server may add methods, event types and optional fields,
// and every addition but a capabilities key is announced in the
// handshake.
const Version = 1

// Request is one request from a client.
//
// A request without an id is a notification: the server acts on it and
// answers nothing.
type Request struct {
	// JSONRPC is the protocol version of the message. It is "2.0".
	JSONRPC string `json:"jsonrpc"`
	// ID is the request's id. The server echoes it in the response.
	ID json.RawMessage `json:"id,omitempty"`
	// Method is the method the client calls.
	Method string `json:"method"`
	// Params is the method's params object.
	Params json.RawMessage `json:"params,omitempty"`
}

// Response is one response to a client.
//
// A response carries either a result or an error, never both.
type Response struct {
	// JSONRPC is the protocol version of the message. It is "2.0".
	JSONRPC string `json:"jsonrpc"`
	// ID is the id of the request the response answers.
	ID json.RawMessage `json:"id,omitempty"`
	// Result is the result of the request.
	Result json.RawMessage `json:"result,omitempty"`
	// Error is the failure of the request.
	Error *Error `json:"error,omitempty"`
}

// Notification is one message the server sends without being asked.
//
// The server sends the event notifications and the permission asks. An
// ask is a request, though: it has an id, and the client answers it.
type Notification struct {
	// JSONRPC is the protocol version of the message. It is "2.0".
	JSONRPC string `json:"jsonrpc"`
	// Method is the method the notification carries.
	Method string `json:"method"`
	// Params is the notification's params object.
	Params json.RawMessage `json:"params,omitempty"`
}

// Error is a failure the server reports.
//
// The code says what kind of failure it was, and the data code says
// which one: a client branches on the data code.
type Error struct {
	// Code is the JSON-RPC code.
	Code int `json:"code"`
	// Message says what happened, in words.
	Message string `json:"message"`
	// Data carries the machine-readable refusal and any recovery data.
	Data *ErrorData `json:"data,omitempty"`
}

// Error reads as the refusal's own message, so a wrapped refusal keeps its
// structured self reachable with errors.As.
func (e *Error) Error() string { return e.Message }

// ErrorData is what an error's data carries.
type ErrorData struct {
	// Code is the machine-readable code, e.g. "session_not_found".
	Code string `json:"code"`
	// Detail says what happened, in words. It repeats the error's own
	// message when there is nothing more to say.
	Detail string `json:"detail,omitempty"`
	// Recovery may accompany attach_reset for clients that negotiated live_state.
	Recovery *AttachRecovery `json:"recovery,omitempty"`
	// A session_busy refusal includes all four values, even zero. Attachments
	// counts every connection, including the caller when attached.
	Attachments *int  `json:"attachments,omitempty"`
	Running     *bool `json:"running,omitempty"`
	ActiveJobs  *int  `json:"active_jobs,omitempty"`
	ActiveFeeds *int  `json:"active_feeds,omitempty"`
}

// AttachRecovery describes how to rebuild a view after an attach reset.
type AttachRecovery struct {
	Opening int64 `json:"opening"`
	// HistoryBeforeSeq is the exclusive upper bound in record sequences.
	HistoryBeforeSeq int64 `json:"history_before_seq"`
	// AfterSeq is the retry cursor in wire event sequences.
	AfterSeq int64 `json:"after_seq"`
	// RetainedAfterSeq is the oldest accepted cursor at the time of refusal.
	RetainedAfterSeq int64            `json:"retained_after_seq"`
	Cause            AttachResetCause `json:"cause"`
}

// AttachResetCause identifies the limit that refused the replay.
type AttachResetCause string

const (
	AttachCursorExpired  AttachResetCause = "cursor_expired"
	AttachReplayOverflow AttachResetCause = "replay_overflow"
)

// ParamsError is a params object the server refused.
//
// The code says which kind of refusal it was: an unknown field is not
// the same failure as a value of the wrong type.
type ParamsError struct {
	// Code is the data code: DataUnknownField or DataInvalidParams.
	Code string
	// Message says what was wrong.
	Message string
	// Field is the name of the unknown field, when there is one.
	Field string
}

// Error returns the failure's message.
func (e *ParamsError) Error() string { return e.Message }

// DecodeParams decodes a params object into a value, strictly.
//
// A params object that holds a field the shape does not know is an
// unknown field, and a params object that is not an object at all is
// invalid. An omitted params object takes the shape's defaults.
//
// The failure is a *ParamsError, so the caller can tell the two apart.
func DecodeParams(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	if isNull(raw) {
		return &ParamsError{Code: DataInvalidParams, Message: "the params are null"}
	}
	if err := checkParams(raw, reflect.TypeOf(v), ""); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &ParamsError{Code: DataInvalidParams, Message: err.Error()}
	}
	return nil
}

// checkParams walks a params object and the shape it decodes into.
//
// A field the shape does not have is an unknown field, and a field
// whose value is null is invalid: the contract says an omitted field
// takes its default and an explicit null is refused. The walk covers
// the nested objects and arrays the shapes define, so the two rules
// hold at every depth.
func checkParams(raw json.RawMessage, shape reflect.Type, path string) *ParamsError {
	if isNull(raw) {
		name := path
		if name == "" {
			name = "params"
		}
		return &ParamsError{Code: DataInvalidParams, Message: fmt.Sprintf("the field %q is null", name)}
	}
	for shape != nil && shape.Kind() == reflect.Pointer {
		shape = shape.Elem()
	}
	if shape == nil {
		return nil
	}
	switch shape.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil
		}
		known := jsonFields(shape)
		for name, value := range fields {
			field, ok := known[name]
			if !ok {
				return &ParamsError{
					Code:    DataUnknownField,
					Message: fmt.Sprintf("json: unknown field %q", name),
					Field:   name,
				}
			}
			if err := checkParams(value, field, joinPath(path, name)); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil
		}
		for i, item := range items {
			if err := checkParams(item, shape.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil
		}
		for name, value := range entries {
			if err := checkParams(value, shape.Elem(), joinPath(path, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// jsonFields returns the fields a shape decodes from a JSON object, by
// their JSON names.
func jsonFields(shape reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, shape.NumField())
	for i := 0; i < shape.NumField(); i++ {
		field := shape.Field(i)
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "" {
			name = field.Name
		}
		fields[name] = field.Type
	}
	return fields
}

// joinPath names a nested field the way the failure reports it.
func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// isNull reports whether a raw message is the JSON null.
func isNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// Errorf returns an error with a data code and a message.
//
// The wire builds its failures with it, so every failure carries the
// code a client branches on.
func Errorf(code int, dataCode, format string, args ...any) *Error {
	msg := fmt.Sprintf(format, args...)
	return &Error{
		Code:    code,
		Message: msg,
		Data:    &ErrorData{Code: dataCode, Detail: msg},
	}
}
