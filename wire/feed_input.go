package wire

import (
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func (s *server) sessionFeedInput(req protocol.Request) (any, *protocol.Error) {
	var params protocol.FeedInputParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" || params.InputID == "" {
		return nil, invalidParams("session_id and input_id are required")
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	var records []core.Record
	if entry.info != nil && entry.info.Records != nil {
		records = entry.info.Records()
	}
	for _, record := range records {
		message, ok := record.(*core.MessageRecord)
		if !ok || message.InputID != params.InputID || !core.IsFeedOrigin(record.Meta().Origin) {
			continue
		}
		result := protocol.FeedInputResult{Text: core.Message{Role: message.Role, Content: message.Content}.Text()}
		fits, err := fitsResponseLine(req, result, s.bounds.withDefaults().QueueBytes)
		if err != nil {
			return nil, failure(err)
		}
		if !fits {
			return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
				"the full feed input does not fit one response line")
		}
		return result, nil
	}
	return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataFeedInputNotFound,
		"the session has no feed input %q", params.InputID)
}
