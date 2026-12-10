package support

import (
	"errors"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// The retry policy, on its own.
//
// Three attempts per request for the failures an endpoint answered, six
// for the network failures it never did. The backoff doubles along the
// plan's list: one second, then two, four, eight and sixteen. A rate
// limit is worth another attempt only when the endpoint asked for a
// wait of thirty seconds or less, and a rejection never is.

// TestTheBackoffDoublesAlongTheList covers the backoff schedule the
// plan starts with: one second and two. The schedule itself doubles for
// as long as a budget covers — the network budget's test pins the four
// deeper waits — and the last entry serves every later attempt.
func TestTheBackoffDoublesAlongTheList(t *testing.T) {
	policy := DefaultPolicy()
	if policy.Attempts != 3 {
		t.Errorf("the budget is %d attempts, want 3", policy.Attempts)
	}
	if len(policy.Backoff) != 5 {
		t.Errorf("the backoff list holds %d entries, want the five the plan documents", len(policy.Backoff))
	}
	if policy.Backoff[4] != 16*time.Second {
		t.Errorf("the schedule's last entry is %v, want sixteen seconds", policy.Backoff[4])
	}
	server := &core.ProviderError{Kind: core.ProviderKindServer, Message: "boom"}
	for _, c := range []struct {
		attempt int
		want    time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
	} {
		wait, ok := policy.Delay(c.attempt, server)
		if !ok {
			t.Errorf("attempt %d is not retried, want a wait", c.attempt)
			continue
		}
		if wait != c.want {
			t.Errorf("the wait after attempt %d is %v, want %v", c.attempt, wait, c.want)
		}
	}
}

// TestTheBudgetRunsOut covers the budget: the third attempt is the last
// one, so a failure after it has no wait.
func TestTheBudgetRunsOut(t *testing.T) {
	policy := DefaultPolicy()
	server := &core.ProviderError{Kind: core.ProviderKindServer, Message: "boom"}
	if _, ok := policy.Delay(3, server); ok {
		t.Error("the third attempt is retried, want the budget to be spent")
	}
}

// TestOnlyTheWorthwhileFailuresAreRetried covers the rule: a rate
// limit, a server failure and a network failure are worth another
// attempt, and a rejection is not.
func TestOnlyTheWorthwhileFailuresAreRetried(t *testing.T) {
	policy := DefaultPolicy()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"a server failure", &core.ProviderError{Kind: core.ProviderKindServer}, true},
		{"a network failure", &core.ProviderError{Kind: core.ProviderKindNetwork}, true},
		{"a rate limit", &core.ProviderError{Kind: core.ProviderKindRateLimited}, true},
		{"a rate limit at MaxRetryAfter", &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: core.MaxRetryAfter}, true},
		{"a rate limit with a long wait", &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: core.MaxRetryAfter + time.Second}, false},
		{"a rejected request", &core.ProviderError{Kind: core.ProviderKindInvalidRequest}, false},
		{"a rejected credential", &core.ProviderError{Kind: core.ProviderKindAuthFailed}, false},
		{"an exhausted quota", &core.ProviderError{Kind: core.ProviderKindUsageLimit}, false},
		{"an inactive plan", &core.ProviderError{Kind: core.ProviderKindPlanInactive}, false},
		{"a failure that is not a provider error", errors.New("boom"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ok := policy.Delay(1, c.err)
			if ok != c.want {
				t.Errorf("the failure is retried=%t, want %t", ok, c.want)
			}
		})
	}
}

// TestTheWaitIsCappedAtThirtySeconds covers the cap: a rate limit that
// asks for a long wait is not retried at all, and one that asks for a
// short one waits no longer than the cap.
func TestTheWaitIsCappedAtThirtySeconds(t *testing.T) {
	policy := DefaultPolicy()
	short := &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: 5 * time.Second}
	wait, ok := policy.Delay(1, short)
	if !ok {
		t.Fatal("the rate limit is not retried, want a wait")
	}
	if wait != 5*time.Second {
		t.Errorf("the wait is %v, want the endpoint's five seconds", wait)
	}
	long := &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: 120 * time.Second}
	if _, ok := policy.Delay(1, long); ok {
		t.Error("the rate limit is retried, want the wait to be over the budget")
	}
}

// TestNetworkFailuresGetADeeperBudget covers the network rule: a network
// failure is the one kind where the transport itself may be the slow
// party — the request hung before it was answered — so the budget is
// deeper than the per-request three, and the backoff doubles.
func TestNetworkFailuresGetADeeperBudget(t *testing.T) {
	policy := DefaultPolicy()
	if policy.NetworkAttempts != 6 {
		t.Errorf("the network budget is %d attempts, want 6", policy.NetworkAttempts)
	}
	network := &core.ProviderError{Kind: core.ProviderKindNetwork, Message: "hung"}
	for _, c := range []struct {
		attempt int
		want    time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
	} {
		wait, ok := policy.Delay(c.attempt, network)
		if !ok {
			t.Errorf("attempt %d is not retried, want a wait", c.attempt)
			continue
		}
		if wait != c.want {
			t.Errorf("the wait after network attempt %d is %v, want %v", c.attempt, wait, c.want)
		}
	}
	if _, ok := policy.Delay(6, network); ok {
		t.Error("the sixth network attempt is retried, want the budget to be spent")
	}
}

// TestRateLimitFailuresGetADeeperBudget covers transient rate limits: a
// burst of 429s gets the same six-attempt exponential backoff budget as
// network failures, and explicit Attempts overrides pin it too.
func TestRateLimitFailuresGetADeeperBudget(t *testing.T) {
	policy := DefaultPolicy()
	if policy.RateLimitAttempts != 6 {
		t.Errorf("the rate-limit budget is %d attempts, want 6", policy.RateLimitAttempts)
	}
	rl := &core.ProviderError{Kind: core.ProviderKindRateLimited, Message: "too many concurrent requests"}
	for _, c := range []struct {
		attempt int
		want    time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
	} {
		wait, ok := policy.Delay(c.attempt, rl)
		if !ok {
			t.Errorf("rate-limit attempt %d is not retried, want a wait", c.attempt)
			continue
		}
		if wait != c.want {
			t.Errorf("wait after rate-limit attempt %d is %v, want %v", c.attempt, wait, c.want)
		}
	}
	if _, ok := policy.Delay(6, rl); ok {
		t.Error("the sixth rate-limit attempt is retried, want the budget to be spent")
	}
	pinned := policy.With(&core.Retry{Attempts: 1})
	if _, ok := pinned.Delay(1, rl); ok {
		t.Error("Attempts=1 override still retried a rate limit")
	}
}

// TestTheNetworkBudgetNeverShortensTheOthers covers the boundary: the
// network budget is the network's alone. A server failure keeps the
// request budget, and the backoff list carries the waits both need.
func TestTheNetworkBudgetNeverShortensTheOthers(t *testing.T) {
	policy := DefaultPolicy()
	server := &core.ProviderError{Kind: core.ProviderKindServer, Message: "boom"}
	if _, ok := policy.Delay(2, server); !ok {
		t.Fatal("the second server attempt is not retried, want a wait")
	}
	if _, ok := policy.Delay(3, server); ok {
		t.Error("the third server attempt is retried, want the request budget to be spent")
	}
}

// TestTheRetryOverrideReachesThePolicy covers the configuration: a model
// that names an override gets it, and a model that names nothing keeps
// the plan's own.
func TestTheRetryOverrideReachesThePolicy(t *testing.T) {
	policy := DefaultPolicy().With(&core.Retry{Attempts: 2, NetworkAttempts: 8})
	if policy.Attempts != 2 {
		t.Errorf("the request budget is %d, want 2", policy.Attempts)
	}
	if policy.NetworkAttempts != 8 {
		t.Errorf("the network budget is %d, want 8", policy.NetworkAttempts)
	}
	network := &core.ProviderError{Kind: core.ProviderKindNetwork}
	if _, ok := policy.Delay(2, network); !ok {
		t.Error("the second network attempt is not retried, want the network budget to hold")
	}
	server := &core.ProviderError{Kind: core.ProviderKindServer}
	if _, ok := policy.Delay(2, server); ok {
		t.Error("the second server attempt is retried, want the request budget to be spent")
	}

	quiet := DefaultPolicy().With(&core.Retry{})
	if quiet.Attempts != 3 || quiet.NetworkAttempts != 6 {
		t.Errorf("an empty override changed the plan: %d and %d, want 3 and 6",
			quiet.Attempts, quiet.NetworkAttempts)
	}

	networkOnly := DefaultPolicy().With(&core.Retry{NetworkAttempts: 4})
	if networkOnly.Attempts != 3 {
		t.Errorf("the request budget is %d, want the plan's 3", networkOnly.Attempts)
	}
	if networkOnly.NetworkAttempts != 4 {
		t.Errorf("the network budget is %d, want 4", networkOnly.NetworkAttempts)
	}

	pinned := DefaultPolicy().With(&core.Retry{Attempts: 1})
	if pinned.Attempts != 1 || pinned.NetworkAttempts != 1 {
		t.Errorf("an override that names attempts alone got %d and %d, want 1 and 1",
			pinned.Attempts, pinned.NetworkAttempts)
	}
}

// TestTheOverrideCarriesABackoff covers the backoff override: a model
// that names milliseconds waits milliseconds, so a test that fails on
// purpose does not sleep the plan's real schedule.
func TestTheOverrideCarriesABackoff(t *testing.T) {
	policy := DefaultPolicy().With(&core.Retry{
		Attempts:  3,
		BackoffMS: []int{1, 1},
	})
	server := &core.ProviderError{Kind: core.ProviderKindServer, Message: "boom"}
	for _, c := range []struct {
		attempt int
		want    time.Duration
	}{
		{1, time.Millisecond},
		{2, time.Millisecond},
	} {
		wait, ok := policy.Delay(c.attempt, server)
		if !ok {
			t.Errorf("attempt %d is not retried, want a wait", c.attempt)
			continue
		}
		if wait != c.want {
			t.Errorf("the wait after attempt %d is %v, want %v", c.attempt, wait, c.want)
		}
	}

	// A model that names no backoff keeps the plan's schedule.
	quiet := DefaultPolicy().With(&core.Retry{Attempts: 3})
	wait, _ := quiet.Delay(1, server)
	if wait != time.Second {
		t.Errorf("the plan backoff became %v, want one second", wait)
	}
}
