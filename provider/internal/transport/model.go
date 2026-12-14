package transport

import (
	"encoding/base64"
	"reflect"
	"sort"

	"github.com/sdougbrown/poo/core"
)

// SortedTools returns the tools in the order a request sends them.
//
// The order is by name, so two sessions that registered the same tools
// in different orders send the same array. The array is part of the
// prompt's prefix, and a prefix that changes breaks the endpoint's
// cache.
func SortedTools(specs []core.ToolSpec) []core.ToolSpec {
	out := make([]core.ToolSpec, len(specs))
	copy(out, specs)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ZeroModelInfo reports that a request carried no model info.
//
// The comparison is the whole struct, so a field the model info grows is
// one the answer already covers.
func ZeroModelInfo(info core.ModelInfo) bool {
	return reflect.DeepEqual(info, core.ModelInfo{})
}

// ToolsMode returns how a run asks for tool calls.
//
// A model info that names a mode wins over the transport's configured
// one, because the model is what can make the calls.
//
// Empty is not a mode of its own. A model that names none, and a transport
// configured with none, takes the default every reader shares —
// core.DefaultToolsMode — rather than a fallback of this layer's own. A
// decision model takes none there, which keeps the text parser off an
// answer that cannot carry a call; a copy of the rule here sent that model
// its tools instead. Only an explicit `none` sends none, and reading empty
// as "send nothing" left a model told about its tools with none on the
// wire, so it wrote the call into its answer.
func ToolsMode(info core.ModelInfo, configured string) string {
	if mode := info.Tools.Mode; mode != "" {
		return string(mode)
	}
	if configured != "" {
		return configured
	}
	return string(core.DefaultToolsMode(info))
}

// AttachmentDataURL renders an attachment as the data URL an image part
// takes.
func AttachmentDataURL(attachment core.ContentBlock) string {
	return "data:" + attachment.MediaType + ";base64," + base64.StdEncoding.EncodeToString(attachment.Data)
}

// audioFormats are the media types an audio part may carry, by the
// format name the API takes.
var audioFormats = map[string]string{
	"audio/wav":  "wav",
	"audio/mpeg": "mp3",
}

// AudioFormat returns the format name an audio part takes for a media
// type. A type the API has no name for returns the empty string.
func AudioFormat(mediaType string) string {
	return audioFormats[mediaType]
}

// AudioMediaType names the media type a format stands for.
//
// A quirk that rewrites the part as a URL needs the media type back, and
// the format is the only name the part keeps.
func AudioMediaType(format string) string {
	for mediaType, name := range audioFormats {
		if name == format {
			return mediaType
		}
	}
	return ""
}
