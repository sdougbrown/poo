package responses

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestSplitMessagesKeepsAllTheText(t *testing.T) {
	for name, tc := range map[string]struct {
		data string
		want []messageText
	}{
		"unfinished last message": {`{"messages":[{"bytes":3,"phase":"commentary"}]}`, []messageText{{"abc", "commentary"}, {text: "def"}}},
		"record longer than text": {`{"messages":[{"bytes":3,"phase":"commentary"},{"bytes":9}]}`, []messageText{{text: "abcdef"}}},
	} {
		got := splitMessages("abcdef", &core.ProviderBlock{API: core.APIResponses, Type: core.ProviderBlockTextCompanion, Data: json.RawMessage(tc.data)})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: split into %v, want %v", name, got, tc.want)
		}
	}
}
