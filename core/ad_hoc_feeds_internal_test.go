package core

import (
	"testing"
	"time"
)

func TestAdHocFeedOptionsDefaultsAreSessionLivedAndUnlimited(t *testing.T) {
	var opts AdHocFeedOptions
	if got := opts.lifetime(); got != 0 {
		t.Errorf("default lifetime = %v, want session-lived (0)", got)
	}
	if got := opts.maxWakes(); got != 0 {
		t.Errorf("default max wakes = %d, want unlimited (0)", got)
	}
	if got := opts.maxDeliveries(); got != DefaultAdHocMaxDeliveries {
		t.Errorf("default max deliveries = %d, want %d", got, DefaultAdHocMaxDeliveries)
	}
}

func TestAdHocFeedOptionsHonorExplicitLifetimeAboveThirtyMinutes(t *testing.T) {
	opts := AdHocFeedOptions{Lifetime: 2 * time.Hour, MaxWakes: 3}
	if got := opts.lifetime(); got != 2*time.Hour {
		t.Errorf("explicit lifetime = %v, want %v without clamping", got, 2*time.Hour)
	}
	if got := opts.maxWakes(); got != 3 {
		t.Errorf("explicit max wakes = %d, want 3", got)
	}
}
