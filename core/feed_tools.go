package core

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/internal/jsonutil"
)

//go:embed feeds.md
var feedsSectionText string

type feedsSectionData struct {
	MaxInstances      int
	OptionalFeeds     []prompt.Feed
	OptionalFeedsText string
	// AdHoc reports that the session offers agent-supplied feed commands.
	AdHoc           bool
	JobsDisabled    bool
	ScriptsDisabled bool
}

// compileFeedsSection renders the section for a session with or
// without ad-hoc feeds.
func compileFeedsSection(adHoc bool) *prompt.Template {
	return prompt.MustCompile(FeedsToolName, feedsSectionText, func(e prompt.Env) any {
		limit := e.MaxFeedInstances
		if limit <= 0 {
			limit = MaxFeedInstances
		}
		return feedsSectionData{
			MaxInstances:      limit,
			OptionalFeeds:     e.OptionalFeeds,
			OptionalFeedsText: formatOptionalFeeds(e.OptionalFeeds),
			AdHoc:             adHoc,
			JobsDisabled:      e.JobsDisabled,
			ScriptsDisabled:   e.ScriptsDisabled,
		}
	})
}

func formatOptionalFeeds(feeds []prompt.Feed) string {
	var b strings.Builder
	for _, feed := range feeds {
		fmt.Fprintf(&b, "- %s", feed.Name)
		if feed.Description != "" {
			fmt.Fprintf(&b, ": %s", feed.Description)
		}
		b.WriteByte('\n')
		if len(feed.Scope) > 0 {
			noun := "field"
			if len(feed.Scope) > 1 {
				noun = "fields"
			}
			fmt.Fprintf(&b, "  The subscription supplies the scope %s ", noun)
			for i, field := range feed.Scope {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(field.Name)
				if field.Description != "" {
					fmt.Fprintf(&b, ": %s", field.Description)
				}
				if field.Pattern != "" {
					fmt.Fprintf(&b, " (must match %s)", field.Pattern)
				}
			}
			b.WriteString(".\n")
		}
	}
	return b.String()
}

// feedsSection and feedsSectionAdHoc are the two forms of
// the section: the session's tool picks the one matching its options.
var (
	feedsSection      = compileFeedsSection(false)
	feedsSectionAdHoc = compileFeedsSection(true)
)

// FeedsToolName identifies the core tool for managing model feeds.
const FeedsToolName = "feeds"

// defaultPromptMinNoProbabilityText is the schema's description of the
// threshold a prompt takes, written from the default beside the
// filter-prompt type so the two cannot disagree.
var defaultPromptMinNoProbabilityText = fmt.Sprintf(
	"The probability of no at which a message is dropped, used with the prompt. The feed's own value applies when it names one, and %v when it names none.",
	DefaultPromptMinNoProbability,
)

// FeedsTool lists, inspects, starts and stops model feeds. Ad-hoc
// subscriptions also require permission to run the underlying Bash call.
type FeedsTool struct{ session *Session }

func (t *FeedsTool) canSubscribe() bool {
	return t.session != nil && (len(t.session.optionalFeeds) > 0 || t.session.adHocFeedsAvailable())
}

// Spec describes the tool.
func (t *FeedsTool) Spec() ToolSpec {
	return t.SpecFor(SpecOptions{})
}

// SpecFor describes the tool adapted to the session's capabilities.
func (t *FeedsTool) SpecFor(opts SpecOptions) ToolSpec {
	actions := `["list","inspect","cancel","yield"]`
	description := "List, inspect or cancel feed instances, or yield until the next feed input, job result, or user message."
	if t.canSubscribe() {
		actions = `["list","inspect","subscribe","cancel","yield"]`
		description = "List, inspect, subscribe or cancel feed instances, or yield until the next feed input, job result, or user message. List shows the available sources and their scope fields."
	}
	return ToolSpec{
		Name:        FeedsToolName,
		Description: description,
		Schema:      feedsSchema(actions, opts),
		Class:       ClassReadOnly,
	}
}

func feedsSchema(actions string, opts SpecOptions) json.RawMessage {
	sourceList := "feed or command"
	argTarget := "command"
	savedProp := ""
	if !opts.ScriptsDisabled {
		sourceList = "feed, command or saved"
		argTarget = "command or saved"
		savedProp = "\n    \"saved\": {\"type\": \"string\", \"description\": \"A saved Bash script to watch instead of a configured feed. Supply exactly one of feed, command or saved.\"},"
	}
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type":"string", "enum":` + actions + `, "description":"Defaults to list. Only subscribe takes source, filter and end conditions. Yield takes no other arguments."},
    "id": {"type":"string", "description":"Feed instance ID from list, such as feed:inbox. Required for inspect and cancel only."},
    "feed": {"type": "string", "description": "The feed's name, as the section that lists the optional feeds spells it."},
    "scope": {"type": "object", "description": "The values the feed watches, keyed by the scope fields the feed declares.", "additionalProperties": true},
    "prompt": {"type": "string", "description": "The question to ask the decision model about each message, replacing the feed's own question while it is set. Phrase it so yes means deliver. An empty string clears it, and the feed's own question applies again."},
    "min_no_probability": {"type": "number", "exclusiveMinimum": 0.5, "maximum": 1, "description": "` + defaultPromptMinNoProbabilityText + `"},
    "data": {"type": "array", "items": {"type": "string"}, "description": "The top-level keys of a record's data object to give the decision model beside the sender and the text, with a nonempty prompt. An omitted or empty list sends no data. It replaces the feed's own list while the prompt is set."},
    "until_job": {"type": "string", "description": "The id of a running job, such as j3. The instance stops when that job ends, and the job's own result is the last wake."},
    "once": {"type": "boolean", "description": "Stop the instance after it delivers its first input. That input still arrives."},
    "command": {"type": "string", "description": "An inline Bash command to watch instead of a configured feed. Supply exactly one of ` + sourceList + `."},` + savedProp + `
    "args": {"type": "array", "items": {"type": "string"}, "description": "Optional string arguments bound to $1, $2, ... for ` + argTarget + `."},
    "input": {"type": "string", "description": "Optional text supplied to an ad-hoc command on stdin."}
  },
  "additionalProperties": false
}`)
}

// Prepare decodes the call's arguments.
func (t *FeedsTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	// Check field presence, not zero values: even once:false belongs to subscribe.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, InvalidArgsf("feeds: expected a JSON object")
	}
	action := "list"
	if v, ok := fields["action"]; ok {
		action = ""
		if err := json.Unmarshal(v, &action); err != nil {
			return nil, InvalidArgsf("feeds: action must be a string")
		}
		delete(fields, "action")
	}
	switch action {
	case "list", "inspect", "cancel":
		p := &feedsPrepared{action: action}
		if action != "list" {
			if v, ok := fields["id"]; ok {
				if err := json.Unmarshal(v, &p.id); err != nil {
					return nil, InvalidArgsf("feeds: id must be a string")
				}
				delete(fields, "id")
			}
			p.id = strings.TrimSpace(p.id)
			if p.id == "" {
				return nil, InvalidArgsf("feeds: %s requires a feed id", action)
			}
			if !IsFeedOrigin(Origin(p.id)) {
				return nil, InvalidArgsf("feeds: %q is not a feed id; use jobs (action: %q) for a job", p.id, action)
			}
		}
		for key := range fields {
			return nil, InvalidArgsf("feeds: %s does not accept %q", action, key)
		}
		return p, nil
	case "yield":
		for key := range fields {
			return nil, InvalidArgsf("feeds: yield does not accept %q", key)
		}
		return &feedsYieldPrepared{}, nil
	case "subscribe":
		if !t.canSubscribe() {
			return nil, InvalidArgsf("feeds: subscribe is unavailable; this session offers no optional or ad-hoc feeds")
		}
	default:
		return nil, InvalidArgsf("feeds: unknown action %q", action)
	}
	prepared, err := prepareFeedSubscription(raw, env)
	if err != nil {
		return nil, err
	}
	if t.session != nil {
		if err := t.session.refuseWorkspaceSubscription(prepared); err != nil {
			return nil, InvalidArgsf("%s: %v", FeedsToolName, err)
		}
	}
	return prepared, nil
}

func prepareFeedSubscription(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	var a struct {
		Action string            `json:"action"`
		Feed   string            `json:"feed"`
		Scope  map[string]string `json:"scope"`
		// Prompt is the question the call sets on the instance, and nil
		// when the call names none: a plain subscription leaves the
		// instance's own question alone.
		Prompt *string `json:"prompt"`
		// MinNoProbability is the drop threshold the call names beside
		// the prompt, and nil when it names none.
		MinNoProbability *float64 `json:"min_no_probability"`
		// Data names the top-level keys of a record's data object the
		// prompt's question is asked with. The decoder leaves it nil
		// when the call names no list, and a non-nil list, empty or
		// not, is the call naming one: an omitted key and an explicit
		// [] both send no data, replacing the feed's own list while
		// the prompt is set.
		Data []string `json:"data"`
		// UntilJob is the job whose end stops the instance, and empty when
		// the call names none.
		UntilJob string `json:"until_job"`
		// Once asks the instance to stop after its first input.
		Once *bool `json:"once"`
		// Command is an inline Bash command to subscribe to.
		Command string `json:"command"`
		// Saved is a saved Bash script name to subscribe to.
		Saved string `json:"saved"`
		// Args and Input are the resolved call inputs for an ad-hoc
		// command or saved script.
		Args  []string `json:"args"`
		Input *string  `json:"input"`
	}
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, InvalidArgsf("feeds: %v", err)
	}
	sources := 0
	if a.Feed != "" {
		sources++
	}
	if a.Command != "" {
		sources++
	}
	if a.Saved != "" {
		sources++
	}
	if sources != 1 {
		if env.ScriptsDisabled {
			return nil, InvalidArgsf("%s: supply exactly one of feed or command", FeedsToolName)
		}
		return nil, InvalidArgsf("%s: supply exactly one of feed, command or saved", FeedsToolName)
	}
	if a.Feed != "" && (a.Args != nil || a.Input != nil) {
		if env.ScriptsDisabled {
			return nil, InvalidArgsf("%s: args and input belong to an ad-hoc command, not a configured feed", FeedsToolName)
		}
		return nil, InvalidArgsf("%s: args and input belong to an ad-hoc command or saved script, not a configured feed", FeedsToolName)
	}
	if a.Feed == "" && a.Scope != nil {
		return nil, InvalidArgsf("%s: an ad-hoc command takes args and input, not scope", FeedsToolName)
	}
	source := a.Command
	var ref *ScriptRef
	if a.Saved != "" {
		if env.Scripts == nil {
			return nil, InvalidArgsf("%s: saved scripts are not available in this session", FeedsToolName)
		}
		def, err := env.Scripts.ResolveScript(ScriptEngineBash, a.Saved)
		if err != nil {
			return nil, InvalidArgsf("%s: %v", FeedsToolName, err)
		}
		source = def.Source
		ref = &ScriptRef{Name: def.Name, Engine: def.Engine, Revision: def.Revision, Sha256: def.Sha256}
	}
	if a.Feed == "" && strings.TrimSpace(source) == "" {
		return nil, InvalidArgsf("%s: the ad-hoc command is empty", FeedsToolName)
	}
	once := a.Once != nil && *a.Once
	var prompt *FeedFilterPrompt
	hasMinNoProbability := false
	if a.Prompt != nil || a.MinNoProbability != nil || a.Data != nil {
		prompt = &FeedFilterPrompt{Data: slices.Clone(a.Data)}
		if a.Prompt != nil {
			prompt.Question = *a.Prompt
		}
		if a.MinNoProbability != nil {
			prompt.MinNoProbability = *a.MinNoProbability
			hasMinNoProbability = true
		}
	}
	return &feedsPrepared{action: "subscribe", sub: feedSubscription{
		feed:                a.Feed,
		scope:               a.Scope,
		prompt:              prompt,
		hasMinNoProbability: hasMinNoProbability,
		end:                 feedEnd{once: once, untilJob: a.UntilJob},
		adHoc:               a.Feed == "",
		adHocSource:         source,
		adHocArgs:           slices.Clone(a.Args),
		adHocInput:          a.Input,
		adHocRef:            ref,
	}}, nil
}

// Call manages a feed without polling jobs or draining pending inputs.
func (t *FeedsTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	if _, ok := in.(*feedsYieldPrepared); ok {
		if !t.session.runCanBeWoken(env.RunID) {
			return ToolResult{}, InvalidArgsf("feeds: nothing can wake this run: no feed is running and no bounded job is running; end your turn instead")
		}
		return ToolResult{Text: "Yielded until the next feed input, job result, or user message."}, nil
	}
	p, ok := in.(*feedsPrepared)
	if !ok {
		return ToolResult{}, InvalidArgsf("%s: the call was not prepared", FeedsToolName)
	}
	s := t.session
	switch p.action {
	case "list":
		return ToolResult{Text: t.list()}, nil
	case "inspect":
		s.mu.Lock()
		result, err := s.inspectFeedLocked(p.id)
		s.mu.Unlock()
		if err == ErrUnknownJob {
			return ToolResult{}, InvalidArgsf("feeds: unknown feed %q", p.id)
		}
		return result, err
	case "cancel":
		if err := s.cancelFeed(p.id); err != nil {
			if err == ErrUnknownJob {
				return ToolResult{}, InvalidArgsf("feeds: unknown or stopped feed %q", p.id)
			}
			return ToolResult{}, err
		}
		return ToolResult{Text: fmt.Sprintf("The feed %s was cancelled.", p.id)}, nil
	}
	return t.subscribe(ctx, p.sub)
}

func (t *FeedsTool) subscribe(ctx context.Context, sub feedSubscription) (ToolResult, error) {
	if sub.adHoc {
		if err := t.session.checkAdHocSubscription(ctx, sub); err != nil {
			return ToolResult{Text: fmt.Sprintf("%s: %v", FeedsToolName, err), IsError: true}, nil
		}
	} else if spec, ok := t.session.optionalFeeds[sub.feed]; ok && spec.WorkspaceDependent {
		if err := t.session.refuseWorkspaceRelativeFeed(fmt.Sprintf("the feed %q", sub.feed)); err != nil {
			return ToolResult{Text: fmt.Sprintf("%s: %v", FeedsToolName, err), IsError: true}, nil
		}
	}
	instance, started, err := t.session.subscribeFeed(sub)
	if err != nil {
		return ToolResult{}, err
	}
	state := "is running"
	if !started {
		state = "is already running"
	}
	label, _ := FeedInstance(Origin(instance))
	text := fmt.Sprintf("The feed %s %s. Use feeds (action: \"inspect\") or feeds (action: \"cancel\") with id %s. The jobs tool also lists and cancels it. Its messages arrive as the feed emits them. If nothing else is left to do, end your turn to wait for them instead of sleeping or polling.", label, state, instance)
	if sub.adHoc {
		if limit := t.session.opts.AdHoc.lifetime(); limit > 0 {
			text += fmt.Sprintf(" The ad-hoc feed stops after %s at most, and never restarts.", limit)
		} else {
			text += " The ad-hoc feed runs until cancelled or the session closes, and never restarts."
		}
	}
	if sub.end.untilJob != "" {
		text += fmt.Sprintf(" The instance stops when the job %s ends.", sub.end.untilJob)
	}
	if sub.end.once {
		text += " The instance stops after it delivers its first input."
	}
	// The call's result says what the prompt did, so a model that set one
	// knows the filter is the one it wrote, and not the manifest's.
	if sub.prompt != nil {
		if sub.prompt.Question == "" {
			text += " The filter prompt is cleared."
		} else {
			text += " The filter prompt is set, and each message is asked that question."
		}
		if notice := filterOverrideNotice(t.session.optionalFeeds[sub.feed], sub.prompt); notice != "" {
			text += " " + notice
		}
	}
	return ToolResult{Text: text}, nil
}

// PromptSection renders the section that lists the feeds the model may
// start, and names ad-hoc sources only when this session offers them.
func (t *FeedsTool) PromptSection(env prompt.Env) string {
	if t.session != nil && t.session.adHocFeedsAvailable() {
		return feedsSectionAdHoc.Render(env)
	}
	return feedsSection.Render(env)
}

type feedsPrepared struct {
	action, id string
	sub        feedSubscription
}

func (p *feedsPrepared) CallAction() string { return p.action }

// feedsYieldPrepared is a validated feeds(action:"yield") call.
// Kept distinct from feedsPrepared so only yield implements YieldResult.
type feedsYieldPrepared struct{}

func (*feedsYieldPrepared) CallAction() string          { return "yield" }
func (*feedsYieldPrepared) CallClass() ToolKind         { return ClassReadOnly }
func (*feedsYieldPrepared) Summary() string             { return "yield" }
func (*feedsYieldPrepared) YieldTimeout() time.Duration { return 0 }

// Summary describes the call.
func (p *feedsPrepared) Summary() string {
	if p.action != "subscribe" {
		return strings.TrimSpace(p.action + " " + p.id)
	}
	if p.sub.adHoc {
		if p.sub.adHocRef != nil {
			return "feeds saved " + p.sub.adHocRef.Name
		}
		return "feeds command"
	}
	return feedInstanceLabel(p.sub.feed, p.sub.scope, p.sub.end)
}

func (t *FeedsTool) list() string {
	s := t.session
	var b strings.Builder
	b.WriteString("Active feeds:\n")
	s.mu.Lock()
	instances := s.listedFeedsLocked()
	if len(instances) == 0 {
		b.WriteString("(none)\n")
	}
	for _, f := range instances {
		kind := "configured"
		if f.adHoc != nil {
			kind = "ad-hoc"
		}
		fmt.Fprintf(&b, "%s · %s · %s · %s · once: %t · until_job: %q · %s\n", f.origin, f.name, f.status, kind, f.end.once, f.end.untilJob, time.Since(f.startedAt).Round(time.Millisecond))
	}
	s.mu.Unlock()
	if t.canSubscribe() {
		b.WriteString("\nAvailable feeds to subscribe:\n")
		_, optional := promptFeeds(s.opts.Feeds)
		b.WriteString(formatOptionalFeeds(optional))
		if s.adHocFeedsAvailable() {
			if s.opts.DisableScripts {
				b.WriteString("- Ad-hoc Bash: supply command.\n")
			} else {
				b.WriteString("- Ad-hoc Bash: supply command or saved.\n")
			}
		}
	}
	return b.String()
}
