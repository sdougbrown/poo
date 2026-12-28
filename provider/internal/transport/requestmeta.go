package transport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/sdougbrown/poo/core"
)

// requestTailItems is how many of a request's last history items its metadata
// lists.
const requestTailItems = 5

// RequestMeta describes a serialized request body whose history is the array
// at the named top-level field. It returns nil for a body with no history
// there, so a transport whose shape names it otherwise reports nothing.
//
// The body is streamed: one item is decoded at a time, and only the last few
// are kept. Other top-level fields are skipped without being kept.
func RequestMeta(body []byte, history string) *core.RequestMeta {
	if len(body) == 0 {
		return nil
	}
	meta := &core.RequestMeta{Bytes: len(body), Hash: shortHash(body)}
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	found := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil
		}
		if key != history {
			if err := skipValue(dec); err != nil {
				return nil
			}
			continue
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			return nil
		}
		found = true
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return nil
			}
			meta.Items++
			var item core.RequestItem
			// A field of an unexpected shape stays empty.
			_ = json.Unmarshal(raw, &item)
			item.Bytes, item.Hash = len(raw), shortHash(raw)
			meta.Tail = append(meta.Tail, item)
			if len(meta.Tail) > requestTailItems {
				meta.Tail = meta.Tail[1:]
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil
		}
	}
	if !found {
		return nil
	}
	return meta
}

// skipValue consumes the next JSON value.
func skipValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim == '}' || delim == ']' {
		return nil
	}
	for dec.More() {
		if delim == '{' {
			if _, err := dec.Token(); err != nil {
				return err
			}
		}
		if err := skipValue(dec); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}
