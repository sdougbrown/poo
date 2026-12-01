package responses

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWithJSONFormatAddsTheAskAndKeepsTheTextObject(t *testing.T) {
	body := []byte(`{"model":"m","text":{"verbosity":"low"},"stream":true}`)
	out, err := WithJSONFormat(body)
	if err != nil {
		t.Fatalf("adding the JSON ask: %v", err)
	}
	var got struct {
		Text struct {
			Verbosity string `json:"verbosity"`
			Format    struct {
				Type string `json:"type"`
			} `json:"format"`
		} `json:"text"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decoding the rewritten body: %v", err)
	}
	if got.Text.Verbosity != "low" {
		t.Errorf("the text verbosity is %q, want the snapshot's low", got.Text.Verbosity)
	}
	if got.Text.Format.Type != "json_object" {
		t.Errorf("the format is %q, want json_object", got.Text.Format.Type)
	}
}

func TestWithJSONFormatAddsTheTextField(t *testing.T) {
	out, err := WithJSONFormat([]byte(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatalf("adding the JSON ask: %v", err)
	}
	if !strings.Contains(string(out), `"text":{"format":{"type":"json_object"}}`) {
		t.Errorf("the rewritten body is %s, want the text format", out)
	}
}

func TestWithJSONFormatLeavesAnExistingAsk(t *testing.T) {
	body := []byte(`{"model":"m","text":{"format":{"type":"json_object"}}}`)
	out, err := WithJSONFormat(body)
	if err != nil {
		t.Fatalf("reading the existing ask: %v", err)
	}
	if string(out) != string(body) {
		t.Errorf("the body changed to %s, want the snapshot unchanged", out)
	}
}

func TestWithJSONFormatRefusesAnotherFormat(t *testing.T) {
	_, err := WithJSONFormat([]byte(`{"model":"m","text":{"format":{"type":"json_schema"}}}`))
	if err == nil {
		t.Fatal("the JSON ask replaced a format it cannot preserve")
	}
}
