package transport

import (
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestAToolsModeIsNeverLeftEmpty covers the default that keeps a request
// from being sent with no tools: a model that names no mode, and a
// transport configured with none, is offered its tools as auto. Reading
// empty as "send nothing" told the model about its tools and put none on
// the wire, so the model wrote the call into its answer instead.
func TestAToolsModeIsNeverLeftEmpty(t *testing.T) {
	for _, c := range []struct {
		name       string
		info       core.ModelInfo
		configured string
		want       string
	}{
		{"nothing named anywhere", core.ModelInfo{}, "", string(core.ToolsAuto)},
		{"the transport names one", core.ModelInfo{}, "native", "native"},
		{"the model names one", core.ModelInfo{Tools: core.ToolCalling{Mode: core.ToolsText}}, "", string(core.ToolsText)},
		{"the model wins over the transport", core.ModelInfo{Tools: core.ToolCalling{Mode: core.ToolsNative}}, "text", string(core.ToolsNative)},
		{"an explicit none stands", core.ModelInfo{Tools: core.ToolCalling{Mode: core.ToolsNone}}, "", string(core.ToolsNone)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := ToolsMode(c.info, c.configured); got != c.want {
				t.Errorf("the tools mode is %q, want %q", got, c.want)
			}
		})
	}
}

// TestNoModelResolvesWithoutAToolsMode covers the default's reach: what a
// model resolves to always names a mode, so no transport has to decide what
// an empty one means.
func TestNoModelResolvesWithoutAToolsMode(t *testing.T) {
	if got := ToolsMode(core.ModelInfo{}, ""); got == "" {
		t.Error("a model that names no tools mode resolved to none at all, want a mode")
	}
}
