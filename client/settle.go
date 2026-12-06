package client

import (
	"encoding/json"

	"github.com/sdougbrown/poo/wire/protocol"
)

// SettleDetail decodes the detail of a run.settled event. A missing or
// malformed detail leaves only the event's reason to render.
func SettleDetail(payload map[string]any) protocol.SettleDetail {
	var detail protocol.SettleDetail
	if raw, err := json.Marshal(payload["detail"]); err == nil && json.Unmarshal(raw, &detail) == nil {
		return detail
	}
	return protocol.SettleDetail{}
}
