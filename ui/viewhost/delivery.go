package viewhost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// slotLimit is the most encoded JSON one slot may render. A larger render is
// dropped and named in a diagnostic, so one runaway region never crowds out
// the rest of the chrome.
const slotLimit = 16 << 10

// rendering is one render of a view: what an update compares against what the
// client holds.
type rendering struct {
	// slots are the rendered slots, by name.
	slots map[string]renderedSlot
	// availability is the intents' availability, by id.
	availability map[string]protocol.Availability
	// state is the encoded client state the view was rendered from.
	state json.RawMessage
	// diagnostics are the host's failures for this render.
	diagnostics []protocol.Diagnostic
}

// renderedSlot is a slot beside its encoding, which an update compares.
type renderedSlot struct {
	slot    protocol.Slot
	encoded []byte
}

// render renders the open view from the state. A slot a plugin renders
// replaces the built-in chrome's, and the plugins' failures join the host's
// diagnostics.
func (p *projection) render() rendering {
	f := rendering{
		slots:        map[string]renderedSlot{},
		availability: p.static.availability(p.state),
	}
	maps.Copy(f.availability, p.plugins.Availability())
	slots := chrome(p.state)
	rendered, diagnostics := p.plugins.Render(p.pluginView())
	maps.Copy(slots, rendered)
	f.diagnostics = diagnostics
	for name, slot := range slots {
		encoded, err := json.Marshal(slot)
		if err != nil {
			continue
		}
		if len(encoded) > slotLimit {
			f.diagnostics = append(f.diagnostics, protocol.Diagnostic{
				Source:  "host",
				Message: fmt.Sprintf("the %s slot rendered %d bytes, over the %d-byte limit a slot may take; it is left empty", name, len(encoded), slotLimit),
			})
			continue
		}
		f.slots[name] = renderedSlot{slot: slot, encoded: encoded}
	}
	f.state = encodeState(p.state)
	return f
}

// encodeState encodes a client state; a state that cannot be encoded is sent
// as an empty object rather than failing the view.
func encodeState(state client.State) json.RawMessage {
	encoded, err := json.Marshal(state)
	if err != nil {
		return json.RawMessage("{}")
	}
	return encoded
}

// snapshot is the full form of a rendering: everything view/open answers.
func (p *projection) snapshot(f rendering) protocol.ViewSnapshot {
	static := p.static
	snapshot := protocol.ViewSnapshot{
		View:         p.view.gen,
		Rev:          p.view.rev,
		Theme:        static.theme,
		Keymap:       static.keymap,
		Palette:      static.palette,
		Intents:      static.intents,
		Availability: f.availability,
		Slots:        slotsOf(f),
		State:        f.state,
		Diagnostics:  f.diagnostics,
	}
	encoded, err := json.Marshal(snapshot)
	if err == nil && len(encoded) > p.host.opts.Budget {
		snapshot.State, snapshot.Diagnostics = p.fitState(len(encoded)-len(f.state), f.diagnostics)
	}
	return snapshot
}

// sendPartial sends what changed since the client's last update, if
// anything did.
//
// A view whose earlier line the queue lost waits for the drain instead: a
// partial patches what the client holds, and the client does not hold what
// the lost line carried.
func (p *projection) sendPartial() {
	v := p.view
	f := p.render()
	v.stale = false
	update := protocol.ViewUpdate{View: v.gen, Rev: v.rev + 1}
	changed := false
	for name, slot := range f.slots {
		if !bytes.Equal(v.sent.slots[name].encoded, slot.encoded) {
			if update.Slots == nil {
				update.Slots = map[string]protocol.Slot{}
			}
			update.Slots[name] = slot.slot
			changed = true
		}
	}
	for name := range v.sent.slots {
		if _, ok := f.slots[name]; !ok {
			update.RemovedSlots = append(update.RemovedSlots, name)
			changed = true
		}
	}
	slices.Sort(update.RemovedSlots)
	for id, availability := range f.availability {
		if previous, ok := v.sent.availability[id]; !ok || previous != availability {
			if update.Availability == nil {
				update.Availability = map[string]protocol.Availability{}
			}
			update.Availability[id] = availability
			changed = true
		}
	}
	if !bytes.Equal(v.sent.state, f.state) {
		update.State = f.state
		changed = true
	}
	if !slices.Equal(v.sent.diagnostics, f.diagnostics) {
		update.Diagnostics = nonNil(f.diagnostics)
		changed = true
	}
	if !changed {
		return
	}
	p.deliver(update, f)
}

// sendFull sends the whole view: the recovery after the queue lost a line.
func (p *projection) sendFull() { p.deliverFull(p.render()) }

func (p *projection) deliverFull(f rendering) {
	v := p.view
	v.stale = false
	static := p.static
	theme := static.theme
	p.deliver(protocol.ViewUpdate{
		View:         v.gen,
		Rev:          v.rev + 1,
		Full:         true,
		Slots:        slotsOf(f),
		Availability: f.availability,
		Intents:      static.intents,
		Theme:        &theme,
		Keymap:       static.keymap,
		Palette:      static.palette,
		State:        f.state,
		Diagnostics:  nonNil(f.diagnostics),
	}, f)
}

// deliver fits an update to the budget and queues it. What the queue took
// becomes what the client holds; a congested queue leaves it as it was, and
// the drain that follows sends a full update.
func (p *projection) deliver(update protocol.ViewUpdate, f rendering) {
	v := p.view
	if encoded, err := json.Marshal(update); err == nil && len(encoded) > p.host.opts.Budget && update.State != nil {
		update.State, update.Diagnostics = p.fitState(len(encoded)-len(update.State), f.diagnostics)
	}
	if p.host.conn.SendView(p.id, update) != wire.SendQueued {
		return
	}
	v.rev = update.Rev
	v.sent = f
	v.lastSend = p.host.opts.Clock.Now()
}

// fitState fits the state to the room the budget leaves beside the rest of
// a line, and adds the diagnostic that says so.
//
// The live state's own Fit chooses the form — summary, then minimal — so the
// view loses the same rows a session/live_state answer would. The client-only
// fields ride along unchanged: they are small, and the chrome reads them.
func (p *projection) fitState(rest int, diagnostics []protocol.Diagnostic) (json.RawMessage, []protocol.Diagnostic) {
	room := p.host.opts.Budget - rest
	fitted := p.state
	live, _ := p.state.LiveState.Fit(room)
	fitted.LiveState = live
	diagnostics = append(slices.Clone(diagnostics), protocol.Diagnostic{
		Source:  "host",
		Message: fmt.Sprintf("the view's state was fitted to its %d-byte budget; session/live_state answers the rows it dropped", p.host.opts.Budget),
	})
	return encodeState(fitted), diagnostics
}

// slotsOf returns a rendering's slots for a snapshot or a full update.
func slotsOf(f rendering) map[string]protocol.Slot {
	slots := make(map[string]protocol.Slot, len(f.slots))
	for name, rendered := range f.slots {
		slots[name] = rendered.slot
	}
	return slots
}

// nonNil returns an empty list for nil, so an update that clears the
// diagnostics sends the empty list rather than omitting it.
func nonNil(diagnostics []protocol.Diagnostic) []protocol.Diagnostic {
	if diagnostics == nil {
		return []protocol.Diagnostic{}
	}
	return diagnostics
}
