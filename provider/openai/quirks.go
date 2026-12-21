package openai

import (
	"encoding/json"
	"log/slog"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/chat"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// The quirk framework.
//
// A quirk profile is a named set of changes one model needs: the way
// its request is shaped and the way its response is repaired. The
// model info names the profiles it needs, and the transport applies
// them in that order.
//
// A profile without a recorded fixture and a test does not belong here.

// The names of the profiles the transport ships.
//
// A model info names them, so the names are part of the contract
// between the catalog and the transport.
const (
	// QuirkThinkTags strips the thinking a model writes in its own tags
	// and makes it a thinking block.
	QuirkThinkTags = "think_tags"
	// QuirkChatTemplateThinking asks a model to think through its chat
	// template.
	QuirkChatTemplateThinking = "chat_template_thinking"
	// QuirkSimplifyToolSchemas reduces the tool schemas to what a weak
	// schema parser reads.
	QuirkSimplifyToolSchemas = "simplify_tool_schemas"
	// QuirkDegenerateStream notes a stream that repeats itself. The
	// note is logged and nothing else: the stream runs on.
	QuirkDegenerateStream = "degenerate_stream"
	// QuirkTextToolCalls reads the tool calls a model writes as text.
	QuirkTextToolCalls = "text_tool_calls"
	// QuirkAudioURL sends an audio part as a URL rather than the base64 the
	// spec names in `input_audio`. Some servers, SGLang among them, mirror
	// `image_url` for sound and refuse the spec's part.
	QuirkAudioURL = "audio_url"
	// QuirkOpaqueReasoning drops reasoning a server sends as an opaque blob
	// rather than text. SubQ Savant streams its reasoning encrypted, and a
	// blob is not the model's thinking; the wire has no field to send it
	// back, so the reader leaves it out.
	QuirkOpaqueReasoning = "opaque_reasoning"
	// QuirkLeakedToolMarkup strips the tool-call markup a model leaks
	// into its prose when its serializer reaches the endpoint as
	// content, and notes the lost call so the model can send it again.
	QuirkLeakedToolMarkup = "leaked_tool_markup"
	// QuirkImpossibleUsage drops a usage report that names more prompt
	// tokens than the request carries bytes. The opencode-go gateway
	// reported such a count for one session: 440,680 prompt tokens for a
	// request of about 74 kilobytes, twenty-six times the run's own
	// estimate, which drove the run to compact against a window it had
	// never filled.
	QuirkImpossibleUsage = "impossible_usage"
)

// quirkProfile is one named quirk.
//
// A profile has two hooks: one shapes the request before it goes out,
// the other repairs the response as it is read. A profile that has
// nothing to do at one of the two points leaves that hook nil.
type quirkProfile struct {
	// name is the profile's name, as a model info spells it.
	name string
	// shapeRequest changes the request before it is serialized.
	shapeRequest func(*requestShape)
	// repairResponse changes the response as it is read.
	repairResponse func(*responseRepair)
}

// requestShape is the request as it is shaped, before it is serialized.
//
// A quirk changes the request here: the name of the reasoning
// parameter, the chat template arguments, the sampling parameters and
// the tool schemas.
type requestShape struct {
	// request is the wire shape of the request.
	request *chat.Request
	// params holds the named parameters the request carries.
	params map[string]json.RawMessage
	// claimed holds the parameter paths the model info's controls
	// already named. A quirk may add what the model info did not, never
	// override it.
	claimed map[string]bool
}

// setParam sets a named parameter.
//
// A name may be a path, e.g. "chat_template_kwargs.enable_thinking",
// and the value is then nested under the parts before it. A parameter
// that is already there keeps the parts another call set.
func (s *requestShape) setParam(name string, value any) {
	if s.claimed[name] {
		return
	}
	if s.claimed == nil {
		s.claimed = map[string]bool{}
	}
	s.claimed[name] = true
	transport.SetNested(s.params, name, value)
}

// quirks holds the registered profiles, by name.
var quirks = map[string]quirkProfile{}

// registerQuirk registers a profile, so a model info can name it.
func registerQuirk(p quirkProfile) {
	quirks[p.name] = p
}

// quirksFor returns the profiles a model info named, in its order.
//
// A name no profile answers is noted and skipped: a model info may
// name a quirk that a later version ships.
func quirksFor(names []string, logger *slog.Logger) []quirkProfile {
	var out []quirkProfile
	for _, name := range names {
		p, ok := quirks[name]
		if !ok {
			logger.Warn("the model info named a quirk the transport does not know", "quirk", name)
			continue
		}
		out = append(out, p)
	}
	return out
}

// KnowsQuirk reports whether the transport ships the named quirk.
//
// A model info that names a quirk the transport does not know gets a
// warning and no repair, so a catalog that wants its rule to hold reads
// the answer here.
func KnowsQuirk(name string) bool {
	_, ok := quirks[name]
	return ok
}

// responseRepair is the response as it is read.
//
// A quirk adds a filter over the model's text: the thinking a model
// writes in its own tags becomes a thinking block, and a stream that
// repeats itself is noted.
type responseRepair struct {
	// logger receives the notes a filter makes.
	logger *slog.Logger
	// model names the model, for the notes.
	model string
	// filters holds the text filters.
	filters []chat.TextFilter
	// textCalls reports that the tool calls the model writes as text
	// are to be read.
	textCalls bool
	// dropReasoning reports that the server's reasoning is an opaque blob
	// and is left out of the answer.
	dropReasoning bool
	// boundUsage reports that a usage report is held to the request's own
	// size.
	boundUsage bool
}

// addFilter adds a filter over the model's text.
func (r *responseRepair) addFilter(f chat.TextFilter) {
	r.filters = append(r.filters, f)
}

// The profiles the transport ships.
func init() {
	registerQuirk(quirkProfile{
		name: QuirkThinkTags,
		repairResponse: func(r *responseRepair) {
			r.addFilter(chat.NewThinkFilter())
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkChatTemplateThinking,
		shapeRequest: func(s *requestShape) {
			s.setParam("chat_template_kwargs.enable_thinking", true)
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkSimplifyToolSchemas,
		shapeRequest: func(s *requestShape) {
			for i := range s.request.Tools {
				s.request.Tools[i].Function.Parameters = simplifySchema(s.request.Tools[i].Function.Parameters)
			}
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkDegenerateStream,
		repairResponse: func(r *responseRepair) {
			r.addFilter(chat.NewDegenerateFilter(r.logger, r.model))
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkTextToolCalls,
		repairResponse: func(r *responseRepair) {
			r.textCalls = true
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkOpaqueReasoning,
		repairResponse: func(r *responseRepair) {
			r.dropReasoning = true
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkLeakedToolMarkup,
		repairResponse: func(r *responseRepair) {
			r.addFilter(chat.NewLeakedMarkupFilter())
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkImpossibleUsage,
		repairResponse: func(r *responseRepair) {
			r.boundUsage = true
		},
	})
	registerQuirk(quirkProfile{
		name: QuirkAudioURL,
		shapeRequest: func(s *requestShape) {
			for i := range s.request.Messages {
				parts, ok := s.request.Messages[i].Content.([]chat.ContentPart)
				if !ok {
					continue
				}
				changed := false
				for j := range parts {
					if parts[j].InputAudio == nil {
						continue
					}
					parts[j] = chat.ContentPart{
						Type: "audio_url",
						AudioURL: &chat.AudioURL{
							URL: "data:" + transport.AudioMediaType(parts[j].InputAudio.Format) + ";base64," + parts[j].InputAudio.Data,
						},
					}
					changed = true
				}
				if changed {
					s.request.Messages[i].Content = parts
				}
			}
		},
	})
}

// simplifySchema reduces a tool's schema to what a weak parser reads.
//
// The keywords a schema parser may not know are dropped, and the shape
// of the tool's arguments is kept: the model still knows which
// arguments the tool takes.
func simplifySchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(raw, &schema); err != nil {
		return raw
	}
	kept := map[string]json.RawMessage{}
	for _, key := range []string{"type", "properties", "required"} {
		if v, ok := schema[key]; ok {
			kept[key] = v
		}
	}
	if len(kept) == 0 {
		return raw
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw
	}
	return out
}

// readerOptions returns how the answer is read: the filters the text goes
// through, whether the calls the model writes as text wait for a native
// call, whether the server's reasoning is dropped, and the largest prompt
// count a report may name.
//
// The quirks add their filters in the order the model info named them, and
// the parser is last: it reads the text the others passed on.
func (t *Transport) readerOptions(settings requestSettings, requestBytes int) chat.ReaderOptions {
	repair := &responseRepair{logger: t.logger, model: settings.info.Name}
	for _, quirk := range settings.quirks {
		if quirk.repairResponse != nil {
			quirk.repairResponse(repair)
		}
	}
	filters := repair.filters
	mode := core.ToolsMode(transport.ToolsMode(settings.info, t.cfg.ToolsMode))
	if repair.textCalls && mode != core.ToolsText && mode != core.ToolsAuto {
		// The model writes its tool calls as text, whatever its mode
		// says.
		mode = core.ToolsText
	}
	if mode == core.ToolsText || mode == core.ToolsAuto {
		filters = append(filters, chat.NewParser(string(mode), settings.info.Tools.TextFormat))
	}
	opts := chat.ReaderOptions{
		Filters:       filters,
		DeferParsed:   t.sendsTools(settings),
		DropReasoning: repair.dropReasoning,
	}
	if repair.boundUsage {
		// No prompt count can exceed the bytes the request carries, so a
		// report above them is not a count of this request.
		opts.InputCeiling = requestBytes
	}
	return opts
}

// sendsTools reports whether the request carries the tools.
//
// A request that carries them may also carry native tool calls, and a
// native call wins over one the model wrote as text.
func (t *Transport) sendsTools(settings requestSettings) bool {
	mode := transport.ToolsMode(settings.info, t.cfg.ToolsMode)
	return mode == string(core.ToolsNative) || mode == string(core.ToolsAuto)
}

// shapeThrough applies each profile's request shaping to one shape, in the order
// the model info named them.
func shapeThrough(quirks []quirkProfile, shape *requestShape) {
	for _, quirk := range quirks {
		if quirk.shapeRequest != nil {
			quirk.shapeRequest(shape)
		}
	}
}
