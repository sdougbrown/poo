package core

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/sdougbrown/poo/core/prompt"
)

//go:embed subscribe_feed.md
var subscribeFeedSectionText string

// subscribeFeedSectionData is what the subscribe_feed section renders
// with.
//
// The section names the feeds the session loads and does not start: they
// run only once the model subscribes to one, so the model has to know what
// it may ask for and what each feed's scope means. The instance cap sits
// beside the feeds, so the prose names the cap the refusal renders, and
// AdHoc says whether the session offers agent-supplied feed commands, so
// the prose names only what the session can actually start.
type subscribeFeedSectionData struct {
	MaxInstances  int
	OptionalFeeds []prompt.Feed
	// AdHoc reports that the session offers agent-supplied feed commands.
	AdHoc bool
}

// compileSubscribeFeedSection renders the section for a session with or
// without ad-hoc feeds.
func compileSubscribeFeedSection(adHoc bool) *prompt.Template {
	return prompt.MustCompile(SubscribeFeedToolName, subscribeFeedSectionText, func(e prompt.Env) any {
		limit := e.MaxFeedInstances
		if limit <= 0 {
			limit = MaxFeedInstances
		}
		return subscribeFeedSectionData{
			MaxInstances:  limit,
			OptionalFeeds: e.OptionalFeeds,
			AdHoc:         adHoc,
		}
	})
}

// subscribeFeedSection and subscribeFeedSectionAdHoc are the two forms of
// the section: the session's tool picks the one matching its options.
var (
	subscribeFeedSection      = compileSubscribeFeedSection(false)
	subscribeFeedSectionAdHoc = compileSubscribeFeedSection(true)
)

// SubscribeFeedToolName is the name of the core's tool for starting a feed
// the session does not start itself.
const SubscribeFeedToolName = "subscribe_feed"

// defaultPromptMinNoProbabilityText is the schema's description of the
// threshold a prompt takes, written from the default beside the
// filter-prompt type so the two cannot disagree.
var defaultPromptMinNoProbabilityText = fmt.Sprintf(
	"The probability of no at which a message is dropped, used with the prompt. The feed's own value applies when it names one, and %v when it names none.",
	DefaultPromptMinNoProbability,
)

// SubscribeFeedTool is the core's own tool for starting an optional feed.
//
// The tool only starts work the session declared and the operator loaded:
// the feed's command and its environment come from the manifest, and the
// model supplies the scope values the manifest's schema accepts and
// nothing else. The tool is read-only for that reason — it reaches no file
// and runs nothing of its own — and the feed it starts is listed and
// stopped like any other.
//
// A call may also say when the instance stops by itself: after its first
// input, or when a job it names ends. The condition is part of the
// instance's identity, so it counts against the cap and a repeated call
// with the same condition reaches the instance already there.
//
// A consumer does not build one: the core registers the tool when the
// session loads an optional feed. The type is exported so a prompt builder
// can ask the tool for its section.
type SubscribeFeedTool struct {
	// session is the session the tool belongs to.
	session *Session
}

// Spec describes the tool.
func (t *SubscribeFeedTool) Spec() ToolSpec {
	return ToolSpec{
		Name:        SubscribeFeedToolName,
		Description: "Start one of the session's optional feeds, with the values it watches. It runs until jobs (action: \"cancel\") stops it, or until the call's own end condition arrives. A prompt screens the feed's messages through the session's decision model.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "feed": {"type": "string", "description": "The feed's name, as the section that lists the optional feeds spells it."},
    "scope": {"type": "object", "description": "The values the feed watches, keyed by the scope fields the feed declares.", "additionalProperties": true},
    "prompt": {"type": "string", "description": "The question to ask the decision model about each message, replacing the feed's own question while it is set. Phrase it so yes means deliver. An empty string clears it, and the feed's own question applies again."},
    "min_no_probability": {"type": "number", "exclusiveMinimum": 0.5, "maximum": 1, "description": "` + defaultPromptMinNoProbabilityText + `"},
    "data": {"type": "array", "items": {"type": "string"}, "description": "The top-level keys of a record's data object to give the decision model beside the sender and the text, with a nonempty prompt. An omitted or empty list sends no data. It replaces the feed's own list while the prompt is set."},
    "until_job": {"type": "string", "description": "The id of a running job, such as j3. The instance stops when that job ends, and the job's own result is the last wake."},
    "once": {"type": "boolean", "description": "Stop the instance after it delivers its first input. That input still arrives."},
    "command": {"type": "string", "description": "An inline Bash command to watch instead of a configured feed. Supply exactly one of feed, command or saved."},
    "saved": {"type": "string", "description": "A saved Bash script to watch instead of a configured feed. Supply exactly one of feed, command or saved."},
    "args": {"type": "array", "items": {"type": "string"}, "description": "Optional string arguments bound to $1, $2, ... for command or saved."},
    "input": {"type": "string", "description": "Optional text supplied to an ad-hoc command on stdin."}
  },
  "additionalProperties": false
}`),
		Class: ClassReadOnly,
	}
}

// Prepare decodes the call's arguments.
func (t *SubscribeFeedTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	var a struct {
		Feed  string            `json:"feed"`
		Scope map[string]string `json:"scope"`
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
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, InvalidArgsf("%s: %v", SubscribeFeedToolName, err)
		}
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
		return nil, InvalidArgsf("%s: supply exactly one of feed, command or saved", SubscribeFeedToolName)
	}
	if a.Feed != "" && (len(a.Args) > 0 || a.Input != nil) {
		return nil, InvalidArgsf("%s: args and input belong to an ad-hoc command or saved script, not a configured feed", SubscribeFeedToolName)
	}
	if a.Feed == "" && (len(a.Scope) > 0) {
		return nil, InvalidArgsf("%s: an ad-hoc command takes args and input, not scope", SubscribeFeedToolName)
	}
	source := a.Command
	var ref *ScriptRef
	if a.Saved != "" {
		if env.Scripts == nil {
			return nil, InvalidArgsf("%s: saved scripts are not available in this session", SubscribeFeedToolName)
		}
		def, err := env.Scripts.ResolveScript(ScriptEngineBash, a.Saved)
		if err != nil {
			return nil, InvalidArgsf("%s: %v", SubscribeFeedToolName, err)
		}
		source = def.Source
		ref = &ScriptRef{Name: def.Name, Engine: def.Engine, Revision: def.Revision, Sha256: def.Sha256}
	}
	if a.Feed == "" && strings.TrimSpace(source) == "" {
		return nil, InvalidArgsf("%s: the ad-hoc command is empty", SubscribeFeedToolName)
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
	return &subscribeFeedPrepared{sub: feedSubscription{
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

// Call starts the feed, and reports the instance the call reached.
//
// The result names the instance the model subscribed to and the id the
// jobs tool lists it under, so the model can cancel it.
func (t *SubscribeFeedTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	p, ok := in.(*subscribeFeedPrepared)
	if !ok {
		return ToolResult{}, InvalidArgsf("%s: the call was not prepared", SubscribeFeedToolName)
	}
	if p.sub.adHoc {
		if err := t.session.checkAdHocSubscription(ctx, p.sub); err != nil {
			return ToolResult{Text: fmt.Sprintf("%s: %v", SubscribeFeedToolName, err), IsError: true}, nil
		}
	}
	instance, started, err := t.session.subscribeFeed(p.sub)
	if err != nil {
		return ToolResult{}, err
	}
	state := "is running"
	if !started {
		state = "is already running"
	}
	label, _ := FeedInstance(Origin(instance))
	text := fmt.Sprintf("The feed %s %s, and the jobs tool lists it as %s. Its messages arrive as the feed emits them. If nothing else is left to do, end your turn to wait for them instead of sleeping or polling.", label, state, instance)
	if p.sub.adHoc {
		if limit := t.session.opts.AdHoc.lifetime(); limit > 0 {
			text += fmt.Sprintf(" The ad-hoc feed stops after %s at most, and never restarts.", limit)
		} else {
			text += " The ad-hoc feed runs until cancelled or the session closes, and never restarts."
		}
	}
	if p.sub.end.untilJob != "" {
		text += fmt.Sprintf(" The instance stops when the job %s ends.", p.sub.end.untilJob)
	}
	if p.sub.end.once {
		text += " The instance stops after it delivers its first input."
	}
	// The call's result says what the prompt did, so a model that set one
	// knows the filter is the one it wrote, and not the manifest's.
	if p.sub.prompt != nil {
		if p.sub.prompt.Question == "" {
			text += " The filter prompt is cleared."
		} else {
			text += " The filter prompt is set, and each message is asked that question."
		}
		if notice := filterOverrideNotice(t.session.optionalFeeds[p.sub.feed], p.sub.prompt); notice != "" {
			text += " " + notice
		}
	}
	return ToolResult{Text: text}, nil
}

// PromptSection renders the section that lists the feeds the model may
// start, and names ad-hoc sources only when this session offers them.
func (t *SubscribeFeedTool) PromptSection(env prompt.Env) string {
	if t.session != nil && t.session.adHocFeedsAvailable() {
		return subscribeFeedSectionAdHoc.Render(env)
	}
	return subscribeFeedSection.Render(env)
}

// subscribeFeedPrepared is a prepared subscribe_feed call.
type subscribeFeedPrepared struct {
	// sub is the subscription the call asks for.
	sub feedSubscription
}

// Summary describes the call.
func (p *subscribeFeedPrepared) Summary() string {
	if p.sub.adHoc {
		if p.sub.adHocRef != nil {
			return "subscribe_feed saved " + p.sub.adHocRef.Name
		}
		return "subscribe_feed command"
	}
	return feedInstanceLabel(p.sub.feed, p.sub.scope, p.sub.end)
}

// registerSubscribeTool adds the tool when the session loads a feed the
// model may start.
//
// A session with no optional feed offers no way to start one: the tool
// would list nothing and every call would refuse.
func (s *Session) registerSubscribeTool() error {
	if len(s.optionalFeeds) == 0 && !s.adHocFeedsAvailable() {
		return nil
	}
	if _, taken := s.opts.Tools[SubscribeFeedToolName]; taken {
		return fmt.Errorf("poo: the tool %q is the core's own", SubscribeFeedToolName)
	}
	if s.opts.Tools == nil {
		s.opts.Tools = make(map[string]Tool, 1)
	}
	s.opts.Tools[SubscribeFeedToolName] = &SubscribeFeedTool{session: s}
	s.opts.ToolOrder = append(s.opts.ToolOrder, SubscribeFeedToolName)
	return nil
}
