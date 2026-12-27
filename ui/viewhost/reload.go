package viewhost

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// ReloadSlash is reserved by hosts that offer plugin reloads.
const ReloadSlash = "/reload"
const reloadIntent = "ui.reload"

func (o Options) staticView(set *plugin.Set) staticView {
	s := newStaticView(set, o.forms())
	if o.ReloadPlugins != nil {
		const title = "Reload UI plugins"
		s.intents[reloadIntent] = protocol.IntentInfo{Title: title}
		s.palette = append(s.palette, protocol.PaletteEntry{ID: reloadIntent, Intent: reloadIntent, Title: title, Slash: ReloadSlash})
	}
	return s
}

// Load files off the owner. Only the requesting view may install the result.
func (p *projection) reload(raw json.RawMessage) (json.RawMessage, *protocol.Error) {
	var args map[string]any
	if len(raw) > 0 && (json.Unmarshal(raw, &args) != nil || len(args) != 0) {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataViewArgsInvalid, "/reload takes no arguments")
	}
	var target *view
	var previous *plugin.Session
	if err := p.call(func() { target = p.view; previous = p.plugins }); err != nil {
		return nil, err
	}
	if target == nil {
		return nil, viewNotOpen(p.id)
	}
	set := p.host.opts.ReloadPlugins()
	if set == nil {
		return nil, unavailable("could not load UI plugins")
	}
	if ds := set.Diagnostics(); len(ds) > 0 {
		return nil, reloadFailure(ds)
	}
	next := p.host.opts.staticView(set)
	session := set.Session()
	var failure *protocol.Error
	if err := p.call(func() {
		if p.view != target || previous != p.plugins {
			failure = unavailable("the view changed during reload")
			return
		}
		p.refresh()
		session.Start(p.host.opts.Clock.Now())
		old := p.static
		p.static, p.plugins = next, session
		frame := p.render()
		if len(frame.diagnostics) > 0 {
			p.static, p.plugins = old, previous
			failure = reloadFailure(frame.diagnostics)
			return
		}
		p.deliverFull(frame)
	}); err != nil {
		return nil, err
	}
	if failure != nil {
		return nil, failure
	}
	return commandResult(protocol.CommandResult{Notice: "Reloaded UI plugins"})
}

func reloadFailure(ds []protocol.Diagnostic) *protocol.Error {
	var messages []string
	for _, d := range ds {
		source := d.Source
		if d.Line > 0 {
			source = fmt.Sprintf("%s:%d", source, d.Line)
		}
		messages = append(messages, sanitize.Line(source+": "+d.Message))
	}
	return unavailable("Kept current UI plugins: " + strings.Join(messages, "; "))
}
