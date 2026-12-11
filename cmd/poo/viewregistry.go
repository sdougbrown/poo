package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/cliregistry"
	"github.com/sdougbrown/poo/ui/viewhost"
)

// registryRunner runs a plugin slash command's registered CLI command where
// the session's own tools run: the settings' executor, with the environment a
// tool's child gets, so a manifest's session:id binding resolves to the
// session that typed the command.
func registryRunner(catalog *cli.Catalog, policy *perm.Policy, probes hook.ProbeEnv) viewhost.Registry {
	if catalog == nil || probes.Executor == nil {
		return nil
	}
	return &registryCommands{tool: cliregistry.NewCall(catalog).WithExecutor(probes.Executor), policy: policy, env: probes.Env}
}

// registryCommands is the view host's registry seam over a session's catalog.
type registryCommands struct {
	// tool is the session's call_cli, so a slash command runs exactly what
	// the model's call runs.
	tool *cliregistry.CallTool
	// policy is the session's permission policy. It may be nil in a build
	// that composes no policy, and then nothing gates the call.
	policy *perm.Policy
	env    []string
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
	// The person's own command is still judged by the policy's rules: a
	// deny holds, and an ask is put to the person with the resolved call
	// before anything runs.
	action, _, _ := r.decide(prepared, raw, call.Dir)
	switch {
	case action == perm.ActionDeny:
		return "", &viewhost.RegistryRefusal{Err: errors.New("the permission policy denies this command")}
	case action == perm.ActionAsk && !call.Confirm:
		return "", &viewhost.RegistryAsk{Summary: prepared.Summary()}
	}
	result, err := r.tool.Call(ctx, prepared, core.ToolEnv{
		PrepareEnv: prepare,
		SessionID:  call.SessionID,
		Env:        r.env,
	})
	if err != nil {
		return "", err
	}
	return result.Text, nil
}

// decide is the policy's judgment of the call, without an ask.
func (r *registryCommands) decide(prepared core.Prepared, arguments json.RawMessage, dir string) (perm.Action, core.AskReason, *core.RepeatCounts) {
	if r.policy == nil {
		return perm.ActionAllow, core.AskReasonPolicy, nil
	}
	return r.policy.Decide(core.ToolCallInfo{
		Spec:       r.tool.Spec(),
		Prepared:   prepared,
		Arguments:  arguments,
		Handle:     "slash",
		WorkingDir: dir,
	})
}
