package wire

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func (s *server) sessionToolInput(req protocol.Request) (any, *protocol.Error) {
	var params protocol.ToolInputParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" || params.RunID == "" || params.Handle == "" {
		return nil, invalidParams("session_id, run_id and handle are required")
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	var records []core.Record
	if entry.info != nil && entry.info.Records != nil {
		records = entry.info.Records()
	}
	foundRun := false
	for _, record := range records {
		switch record := record.(type) {
		case *core.RunStartedRecord:
			foundRun = foundRun || record.RunID == params.RunID
		case *core.ToolCallRecord:
			if record.RunID != params.RunID {
				continue
			}
			foundRun = true
			if record.Handle != params.Handle {
				continue
			}
			result := protocol.ToolInputResult{Arguments: string(record.Arguments)}
			encoded, err := json.Marshal(result)
			if err != nil {
				return nil, failure(err)
			}
			line, err := json.Marshal(protocol.Response{JSONRPC: "2.0", ID: req.ID, Result: encoded})
			if err != nil {
				return nil, failure(err)
			}
			if len(line)+1 > halfQueueBudget(s.bounds.withDefaults().QueueBytes) {
				return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
					"the full tool input does not fit one response line")
			}
			return result, nil
		}
	}
	if !foundRun {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataRunNotFound, "there is no run %q", params.RunID)
	}
	return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataToolCallNotFound,
		"the run has no tool call with handle %q", params.Handle)
}
