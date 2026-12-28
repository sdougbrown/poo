package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// requestTailItems is how many of a request's last items its metadata lists.
const requestTailItems = 5

// RequestMeta describes a request body without its content, so a reader can
// check what a request carried. Its size does not grow with the history.
type RequestMeta struct {
	// Items is the number of history items the body carried.
	Items int `json:"items"`
	// Bytes is the length of the body.
	Bytes int `json:"bytes"`
	// Hash identifies the body's exact bytes.
	Hash string `json:"hash"`
	// Tail describes the last items, oldest first.
	Tail []RequestItem `json:"tail,omitempty"`
}

// RequestItem describes one history item of a request body.
type RequestItem struct {
	// Type, Role and Phase are the item's own fields, and empty when the
	// wire API gives the item none.
	Type  string `json:"type,omitempty"`
	Role  string `json:"role,omitempty"`
	Phase string `json:"phase,omitempty"`
	Bytes int    `json:"bytes"`
	Hash  string `json:"hash"`
}

// requestMeta describes a serialized request body, and returns nil when there
// is none. The history is the "input" array of a Responses body and the
// "messages" array of the other APIs.
func requestMeta(body []byte) *RequestMeta {
	if len(body) == 0 {
		return nil
	}
	meta := &RequestMeta{Bytes: len(body), Hash: shortHash(body)}
	var history struct {
		Input    []json.RawMessage `json:"input"`
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &history) != nil {
		return meta
	}
	items := history.Input
	if items == nil {
		items = history.Messages
	}
	meta.Items = len(items)
	for _, raw := range items[max(0, len(items)-requestTailItems):] {
		var item RequestItem
		// A field of an unexpected shape stays empty.
		_ = json.Unmarshal(raw, &item)
		item.Bytes, item.Hash = len(raw), shortHash(raw)
		meta.Tail = append(meta.Tail, item)
	}
	return meta
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}
