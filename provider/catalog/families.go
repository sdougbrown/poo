package catalog

import (
	"strings"

	"github.com/sdougbrown/poo/core"
)

// family is a rule about a family of models.
//
// A family is matched by the model's id, and the rule fills the fields
// every model of the family shares. The note says what the family's
// models need, and it is why the rule exists.
type family struct {
	// name is the family's name.
	name string
	// match reports whether a model id belongs to the family.
	match func(modelID string) bool
	// describe fills the fields the family knows.
	describe func(info *core.ModelInfo)
	// note says what the family's models need.
	note string
}

// families are the curated rules for the model families poo knows.
//
// The rules are matched by the model's id, and every rule that matches
// fills its fields. A rule never clears a field an earlier rule set,
// so the rules may be listed in any order.
var families = []family{
	{
		name:  "gemma",
		match: hasPrefix("gemma"),
		describe: func(info *core.ModelInfo) {
			info.ContextLimit = 262144
			info.Ops = []core.Op{core.OpChat, core.OpSystemOne}
			info.Inputs = []core.Modality{core.ModalityText}
			info.Tools = core.ToolCalling{Mode: core.ToolsAuto, TextFormat: "auto"}
			info.Reasoning = core.ReasoningControl{
				Mode:  core.ReasoningToggle,
				Param: core.ReasoningPathToggle,
			}
			info.Temperature = core.TempFree
			info.PromptCache = core.CacheAuto
		},
		note: "gemma4 writes its tool calls as text rather than through the wire " +
			"format, so the tools mode is auto and the text parser reads the calls. " +
			"It thinks only when the request asks it to, so the reasoning control is " +
			"the chat template's enable_thinking switch.",
	},
	{
		name:  "qwen",
		match: hasPrefix("qwen"),
		describe: func(info *core.ModelInfo) {
			info.ContextLimit = 262144
			info.Ops = []core.Op{core.OpChat, core.OpSystemOne}
			info.Inputs = []core.Modality{core.ModalityText}
			info.Tools = core.ToolCalling{Mode: core.ToolsNative, TextFormat: "auto"}
			info.Reasoning = core.ReasoningControl{
				Mode:  core.ReasoningToggle,
				Param: core.ReasoningPathToggle,
			}
			info.Temperature = core.TempFree
			info.PromptCache = core.CacheAuto
		},
		note: "qwen streams its reasoning as reasoning_content, which the provider " +
			"keeps apart from the answer, so the transcript shows the model's " +
			"thinking.",
	},
	{
		name:  "minimax",
		match: hasPrefix("minimax"),
		describe: func(info *core.ModelInfo) {
			info.ContextLimit = 1000000
			info.Ops = []core.Op{core.OpChat}
			info.Inputs = []core.Modality{core.ModalityText}
			info.Tools = core.ToolCalling{Mode: core.ToolsNative, TextFormat: "auto"}
			info.Reasoning = core.ReasoningControl{Mode: core.ReasoningNone}
			info.Temperature = core.TempFree
			info.PromptCache = core.CacheAuto
		},
		note: "minimax thinks before it answers and takes no reasoning control, so " +
			"the catalog cannot turn the thinking off.",
	},
	{
		name:  "deepseek",
		match: hasPrefix("deepseek"),
		describe: func(info *core.ModelInfo) {
			info.Quirks = []string{"leaked_tool_markup"}
		},
		note: "deepseek writes a tool call into its answer, in its own serializer " +
			"markup, when the request reaches it with no tools on the wire. The " +
			"leaked_tool_markup quirk strips that markup and tells the model the " +
			"call never arrived, so the next turn sends it again. The rule matches " +
			"the model id, so every provider that serves one — the official API, " +
			"ollama-cloud, baseten — inherits it.",
	},
	{
		name:  "subq-savant",
		match: hasPrefix("subq-savant"),
		describe: func(info *core.ModelInfo) {
			info.ContextLimit = 4000000
			info.Ops = []core.Op{core.OpChat}
			info.Inputs = []core.Modality{core.ModalityText, core.ModalityImage}
			info.Tools = core.ToolCalling{Mode: core.ToolsNative, TextFormat: "auto"}
			info.Reasoning = core.ReasoningControl{
				Mode:  core.ReasoningEffort,
				Param: core.ReasoningPathEffort,
			}
			info.ReasoningLevels = []string{"low", "high", "max"}
			info.Temperature = core.TempFixed
			info.PromptCache = core.CacheAuto
			info.Quirks = []string{"opaque_reasoning", "leaked_tool_markup"}
		},
		note: "savant streams its reasoning encrypted rather than as text, so the " +
			"transport drops the blob instead of showing it as the model's thinking. " +
			"The API fixes the temperature at 1 and takes no other value, so the " +
			"transport never sends one, and the effort levels are the only way to ask " +
			"for less reasoning.",
	},
	{
		name:  "glm",
		match: hasPrefix("glm"),
		describe: func(info *core.ModelInfo) {
			info.Ops = []core.Op{core.OpChat}
			info.Tools = core.ToolCalling{Mode: core.ToolsNative, TextFormat: "auto"}
			info.Reasoning = core.ReasoningControl{
				Mode:  core.ReasoningEffort,
				Param: core.ReasoningPathEffort,
			}
			info.ReasoningLevels = []string{"low", "high", "max"}
			info.Temperature = core.TempFree
		},
		note: "glm streams its reasoning as text the transport keeps apart " +
			"from the answer, and the thinking depth is the effort parameter " +
			"whose levels are low, high and max; the temperature is free " +
			"within the API's own range.",
	},
}

// hasPrefix returns a matcher for the model ids that start with a
// prefix.
func hasPrefix(prefix string) func(string) bool {
	return func(modelID string) bool {
		return strings.HasPrefix(strings.ToLower(modelID), prefix)
	}
}
