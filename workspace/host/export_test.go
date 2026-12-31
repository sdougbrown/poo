package host

import "time"

// SetCloseTimeoutForTest shortens a host's fallback shutdown budget in tests.
func SetCloseTimeoutForTest(h *Host, timeout time.Duration) {
	h.closeTimeout = timeout
}
