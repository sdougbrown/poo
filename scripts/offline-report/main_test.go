package main

import (
	"strings"
	"testing"
)

func TestOnlyObservedTopLevelPairs(t *testing.T) {
	input := `{"record":"tool.call","run_id":"a","handle":"1","tool":"edit","arguments":{"path":"private"}}
{"record":"tool.result","run_id":"a","handle":"1","tool":"edit","outcome":"ok"}
{"record":"tool.call","run_id":"a","handle":"2","tool":"read","arguments":{"path":"private"}}
{"record":"tool.call","run_id":"a","handle":"3","tool":"edit","parent":"2"}
{"record":"tool.call","run_id":"a","handle":"4","tool":"edit","arguments":{"path":"private"}}
{"record":"tool.result","run_id":"a","handle":"4","tool":"edit","outcome":"ok","redacted":true}
{"record":"tool.call","run_id":"a","handle":"5","tool":"edit","arguments":{"path":"private"}}
{"record":"tool.result","run_id":"a","handle":"5","tool":"edit","outcome":"ok"}
{"record":"tool.call","run_id":"b","handle":"1","tool":"read","arguments":{"path":"private"}}
{"record":"tool.call","run_id":"b","handle":"2","tool":"edit"}
{"record":"secret`
	got, err := analyze(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	want := report{TopLevel: 6, Nested: 1, SuccessfulEdits: 2, UnknownEdits: 2, Comparable: 1, SamePathReads: 1, InvalidRecords: 1}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
