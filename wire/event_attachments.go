package wire

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func eventAttachmentMetadata(evt protocol.Event) []core.AttachmentMeta {
	switch core.EventName(evt.Type) {
	case core.EventInputQueued, core.EventInputDelivered:
		metadata, _ := evt.Payload["attachments"].([]core.AttachmentMeta)
		return metadata
	default:
		return nil
	}
}

func compactInputEvent(evt protocol.Event) protocol.Event {
	count := len(eventAttachmentMetadata(evt))
	evt.Payload = maps.Clone(evt.Payload)
	delete(evt.Payload, "attachments")
	evt.Payload["attachment_count"] = count
	return evt
}

func projectInputEvent(evt protocol.Event, budget int) protocol.Event {
	if len(eventAttachmentMetadata(evt)) != 0 && sizeOfEvent(evt) > budget {
		return compactInputEvent(evt)
	}
	return evt
}

func encodeEventLine(evt protocol.Event, queueBytes int) ([]byte, error) {
	line, err := encodeNotificationLine(protocol.MethodEvent, evt)
	if err == nil && len(line) > halfQueueBudget(queueBytes) && len(eventAttachmentMetadata(evt)) != 0 {
		return encodeNotificationLine(protocol.MethodEvent, compactInputEvent(evt))
	}
	return line, err
}

func (entry *session) eventAt(seq int64) (protocol.Event, bool) {
	if b := entry.buffer; b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		return eventAt(b.events, seq)
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return eventAt(entry.events, seq)
}

func eventAt(events []protocol.Event, seq int64) (protocol.Event, bool) {
	i, found := slices.BinarySearchFunc(events, seq, func(evt protocol.Event, seq int64) int {
		return cmp.Compare(evt.Seq, seq)
	})
	if !found {
		return protocol.Event{}, false
	}
	return events[i], true
}

func (s *server) sessionEventAttachments(req protocol.Request) (any, *protocol.Error) {
	var params protocol.EventAttachmentsParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" || params.InputID == "" || params.Seq <= 0 || params.Offset < 0 {
		return nil, invalidParams("session_id, input_id, a positive seq and a nonnegative offset are required")
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	evt, found := entry.eventAt(params.Seq)
	inputID, _ := evt.Payload["input_id"].(string)
	if !found || inputID != params.InputID || (evt.Type != string(core.EventInputQueued) && evt.Type != string(core.EventInputDelivered)) {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataEventNotFound, "there is no retained input event at sequence %d", params.Seq)
	}
	metadata := eventAttachmentMetadata(evt)
	if params.Offset > len(metadata) {
		return nil, invalidParams("the offset is past the end of the attachments")
	}

	result := protocol.EventAttachmentsResult{Attachments: []protocol.AttachmentMeta{}}
	remaining := metadata[params.Offset:]
	if len(remaining) > 0 {
		// Reserve room for the response envelope and the largest possible cursor.
		result.NextOffset = len(metadata)
		line, rerr := s.resultLine(req, result)
		if rerr != nil {
			return nil, rerr
		}
		budget := pageBudget(s.bounds.EventPageBytes, s.bounds.QueueBytes) - len(line)
		page, more := core.PageHeadWithinByteBudget(remaining, func(meta core.AttachmentMeta) int {
			encoded, _ := json.Marshal(meta)
			return len(encoded)
		}, budget)
		result.Attachments = make([]protocol.AttachmentMeta, 0, len(page))
		for _, meta := range page {
			result.Attachments = append(result.Attachments, protocol.AttachmentMeta{
				Modality: string(meta.Modality), MediaType: meta.MediaType, Size: meta.Size, Hash: meta.Hash,
			})
		}
		result.NextOffset = 0
		if more {
			result.NextOffset = params.Offset + len(page)
		}
	}
	line, rerr := s.resultLine(req, result)
	if rerr != nil {
		return nil, rerr
	}
	if len(line) > halfQueueBudget(s.bounds.QueueBytes) {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "the attachment metadata page does not fit one response line")
	}
	return result, nil
}
