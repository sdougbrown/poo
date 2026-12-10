package core_test

import (
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

func TestAProviderErrorShowsItsStatusWhenItHasOne(t *testing.T) {
	with := &core.ProviderError{Kind: core.ProviderKindServer, Message: "overloaded", Status: 503}
	if got, want := with.Error(), "overloaded (status 503)"; got != want {
		t.Errorf("the error reads %q, want %q", got, want)
	}
	without := &core.ProviderError{Kind: core.ProviderKindNetwork, Message: "connection reset"}
	if got := without.Error(); got != "connection reset" {
		t.Errorf("the error reads %q, want the message alone", got)
	}
}

// The retry rule: a rate limit is worth another attempt only when
// the endpoint asked for a wait of thirty seconds or less, a server
// failure and a network failure always are, and a rejection never is.

// TestTheRetryRuleFollowsThePlan covers the retryable failures, one row
// at a time.
func TestTheRetryRuleFollowsThePlan(t *testing.T) {
	cases := []struct {
		name string
		err  *core.ProviderError
		want bool
	}{
		{
			name: "a rate limit with no wait asked is retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindRateLimited},
			want: true,
		},
		{
			name: "a rate limit with a short wait is retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: 5 * time.Second},
			want: true,
		},
		{
			name: "a rate limit with a wait of exactly MaxRetryAfter is retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: core.MaxRetryAfter},
			want: true,
		},
		{
			name: "a rate limit with a long wait is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: core.MaxRetryAfter + time.Second},
			want: false,
		},
		{
			name: "a rate limit with a wait of five minutes is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindRateLimited, RetryAfter: 5 * time.Minute},
			want: false,
		},
		{
			name: "a server failure is retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindServer},
			want: true,
		},
		{
			name: "a network failure is retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindNetwork},
			want: true,
		},
		{
			name: "a rejected credential is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindAuthFailed},
			want: false,
		},
		{
			name: "a rejected request is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindInvalidRequest},
			want: false,
		},
		{
			name: "an exhausted quota is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindUsageLimit},
			want: false,
		},
		{
			name: "an inactive plan is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindPlanInactive},
			want: false,
		},
		{
			name: "a context-length failure is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindContextLength},
			want: false,
		},
		{
			name: "an interrupted stream is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindInterruptedStream},
			want: false,
		},
		{
			name: "a truncated output is not retryable",
			err:  &core.ProviderError{Kind: core.ProviderKindOutputTruncated},
			want: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.err.Retryable(); got != c.want {
				t.Errorf("the failure is retryable=%t, want %t", got, c.want)
			}
		})
	}
}
