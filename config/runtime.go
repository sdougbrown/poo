package config

import "github.com/sdougbrown/poo/core"

// ToolSpecs returns the specs of the tools the session offers.
//
// The order is the order the profile offers them in, and the specs are
// the tools' own: a name, a class and whether a call may run in the
// background.
func (r *Runtime) ToolSpecs() []core.ToolSpec {
	specs := make([]core.ToolSpec, 0, len(r.Options.ToolOrder))
	for _, name := range r.Options.ToolOrder {
		tool, ok := r.Options.Tools[name]
		if !ok || tool == nil {
			continue
		}
		specs = append(specs, tool.Spec())
	}
	return specs
}

// SessionTools returns the tools a session records in its header.
//
// The list derives from the specs the session offers: one source for a
// tool's name and class, so the log cannot drift from the wire.
func (r *Runtime) SessionTools() []core.ToolInfo {
	specs := r.ToolSpecs()
	tools := make([]core.ToolInfo, 0, len(specs))
	for _, spec := range specs {
		tools = append(tools, core.ToolInfo{
			Name:       spec.Name,
			Class:      spec.Class,
			Background: spec.Background,
			Idempotent: spec.Idempotent,
		})
	}
	return tools
}
