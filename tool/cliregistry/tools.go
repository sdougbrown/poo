package cliregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	registry "github.com/sdougbrown/cli-registry"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/safety/exec"
)

// Tools returns one tool per catalog entry, in name order.
//
// A catalog short enough to show is offered entry by entry instead of behind
// a call: the model sees each entry's own name, description and argument
// schema in the tool list, so a call that names the command inside its
// arguments would say the same thing twice. The tools share this tool's
// catalog and executor, so an entry offered this way runs exactly where and
// how the call over the catalog runs it, and reaches exactly the entries the
// call can reach.
func (t *CallTool) Tools() []core.Tool {
	entries := t.catalog.Entries()
	if len(entries) == 0 {
		return nil
	}
	tools := make([]core.Tool, 0, len(entries))
	for _, entry := range entries {
		tools = append(tools, &entryTool{catalog: t.catalog, entry: entry, executor: t.executor})
	}
	return tools
}

// entryTool is one catalog entry offered as a tool of its own.
//
// The entry's schema is the tool's schema: the model passes the command's
// arguments directly, with nothing wrapping them. Everything the entry means
// beyond that — its argv, its bindings, its timeout, its environment and the
// shape of its observation — is the catalog's, so this tool is the call over
// the catalog with a shorter argument path.
type entryTool struct {
	// catalog is the set of tools the entry belongs to.
	catalog *Catalog
	// entry is the registered tool this one offers.
	entry Entry
	// executor runs the entry. Nil means the local executor, the way it
	// does for bash.
	executor exec.Executor
}

// LocalWorkspaceSurface reports that a registered CLI entry runs a local
// process in the session's working directory and has no remote workspace
// transport.
func (t *entryTool) LocalWorkspaceSurface() string {
	return fmt.Sprintf("the CLI entry %q", t.entry.Name)
}

// CanBackgroundRunningCall reports that an entry's running command can
// finish under a job without restarting: the entry runs where the call
// over the catalog runs it, so its process runs detached from the run
// the same way.
func (*entryTool) CanBackgroundRunningCall() bool { return true }

// Spec describes the tool.
func (t *entryTool) Spec() core.ToolSpec {
	schema := entrySchema(t.entry.Schema)
	spec := core.ToolSpec{
		Name:        t.entry.Name,
		Description: t.entry.Description,
		Schema:      schema,
		Class:       core.ClassSideEffecting,
		// A registered tool runs where bash runs, so it leaves the turn
		// the same way: a background-capable entry turns a call asked for
		// in the background into a job.
		Background: entryBackground(t.entry.Background),
	}
	// poo adds its own background argument to a tool that may run in the
	// background and refuses a tool whose schema already defines it. A
	// manifest that declares the name keeps its own argument, and the entry
	// runs in the turn rather than failing the session.
	if core.SchemaDefinesBackground(schema) {
		spec.Background = core.BackgroundNever
	}
	return spec
}

// entryBackground maps the mode a manifest declares onto poo's. The two
// vocabularies do not meet on a string cast: the library writes "never"
// where poo keeps the zero value, so a tool that never leaves the turn must
// not arrive as one that said nothing.
func entryBackground(mode registry.Background) core.Background {
	switch mode {
	case registry.BackgroundNever:
		return core.BackgroundNever
	case registry.BackgroundAlways:
		return core.BackgroundAlways
	default:
		return core.BackgroundAllowed
	}
}

// Prepare validates the arguments and plans the command.
//
// The arguments are the entry's own object, not a command name wrapping them:
// a direct tool has no command to name. The plan is the command and nothing
// else, and a value that does not fit the entry's schema is refused here,
// before a process exists.
func (t *entryTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	if t.catalog == nil {
		return nil, core.InvalidArgsf("%s: no CLI registry is configured", t.entry.Name)
	}
	args, err := entryArgs(t.entry.Name, raw)
	if err != nil {
		return nil, err
	}
	plan, err := t.catalog.Plan(t.entry.Name, args)
	if err != nil {
		return nil, planError(t.entry.Name, t.entry.Name, t.entry.Schema, err)
	}
	key := jsonutil.Marshal(struct {
		Command string         `json:"command"`
		Args    map[string]any `json:"args"`
	}{t.entry.Name, args})
	return &preparedCall{command: t.entry.Name, args: args, plan: plan, key: key}, nil
}

// Call runs the planned command through the session's executor.
func (t *entryTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	return runCall(ctx, t.entry.Name, t.executor, in, env)
}

// entryArgs decodes a direct tool's arguments.
//
// The whole object is the command's arguments. An omitted object is the empty
// one, because a command that takes no arguments is called with nothing to
// say; an explicit null is not the same thing, because the schema's type is an
// object.
func entryArgs(name string, raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return args, nil
	}
	if string(trimmed) == "null" {
		return nil, core.InvalidArgsf("%s: the arguments must be an object, not null", name)
	}
	if err := json.Unmarshal(trimmed, &args); err != nil {
		return nil, core.InvalidArgsf("%s: the arguments must be an object: %v", name, err)
	}
	return args, nil
}

// entrySchema returns the JSON schema the model reads for an entry's arguments.
//
// A manifest that declares no schema takes the empty object schema, so the
// tool list never carries a tool whose arguments are unconstrained and
// undocumented.
func entrySchema(schema map[string]any) json.RawMessage {
	if len(schema) == 0 {
		return json.RawMessage(emptyEntrySchema)
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return json.RawMessage(emptyEntrySchema)
	}
	return raw
}

// emptyEntrySchema is the schema of an entry that declares no arguments.
const emptyEntrySchema = `{"type":"object","properties":{},"additionalProperties":false}`
