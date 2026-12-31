package remote_test

import (
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// TestCoreAndProtocolAddressParserAgreement covers the private mirror in
// core. Core cannot import workspace/protocol under its stdlib-only
// rule, so both parsers must accept and reject the same representative
// addresses.
func TestCoreAndProtocolAddressParserAgreement(t *testing.T) {
	addresses := []string{
		"unix:///tmp/poo.sock",
		"unix:///a/../b",
		"unix:///tmp/with space.sock",
		"unix:///tmp/caf\u00e9.sock",
		"tcp://127.0.0.1:7777",
		"tcp://localhost:0",
		"tcp://example.com:65535",
		"tcp://[::1]:8080",
		"tcp://caf\u00e9.example:80",
		"",
		"unix://",
		"unix://relative.sock",
		"unix://host/tmp/a.sock",
		"unix://user@/tmp/a.sock",
		"unix:///tmp/a?s=1",
		"unix:///tmp/a#f",
		"unix:///tmp/a\nb",
		"unix:///tmp/a\x7fb",
		"tcp://",
		"tcp://host",
		"tcp://:80",
		"tcp://user@host:80",
		"tcp://host:80/path",
		"tcp://host:80?x=1",
		"tcp://host:80#f",
		"tcp://host:99999",
		"tcp://host:-1",
		"tcp://host:abc",
		"tcp://ho st:80",
		"tcp:// host:80",
		"tcp://[::1]",
		"tcp://[::1]:",
		"tcp://host:80\x01",
		"http://host:80",
		"file:///tmp/a",
		"unix:/tmp/a",
		"TCP://host:80",
		"\ttcp://host:80",
	}
	for _, address := range addresses {
		_, protocolErr := protocol.ParseAddress(address)
		coreErr := core.RemoteWorkspace{Address: address, CredentialEnv: "WS_TOKEN"}.Validate(nil)
		if (protocolErr == nil) != (coreErr == nil) {
			t.Errorf("address %q: protocol accepts=%v (%v), core accepts=%v (%v)", address, protocolErr == nil, protocolErr, coreErr == nil, coreErr)
		}
	}
}
