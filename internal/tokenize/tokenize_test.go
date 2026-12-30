package tokenize

import (
	"reflect"
	"testing"
)

func TestWords(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{in: "", want: nil},
		{in: "git_status", want: []string{"git", "status"}},
		{in: "fixture/echo-v2", want: []string{"fixture", "echo", "v2"}},
		{in: "camelCaseWord", want: []string{"camel", "case", "word"}},
		{in: "HTTPServer", want: []string{"http", "server"}},
		{in: "getURLPath", want: []string{"get", "url", "path"}},
		{in: "MCPTool", want: []string{"mcp", "tool"}},
		{in: "XML", want: []string{"xml"}},
	}
	for _, tc := range tests {
		got := Words(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Words(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestWordSetAndStopWords(t *testing.T) {
	set := WordSet("HTTPServer http_server")
	want := map[string]bool{"http": true, "server": true}
	if !reflect.DeepEqual(set, want) {
		t.Fatalf("WordSet = %v, want %v", set, want)
	}
	if !IsStopWord("the") || !IsStopWord("where") || !IsStopWord("a") {
		t.Error("expected common English stop words to match IsStopWord")
	}
	if IsStopWord("tool") || IsStopWord("server") {
		t.Error("domain terms must not be global stop words")
	}
}
