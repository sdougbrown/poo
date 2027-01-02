package remote

import "net/http"

// SetTestTransport installs a round tripper for tests in place of the
// dedicated transport.
func SetTestTransport(d *Dialer, rt http.RoundTripper) {
	d.testTransport = rt
}
