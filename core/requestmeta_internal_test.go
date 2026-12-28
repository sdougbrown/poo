package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRequestMetaStaysBoundedAndOmitsContent(t *testing.T) {
	var items []string
	for i := range 100 {
		items = append(items, fmt.Sprintf(`{"type":"message","role":"assistant","phase":"commentary","content":"secret-%d"}`, i))
	}
	for _, field := range []string{"input", "messages"} {
		body := []byte(`{"` + field + `":[` + strings.Join(items, ",") + `]}`)
		got := requestMeta(body)
		if got.Items != 100 || got.Bytes != len(body) || len(got.Tail) != requestTailItems {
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

func TestRequestMetaSurvivesARetry(t *testing.T) {
	b := &eventBus{}
	b.inspect.requests = []InspectedRequest{{}}
	trace := &RequestTrace{bus: b}
	b.inspect.active = trace
	trace.sent(&RequestMeta{Items: 3})
	trace.Sent(time.Time{}, 0, 0)
	if got := b.inspect.requests[0].Sent; got == nil || got.Items != 3 {
		t.Errorf("the retried request holds %+v", got)
	}
}
