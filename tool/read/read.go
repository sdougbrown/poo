// Package read implements the read tool: a line-based view of a file.
//
// The tool shows the model an explicit range of a file, so it can resume
// from a known position instead of re-reading the whole thing.
package read

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/safety/protect"
)

// Defaults for the read tool.
const (
	// DefaultOffset is the line a read starts at when the model does
	// not ask for an offset.
	DefaultOffset = 1
	// DefaultLimit is the number of lines a read shows when the model
	// does not ask for a limit.
	DefaultLimit = 2000
	// MaxLineChars is the number of characters a single line may show.
	// Longer lines are truncated, so a minified file cannot flood the
	// context.
	MaxLineChars = 2000
	// OutputCapMax is the largest read output the model ever sees.
	OutputCapMax = caps.ReadOutputMax
	// CharsPerToken is the plan's estimate of characters per token.
	CharsPerToken = core.CharsPerToken
	// BinarySniffBytes is how much of a file is read to decide whether it
	// is binary.
	BinarySniffBytes = 8 << 10
	// MaxImageBytes is the largest image the tool returns.
	MaxImageBytes = core.MaxImageBytes
	// MaxAudioBytes is the largest recording the tool returns, the cap the
	// core enforces on a request: a larger file is refused here rather than
	// sent to fail there.
	MaxAudioBytes = core.MaxAudioBytes
)

// OutputCap returns the cap on a read's output.
//
// The cap is context-relative: min(70000, floor(0.10 × context_limit × 3.5))
// characters.
func OutputCap(contextLimit int) int {
	return caps.ReadOutput(contextLimit, CharsPerToken)
}

// Tool is the read tool.
type Tool struct {
	// OutputCap is the cap on the output. Zero means the cap is taken from
	// the run's settings. A nonzero cap applies to a nested call as well.
	OutputCap int
	// inputs are the modalities the run's model reads, so a file of one is
	// returned rather than refused.
	inputs map[core.Modality]bool
}

// Option sets up the read tool.
type Option func(*Tool)

// WithInputs reports which modalities the run's model reads.
//
// A model that reads none of them is told what the file is instead, so the
// refusal costs a line and not a request the provider rejects.
func WithInputs(modalities ...core.Modality) Option {
	return func(t *Tool) {
		t.inputs = make(map[core.Modality]bool, len(modalities))
		for _, modality := range modalities {
			t.inputs[modality] = true
		}
	}
}

// New returns a read tool.
func New(opts ...Option) *Tool {
	t := &Tool{}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// RemoteSettings returns the settings a remote host runs a read call with.
// A tool instance's output cap wins over the session's, as it does locally.
func (t *Tool) RemoteSettings(settings core.ToolSettings) core.ToolSettings {
	if t.OutputCap > 0 {
		settings.ReadOutputCapChars = t.OutputCap
	}
	return settings
}

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	description := "Read a range of lines from a file."
	if t.inputs[core.ModalityImage] {
		description += " An image file is read as the image itself."
	}
	if t.inputs[core.ModalityAudio] {
		description += " An audio file is read as the recording itself."
	}
	return core.ToolSpec{
		Name:        "read",
		Description: description,
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "The path of the file to read."},
    "offset": {"type": "integer", "description": "The first line to show, 1-indexed."},
    "limit": {"type": "integer", "description": "How many lines to show."}
  },
  "required": ["path"]
,"additionalProperties":false}`),
		Class:      core.ClassReadOnly,
		PrimaryArg: "path",
	}
}

// args are the tool's arguments.
type args struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// argAliases are the cross-harness spellings read accepts beside its schema
// keys.
var argAliases = jsonutil.WithPathAliases(map[string]string{
	"start_line": "offset",
	"line":       "offset",
	"lines":      "limit",
	"max_lines":  "limit",
})

// NormalizeArgs rewrites common cross-harness argument aliases to read's
// canonical schema keys when the canonical key is absent.
func (t *Tool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	return jsonutil.RewriteAliases(raw, argAliases)
}

// prepared is a validated read call.
type prepared struct {
	path      string
	abs       string
	offset    int
	limit     int
	workspace *core.WorkspaceProjection
}

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	return p.workspace.Location() + fmt.Sprintf("%s (offset %d, limit %d)", p.path, p.offset, p.limit)
}

// CanonicalKey returns the call's prepared input.
//
// The resolved path is the file the call reads, so two spellings of the
// same path share the key.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}{p.abs, p.offset, p.limit})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Path      string                    `json:"path"`
		Offset    int                       `json:"offset"`
		Limit     int                       `json:"limit"`
		Workspace *core.WorkspaceProjection `json:"workspace,omitempty"`
	}{p.path, p.offset, p.limit, p.workspace})
	return args
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, core.InvalidArgsf("read: %v", err)
		}
	}
	if strings.TrimSpace(a.Path) == "" {
		return nil, core.InvalidArgsf("read: path must not be empty")
	}
	if a.Offset < 0 {
		return nil, core.InvalidArgsf("read: offset must not be negative")
	}
	if a.Limit < 0 {
		return nil, core.InvalidArgsf("read: limit must not be negative")
	}
	// The path is resolved once, so the file that is read is the file
	// the protection check named.
	given, err := fileio.ResolveFor(env, a.Path)
	if err != nil {
		return nil, core.InvalidArgsf("read: %v", err)
	}
	// A protected path is refused before the file is opened, so the
	// model never sees what it holds. The check sees the given spelling
	// and the resolved target, so a link named by a glob is refused.
	var abs string
	var protected bool
	if env.Remote {
		abs, protected, err = protect.CheckLexical(env.ProtectedPaths, given)
	} else {
		abs, protected, err = protect.Check(env.ProtectedPaths, given)
	}
	if env.RestrictRead && (!fileio.Reachable(env, abs) || !fileio.ReachableSpelling(env, given)) {
		return nil, core.InvalidArgsf("read: path is outside the working directory: %s", a.Path)
	}
	if err != nil {
		return nil, core.InvalidArgsf("read: %v", err)
	}
	if protected {
		return nil, core.InvalidArgsf("read: path is protected by configuration: %s", a.Path)
	}
	offset := a.Offset
	if offset == 0 {
		offset = DefaultOffset
	}
	limit := a.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	return &prepared{path: a.Path, abs: abs, offset: offset, limit: limit, workspace: env.WorkspaceProjection}, nil
}

// accepts reports whether the model this call runs for reads a modality.
//
// The run's model decides it, so a session that switched models answers for
// the model it has now; the tool's own answer is the fallback for a caller
// that names no model.
func (t *Tool) accepts(modality core.Modality, env core.ToolEnv) bool {
	if env.Model.Inputs != nil {
		return env.Model.Reads(modality)
	}
	return t.inputs[modality]
}

// attachmentType reports the modality and media type a file's head names, and
// whether it names one the tool returns.
func attachmentType(head []byte) (core.Modality, string, bool) {
	if media, ok := core.ImageMediaType(head); ok && core.IsMediaType(core.ModalityImage, media) {
		return core.ModalityImage, media, true
	}
	if media, ok := audioMediaType(head); ok && core.IsMediaType(core.ModalityAudio, media) {
		return core.ModalityAudio, media, true
	}
	return "", "", false
}

// maxBytes names the largest file of a modality the tool returns.
func maxBytes(modality core.Modality) int64 {
	switch modality {
	case core.ModalityAudio:
		return MaxAudioBytes
	}
	return MaxImageBytes
}

// audioMediaType reports the media type of the audio the head of a file starts
// with, and whether it is one. The two types are the ones the API accepts.
func audioMediaType(head []byte) (string, bool) {
	switch {
	case len(head) > 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return "audio/wav", true
	case len(head) > 3 && string(head[0:3]) == "ID3":
		return "audio/mpeg", true
	case mp3Head(head):
		return "audio/mpeg", true
	}
	return "", false
}

// mp3Head reports whether a file's head starts at an MP3 frame header.
//
// Eleven set bits start every MPEG audio frame, so the two bits after them must
// name a layer and a version MP3 has: an AAC stream's ADTS header shares the
// syncword and sets the layer bits to the value MP3 reserves.
func mp3Head(head []byte) bool {
	if len(head) < 2 || head[0] != 0xff || head[1]&0xe0 != 0xe0 {
		return false
	}
	version := (head[1] >> 3) & 0x03
	layer := (head[1] >> 1) & 0x03
	return version != 0x01 && layer != 0x00
}

// Call reads the file.
//
// The context is honoured: a cancelled run stops paying for the read.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}
	p, ok := in.(*prepared)
	if !ok {
		return core.ToolResult{}, errors.New("read: prepared value is not a read call")
	}

	path := p.abs

	gate, err := fileio.CallGate(env.PrepareEnv, env.ProtectedPaths, env.RestrictRead, true)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}
	f, _, err := protect.OpenChecked(path, gate.Verify)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}
	if info.IsDir() {
		return core.ToolResult{Text: fmt.Sprintf("read: %s is a directory", path), IsError: true}, nil
	}

	// A NUL byte in the first 8 KiB means the file is binary.
	sniff := make([]byte, BinarySniffBytes)
	n, err := f.Read(sniff)
	if err != nil && !errors.Is(err, io.EOF) {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}
	// An attachment carries NUL bytes, so it is recognised before the binary
	// refusal, and the whole file is returned as what it is.
	if modality, media, ok := attachmentType(sniff[:n]); ok {
		if !t.accepts(modality, env) {
			return core.ToolResult{
				Text: fmt.Sprintf("read: %s is %s (%s, %d bytes); this model does not accept %s input", path, modality, media, info.Size(), modality),
			}, nil
		}
		if limit := maxBytes(modality); info.Size() > limit {
			return core.ToolResult{
				Text: fmt.Sprintf("read: %s is %s of %d bytes; the limit is %d bytes", path, modality, info.Size(), limit),
			}, nil
		}
		// The sniff moved the offset; the whole file is the attachment. A run
		// stopped while the head was read does not pay for the rest.
		if err := ctx.Err(); err != nil {
			return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
		}
		return core.ToolResult{
			Text:        fmt.Sprintf("read: %s (%s, %d bytes)", path, modality, len(data)),
			Attachments: []core.Attachment{{Modality: modality, MediaType: media, Data: data}},
		}, nil
	}
	if idx := indexNUL(sniff[:n]); idx >= 0 {
		return core.ToolResult{
			Text:    fmt.Sprintf("read: %s is a binary file (%d bytes); use grep or a command instead", path, info.Size()),
			IsError: true,
		}, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}

	cap := t.OutputCap
	if cap <= 0 {
		cap = env.Settings.ReadOutputCapChars
	}
	if cap <= 0 {
		cap = OutputCapMax
	}

	body, total, first, last, capped, err := readRange(ctx, f, p.offset, p.limit, cap)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("read: %v", err), IsError: true}, nil
	}

	header := fmt.Sprintf("[%s · lines %d–%d of %d]", p.path, first, last, total)
	if first == 0 {
		// The range is empty: the offset is past the end of the file.
		header = fmt.Sprintf("[%s · no lines at offset %d of %d]", p.path, p.offset, total)
	}
	if capped {
		header = fmt.Sprintf("[%s · lines %d–%d of %d · capped]", p.path, first, last, total)
	}
	text := header + "\n" + body

	return core.ToolResult{Text: text}, nil
}

// readRange reads the requested lines, honouring the output cap.
//
// It returns the body, the total number of lines, the first and last
// line shown, and whether the cap ended the read early. The file is read
// once, so a large file costs one pass.
//
// The cap and the line cap are counted in characters, and a cut never
// splits a rune. A line longer than the line cap is read to its end and
// truncated, so a minified file is readable and costs a bounded buffer.
func readRange(ctx context.Context, f *os.File, offset, limit, cap int) (string, int, int, int, bool, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, 0, 0, false, err
	}
	br := bufio.NewReader(f)

	var b strings.Builder
	line := 0
	total := 0
	first := 0
	last := 0
	capped := false
	// room is how much of the cap is left, in characters.
	room := cap

	for {
		// A cancelled run stops the scan: the model will never see the
		// rest.
		if err := ctx.Err(); err != nil {
			return "", 0, 0, 0, false, err
		}
		text, eof, err := readLine(br, MaxLineChars)
		if err != nil {
			return "", 0, 0, 0, false, err
		}
		if eof && text == "" {
			// The file ended.
			break
		}
		line++
		total = line
		if line < offset {
			if eof {
				break
			}
			continue
		}
		if first > 0 && line-first >= limit {
			// The range is complete, but the rest of the file is still
			// counted, so the header can name the total.
			if eof {
				break
			}
			continue
		}
		if first == 0 {
			first = line
		}
		if capped {
			// The cap already ended the body, so the rest is only
			// counted.
			if eof {
				break
			}
			continue
		}

		chunk := text + "\n"
		chars := utf8.RuneCountInString(chunk)
		if chars > room {
			// The cap ends the read. The first line is still shown, in
			// part, so the model can make progress.
			if room > 0 {
				chunk = truncateRunes(chunk, room)
				b.WriteString(chunk)
				last = line
			}
			capped = true
			room = 0
			if eof {
				break
			}
			continue
		}
		b.WriteString(chunk)
		room -= chars
		last = line

		if eof {
			break
		}
	}
	if first == 0 {
		// The file has fewer lines than the offset.
		return "", total, 0, 0, false, nil
	}
	return b.String(), total, first, last, capped, nil
}

// readLine reads one line, keeping at most limit characters.
//
// The rest of the line is discarded rather than held in memory, so a
// minified file costs a bounded buffer. It reports whether the file
// ended with the line.
//
// A carriage return is stripped, so a file with CRLF endings reads the
// same as a file with LF endings.
func readLine(br *bufio.Reader, limit int) (string, bool, error) {
	// A rune is at most four bytes, so this budget holds more than limit
	// characters. The cut to limit characters therefore always lands
	// before the budget's own cut, which may split a rune.
	budget := limit*4 + 4
	var b strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		if b.Len() < budget {
			room := budget - b.Len()
			if room > len(chunk) {
				room = len(chunk)
			}
			b.Write(chunk[:room])
		}
		switch {
		case err == nil:
			text := trimCarriageReturn(strings.TrimSuffix(b.String(), "\n"))
			return truncateRunes(text, limit), false, nil
		case errors.Is(err, bufio.ErrBufferFull):
			// The line is longer than the buffer. Keep reading.
			continue
		case errors.Is(err, io.EOF):
			text := trimCarriageReturn(b.String())
			return truncateRunes(text, limit), true, nil
		default:
			return "", false, err
		}
	}
}

// trimCarriageReturn drops a carriage return from the end of a line.
func trimCarriageReturn(s string) string {
	return strings.TrimSuffix(s, "\r")
}

// truncateRunes keeps a string within a character budget, without
// splitting a rune.
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == limit {
			return s[:i]
		}
		count++
	}
	return s
}

// indexNUL returns the index of the first NUL byte, or -1.
func indexNUL(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}
