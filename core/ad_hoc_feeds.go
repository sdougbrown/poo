package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// AdHocFeedDefaults bound agent-supplied feed commands.
const (
	// DefaultAdHocMaxDeliveries is the cross-source delivery budget when
	// the operator sets none.
	DefaultAdHocMaxDeliveries = 256
	// DefaultAdHocMaxWakes is the session wake budget for ad-hoc feeds
	// when the operator sets none. Zero means unlimited.
	DefaultAdHocMaxWakes = 0
)

var (
	errAdHocExpired   = errors.New("the ad-hoc feed reached its lifetime cap")
	errAdHocCutoff    = errors.New("the ad-hoc feed reached the session's delivery budget")
	errAdHocWakeLimit = errors.New("the ad-hoc feed reached the session's wake budget")
)

// Sentinels a runner's failure can wrap so the session records why the
// ad-hoc command stopped without matching the runner's message text.
var (
	// ErrAdHocCommandFailed reports the command exited nonzero.
	ErrAdHocCommandFailed = errors.New("the ad-hoc feed command failed")
	// ErrAdHocMalformedOutput reports stdout did not follow the protocol.
	ErrAdHocMalformedOutput = errors.New("the ad-hoc feed wrote output that did not follow the feed protocol")
	// ErrAdHocStartFailed reports the command could not be started.
	ErrAdHocStartFailed = errors.New("the ad-hoc feed command could not start")
)

// AdHocFeedName is the feed name an agent-supplied subscription carries.
const AdHocFeedName = "adhoc"

// Ad-hoc feed end reasons, recorded with feed.ended.
const (
	// AdHocReasonExpired reports the lifetime cap.
	AdHocReasonExpired = "expired"
	// AdHocReasonCancelled reports jobs (action: "cancel") or an end condition.
	AdHocReasonCancelled = "cancelled"
	// AdHocReasonCommandFailed reports the command exited nonzero.
	AdHocReasonCommandFailed = "command_failed"
	// AdHocReasonStartFailed reports the command could not be started.
	AdHocReasonStartFailed = "start_failed"
	// AdHocReasonMalformedOutput reports stdout did not follow the protocol.
	AdHocReasonMalformedOutput = "malformed_output"
	// AdHocReasonFailed reports a failure the runner did not classify.
	AdHocReasonFailed = "failed"
	// AdHocReasonCutoff reports the delivery budget stopped the source.
	AdHocReasonCutoff = "cutoff"
	// AdHocReasonWakeLimit reports the wake budget stopped the source.
	AdHocReasonWakeLimit = "wake_limit"
)

// AdHocFeedOptions configure agent-supplied feed commands.
//
// Disabled by default: only configured feeds are exposed unless the
// operator opts in. MaxDeliveries is a finite session budget and takes
// the default when zero; MaxWakes is a finite session wake budget and
// zero is unlimited. Lifetime caps one ad-hoc instance; zero is
// session-lived.
type AdHocFeedOptions struct {
	Enabled       bool
	MaxDeliveries int
	MaxWakes      int
	// Lifetime caps one ad-hoc instance. Zero or negative is session-lived;
	// a positive value is an explicit cap and is never clamped.
	Lifetime time.Duration
	// Runner builds a feed runner for a resolved Bash command, its
	// arguments and its stdin, using the session's executor, sandbox and
	// environment.
	Runner func(command string, args []string, input *string) FeedRunner
}

func (o AdHocFeedOptions) lifetime() time.Duration {
	if o.Lifetime <= 0 {
		return 0
	}
	return o.Lifetime
}

func (o AdHocFeedOptions) maxDeliveries() int {
	if o.MaxDeliveries <= 0 {
		return DefaultAdHocMaxDeliveries
	}
	return o.MaxDeliveries
}

func (o AdHocFeedOptions) maxWakes() int {
	if o.MaxWakes <= 0 {
		return DefaultAdHocMaxWakes
	}
	return o.MaxWakes
}

// adHocFeedsAvailable reports whether this session offers agent-supplied
// feed commands. The feeds and jobs tools share one gate, so
// the model cannot start feed instances it cannot list or stop.
func (s *Session) adHocFeedsAvailable() bool {
	_, bash := s.opts.Tools[ScriptEngineBash]
	return bash && s.opts.AdHoc.Enabled && s.opts.AdHoc.Runner != nil
}

// adHocFeed is the per-instance metadata of an agent-supplied feed.
type adHocFeed struct {
	// deadline is when the instance stops on its own; zero when it is
	// session-lived.
	deadline time.Time
	// cutoff reports that the delivery budget stopped this instance and
	// its cutoff report was queued once.
	cutoff bool
}

// adHocSpec builds the FeedSpec and identity scope for one ad-hoc
// subscription.
func (s *Session) adHocSpec(sub feedSubscription) FeedSpec {
	runner := s.opts.AdHoc.Runner
	return FeedSpec{
		Name:               AdHocFeedName,
		Description:        "An agent-supplied command subscribed to this session.",
		Optional:           true,
		Restart:            false,
		OnIdle:             OnIdleWake,
		WorkspaceDependent: true,
		Run: func(ctx context.Context, io FeedIO) error {
			if runner == nil {
				return errors.New("this binary runs no ad-hoc feed command")
			}
			return runner(sub.adHocSource, sub.adHocArgs, sub.adHocInput)(ctx, io)
		},
	}
}

func adHocRefScope(source string, args []string, input *string, ref *ScriptRef, end feedEnd) map[string]string {
	h := sha256.New()
	h.Write([]byte(source))
	h.Write([]byte{0})
	for _, a := range args {
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	if input != nil {
		h.Write([]byte{1})
		h.Write([]byte(*input))
	}
	if ref != nil {
		fmt.Fprintf(h, "\x02%s@%d:%s", ref.Name, ref.Revision, ref.Sha256)
	}
	fmt.Fprintf(h, "\x03%t:%s", end.once, end.untilJob)
	return map[string]string{"ref": hex.EncodeToString(h.Sum(nil))[:16]}
}

// checkAdHocSubscription validates and authorizes an agent-supplied feed.
func (s *Session) checkAdHocSubscription(ctx context.Context, sub feedSubscription) error {
	if !s.opts.AdHoc.Enabled {
		return fmt.Errorf("ad-hoc feeds are disabled; subscribe to a configured feed instead")
	}
	if sub.prompt != nil {
		return fmt.Errorf("an ad-hoc feed takes no filter prompt")
	}
	if _, ok := s.opts.Tools[ScriptEngineBash]; !ok {
		return fmt.Errorf("ad-hoc feeds need the bash tool, and this session does not offer it")
	}
	if s.opts.AdHoc.Runner == nil {
		return fmt.Errorf("this binary runs no ad-hoc feed command")
	}
	if err := s.refuseWorkspaceRelativeFeed("an ad-hoc command feed"); err != nil {
		return err
	}
	arguments, _ := json.Marshal(struct {
		Command string   `json:"command"`
		Args    []string `json:"args,omitempty"`
		Input   *string  `json:"input,omitempty"`
	}{sub.adHocSource, sub.adHocArgs, sub.adHocInput})
	// Plan as a nested call so background shorthand cannot rewrite the
	// command the feed runner will execute.
	call := ToolCall{Name: ScriptEngineBash, Arguments: arguments}
	plan := s.planOneCall(ctx, "", 0, call, false, true, nil)
	if plan.prepareErr != nil {
		return plan.prepareErr
	}
	info := s.toolCallInfo(0, "", call.Name, plan.prepared, plan)
	if policy := s.opts.Policy; policy != nil {
		hctx := s.hookContextForCall(ctx, "", "", 0, false, info)
		decision, err := policy.BeforeTool(hctx, info)
		if err != nil {
			return err
		}
		if decision.Denied {
			text := decision.Detail
			if text == "" {
				text = "Blocked: the permission policy denied this ad-hoc feed."
			}
			return errors.New(text)
		}
	}
	// The consumer before-tool hooks gate every Bash tool call, so an
	// ad-hoc subscription runs the same chain: a hook may refuse the
	// command or answer it, and a refusal wins over everything.
	for _, h := range s.opts.BeforeTool {
		hookInfo := cloneToolCallInfo(info)
		decision, err := h.BeforeTool(s.hookContextForCall(ctx, "", "", 0, false, info), hookInfo)
		if err != nil {
			return fmt.Errorf("the %s hook: %w", hookName(h), err)
		}
		if decision.Denied {
			text := decision.Detail
			if text == "" {
				text = "Blocked: a before-tool hook denied this ad-hoc feed."
			}
			return errors.New(text)
		}

	}
	return nil
}

// notifyAdHoc queues one session-owned notice about an ad-hoc feed,
// such as its expiry or the delivery cutoff.
func (s *Session) notifyAdHoc(f *feedState, text string) {
	if f.adHoc == nil {
		return
	}
	_ = s.queueFeedInput(feedInput{
		instance: f.instance,
		text:     text,
		onIdle:   OnIdleWake,
		notice:   true,
	})
}

// startAdHocDeadline cancels an ad-hoc instance at its explicit lifetime
// cap. A session-lived instance starts no timer.
func (s *Session) startAdHocDeadline(f *feedState) {
	if f.adHoc == nil {
		return
	}
	limit := s.opts.AdHoc.lifetime()
	if limit <= 0 {
		return
	}
	f.adHoc.deadline = time.Now().Add(limit)
	ctx := f.ctx
	cancel := f.cancel
	deadline := f.adHoc.deadline
	go func() {
		wait := time.Until(deadline)
		if wait <= 0 {
			cancel(errAdHocExpired)
			return
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel(errAdHocExpired)
		case <-ctx.Done():
		}
	}()
}

// adHocEndReason classifies how an ad-hoc attempt ended for the session
// record. The runner wraps its failures with the core's sentinels, so
// classification never depends on a runner's message wording.
func adHocEndReason(f *feedState, outcome FeedOutcome, err error) string {
	switch {
	case outcome == FeedExpired && errors.Is(context.Cause(f.ctx), errAdHocWakeLimit):
		return AdHocReasonWakeLimit
	case outcome == FeedExpired:
		return AdHocReasonExpired
	case outcome == FeedCutoff:
		return AdHocReasonCutoff
	case outcome == FeedFailed && errors.Is(err, ErrAdHocMalformedOutput):
		return AdHocReasonMalformedOutput
	case outcome == FeedFailed && errors.Is(err, ErrAdHocCommandFailed):
		return AdHocReasonCommandFailed
	case outcome == FeedFailed && errors.Is(err, ErrAdHocStartFailed):
		return AdHocReasonStartFailed
	case outcome == FeedCancelled:
		return AdHocReasonCancelled
	case outcome == FeedFailed:
		return AdHocReasonFailed
	}
	return ""
}

// adHocDeliveryAllowedLocked reports whether the session's finite
// cross-source delivery budget admits one more input, under the session
// lock. When the budget is spent, the instance is stopped once and the
// cutoff report is queued by the supervisor. The charge is recorded only
// when the input is accepted, so a refused emit spends nothing.
func (s *Session) adHocDeliveryAllowedLocked(f *feedState) bool {
	if s.adHocDeliveries >= s.opts.AdHoc.maxDeliveries() {
		if f.adHoc != nil {
			f.adHoc.cutoff = true
			s.cancelFeedLocked(f, errAdHocCutoff)
		}
		return false
	}
	return true
}

// chargeAdHocDelivery records one accepted input against the session's
// delivery budget. The caller holds the session lock.
func (s *Session) chargeAdHocDelivery() {
	s.adHocDeliveries++
}

// flushAdHocCutoffNotice queues the one delivery-budget notice after
// the feed supervisor has stopped and released the session lock.
func (s *Session) flushAdHocCutoffNotice(f *feedState) {
	if f.adHoc == nil || !f.adHoc.cutoff {
		return
	}
	s.mu.Lock()
	if s.adHocCutoffNoticed {
		s.mu.Unlock()
		return
	}
	s.adHocCutoffNoticed = true
	s.mu.Unlock()
	s.notifyAdHoc(f, "The ad-hoc feed reached the session's delivery budget and was stopped. No more lines from agent-supplied feeds will be delivered in this session.")
}

// cancelFeedLocked stops an instance from the supervisor's own emit path.
func (s *Session) cancelFeedLocked(f *feedState, cause error) {
	if f.status == feedStopped {
		return
	}
	f.ending = true
	f.cancel(cause)
}

// adHocWakeAllowedLocked reports whether the session's wake budget admits
// a queued result. A zero budget is unlimited. Session-owned notices are
// never gated, so the notice reporting a spent budget is itself
// delivered. When the budget is spent, the source is stopped and a single
// wake-limit notice is left for the caller to queue after releasing the
// lock. The caller holds s.mu.
//
// The budget is not charged here: a wake that is held or a run that never
// starts must not consume it. The successful-start path charges it.
func (s *Session) adHocWakeAllowedLocked(result jobResult) bool {
	if result.notice || !IsFeedOrigin(result.origin) {
		return true
	}
	f := s.feeds[string(result.origin)]
	if f == nil || f.adHoc == nil {
		return true
	}
	if limit := s.opts.AdHoc.maxWakes(); limit > 0 && s.adHocWakes >= limit {
		if !s.adHocWakeNoticed {
			s.adHocWakeNoticed = true
			s.adHocWakeNotice = f
		}
		s.cancelFeedLocked(f, errAdHocWakeLimit)
		return false
	}
	return true
}

// adHocWakeChargeLocked charges one wake to the budget when the woken
// run's batch carries an ad-hoc feed input that is not a notice. The
// caller holds s.mu.
func (s *Session) adHocWakeChargeLocked(results []jobResult) {
	for _, result := range results {
		if result.notice || !IsFeedOrigin(result.origin) {
			continue
		}
		if f := s.feeds[string(result.origin)]; f != nil && f.adHoc != nil {
			s.adHocWakes++
			return
		}
	}
}

// flushAdHocWakeNotice queues the one wake-limit notice, if any, after
// the session lock is released.
func (s *Session) flushAdHocWakeNotice() {
	s.mu.Lock()
	f := s.adHocWakeNotice
	s.adHocWakeNotice = nil
	s.mu.Unlock()
	if f != nil {
		s.notifyAdHoc(f, "The ad-hoc feed reached the session's unattended wake budget and was stopped. No more agent-supplied feeds will wake this session.")
	}
}
