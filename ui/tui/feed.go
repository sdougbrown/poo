package tui

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// feedInput is one feed message the transcript draws: collapsed to a head
// line, expanded to the message the model read.
type feedInput struct {
	// instance is the feed instance label the origin carried, or the
	// element's name when the origin carries none.
	instance string
	// text is the rendered <feed> element the model read.
	text string
	// element is text parsed, or the zero value when text is not a feed
	// element.
	element feedElement
	// attachments are the files the input carried beside its text.
	attachments []protocol.AttachmentMeta
	// attachmentCount is how many attachments the event named when their
	// metadata was compacted away.
	attachmentCount int
	expanded        bool
	revision        int
}

func newFeedInput(origin, text string, attachments []protocol.AttachmentMeta, attachmentCount int) *feedInput {
	element := parseFeedElement(text)
	instance := ""
	if label, ok := strings.CutPrefix(origin, client.OriginFeedPrefix); ok {
		instance = label
	}
	if instance == "" {
		instance = element.name
	}
	if len(attachments) > 0 {
		attachmentCount = 0
	}
	return &feedInput{
		instance:        instance,
		text:            text,
		element:         element,
		attachments:     attachments,
		attachmentCount: attachmentCount,
		revision:        1,
	}
}

// toggle expands or collapses the feed input.
func (f *feedInput) toggle() {
	f.expanded = !f.expanded
	f.revision++
}

// feedElement is the parsed <feed> element the model read.
type feedElement struct {
	name, from, fault, log string
	body, tail             string
	ok                     bool
}

// parseFeedElement reads the rendered <feed> element and any text after it,
// such as a backlog drop note. A message that is not a feed element reports
// ok false, and the transcript shows its text whole.
func parseFeedElement(text string) feedElement {
	decoder := xml.NewDecoder(strings.NewReader(text))
	for {
		token, err := decoder.Token()
		if err != nil {
			return feedElement{}
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local != "feed" {
			return feedElement{}
		}
		var raw struct {
			Name  string `xml:"name,attr"`
			From  string `xml:"from,attr"`
			Fault string `xml:"fault,attr"`
			Log   string `xml:"log,attr"`
			Body  string `xml:",chardata"`
		}
		if err := decoder.DecodeElement(&raw, &start); err != nil {
			return feedElement{}
		}
		element := feedElement{name: raw.Name, from: raw.From, fault: raw.Fault, log: raw.Log, body: raw.Body, ok: true}
		var tail strings.Builder
		for {
			token, err := decoder.Token()
			if err != nil {
				break
			}
			if data, ok := token.(xml.CharData); ok {
				tail.Write(data)
			}
		}
		element.tail = strings.TrimSpace(tail.String())
		return element
	}
}

// feedHeadText is the collapsed head before styling: the feed instance and
// the sender or fault it names.
func feedHeadText(input *feedInput, element feedElement, width int) string {
	head := "• feed"
	if input.instance != "" {
		head += " " + sanitize.Line(input.instance)
	}
	if element.from != "" {
		head += " · from " + sanitize.Line(element.from)
	}
	if element.fault != "" {
		head += " · ⚑ " + sanitize.Line(element.fault)
	}
	return ansi.Truncate(head, max(0, width), "…")
}

func (t *transcript) styleFeedHead(text string) string {
	const prefix = "• feed"
	if rest, ok := strings.CutPrefix(text, prefix); ok {
		return tokenStyle(t.md.tokens, "tool_name").Render(prefix) +
			tokenStyle(t.md.tokens, "tool_summary").Render(rest)
	}
	return tokenStyle(t.md.tokens, "tool_name").Render(text)
}

// feedRows draws a feed input at a width: its head, and the formatted message
// when expanded. source holds the unwrapped lines a copy maps back onto.
func (t *transcript) feedRows(input *feedInput, width int) (rows, source []string) {
	element := input.element
	head := feedHeadText(input, element, width)
	rows = append(rows, t.styleFeedHead(head))
	source = append(source, head)
	if !input.expanded {
		return rows, source
	}
	const indent = "  "
	labelStyle := tokenStyle(t.md.tokens, "muted")
	bodyStyle := tokenStyle(t.md.tokens, "fg")
	addRow := func(line string, style lipgloss.Style) {
		source = append(source, line)
		for _, row := range wrapRow(line, width, len(indent)) {
			rows = append(rows, style.Render(row))
		}
	}
	addField := func(label, value string) {
		if value == "" {
			return
		}
		addRow(indent+label+": "+value, labelStyle)
	}
	addField("from", sanitize.Line(element.from))
	addField("fault", sanitize.Line(element.fault))
	addField("log", sanitize.Line(element.log))
	body := input.text
	if element.ok {
		body = element.body
	}
	if body = sanitize.Text(body); body != "" {
		addRow(indent+"message:", labelStyle)
		for _, line := range strings.Split(body, "\n") {
			addRow(indent+line, bodyStyle)
		}
	}
	for _, line := range strings.Split(sanitize.Text(element.tail), "\n") {
		if line != "" {
			addRow(indent+line, bodyStyle)
		}
	}
	for _, attachment := range input.attachments {
		addField("attachment", feedAttachment(attachment))
	}
	if len(input.attachments) == 0 && input.attachmentCount > 0 {
		addField("attachments", fmt.Sprintf("%d", input.attachmentCount))
	}
	return rows, source
}

// feedAttachment formats one attachment's metadata without its bytes.
func feedAttachment(meta protocol.AttachmentMeta) string {
	kind := sanitize.Line(meta.MediaType)
	if kind == "" {
		kind = sanitize.Line(meta.Modality)
	}
	if kind == "" {
		kind = "file"
	}
	if meta.Size > 0 {
		return fmt.Sprintf("%s · %d bytes", kind, meta.Size)
	}
	return kind
}

// payloadAttachments reads an input event's attachment metadata and the
// separate count a compacted event carries.
func payloadAttachments(payload map[string]any) ([]protocol.AttachmentMeta, int) {
	var metas []protocol.AttachmentMeta
	if raw, ok := payload["attachments"]; ok {
		if data, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(data, &metas)
		}
	}
	var count int
	if raw, ok := payload["attachment_count"]; ok {
		if data, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(data, &count)
		}
	}
	return metas, count
}
