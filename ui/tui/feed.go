package tui

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// feedDelivery is one feed input as the transcript receives it, from a live
// input.delivered event or a replayed history item.
type feedDelivery struct {
	origin          string
	inputID         string
	text            string
	attachments     []protocol.AttachmentMeta
	attachmentCount int
	elided          int
}

// defaultFeedMarker marks a feed wake head when the theme sets no feed_marker.
// It is distinct from the tool bullet and the user chevron.
const defaultFeedMarker = "⇢ "

// feedInput is one feed message the transcript draws: collapsed to a head
// line, expanded to the message the model read.
type feedInput struct {
	// instance is the feed instance label the origin carried, or the
	// element's name when the origin carries none.
	instance string
	// id names the input for a full-text lookup when elided is positive.
	id string
	// text is the rendered <feed> element the model read, or its capped
	// preview when elided is positive.
	text string
	// element is text parsed, or the zero value when text is not a feed
	// element.
	element feedElement
	// attachments are the files the input carried beside its text.
	attachments []protocol.AttachmentMeta
	// attachmentCount is how many attachments the event named when their
	// metadata was compacted away.
	attachmentCount int
	// elided counts characters the preview left out.
	elided          int
	loading, failed bool
	expanded        bool
	revision        int
}

func newFeedInput(delivery feedDelivery) *feedInput {
	element := parseFeedElement(delivery.text)
	instance := ""
	if label, ok := strings.CutPrefix(delivery.origin, client.OriginFeedPrefix); ok {
		instance = label
	}
	if instance == "" {
		instance = element.name
	}
	attachmentCount := delivery.attachmentCount
	if len(delivery.attachments) > 0 {
		attachmentCount = 0
	}
	return &feedInput{
		instance:        instance,
		id:              delivery.inputID,
		text:            delivery.text,
		element:         element,
		attachments:     delivery.attachments,
		attachmentCount: attachmentCount,
		elided:          delivery.elided,
		revision:        1,
	}
}

// toggle expands or collapses the feed input.
func (f *feedInput) toggle() {
	f.expanded = !f.expanded
	f.revision++
}

// BeginInput claims the full-text lookup for an expanded capped preview.
func (f *feedInput) BeginInput(sessionID string) (protocol.FeedInputParams, bool) {
	if f.loading || sessionID == "" || f.id == "" || f.elided <= 0 {
		return protocol.FeedInputParams{}, false
	}
	f.loading, f.failed = true, false
	f.revision++
	return protocol.FeedInputParams{SessionID: sessionID, InputID: f.id}, true
}

// FinishInput runs on the UI loop. A failed lookup leaves the preview in
// place so the next expansion can retry it.
func (f *feedInput) FinishInput(text string, err error) {
	f.loading, f.failed = false, err != nil
	if err == nil {
		f.text = text
		f.element = parseFeedElement(text)
		f.elided = 0
	}
	f.revision++
}

// feedInputMsg carries the full text a feed input lookup returned, or the
// failure that stopped it.
type feedInputMsg struct {
	feed *feedInput
	text string
	err  error
}

// feedDeliveryFromEvent reads a live input.delivered event's feed fields.
func feedDeliveryFromEvent(payload map[string]any) feedDelivery {
	origin, _ := payload["origin"].(string)
	inputID, _ := payload["input_id"].(string)
	text, _ := payload["text"].(string)
	attachments, count := payloadAttachments(payload)
	return feedDelivery{
		origin:          origin,
		inputID:         inputID,
		text:            text,
		attachments:     attachments,
		attachmentCount: count,
		elided:          payloadInt(payload, "elided_chars"),
	}
}

// feedElement is the parsed <feed> element the model read.
type feedElement struct {
	name, from, fault, log string
	body, tail             string
	ok                     bool
}

// parseFeedElement reads the rendered <feed> element and any text after it,
// such as a backlog drop note. The parser is deliberately lenient: the core
// formatter leaves control characters in place, and a capped live preview can
// end before the closing tag. A message that is not a feed element reports ok
// false, and the transcript shows its text whole.
func parseFeedElement(text string) feedElement {
	const open, close = "<feed", "</feed>"
	if !strings.HasPrefix(text, open) {
		return feedElement{}
	}
	end := -1
	quoted := false
	for i := len(open); i < len(text); i++ {
		switch text[i] {
		case '"':
			quoted = !quoted
		case '>':
			if !quoted {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return feedElement{}
	}
	element := feedElement{ok: true}
	attrs := text[len(open):end]
	for len(attrs) > 0 {
		attrs = strings.TrimLeft(attrs, " \t")
		if attrs == "" {
			break
		}
		eq := strings.IndexByte(attrs, '=')
		if eq < 0 {
			return feedElement{}
		}
		key := strings.TrimSpace(attrs[:eq])
		rest := strings.TrimSpace(attrs[eq+1:])
		if !strings.HasPrefix(rest, `"`) {
			return feedElement{}
		}
		rest = rest[1:]
		quote := strings.IndexByte(rest, '"')
		if quote < 0 {
			return feedElement{}
		}
		value := html.UnescapeString(rest[:quote])
		attrs = rest[quote+1:]
		switch key {
		case "name":
			element.name = value
		case "from":
			element.from = value
		case "fault":
			element.fault = value
		case "log":
			element.log = value
		}
	}
	rest := text[end+1:]
	if at := strings.Index(rest, close); at >= 0 {
		element.body = html.UnescapeString(rest[:at])
		element.tail = strings.TrimSpace(rest[at+len(close):])
	} else {
		element.body = html.UnescapeString(rest)
	}
	return element
}

// feedPrefix is the prefix a feed wake head draws: the theme's feed marker
// plus the word "feed".
func (t *transcript) feedPrefix() string {
	marker := defaultFeedMarker
	if t.feedMarkerSet {
		marker = sanitize.Line(t.feedMarker)
	}
	return marker + "feed"
}

// feedHeadText is the collapsed head before styling: the feed instance and
// the sender or fault it names.
func (t *transcript) feedHeadText(input *feedInput, element feedElement, width int) string {
	head := t.feedPrefix()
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
	prefix := t.feedPrefix()
	if rest, ok := strings.CutPrefix(text, prefix); ok {
		return tokenStyle(t.md.tokens, "transcript_feed").Render(prefix) +
			tokenStyle(t.md.tokens, "transcript_feed_summary").Render(rest)
	}
	return tokenStyle(t.md.tokens, "transcript_feed").Render(text)
}

// feedRows draws a feed input at a width: its head, and the formatted message
// when expanded. source holds the unwrapped lines a copy maps back onto.
func (t *transcript) feedRows(input *feedInput, width int) (rows, source []string) {
	element := input.element
	head := t.feedHeadText(input, element, width)
	rows = append(rows, t.styleFeedHead(head))
	source = append(source, head)
	if !input.expanded {
		return rows, source
	}
	const indent = "  "
	labelStyle := tokenStyle(t.md.tokens, "transcript_feed_label")
	bodyStyle := tokenStyle(t.md.tokens, "transcript_feed_body")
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
	if input.elided > 0 {
		addRow(indent+fmt.Sprintf("… %d more characters", input.elided), labelStyle)
	}
	if input.loading {
		addRow(indent+"Loading full input…", labelStyle)
	}
	if input.failed {
		addRow(indent+"Full input unavailable. Reopen to retry.", labelStyle)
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
	return metas, payloadInt(payload, "attachment_count")
}

// payloadInt reads a numeric event field as JSON decoded it.
func payloadInt(payload map[string]any, key string) int {
	value, _ := payload[key].(float64)
	return int(value)
}
