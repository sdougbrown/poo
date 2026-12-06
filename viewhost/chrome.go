package viewhost

import (
	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/footer"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The chrome's footer slots. slotFooterLeft and slotFooterRight are the
// vocabulary the view surface reads.
var (
	slotFooterLeft  = protocol.SlotFooterLeft
	slotFooterRight = protocol.SlotFooterRight
)

// chrome renders the built-in slots from the state: where the session works
// and what it talks to on the left, what it has spent and is running on the
// right. The segments are the client package's own — one footer both doors
// draw — and the chrome dresses them in the slots they ride. A field the
// state does not carry (a fitted snapshot's rows, a repository the host
// could not read) is left out rather than guessed. The footer draws plain:
// text in token foregrounds, the powerline look living only in the plugins
// that opt into it.
func chrome(state client.State) map[string]protocol.Slot {
	return map[string]protocol.Slot{
		slotFooterLeft:  {Lines: []protocol.Line{{Style: "plain", Align: "left", Segments: footer.FooterLeft(state)}}},
		slotFooterRight: {Lines: []protocol.Line{{Style: "plain", Align: "right", Segments: footer.FooterRight(state)}}},
	}
}
