package core

import (
	"errors"
	"testing"
)

// TestARetryOverrideNamesItsOffendingField covers the shared rule both
// config surfaces lean on: a negative attempts, network attempts, or
// backoff wait is refused, and the error names the path under the
// override that offended.
func TestARetryOverrideNamesItsOffendingField(t *testing.T) {
	valid := Retry{Attempts: 3, NetworkAttempts: 6, BackoffMS: []int{1000, 2000}}
	if err := valid.Validate(); err != nil {
		t.Errorf("the valid override is refused: %v", err)
	}
	if err := (*Retry)(nil).Validate(); err != nil {
		t.Errorf("a nil override is refused: %v", err)
	}
	for _, c := range []struct {
		name  string
		bad   Retry
		field string
	}{
		{"attempts", Retry{Attempts: -1}, "attempts"},
		{"network attempts", Retry{NetworkAttempts: -3}, "network_attempts"},
		{"a backoff wait", Retry{BackoffMS: []int{1000, -2}}, "backoff_ms[1]"},
	} {
		err := c.bad.Validate()
		if err == nil {
			t.Errorf("the override with a negative %s is accepted", c.name)
			continue
		}
		var ce *ConfigError
		if !errors.As(err, &ce) {
			t.Errorf("the failure for %s is %T, want a config error", c.name, err)
			continue
		}
		if ce.Field != c.field {
			t.Errorf("the failure for %s names the field %q, want %q", c.name, ce.Field, c.field)
		}
	}
}
