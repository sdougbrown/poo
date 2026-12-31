// Package perm implements poo's permission policy.
//
// The package holds three things: the policy that decides what a tool
// call may do, the chain of askers that answers a call the policy asks
// about, and the seam a wire client implements to answer one.
//
// The policy is a before-tool hook. The core installs it with
// poo.WithPolicy, and it runs before every other before-tool hook. It
// only ever allows or denies a call. An ask happens inside the policy,
// and the policy blocks on the asker chain until the ask is answered.
package perm

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/urlnorm"
	"github.com/sdougbrown/poo/safety/protect"
)

// Action is what a rule, a setting or a fallback says to do with a
// call.
type Action string

const (
	// ActionAllow lets the call run.
	ActionAllow Action = "allow"
	// ActionAsk asks the asker chain about the call.
	ActionAsk Action = "ask"
	// ActionDeny refuses the call.
	ActionDeny Action = "deny"
)

// The defaults a policy uses when nothing says otherwise.
const (
	// DefaultUnmatched is the action for a side-effecting call no rule
	// matches.
	DefaultUnmatched = ActionAsk
	// DefaultFallback is the decision when the asker chain is
	// exhausted.
	DefaultFallback = ActionDeny
	// DefaultChainTimeout is how long the whole chain may take.
	DefaultChainTimeout = 120 * time.Second
	// DefaultDoomLoopThreshold is the exact repeat count that triggers
	// the doom loop's action.
	DefaultDoomLoopThreshold = 3
	// DefaultDoomLoopNearThreshold is the near repeat count that
	// triggers the doom loop's action.
	DefaultDoomLoopNearThreshold = 5
	// DefaultDoomLoopAction is what a doom loop does.
	DefaultDoomLoopAction = ActionAsk
)

// The texts a refusal shows the model.
const (
	// DeniedText is the text a policy refusal shows the model.
	DeniedText = "Blocked: the permission policy denied this call."
	// DoomLoopDeniedText is the text a doom-loop refusal shows the
	// model. The count is the number of repeats that triggered the
	// loop.
	DoomLoopDeniedText = "Blocked: this exact call was repeated %d times. Try a different approach."
	// AskDeniedText is the text a refused ask shows the model. The name
	// is who refused it: an asker, or the fallback.
	AskDeniedText = "Blocked: the permission ask was denied by %s."
	// AskDeniedMessageText is the text a refused ask with a message
	// shows the model. The name is who refused it, and the message is
	// the note the answer carried.
	AskDeniedMessageText = "Blocked: the permission ask was denied by %s: %s."
)

// Rule is one policy rule.
//
// A rule matches on the tool's name or on its class, and a rule that
// names a tool may match on the call's primary argument: by its
// prefix, or by the substrings the argument carries.
type Rule struct {
	// Tool is the name of the tool the rule matches, exactly.
	Tool string
	// ToolAction restricts a named tool to one prepared action.
	ToolAction string `json:"tool_action,omitempty"`
	// Class is the effective class of the calls the rule matches.
	Class core.ToolKind
	// CommandPrefix matches the prefix of the call's primary argument:
	// the command of a bash call, or the argument the tool names —
	// the fetch tool's URL, for one.
	//
	// The prefix is a heuristic and not a safety boundary. A value
	// that is no absolute http(s) URL compares lexically: "git status
	// && rm -rf x" matches the prefix "git status". A URL compares in
	// its canonical form, under the prefix's scheme when it names one.
	// A prefix that names no scheme is a hostname rule. The call's own
	// URL decides the scheme, so one hostname covers its http and https
	// URLs alike. The host's spellings and its subdomains are judged
	// the way an explicit-scheme prefix is judged.
	CommandPrefix string
	// CommandContains holds substrings the call's primary argument may
	// carry: the command of a bash call, for one. One substring matching
	// is enough, wherever it sits in the value.
	//
	// The comparison is text, so the matcher is a tripwire and not a
	// safety boundary: a command spelled around the substring — extra
	// spaces, split flags — matches nothing. It exists to name the
	// risky parts of a command, so a policy can allow what no rule
	// covers and ask about the calls that carry one.
	CommandContains []string
	// Action is what the rule says to do with a matching call.
	Action Action
}

// DoomLoop is the doom loop's settings.
//
// The loop is a permission case: the core counts the repeats of a call
// and the policy decides what a loop does.
type DoomLoop struct {
	// Threshold is the exact repeat count that triggers the action.
	Threshold int
	// NearThreshold is the near repeat count that triggers the action.
	NearThreshold int
	// Action is what a loop does: allow, ask or deny.
	Action Action
}

// Options configure a policy.
type Options struct {
	// Rules are the policy's rules, in order. The first match wins.
	Rules []Rule
	// PrimaryArgs are the tools' primary arguments, by tool name. A
	// policy built with them validates a prefix rule against the map
	// at construction, beside the matcher that reads it at match time;
	// a policy built without them skips that check, for a consumer
	// that owns its own tool knowledge.
	PrimaryArgs map[string]string
	// AskOutside names the tools whose path argument routes a call
	// outside the working directory through the asker chain, by tool
	// name. The value is the argument that carries the path. A call
	// such a tool makes to a path outside the working directory is
	// asked about after the rules: it never takes the read-only
	// auto-allow, and the unmatched action does not apply to it. The
	// boundary is the call's own working directory when it names one,
	// else the policy's.
	AskOutside map[string]string
	// Unmatched is the action for a side-effecting call no rule
	// matches. It defaults to DefaultUnmatched.
	Unmatched Action
	// Fallback is the decision when the asker chain is exhausted. It
	// defaults to DefaultFallback.
	Fallback Action
	// DoomLoop is the doom loop's settings. The zero value takes the
	// defaults.
	DoomLoop DoomLoop
	// Askers are the asker chain, in order.
	Askers []Asker
	// ChainTimeout is how long the whole chain may take. It defaults
	// to DefaultChainTimeout.
	ChainTimeout time.Duration
	// WorkingDir is the directory the run works in.
	//
	// The directory is part of the evidence a decision model is asked
	// about.
	WorkingDir string
}

// Policy is a permission policy.
//
// The policy decides about every prepared call: the doom loop is asked
// about first, then the rules, then the ask-outside tools, and a
// side-effecting call no rule matches takes the unmatched action. A
// read-only call no rule matches is allowed. A call an ask-outside
// tool makes to a path outside the working directory is asked about
// after the rules, whatever the unmatched action is.
type Policy struct {
	policyConfig
	// mu guards the ask counter.
	mu sync.Mutex
	// asks counts the asks the policy made, so every ask has its own id.
	asks int
}

// policyConfig holds the immutable settings shared by a policy's openings.
type policyConfig struct {
	// rules are the policy's rules, in order.
	rules []Rule
	// unmatched is the action for a side-effecting call no rule
	// matches.
	unmatched Action
	// doomLoop is the doom loop's settings.
	doomLoop DoomLoop
	// doomLoopActionSet reports whether the options named the doom
	// loop's action, rather than taking the default.
	doomLoopActionSet bool
	// askOutside names the tools whose path argument routes a call
	// outside the working directory through the asker chain. The map
	// carries the argument that holds the path.
	askOutside map[string]string
	// chain is the asker chain.
	chain *chain
	// warnings are the construction-time notes the policy carries: a
	// prefix rule whose prefix the URL grammar refuses.
	warnings []string
	// workingDir is the directory the run works in.
	workingDir string
}

// The policy is the core's policy slot: the core installs it with
// poo.WithPolicy, and it only ever allows or denies.
var _ core.PolicyHook = (*Policy)(nil)

// New builds a policy.
//
// A malformed policy is a construction error: a rule with no matcher or
// with two, an unknown action, a command prefix on a rule that names no
// tool, or a fallback that is not a decision.
func New(opts Options) (*Policy, error) {
	unmatched := opts.Unmatched
	if unmatched == "" {
		unmatched = DefaultUnmatched
	}
	if err := checkAction("the unmatched action", unmatched, ActionAllow, ActionAsk, ActionDeny); err != nil {
		return nil, err
	}
	fallback := opts.Fallback
	if fallback == "" {
		fallback = DefaultFallback
	}
	if err := checkAction("the fallback", fallback, ActionAllow, ActionDeny); err != nil {
		return nil, err
	}
	doomLoop, err := checkDoomLoop(opts.DoomLoop)
	if err != nil {
		return nil, err
	}
	var warnings []string
	if len(opts.AskOutside) > 0 && opts.WorkingDir == "" {
		warnings = append(warnings, "the ask-outside tools name no working directory; the policy judges a call's path against the directory the call itself carries, and a call that names none is allowed")
	}
	for i, rule := range opts.Rules {
		if err := checkRule(i, rule); err != nil {
			return nil, err
		}
		if (rule.CommandPrefix == "" && len(rule.CommandContains) == 0) || opts.PrimaryArgs == nil {
			continue
		}
		if opts.PrimaryArgs[rule.Tool] == "" {
			if rule.CommandPrefix != "" {
				return nil, fmt.Errorf("perm: rule %d matches %q by prefix, and the tool has no primary argument a prefix could match", i, rule.Tool)
			}
			return nil, fmt.Errorf("perm: rule %d matches %q by substrings, and the tool has no primary argument a substring could match", i, rule.Tool)
		}
		if rule.CommandPrefix != "" && urlnorm.RefusedPrefix(rule.CommandPrefix) {
			warnings = append(warnings, fmt.Sprintf("the rule %d's prefix for %q spells a URL the prefix grammar refuses; it matches only values that compare as text", i, rule.Tool))
		}
	}
	timeout := opts.ChainTimeout
	if timeout <= 0 {
		timeout = DefaultChainTimeout
	}
	return &Policy{policyConfig: policyConfig{
		rules:      append([]Rule(nil), opts.Rules...),
		unmatched:  unmatched,
		doomLoop:   doomLoop,
		askOutside: copyStringMap(opts.AskOutside),
		workingDir: opts.WorkingDir,
		warnings:   warnings,

		doomLoopActionSet: opts.DoomLoop.Action != "",
		chain: &chain{
			askers:   append([]Asker(nil), opts.Askers...),
			timeout:  timeout,
			fallback: fallback,
			clock:    systemClock{},
		},
	}}, nil
}

// checkRule reports whether a rule is well formed.
func checkRule(index int, rule Rule) error {
	where := fmt.Sprintf("rule %d", index)
	switch {
	case rule.ToolAction != "" && (rule.Tool == "" || rule.Class != ""):
		return fmt.Errorf("perm: %s: tool_action requires a tool and cannot match a class", where)
	case rule.Tool == "" && rule.Class == "":
		return fmt.Errorf("perm: %s matches neither a tool nor a class", where)
	case rule.Tool != "" && rule.Class != "":
		return fmt.Errorf("perm: %s matches both a tool and a class", where)
	}
	if rule.Class != "" {
		switch rule.Class {
		case core.ClassReadOnly, core.ClassSideEffecting:
		default:
			return fmt.Errorf("perm: %s matches the unknown class %q", where, rule.Class)
		}
	}
	if rule.CommandPrefix != "" && rule.Tool == "" {
		return fmt.Errorf("perm: %s has a command prefix, which needs a named tool: the prefix matches the call's primary argument", where)
	}
	if len(rule.CommandContains) > 0 && rule.Tool == "" {
		return fmt.Errorf("perm: %s has command substrings, which need a named tool: the substrings match the call's primary argument", where)
	}
	if rule.CommandPrefix != "" && len(rule.CommandContains) > 0 {
		return fmt.Errorf("perm: %s has a command prefix and command substrings: a rule carries one command matcher", where)
	}
	for _, substring := range rule.CommandContains {
		if substring == "" {
			return fmt.Errorf("perm: %s has an empty command substring: a substring that matches everywhere matches everything", where)
		}
	}
	return checkAction(where+"'s action", rule.Action, ActionAllow, ActionAsk, ActionDeny)
}

// checkAction reports whether an action is one of the allowed ones.
func checkAction(where string, action Action, allowed ...Action) error {
	for _, a := range allowed {
		if action == a {
			return nil
		}
	}
	return fmt.Errorf("perm: %s is %q, want one of %v", where, action, allowed)
}

// checkDoomLoop returns the doom loop's settings with the defaults
// filled in.
func checkDoomLoop(loop DoomLoop) (DoomLoop, error) {
	if loop.Threshold == 0 {
		loop.Threshold = DefaultDoomLoopThreshold
	}
	if loop.NearThreshold == 0 {
		loop.NearThreshold = DefaultDoomLoopNearThreshold
	}
	if loop.Action == "" {
		loop.Action = DefaultDoomLoopAction
	}
	if loop.Threshold < 1 {
		return loop, fmt.Errorf("perm: the doom loop's threshold is %d, want a positive count", loop.Threshold)
	}
	if loop.NearThreshold < 1 {
		return loop, fmt.Errorf("perm: the doom loop's near threshold is %d, want a positive count", loop.NearThreshold)
	}
	if err := checkAction("the doom loop's action", loop.Action, ActionAllow, ActionAsk, ActionDeny); err != nil {
		return loop, err
	}
	return loop, nil
}

// ReadAllowed reports whether the policy would allow a read of path in
// workingDir without consulting the asker chain. A tool uses it to avoid
// exposing source text that a read call would not show. An ask is not an
// allow: the caller withholds until the read itself is allowed.
//
// The read spec fabricated below mirrors tool/read's Spec() (name,
// class, primary argument). depcheck keeps safety/perm from importing
// tool/read, so keep the two in sync when read's spec changes.
func (p *Policy) ReadAllowed(path, workingDir string) bool {
	if path == "" {
		return false
	}
	args, err := json.Marshal(struct {
		Path string `json:"path"`
	}{path})
	if err != nil {
		return false
	}
	info := core.ToolCallInfo{
		Spec:       core.ToolSpec{Name: "read", Class: core.ClassReadOnly, PrimaryArg: "path"},
		Arguments:  args,
		WorkingDir: workingDir,
	}
	action, _, _ := p.decide(info)
	return action == ActionAllow
}

// BeforeTool decides what a call may do.
//
// The doom loop is asked about first: a call the model keeps making is
// a permission case, and the loop's action applies before the rules.
// Then the rules are tried in order, and the first match wins. A
// side-effecting call no rule matches takes the unmatched action, and a
// read-only call no rule matches is allowed.
//
// An ask blocks here: the policy waits for the chain, and the chain's
// deadline is the policy's own.
func (p *Policy) BeforeTool(ctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	action, reason, counts := p.decide(info)
	switch action {
	case ActionAllow:
		if reason == core.AskReasonDoomLoop {
			// The loop is forgiven, so it starts over, and the outcome
			// is visible even though no asker answered.
			p.answer(ctx, decisionAllow, reason)
			p.reset(ctx, info)
		}
		return core.Allow(), nil
	case ActionDeny:
		if reason == core.AskReasonDoomLoop {
			p.answer(ctx, decisionDeny, reason)
			return core.Deny(doomLoopDeniedText(info, counts)), nil
		}
		return core.Deny(DeniedText), nil
	}
	return p.ask(ctx, info, reason, counts)
}

// The decisions a deterministic action reports.
const (
	decisionAllow = "allow"
	decisionDeny  = "deny"
)

// decide returns what the policy does with a call.
//
// A call that failed its validation is not a call the rules can judge:
// only the doom loop applies, because the same malformed call repeated
// is the same loop. The core gives it the preparation failure as its
// result.
func (p *Policy) decide(info core.ToolCallInfo) (Action, core.AskReason, *core.RepeatCounts) {
	if info.PrepareFailed {
		if counts, ok := p.doomLoopCounts(info); ok {
			return p.doomLoop.Action, core.AskReasonDoomLoop, counts
		}
		return ActionAllow, core.AskReasonPolicy, nil
	}
	if counts, ok := p.doomLoopCounts(info); ok {
		return p.doomLoop.Action, core.AskReasonDoomLoop, counts
	}
	if rule, ok := p.match(info); ok {
		return rule.Action, core.AskReasonPolicy, nil
	}
	if p.asksOutside(info) {
		return ActionAsk, core.AskReasonPolicy, nil
	}
	if info.Spec.Class == core.ClassReadOnly {
		return ActionAllow, core.AskReasonPolicy, nil
	}
	return p.unmatched, core.AskReasonPolicy, nil
}

// asksOutside reports whether the call is one the ask-outside tools
// route through the asker chain: a prepared call whose path argument
// resolves outside the working directory. A prepared call that lists
// its own paths (PathLister) is judged on those, not on the path
// argument. The boundary is the call's
// working directory, falling back to the build-time one.
func (p *Policy) asksOutside(info core.ToolCallInfo) bool {
	arg, ok := p.askOutside[info.Spec.Name]
	if !ok {
		return false
	}
	dir := p.workingDirOf(info)
	if dir == "" {
		return false
	}
	// A prepared call that lists its own paths is authoritative: the
	// raw arguments may name anything, and a model cannot suppress the
	// evaluation of the targets the call will touch by what it writes
	// beside them.
	if lister, ok := info.Prepared.(core.PathLister); ok {
		for _, path := range lister.Paths() {
			if path == "" {
				continue
			}
			outside, err := outsideDirFor(info, path, dir)
			if err != nil || outside {
				return true
			}
		}
		return false
	}
	// A call that names no paths of its own is judged by the
	// configured path argument.
	if value, ok := stringField(info.Arguments, arg); ok && value != "" {
		outside, err := outsideDirFor(info, value, dir)
		return err != nil || outside
	}
	return false
}

// outsideDirFor reports whether path lies outside dir, using lexical
// comparison for a remote call and local resolution otherwise.
func outsideDirFor(info core.ToolCallInfo, path, dir string) (bool, error) {
	if info.Remote {
		return isOutsideDirLexical(path, dir)
	}
	return isOutsideDir(path, dir)
}

// isOutsideDir reports whether path resolves outside dir through fileio.Resolve.
func isOutsideDir(path, dir string) (bool, error) {
	resolved, err := fileio.Resolve(path, dir)
	if err != nil {
		return false, err
	}
	return !protect.Within(protect.Resolve(dir), protect.Resolve(resolved)), nil
}

// isOutsideDirLexical reports whether path lies outside dir by lexical
// comparison against a remote workspace root, with no local home expansion
// or symlink resolution.
func isOutsideDirLexical(path, dir string) (bool, error) {
	resolved, err := fileio.ResolveFor(core.PrepareEnv{WorkingDir: dir, Remote: true}, path)
	if err != nil {
		return false, err
	}
	return !protect.Within(protect.LexicalAbs(dir), resolved), nil
}

// workingDirOf is the working directory the policy judges the call
// against: the call's own directory when it names one, else the
// build-time one.
func (p *Policy) workingDirOf(info core.ToolCallInfo) string {
	if info.WorkingDir != "" {
		return info.WorkingDir
	}
	return p.workingDir
}

// copyStringMap copies a string map, so a caller's map changes do not
// reach a built policy. A nil map copies to nil.
func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// doomLoopCounts returns the counts that trigger the doom loop.
//
// The exact count triggers the loop at the exact threshold, and the near
// count at the near threshold.
func (p *Policy) doomLoopCounts(info core.ToolCallInfo) (*core.RepeatCounts, bool) {
	exact := info.RepeatCount >= p.doomLoop.Threshold
	near := info.NearRepeatCount >= p.doomLoop.NearThreshold
	if !exact && !near {
		return nil, false
	}
	return &core.RepeatCounts{Exact: info.RepeatCount, Near: info.NearRepeatCount}, true
}

// doomLoopCount returns the number of repeats that triggered the loop.
//
// The count is the larger of the two: the call itself, or the shape it
// repeats, was made that many times.
func doomLoopCount(counts *core.RepeatCounts) int {
	if counts == nil {
		return 0
	}
	if counts.Exact >= counts.Near {
		return counts.Exact
	}
	return counts.Near
}

func doomLoopDeniedText(info core.ToolCallInfo, counts *core.RepeatCounts) string {
	count := doomLoopCount(counts)
	if len(info.RunningJobs) > 0 {
		jobs := strings.Join(info.RunningJobs, ", ")
		verb := "is"
		if len(info.RunningJobs) > 1 {
			verb = "are"
		}
		return fmt.Sprintf(
			"Blocked: this exact %s call was repeated %d times while %s %s running. %s",
			info.Spec.Name, count, jobs, verb, core.JobWaitAdvice(info.RunningJobs),
		)
	}
	return fmt.Sprintf(DoomLoopDeniedText, count)
}

// match returns the first rule that matches the call.
//
// The rules are tried in order, and the first match wins. A rule with
// a command prefix matches only a call whose command starts with the
// prefix, and a rule with command substrings matches only a call whose
// command carries one of them.
func (p *Policy) match(info core.ToolCallInfo) (Rule, bool) {
	for _, rule := range p.rules {
		if !rule.matchesTool(info) {
			continue
		}
		if rule.CommandPrefix != "" && !rule.matchesCommand(info) {
			continue
		}
		if len(rule.CommandContains) > 0 && !rule.matchesContains(info) {
			continue
		}
		return rule, true
	}
	return Rule{}, false
}

// matchesTool reports whether the rule matches the call's tool.
func (r Rule) matchesTool(info core.ToolCallInfo) bool {
	if r.Tool != "" {
		return r.Tool == info.Spec.Name && (r.ToolAction == "" || r.ToolAction == info.ToolAction)
	}
	return r.Class != "" && r.Class == info.Spec.Class
}

// matchesCommand reports whether the call's primary argument starts
// with the rule's prefix.
//
// The comparison is lexical. The leading whitespace is trimmed and the
// rest is compared as text. A compound command matches its first part,
// so the prefix is a heuristic and not a safety boundary. A tool with
// no primary argument has nothing a prefix could match, so its rule
// matches nothing.
//
// A value that is an absolute http(s) URL compares in the URL's
// canonical form, and the prefix is judged by one grammar:
// urlnorm.CanonicalPrefix. The comparison stays within the prefix's
// host, or its subdomains. The prefix's scheme holds when it names
// one; the call's scheme decides when it does not. The same host
// spelled the ways a URL can be spelled matches one prefix, and an
// adjacent host, or the other scheme, matches nothing. The query and
// the fragment take no part in the comparison. A prefix whose
// grammar the canonical form refuses — a foreign scheme, userinfo in
// its authority — matches nothing canonically. The lexical comparison
// below decides instead.
func (r Rule) matchesCommand(info core.ToolCallInfo) bool {
	value, ok := commandText(info)
	if !ok {
		return false
	}
	return urlnorm.PrefixMatches(value, r.CommandPrefix)
}

// matchesContains reports whether the call's primary argument carries
// one of the rule's substrings.
//
// The comparison is a plain substring search on the value's text: one
// substring matching, wherever it sits in the value, is enough. The
// leading whitespace is trimmed, the way the prefix comparison trims
// it, and the substrings compare as they are written. A tool with no
// primary argument has nothing a substring could match, so its rule
// matches nothing. The matcher is a tripwire and not a safety
// boundary: a value spelled around the substring matches nothing.
func (r Rule) matchesContains(info core.ToolCallInfo) bool {
	value, ok := commandText(info)
	if !ok {
		return false
	}
	for _, substring := range r.CommandContains {
		if strings.Contains(value, substring) {
			return true
		}
	}
	return false
}

// commandText returns the call's primary argument as trimmed text.
//
// The command matchers read the argument the same way: the tool's
// primary argument, as a top-level string, with the leading whitespace
// trimmed. A tool with no primary argument has nothing to match.
func commandText(info core.ToolCallInfo) (string, bool) {
	name := info.Spec.PrimaryArg
	if name == "" {
		return "", false
	}
	value, ok := stringField(info.Arguments, name)
	if !ok {
		return "", false
	}
	return strings.TrimLeftFunc(value, unicode.IsSpace), true
}

// stringField returns the raw value of a top-level string argument.
func stringField(args json.RawMessage, name string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return "", false
	}
	raw, ok := fields[name]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

// reset clears the repeat counters of a call.
//
// The counters are the doom loop's, and a loop the policy allowed starts
// over: the next call of the same shape is counted from one.
func (p *Policy) reset(ctx core.HookContext, info core.ToolCallInfo) {
	if ctx.Permissions == nil {
		return
	}
	ctx.Permissions.ResetRepeats(info.Handle)
}

// answer reports a doom loop's deterministic outcome.
//
// The plan makes the outcome visible either way: an allow and a deny
// through the action are recorded as a permission answer, with the
// policy as who answered and the loop as the reason.
func (p *Policy) answer(ctx core.HookContext, decision string, reason core.AskReason) {
	if ctx.Permissions == nil {
		return
	}
	ctx.Permissions.Answered(core.PermissionAnswer{
		Decision:   decision,
		AnsweredBy: policyName,
		Provenance: core.ProvenanceAnswered,
		Reason:     reason,
	})
}

// policyName names the policy in a deterministic answer.
const policyName = "policy"

// ask asks the chain about a call.
//
// The ask is reported before the chain is asked, so a client knows what
// the run is waiting on, and the answer is reported when the ask is
// resolved. The ask resolves once: an answer that arrives after the
// resolution is dropped.
func (p *Policy) ask(ctx core.HookContext, info core.ToolCallInfo, reason core.AskReason, counts *core.RepeatCounts) (core.ToolDecision, error) {
	ask := Ask{
		AskID:       p.nextAskID(),
		SessionID:   ctx.SessionID,
		RunID:       ctx.RunID,
		Tool:        info.Spec.Name,
		Action:      info.ToolAction,
		Summary:     summaryOf(info),
		Class:       info.Spec.Class,
		Reason:      reason,
		RepeatCount: counts,
		Script:      scriptOf(info),
		Arguments:   argumentsOf(info),
		HistoryView: ctx.HistoryView,
		WorkingDir:  p.workingDirOf(info),
		Workspace:   workspaceOf(info),
		Interrupted: ctx.Interrupted,
	}
	resolution := p.chain.askReported(ctx, ask, ctx.Permissions)
	if ctx.Permissions != nil {
		ctx.Permissions.Answered(core.PermissionAnswer{
			AskID:      ask.AskID,
			Decision:   string(resolution.decision),
			AnsweredBy: resolution.answeredBy,
			Provenance: resolution.provenance,
			Reason:     ask.Reason,
			Message:    resolution.message,
		})
	}
	if resolution.decision == DecisionAllow {
		// A loop an asker allowed starts over, exactly as one the
		// policy allowed does: the model has been told the loop is
		// fine, so the next call of the same shape is counted from
		// one. Without this the asker is asked again at four, five,
		// six, and every yes is a fresh interruption for a loop that
		// was already forgiven.
		if reason == core.AskReasonDoomLoop {
			p.reset(ctx, info)
		}
		return core.Allow(), nil
	}
	// A refused ask about a loop is the loop's refusal, whatever refused
	// it: the model is told what it repeated, not who said no.
	if reason == core.AskReasonDoomLoop {
		return core.Deny(doomLoopDeniedText(info, counts)), nil
	}
	denied := fmt.Sprintf(AskDeniedText, resolution.answeredBy)
	if resolution.message != "" {
		denied = fmt.Sprintf(AskDeniedMessageText, resolution.answeredBy, resolution.message)
	}
	return core.Deny(denied), nil
}

// workspaceOf returns a copy of the call's sanitized remote workspace
// projection, or nil for a local call.
func workspaceOf(info core.ToolCallInfo) *core.WorkspaceProjection {
	if info.Workspace == nil {
		return nil
	}
	w := *info.Workspace
	return &w
}

// scriptOf returns the saved script definition a prepared call resolved
// to, or nil when it used none.
func scriptOf(info core.ToolCallInfo) *core.ScriptRef {
	user, ok := info.Prepared.(core.ScriptUser)
	if !ok {
		return nil
	}
	return user.ScriptUse()
}

// argumentsOf returns the arguments a decision model may see.
//
// A tool that names its evidence arguments chooses what is exposed; any
// other tool exposes the raw arguments the model wrote.
func argumentsOf(info core.ToolCallInfo) json.RawMessage {
	if evidence, ok := info.Prepared.(core.EvidenceArgumenter); ok {
		if args := evidence.EvidenceArguments(); json.Valid(args) {
			return args
		}
	}
	return validJSON(info.Arguments)
}

// validJSON returns the arguments as valid JSON.
//
// A model that sent malformed arguments is still shown faithfully: the
// raw text becomes a JSON string rather than breaking the evidence.
func validJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	if json.Valid(raw) {
		return append(json.RawMessage(nil), raw...)
	}
	quoted, err := json.Marshal(string(raw))
	if err != nil {
		return json.RawMessage("{}")
	}
	return quoted
}

// nextAskID returns the id of the next ask.
//
// The ids are unique within the policy, and a policy belongs to one
// session.
func (p *Policy) nextAskID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asks++
	return fmt.Sprintf("a%d", p.asks)
}

// summaryOf returns the call's summary for a permission ask.
//
// The summary a transcript shows may be the model's own description of a
// call it has not run. A permission decision must not rest on that, so a
// tool that says what its ask shows names the call itself.
//
// A call with no prepared value has no summary: the core never asks
// the policy about such a call, but the policy does not assume it.
func summaryOf(info core.ToolCallInfo) string {
	if info.Prepared == nil {
		return ""
	}
	if asker, ok := info.Prepared.(core.AskSummaryer); ok {
		return core.CapSummary(asker.AskSummary())
	}
	return core.CapSummary(info.Prepared.Summary())
}

// Askers returns the policy's asker chain.
//
// The chain is the one the policy asks, in the order it asks it.
func (p *Policy) Askers() []Asker {
	return append([]Asker(nil), p.chain.askers...)
}

// canAsk reports whether the policy can produce a configured ask.
//
// The unmatched action, a rule that asks, a doom loop whose action
// the options set to ask and the ask-outside tools all count. An
// unmatched ask counts even as the default: with no asker, every
// side-effecting call no rule covers takes the fallback. The doom
// loop's default ask does not count: it takes the fallback only for a
// call repeated past the threshold, which is what the loop is for.
func (p *Policy) canAsk() bool {
	if p.unmatched == ActionAsk {
		return true
	}
	if p.doomLoopActionSet && p.doomLoop.Action == ActionAsk {
		return true
	}
	if len(p.askOutside) > 0 {
		return true
	}
	for _, rule := range p.rules {
		if rule.Action == ActionAsk {
			return true
		}
	}
	return false
}

// Warning returns the warning a config load prints, or an empty string
// when there is nothing to warn about.
//
// The warning carries the policy's construction-time notes: a prefix
// rule whose prefix the URL grammar refuses. Such a rule matches only
// values that compare as text. It also fires when the policy can ask
// (see canAsk) and no asker in the chain can ever answer one: every
// ask then falls back to the policy's fallback decision, and the
// warning names it.
func Warning(policy *Policy, askers []Asker) string {
	if policy == nil {
		return ""
	}
	messages := append([]string(nil), policy.warnings...)
	if policy.canAsk() && !anyCanAnswer(askers) {
		messages = append(messages, fmt.Sprintf("the permission policy can ask, but no asker in the chain can ever answer; every ask falls back to %q",
			policy.chain.fallback))
	}
	return strings.Join(messages, "; ")
}

// anyCanAnswer reports whether any asker in the chain may answer an
// ask at some point in this build.
func anyCanAnswer(askers []Asker) bool {
	for _, asker := range askers {
		if canEverAnswer(asker) {
			return true
		}
	}
	return false
}

// canEverAnswer reports whether the asker may answer an ask at some
// point in this build.
//
// An asker that does not say whether it can ever answer is taken at its
// word: it may answer later, so the chain is not dead.
func canEverAnswer(asker Asker) bool {
	if asker == nil {
		return false
	}
	available, err := guard(func() (bool, error) {
		if a, ok := asker.(Availability); ok {
			return a.CanEverAnswer(), nil
		}
		return true, nil
	})
	return err == nil && available
}

// declaresAnswers reports whether the client said it answers asks.
//
// A client that fails to say so is taken as one that cannot: the ask
// would wait for a reply that may not come.
func declaresAnswers(client Client) bool {
	answers, err := guard(func() (bool, error) {
		return client.PermissionAnswers(), nil
	})
	return err == nil && answers
}

// WireClientWarning returns the warning a connected wire client that
// cannot answer reads with its session, or an empty string when there
// is nothing to warn about.
//
// The warning fires when the policy can ask, the chain asks the wire
// client, and the client did not declare the permission_answers
// capability: the client is then never asked, and every ask falls back
// to the policy's fallback decision, which the warning names together
// with the capability that fixes it. A chain whose other asker can
// answer is not warned about: the ask does not fall back.
func WireClientWarning(policy *Policy, askers []Asker, client Client) string {
	if policy == nil || !policy.canAsk() || client == nil {
		return ""
	}
	// A chain without the wire asker, and one whose other asker can
	// answer, are the load warning's business, not this one's.
	if !declaresAnswers(client) {
		return wireClientFallback(askers, policy)
	}
	return ""
}

// wireClientFallback builds the warning a connected client that cannot
// answer reads, or an empty string when the chain does not ask the wire
// or another asker can answer.
func wireClientFallback(askers []Asker, policy *Policy) string {
	var rest []Asker
	hasWire := false
	for _, asker := range askers {
		if asking, ok := asker.(ClientAsking); ok && asking.AsksClient() {
			hasWire = true
			continue
		}
		rest = append(rest, asker)
	}
	if !hasWire || anyCanAnswer(rest) {
		return ""
	}
	return fmt.Sprintf("the permission policy can ask, but the client did not declare the permission_answers capability and is never asked; every ask falls back to %q; declare capabilities.permission_answers in poo/initialize to receive the asks",
		policy.chain.fallback)
}

// askerName returns the name an asker's answers carry.
//
// The name is the asker's own when it has one, and its type name
// otherwise.
func askerName(asker Asker) string {
	if named, ok := asker.(interface{ AskerName() string }); ok {
		if name := named.AskerName(); name != "" {
			return name
		}
	}
	t := reflect.TypeOf(asker)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t != nil && t.Name() != "" {
		return t.Name()
	}
	return "asker"
}
