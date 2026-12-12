package protocol

import (
	"encoding/json"
	"maps"
	"reflect"
	"testing"
)

func TestAttachmentDecoderCoversDeclaredFields(t *testing.T) {
	covered := make(map[string]bool)
	for _, want := range []map[string]string{
		{"media_type": "image/png", "data": "iVBORw0KGgo="},
		{"blob_id": "photo"},
	} {
		raw, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		var attachment Attachment
		if err := DecodeParams(raw, &attachment); err != nil {
			t.Fatalf("decoding %s: %v", raw, err)
		}
		encoded, err := json.Marshal(attachment)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Errorf("attachment round trip: got %s, want %s", encoded, raw)
		}
		for key := range want {
			covered[key] = true
		}
	}
	for key := range jsonFields(reflect.TypeFor[Attachment]()) {
		if !covered[key] {
			t.Errorf("attachment field %q needs a decoder fixture", key)
		}
	}
}
