package toolview

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Style connects shared semantic rows to a terminal's theme and syntax renderer.
// Code receives sanitized source and a language name, and may return ANSI text.
type Style struct {
	Displays map[string]protocol.ToolDisplay
	Token    func(name, text string) string
	Code     func(source, language string) string
}

func (s Style) token(name, text string) string {
	if s.Token != nil {
		return s.Token(name, text)
	}
	return text
}

func firstStyle(styles []Style) Style {
	if len(styles) > 0 {
		return styles[0]
	}
	return Style{}
}

// Backgrounds name the theme tokens a row's background comes from.
const (
	HeaderBackground = "tool_header_bg"
	InputBackground  = "tool_input_bg"
	OutputBackground = "tool_output_bg"
	ErrorBackground  = "tool_error_bg"
)

type inputField struct{ name, label, role, text string }

func valueText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	data, _ := json.MarshalIndent(value, "", "  ")
	return string(data)
}

// input unwraps registry calls without depending on which commands are installed.
func (c *Call) input(style Style) (string, []inputField) {
	name := c.Tool
	var args map[string]any
	decoder := json.NewDecoder(strings.NewReader(c.Arguments))
	decoder.UseNumber()
	if decoder.Decode(&args) != nil {
		if c.Arguments != "" {
			return name, []inputField{{name: "input", label: "input", role: "label", text: c.Arguments}}
		}
		return name, nil
	}
	if command, ok := args["command"].(string); ok && c.Tool == "call_cli" {
		if nested, ok := args["args"].(map[string]any); ok {
			name, args = command, nested
		}
	}
	display := style.Displays[name]
	fields := make([]inputField, 0, len(args))
	seen := map[string]bool{}
	add := func(key, label, role string) {
		value, ok := args[key]
		if !ok || seen[key] {
			return
		}
		seen[key] = true
		if label == "" {
			label = key
		}
		if role == "" {
			role = fieldRole(key)
		}
		fields = append(fields, inputField{key, label, role, valueText(value)})
	}
	for _, field := range display.Fields {
		add(field.Name, field.Label, field.Role)
	}
	for _, key := range []string{"description", "path", "command", "agent", "query", "script", "prompt"} {
		add(key, "", "")
	}
	keys := make([]string, 0, len(args))
	for key := range args {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		add(key, "", "")
	}
	return name, fields
}

func fieldRole(name string) string {
	switch name {
	case "description", "path", "command", "query", "url", "pattern", "name", "agent":
		return "summary"
	case "script", "code", "source":
		return "code"
	case "prompt", "message", "instructions", "task":
		return "prompt"
	default:
		return "label"
	}
}

func (c *Call) failedOutcome() bool {
	return c.Outcome != "" && c.Outcome != "success" && c.Outcome != "ok" && c.Outcome != "started"
}

// Head draws one actionable line without exposing a raw JSON preview.
func (c *Call) Head(width int, marker string, styles ...Style) string {
	style := firstStyle(styles)
	name, fields := c.input(style)
	if display, ok := style.Displays[name]; ok && display.Marker != "" {
		marker = display.Marker
	}
	summary := c.Summary
	if strings.Contains(summary, "{\"") || strings.HasPrefix(strings.TrimSpace(summary), "{") || (c.Tool == "call_cli" && strings.Contains(summary, "{")) {
		summary = ""
	}
	for _, field := range fields {
		if field.role != "summary" || field.text == "" {
			continue
		}
		if summary == "" || slices.ContainsFunc(style.Displays[name].Fields, func(f protocol.ToolField) bool {
			return f.Name == field.name && f.Role == "summary"
		}) {
			summary = field.text
		}
		break
	}
	summary, _, _ = strings.Cut(summary, "\n")
	head := style.token("tool_name", sanitize.Line(marker+name))
	suffix := ""
	if c.Outcome != "" {
		token := "tool_success"
		if c.failedOutcome() {
			token = "tool_error"
		}
		suffix = style.token(token, " · ⚑ "+sanitize.Line(c.Outcome))
	}
	if n := len(c.Children); n > 0 {
		suffix += style.token("tool_label", fmt.Sprintf(" · %d nested", n))
	}
	if room := width - ansi.StringWidth(head+suffix) - 1; room > 0 && summary != "" {
		head += " " + style.token("tool_summary", ansi.Truncate(sanitize.Line(summary), room, "…"))
	}
	return ansi.Truncate(head+suffix, max(0, width), "…")
}

// Row is one drawn row. Head identifies a row that toggles a call.
// Logical is the unwrapped line the row is a piece of, and Continues
// says the row goes on with the previous row's Logical: a copy reads
// each logical line once.
type Row struct {
	Text       string
	Background string
	Head       *Call
	Logical    string
	Continues  bool
}

// Rows draws details only for expanded calls.
func (c *Call) Rows(width int, marker string, styles ...Style) []Row {
	return c.rows(nil, width, "", marker, c.expanded, firstStyle(styles))
}

// Details expands the call while preserving its children's expansion state.
func (c *Call) Details(width int, marker string, styles ...Style) []Row {
	return c.rows(nil, width, "", marker, true, firstStyle(styles))
}

func (c *Call) rows(rows []Row, width int, indent, marker string, expanded bool, style Style) []Row {
	head := ansi.Truncate(indent+c.Head(max(0, width-len(indent)), marker, style), max(0, width), "…")
	rows = append(rows, Row{Text: head, Head: c, Logical: head, Background: HeaderBackground})
	if !expanded {
		return rows
	}
	padding := indent + "  "
	if len(padding) >= width {
		padding = ""
	}
	background := InputBackground
	textRows := func(label, text, role, language string) {
		if text == "" {
			return
		}
		if label != "" {
			row := ansi.Truncate(padding+style.token("tool_label", sanitize.Line(label)+":"), max(0, width), "…")
			rows = append(rows, Row{Text: row, Logical: row, Background: background})
		}
		text = sanitize.Text(text)
		if role == "code" && style.Code != nil {
			text = style.Code(text, language)
		} else {
			text = style.token("tool_"+role, text)
		}
		for _, line := range strings.Split(text, "\n") {
			logical := padding + line
			for i, wrapped := range markdown.Wrap(logical, width, len(padding)) {
				rows = append(rows, Row{Text: ansi.Truncate(wrapped, max(0, width), "…"), Logical: logical, Continues: i > 0, Background: background})
			}
		}
	}
	name, fields := c.input(style)
	for _, field := range fields {
		if name == "edit" && (field.name == "old" || field.name == "new" || field.name == "edits") {
			continue
		}
		role := field.role
		language := ""
		if field.role == "code" {
			language = "javascript"
			if name == "bash" {
				language = "bash"
			}
		}
		if name == "bash" && field.name == "command" {
			role, language = "code", "bash"
		}
		textRows(field.label, field.text, role, language)
	}
	if name == "edit" {
		for _, field := range editFields(c.Arguments) {
			textRows(field.label, field.text, field.role, "")
		}
	}
	textRows("", c.inputNotice(), "label", "")
	background = OutputBackground
	if c.failedOutcome() {
		background = ErrorBackground
	}
	if name == "bash" {
		for _, field := range bashResult(c.Text) {
			textRows(field.label, field.text, field.role, "")
		}
	} else {
		textRows("result", Pretty(c.Text), "label", "")
	}
	if c.Elided > 0 {
		textRows("", fmt.Sprintf("… %d characters elided", c.Elided), "label", "")
	}
	for _, child := range c.Children {
		rows = child.rows(rows, width, padding, marker, child.expanded, style)
	}
	return rows
}

func editFields(arguments string) []inputField {
	type replacement struct {
		Old, New   string
		ReplaceAll bool `json:"replace_all"`
	}
	var args struct {
		replacement
		Edits []replacement
	}
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return nil
	}
	edits := args.Edits
	if edits == nil {
		edits = []replacement{args.replacement}
	}
	var fields []inputField
	for i, edit := range edits {
		if args.Edits != nil {
			scope := "first match"
			if edit.ReplaceAll {
				scope = "all matches"
			}
			fields = append(fields, inputField{text: fmt.Sprintf("edit %d: %s", i+1, scope), role: "label"})
		}
		for _, part := range []struct{ text, prefix, role string }{{edit.Old, "- ", "removed"}, {edit.New, "+ ", "added"}} {
			if part.text == "" {
				continue
			}
			lines := strings.Split(part.text, "\n")
			for i := range lines {
				lines[i] = part.prefix + lines[i]
			}
			fields = append(fields, inputField{text: strings.Join(lines, "\n"), role: part.role})
		}
	}
	return fields
}

func bashResult(text string) []inputField {
	_, body := SplitHandle(text)
	var result map[string]any
	if json.Unmarshal([]byte(body), &result) != nil {
		return []inputField{{label: "result", text: Pretty(text), role: "label"}}
	}
	if _, ok := result["returncode"]; !ok {
		return []inputField{{label: "result", text: Pretty(text), role: "label"}}
	}
	status := "exit " + valueText(result["returncode"])
	role := "success"
	if result["returncode"] != float64(0) {
		role = "error"
	}
	if result["truncated"] == true {
		status += " · output truncated"
	}
	if dir, ok := result["shell_dir"].(string); ok && dir != "" {
		status += " · cwd " + dir
	}
	if gen, ok := result["shell_generation"].(float64); ok && gen > 0 {
		status += fmt.Sprintf(" · shell #%.0f", gen)
	}
	if result["shell_reset"] == true {
		status += " · shell reset"
	}
	if result["timed_out"] == true {
		status += " · timed out"
		role = "error"
	}
	if signal, ok := result["signal"].(string); ok && signal != "" {
		status += " · signal " + signal
		role = "error"
	}
	fields := []inputField{{label: "result", text: status, role: role}}
	for _, key := range []string{"output", "output_head", "output_tail", "stderr", "stderr_head", "stderr_tail"} {
		if output, ok := result[key].(string); ok && output != "" {
			if strings.HasSuffix(key, "_tail") {
				fields = append(fields, inputField{text: "… output elided …", role: "label"})
			}
			label, role := "", "label"
			if strings.HasPrefix(key, "stderr") {
				role = "error"
				if key != "stderr_tail" {
					label = "stderr"
				}
			}
			fields = append(fields, inputField{label: label, text: output, role: role})
		}
	}
	if count, ok := result["elided_chars"].(float64); ok && count > 0 {
		fields = append(fields, inputField{text: fmt.Sprintf("… %.0f characters elided", count), role: "label"})
	}
	if hint, ok := result["hint"].(string); ok {
		fields = append(fields, inputField{text: hint, role: "label"})
	}
	return fields
}
