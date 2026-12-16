package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AdHocFeedDefaults bound agent-supplied feed commands.
const (
	// AdHocFeedLifetime is the fixed ceiling an ad-hoc feed may run.
	AdHocFeedLifetime = 30 * time.Minute
	// DefaultAdHocMaxDeliveries is the cross-source delivery budget when
	// the operator sets none.
	DefaultAdHocMaxDeliveries = 256
	// DefaultAdHocMaxWakes is the session wake budget for ad-hoc feeds
	// when the operator sets none.
	DefaultAdHocMaxWakes = 8
)

var (
	errAdHocExpired   = errors.New("the ad-hoc feed reached its lifetime ceiling")
	errAdHocCutoff    = errors.New("the ad-hoc feed reached the session's delivery budget")
	errAdHocWakeLimit = errors.New("the ad-hoc feed reached the session's wake budget")
)

// AdHocFeedName is the feed name an agent-supplied subscription carries.
const AdHocFeedName = "adhoc"

// Ad-hoc feed end reasons, recorded with feed.ended.
const (
	// AdHocReasonExpired reports the lifetime ceiling.
	AdHocReasonExpired = "expired"
	// AdHocReasonCancelled reports cancel_job or an end condition.
	AdHocReasonCancelled = "cancelled"
	// AdHocReasonCommandFailed reports the command exited nonzero.
	AdHocReasonCommandFailed = "command_failed"
	// AdHocReasonMalformedOutput reports stdout did not follow the protocol.
	AdHocReasonMalformedOutput = "malformed_output"
	// AdHocReasonCutoff reports the delivery budget stopped the source.
	AdHocReasonCutoff = "cutoff"
	// AdHocReasonWakeLimit reports the wake budget stopped the source.
	AdHocReasonWakeLimit = "wake_limit"
)

// AdHocFeedOptions configure agent-supplied feed commands.
//
// Disabled by default: only configured feeds are exposed unless the
// operator opts in. MaxDeliveries and MaxWakes are finite session
// budgets; a zero budget takes the default, never unlimited.
type AdHocFeedOptions struct {
	Enabled       bool
	MaxDeliveries int
	MaxWakes      int
	// Lifetime caps one ad-hoc instance. Zero takes AdHocFeedLifetime;
	// a larger value is clamped to it.
	Lifetime time.Duration
	// Runner builds a feed runner for a resolved Bash command and its
	// arguments, using the session's executor, sandbox and environment.
	Runner func(command string, args []string) FeedRunner
}

func (o AdHocFeedOptions) lifetime() time.Duration {
	if o.Lifetime <= 0 || o.Lifetime > AdHocFeedLifetime {
		return AdHocFeedLifetime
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

// adHocFeed is the per-instance metadata of an agent-supplied feed.
type adHocFeed struct {
	// source is the resolved command source.
	source string
	// args are the resolved argument values.
	args []string
	// sourceHash is the SHA-256 of source.
	sourceHash string
	// ref is the saved script reference, when the source was saved.
	ref *ScriptRef
	// deadline is when the instance stops on its own.
	deadline time.Time
	// cutoff reports that the delivery budget stopped this instance and
	// its cutoff report was queued once.
	cutoff bool
	// wakeStopped reports that the wake budget stopped this instance.
	wakeStopped bool
}

// adHocSpec builds the FeedSpec and identity scope for one ad-hoc
// subscription.
func (s *Session) adHocSpec(sub feedSubscription) FeedSpec {
	runner := s.opts.AdHoc.Runner
	return FeedSpec{
		Name:        AdHocFeedName,
		Description: "An agent-supplied command subscribed to this session.",
		Optional:    true,
		Restart:     false,
		OnIdle:      OnIdleWake,
		Run: func(ctx context.Context, io FeedIO) error {
			if runner == nil {
				return errors.New("this binary runs no ad-hoc feed command")
			}
			return runner(sub.adHocSource, sub.adHocArgs)(ctx, io)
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

// adHocPermissionReporter keeps a subscription's permission ask
// independent of any run: it presents asks to the policy's asker chain
// without writing a run-owned permission record.
type adHocPermissionReporter struct{}

func (adHocPermissionReporter) Asked(PermissionAsk)       {}
func (adHocPermissionReporter) Answered(PermissionAnswer) {}
func (adHocPermissionReporter) ResetRepeats(string)       {}
func (adHocPermissionReporter) BeginPermission(ask PermissionAsk, opts PermissionRequestOptions) *PermissionRequest {
	return NewPermissionRequest(ask, opts)
}

func adHocSourceHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

// checkAdHocSubscription validates and authorizes an agent-supplied feed.
func (s *Session) checkAdHocSubscription(ctx context.Context, sub feedSubscription) error {
	if !s.opts.AdHoc.Enabled {
		return fmt.Errorf("ad-hoc feeds are disabled; subscribe to a configured feed instead")
	}
	if sub.prompt != nil {
		return fmt.Errorf("an ad-hoc feed takes no filter prompt")
	}
	if s.opts.AdHoc.Runner == nil {
		return fmt.Errorf("this binary runs no ad-hoc feed command")
	}
	if _, ok := s.opts.Tools[ScriptEngineBash]; !ok {
		return fmt.Errorf("ad-hoc feeds need the bash tool, and this session does not offer it")
	}
	arguments, _ := json.Marshal(struct {
		Command string   `json:"command"`
		Args    []string `json:"args,omitempty"`
		Input   *string  `json:"input,omitempty"`
	}{sub.adHocSource, sub.adHocArgs, sub.adHocInput})
	info := ToolCallInfo{
		Spec:          s.toolSpecFor(ScriptEngineBash),
		Arguments:     arguments,
		WorkingDir:    s.opts.WorkingDir,
		PrepareFailed: false,
	}
	if policy := s.opts.Policy; policy != nil {
		hctx := s.hookContext(ctx, 0, false)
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
	})
}

// startAdHocDeadline cancels an ad-hoc instance at its lifetime ceiling.
func (s *Session) startAdHocDeadline(f *feedState) {
	if f.adHoc == nil {
		return
	}
	f.adHoc.deadline = time.Now().Add(s.opts.AdHoc.lifetime())
	ctx := f.ctx
	deadline := f.adHoc.deadline
	go func() {
		wait := time.Until(deadline)
		if wait <= 0 {
			f.cancel(errAdHocExpired)
			return
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
			f.cancel(errAdHocExpired)
		case <-ctx.Done():
		}
	}()
}

// adHocEndReason classifies how an ad-hoc attempt ended for the session
// record.
func adHocEndReason(f *feedState, outcome FeedOutcome, err error) string {
	switch {
	case outcome == FeedExpired && errors.Is(context.Cause(f.ctx), errAdHocWakeLimit):
		return AdHocReasonWakeLimit
	case outcome == FeedExpired:
		return AdHocReasonExpired
	case outcome == FeedCutoff:
		return AdHocReasonCutoff
	case outcome == FeedFailed && err != nil && strings.Contains(err.Error(), "not a feed message"):
		return AdHocReasonMalformedOutput
	case outcome == FeedFailed && err != nil && strings.Contains(err.Error(), "exited with status"):
		return AdHocReasonCommandFailed
	case outcome == FeedCancelled:
		return AdHocReasonCancelled
	case outcome == FeedFailed:
		return AdHocReasonMalformedOutput
	}
	return ""
}

// admitAdHocDelivery enforces the session's finite cross-source delivery
// budget. When the budget is spent, the instance stops once, its cutoff
// report is queued once, and the producer's next write is refused.
func (s *Session) admitAdHocDelivery(f *feedState, attempt int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adHocDeliveries >= s.opts.AdHoc.maxDeliveries() {
		if f.adHoc != nil {
			f.adHoc.cutoff = true
			s.cancelFeedLocked(f, errAdHocCutoff)
		}
		return errAdHocCutoff
	}
	s.adHocDeliveries++
	return nil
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

// admitAdHocWakeLocked enforces the session's finite wake budget for
// ad-hoc feed inputs. When the budget is spent, the source is stopped
// and a single wake-limit notice is left for the caller to queue after
// releasing the lock. The caller holds s.mu.
func (s *Session) admitAdHocWakeLocked(result jobResult) bool {
	if !IsFeedOrigin(result.origin) {
		return true
	}
	f := s.feeds[string(result.origin)]
	if f == nil || f.adHoc == nil {
		return true
	}
	if s.adHocWakes >= s.opts.AdHoc.maxWakes() {
		if !s.adHocWakeNoticed {
			s.adHocWakeNoticed = true
			s.adHocWakeNotice = f
		}
		f.adHoc.wakeStopped = true
		s.cancelFeedLocked(f, errAdHocWakeLimit)
		return false
	}
	s.adHocWakes++
	return true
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
