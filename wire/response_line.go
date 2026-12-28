package wire

import (
	"encoding/json"

	"github.com/sdougbrown/poo/wire/protocol"
)

// fitsResponseLine reports whether result fits one response line within half
// the output queue's byte budget.
func fitsResponseLine(req protocol.Request, result any, queueBytes int) (bool, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	line, err := json.Marshal(protocol.Response{JSONRPC: "2.0", ID: req.ID, Result: encoded})
	if err != nil {
		return false, err
	}
	return len(line)+1 <= halfQueueBudget(queueBytes), nil
}
