package transport

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRequestMetaStaysBoundedAndOmitsContent(t *testing.T) {
	var items []string
	for i := range 100 {
		items = append(items, fmt.Sprintf(`{"type":"message","role":"assistant","phase":"commentary","content":"secret-%d"}`, i))
	}
	for _, field := range []string{"input", "messages"} {
		body := []byte(`{"` + field + `":[` + strings.Join(items, ",") + `]}`)
		got := RequestMeta(body, field)
		if got == nil || got.Items != 100 || got.Bytes != len(body) || len(got.Tail) != requestTailItems {
			t.Fatalf("%s: %+v", field, got)
		}
		last := got.Tail[len(got.Tail)-1]
		if last.Bytes != len(items[99]) || last.Hash != shortHash([]byte(items[99])) || last.Phase != "commentary" {
			t.Errorf("%s: the last item is %+v", field, last)
		}
		encoded, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "secret") {
			t.Errorf("%s: the metadata carries content: %s", field, encoded)
		}
	}
}

func TestRequestMetaIgnoresAnotherShape(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"secret"}]}`)
	if got := RequestMeta(body, "messages"); got != nil {
		t.Errorf("a body without the named history reported %+v", got)
	}
	if got := RequestMeta([]byte(`{"messages":[{"role":"user"},`), "messages"); got != nil {
		t.Errorf("a malformed body reported %+v", got)
	}
	if got := RequestMeta([]byte(`{"instructions":"secret"}`), "messages"); got != nil {
		t.Errorf("a body with no history reported %+v", got)
	}
	if RequestMeta(nil, "messages") != nil {
		t.Error("an empty body reported metadata")
	}
}

func TestRequestMetaSkipsNestedFieldsBeforeTheHistory(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}],"instructions":"secret","messages":[{"role":"user","content":"hi"}],"metadata":{"n":1}}`)
	got := RequestMeta(body, "messages")
	if got == nil || got.Items != 1 || len(got.Tail) != 1 || got.Tail[0].Role != "user" {
		t.Fatalf("metadata: %+v", got)
	}
}
