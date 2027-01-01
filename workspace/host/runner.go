package host

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	safeexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/codegraph"
	"github.com/sdougbrown/poo/tool/edit"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/patch"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
	"github.com/sdougbrown/poo/workspace/protocol"
)

const maxErrorTextBytes = 16 << 10

var errInvalidRequestPolicy = errors.New("the request policy is invalid")

// hostBoundary is the host's selected-workspace confinement: a host call
// never reaches outside its effective root.
const hostBoundary = true

var fileToolNames = map[string]bool{
	"read":      true,
	"write":     true,
	"edit":      true,
	"grep":      true,
	"patch":     true,
	"codegraph": true,
}

// standardTools returns the tools a host links when Config.Tools is nil.
// codegraph is tree-only: it has no embedder and no language-server locator.
// Bash runs under the host's validated containment executor; there is no
// local Bash path.
func standardTools(executor safeexec.Executor) map[string]core.Tool {
	return map[string]core.Tool{
		"read":      read.New(),
		"write":     write.New(),
		"edit":      edit.New(),
		"grep":      grep.New(),
		"patch":     patch.New(),
		"codegraph": codegraph.New(),
		"bash":      bash.New(bash.WithExecutor(executor)),
	}
}

// hostPolicy is the immutable policy the host was started with.
type hostPolicy struct {
	protectedPaths []string
	protected      *protect.Set
	restrictRead   bool
	restrictGrep   bool
	restrictEdit   bool
	restrictWrite  bool
	restrictPatch  bool
}

func hostPolicyFrom(cfg Config) (hostPolicy, error) {
	for _, glob := range cfg.ProtectedPaths {
		if strings.ContainsAny(glob, "\x00\r\n") {
			return hostPolicy{}, errors.New("invalid protected path glob")
		}
	}
	protected, err := protect.Compile(cfg.ProtectedPaths)
	if err != nil {
		return hostPolicy{}, fmt.Errorf("invalid protected path glob: %w", err)
	}
	return hostPolicy{
		protectedPaths: append([]string(nil), cfg.ProtectedPaths...),
		protected:      protected,
		restrictRead:   cfg.RestrictRead,
		restrictGrep:   cfg.RestrictGrep,
		restrictEdit:   cfg.RestrictEdit,
		restrictWrite:  cfg.RestrictWrite,
		restrictPatch:  cfg.RestrictPatch,
	}, nil
}

// effectivePolicy is one request's policy: the host's immutable policy with
// the request's additive tightening. Request read roots are never granted.
type effectivePolicy struct {
	protectedPaths             []string
	protected                  *protect.Set
	restrictRead               bool
	restrictGrep               bool
	restrictEdit               bool
	restrictWrite              bool
	restrictPatch              bool
	background                 bool
	jobsDisabled               bool
	disableBackgroundShorthand bool
	sleepWaitThreshold         time.Duration
	runningJobs                []string
	prepareEnvHook             func()
}

// restriction merges a host policy restriction with a request restriction.
// The selected workspace boundary is always restricted: both policies can
// turn the same restriction on, never remove it.
func restriction(host, request bool) bool {
	return host || request || hostBoundary
}

func (h *Host) mergePolicy(request protocol.Policy) (effectivePolicy, error) {
	if h.mergePolicyHook != nil {
		h.mergePolicyHook()
	}
	for _, glob := range request.ProtectedPaths {
		if strings.ContainsAny(glob, "\x00\r\n") {
			return effectivePolicy{}, errInvalidRequestPolicy
		}
	}
	globs := make([]string, 0, len(h.policy.protectedPaths)+len(request.ProtectedPaths))
	globs = append(globs, h.policy.protectedPaths...)
	globs = append(globs, request.ProtectedPaths...)
	protected, err := protect.Compile(globs)
	if err != nil {
		return effectivePolicy{}, errInvalidRequestPolicy
	}
	return effectivePolicy{
		protectedPaths:             globs,
		protected:                  protected,
		restrictRead:               restriction(h.policy.restrictRead, request.RestrictRead),
		restrictGrep:               restriction(h.policy.restrictGrep, request.RestrictGrep),
		restrictEdit:               restriction(h.policy.restrictEdit, request.RestrictEdit),
		restrictWrite:              restriction(h.policy.restrictWrite, request.RestrictWrite),
		restrictPatch:              restriction(h.policy.restrictPatch, request.RestrictPatch),
		background:                 request.Background,
		jobsDisabled:               request.JobsDisabled,
		disableBackgroundShorthand: request.DisableBackgroundShorthand,
		sleepWaitThreshold:         time.Duration(request.SleepWaitThresholdMS) * time.Millisecond,
		runningJobs:                append([]string(nil), request.RunningJobs...),
		prepareEnvHook:             h.prepareEnvHook,
	}, nil
}

func (p effectivePolicy) prepareEnv(root string) core.PrepareEnv {
	if p.prepareEnvHook != nil {
		p.prepareEnvHook()
	}
	return core.PrepareEnv{
		WorkingDir:                 root,
		LexicalBoundary:            true,
		ProtectedPaths:             append([]string(nil), p.protectedPaths...),
		ReadRoots:                  nil,
		RestrictRead:               p.restrictRead,
		RestrictGrep:               p.restrictGrep,
		RestrictEdit:               p.restrictEdit,
		RestrictWrite:              p.restrictWrite,
		RestrictPatch:              p.restrictPatch,
		Background:                 p.background,
		JobsDisabled:               p.jobsDisabled,
		DisableBackgroundShorthand: p.disableBackgroundShorthand,
		ScriptsDisabled:            true,
		SleepWaitThreshold:         p.sleepWaitThreshold,
		RunningJobs:                append([]string(nil), p.runningJobs...),
	}
}

// serveCall validates the request policy and runs the linked tool on the
// host tree with per-request environments. A Prepare or Call error becomes a
// model-visible error result; policy and root failures are host errors.
func (h *Host) serveCall(w http.ResponseWriter, r *http.Request, req protocol.CallRequest, tool core.Tool, root string, ticket *admissionTicket) {
	callCtx, cancelCall := context.WithCancelCause(r.Context())
	defer cancelCall(nil)
	digest := sha256.Sum256([]byte(req.CallID))
	release, cancelled, err := h.beginCall(digest, cancelCall, ticket)
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, errHostShuttingDown) {
			status = http.StatusServiceUnavailable
		}
		writeError(w, status, err.Error())
		return
	}
	if cancelled {
		cancelCall(context.Canceled)
		writeJSON(w, http.StatusOK, protocol.CallResponse{Result: errorResult(callCancelled(callCtx))})
		return
	}
	defer release()
	stop := context.AfterFunc(h.baseCtx, func() { cancelCall(context.Canceled) })
	defer stop()
	if callCtx.Err() != nil {
		writeJSON(w, http.StatusOK, protocol.CallResponse{Result: errorResult(callCancelled(callCtx))})
		return
	}
	policy, err := h.mergePolicy(req.Policy)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("workspace %q: %s", boundedLabel(req.Workspace), err.Error()))
		return
	}
	if len(policy.protectedPaths) > 0 {
		callCtx = safeexec.WithMasker(callCtx, policy.protected)
	}
	prepareEnv := policy.prepareEnv(root)
	if callCtx.Err() != nil {
		writeJSON(w, http.StatusOK, protocol.CallResponse{Result: errorResult(callCancelled(callCtx))})
		return
	}
	prepared, err := tool.Prepare(req.Arguments, prepareEnv)
	if err != nil {
		writeJSON(w, http.StatusOK, protocol.CallResponse{Result: errorResult(err)})
		return
	}
	env := h.toolEnv(req, prepareEnv)
	if callCtx.Err() != nil {
		writeJSON(w, http.StatusOK, protocol.CallResponse{Result: errorResult(callCancelled(callCtx))})
		return
	}
	result, err := tool.Call(callCtx, prepared, env)
	if err != nil {
		writeJSON(w, http.StatusOK, protocol.CallResponse{Result: errorResult(err)})
		return
	}
	writeJSON(w, http.StatusOK, protocol.CallResponse{Result: resultFrom(result)})
}

func callCancelled(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return context.Canceled
}

// beginCall promotes an unresolved admission to an active call under the
// admission lock. Shutdown and duplicate active IDs are refused first; a
// cancelled admission fails closed before any policy merge, preparation or
// tool work; otherwise the cancellation owner is installed atomically. The
// returned release unregisters the call on every exit.
func (h *Host) beginCall(digest [sha256.Size]byte, cancel context.CancelCauseFunc, ticket *admissionTicket) (func(), bool, error) {
	h.callMu.Lock()
	defer h.callMu.Unlock()
	if h.admissionStopped {
		ticket.releaseLocked(h)
		return nil, false, errHostShuttingDown
	}
	if h.activeByID == nil {
		h.activeByID = make(map[[sha256.Size]byte]*activeCall)
	}
	if _, duplicate := h.activeByID[digest]; duplicate {
		ticket.releaseLocked(h)
		return nil, false, errCallIDActive
	}
	cancelled := h.admissionCancelledLocked(digest, ticket.startSeq)
	ticket.releaseLocked(h)
	if cancelled {
		return nil, true, nil
	}
	entry := &activeCall{cancel: cancel}
	h.activeByID[digest] = entry
	h.activeCalls++
	var once sync.Once
	release := func() {
		once.Do(func() {
			h.callMu.Lock()
			if h.activeByID[digest] == entry {
				delete(h.activeByID, digest)
			}
			h.activeCalls--
			if h.activeCalls == 0 && h.activeZero != nil {
				close(h.activeZero)
				h.activeZero = nil
			}
			h.callMu.Unlock()
		})
	}
	return release, false, nil
}

// waitActiveCalls waits for every registered call to finish its teardown,
// bounded by ctx.
func (h *Host) waitActiveCalls(ctx context.Context) error {
	h.callMu.Lock()
	if h.activeCalls == 0 {
		h.callMu.Unlock()
		return nil
	}
	if h.activeZero == nil {
		h.activeZero = make(chan struct{})
	}
	done := h.activeZero
	h.callMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Host) toolEnv(req protocol.CallRequest, prepareEnv core.PrepareEnv) core.ToolEnv {
	var inputs []core.Modality
	if len(req.Call.Inputs) > 0 {
		inputs = make([]core.Modality, len(req.Call.Inputs))
		for i, name := range req.Call.Inputs {
			inputs[i] = core.Modality(name)
		}
	}
	return core.ToolEnv{
		PrepareEnv: prepareEnv,
		SessionID:  req.Call.SessionID,
		RunID:      req.Call.RunID,
		Handle:     req.Call.Handle,
		JobID:      req.Call.JobID,
		Service:    req.Call.Service,
		Env:        h.childEnv(req.Tool, req.Env),
		FinalEnv:   true,
		Model:      core.ModelInfo{Inputs: inputs},
		Settings: core.ToolSettings{
			BashTimeoutS:        req.Settings.BashTimeoutS,
			BashTimeoutNS:       req.Settings.BashTimeoutNS,
			ObservationCapChars: req.Settings.ObservationCapChars,
			ReadOutputCapChars:  req.Settings.ReadOutputCapChars,
		},
	}
}

// childEnv builds the child environment for one host call. File tools carry
// no environment; any other tool gets the request environment normalized to a
// non-nil slice with the host's own credential name removed. The host never
// passes its own environment to a child.
func (h *Host) childEnv(tool string, requestEnv []string) []string {
	if fileToolNames[tool] {
		return []string{}
	}
	base := make([]string, 0, len(requestEnv))
	base = append(base, requestEnv...)
	env := safeexec.ScrubEnv(base, safeexec.Scrub{Deny: []string{h.credentialEnv}})
	if env == nil {
		return []string{}
	}
	return env
}

func boundErrorText(text string) string {
	if len(text) > maxErrorTextBytes {
		return truncateText(text, maxErrorTextBytes) + "\n[error truncated]"
	}
	return text
}

func errorResult(err error) protocol.Result {
	return protocol.Result{Text: boundErrorText(err.Error()), IsError: true}
}

func truncateText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func resultFrom(result core.ToolResult) protocol.Result {
	text := result.Text
	if result.IsError {
		text = boundErrorText(text)
	}
	out := protocol.Result{
		Text:       text,
		Structured: result.Structured,
		IsError:    result.IsError,
	}
	if len(result.Attachments) > 0 {
		out.Attachments = make([]protocol.Attachment, len(result.Attachments))
		for i, attachment := range result.Attachments {
			out.Attachments[i] = protocol.Attachment{
				Modality:  string(attachment.Modality),
				MediaType: attachment.MediaType,
				Data:      attachment.Data,
			}
		}
	}
	return out
}
