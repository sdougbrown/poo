package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/tool/cliregistry"
	"github.com/sdougbrown/poo/ui/viewhost"
)

type sessionRegistry func(string) (*cli.Catalog, hook.ProbeEnv)

func (lookup sessionRegistry) Run(ctx context.Context, call viewhost.RegistryCall) (string, error) {
	runner := registryRunner(lookup(call.SessionID))
	if runner == nil {
		return "", &viewhost.RegistryRefusal{Err: errors.New("this session runs no CLI registry")}
	}
	return runner.Run(ctx, call)
}

// registryRunner runs a plugin slash command's registered CLI command where
// the session's own tools run: the settings' executor, with the environment a
// tool's child gets, so a manifest's session:id binding resolves to the
// session that typed the command.
func registryRunner(catalog *cli.Catalog, probes hook.ProbeEnv) viewhost.Registry {
	if catalog == nil || probes.Executor == nil {
		return nil
	}
	return &registryCommands{tool: cliregistry.NewCall(catalog).WithExecutor(probes.Executor), env: probes.Env}
}

// registryCommands is the view host's registry seam over a session's catalog.
type registryCommands struct {
	// tool is the session's call_cli, so a slash command runs exactly what
	// the model's call runs.
	tool *cliregistry.CallTool
	env  []string
}

// Run plans and runs one entry of the catalog.
//
// The plan is the registry's own validation: the arguments are checked against
// the entry's schema before any process exists. The call is the tool's own, so
// a slash command runs exactly what the model's call_cli runs, in the same
// place and with the same environment rules.
func (r *registryCommands) Run(ctx context.Context, call viewhost.RegistryCall) (string, error) {
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"command": call.Command, "args": args})
	if err != nil {
		return "", err
	}
	prepare := core.PrepareEnv{WorkingDir: call.Dir}
	prepared, err := r.tool.Prepare(raw, prepare)
	if err != nil {
		// The call itself is wrong: an unknown entry, or arguments the
		// entry's schema does not take.
		return "", &viewhost.RegistryRefusal{Err: err}
	}
	run := r.tool.Call
	if call.RequireJSON {
		run = r.tool.CallJSON
	}
	result, err := run(ctx, prepared, core.ToolEnv{
		PrepareEnv: prepare,
		SessionID:  call.SessionID,
		Env:        r.env,
	})
	if err != nil {
		return "", err
	}
	if call.RequireJSON {
		if result.IsError {
			return "", errors.New("registered command failed")
		}
		return string(result.Structured), nil
	}
	return result.Text, nil
}
