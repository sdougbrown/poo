package remote

import (
	"net/http"
	"time"
)

// SetTestTransport installs a round tripper for tests in place of the
// dedicated transport.
func SetTestTransport(d *Dialer, rt http.RoundTripper) {
	d.testTransport = rt
}

// SetCancelTimingForTest shortens a dialer's cancel flush grace and cancel
// request timeout so cancellation-ordering tests stay fast.
func SetCancelTimingForTest(d *Dialer, grace, timeout time.Duration) {
	d.cancelGrace = grace
	d.cancelTimeout = timeout
}
