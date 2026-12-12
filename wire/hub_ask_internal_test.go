package wire

import (
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestExtensionCannotResolveAPermissionAsk(t *testing.T) {
	srv := newServer(Options{Hub: NewHub()})
	n := notifier{srv: srv}
	resolution := protocol.ResolvedParams{SessionID: "s1", AskID: "a1", Decision: protocol.DecisionAllow}
	if err := n.Notify(protocol.MethodPermissionResolved, resolution); err == nil {
		t.Fatal("the extension sent a permission resolution")
	}
}
