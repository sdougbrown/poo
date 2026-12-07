package script

import (
	"encoding/json"
	"fmt"

	"github.com/sdougbrown/poo"
)

type Feedback struct {
	Count   int
	Samples []string
}

func (f *Feedback) Record(r poo.NestedResult) bool {
	reason := failure(r)
	if reason == "" {
		return true
	}
	f.Count++
	if len(f.Samples) < 5 {
		f.Samples = append(f.Samples, fmt.Sprintf("%s %s: %s", r.Handle, r.Tool, reason))
	}
	return false
}

func failure(r poo.NestedResult) string {
	if r.Outcome == poo.OutcomeOK || r.Outcome == poo.OutcomeError {
		var status struct {
			Returncode json.RawMessage `json:"returncode"`
			TimedOut   *bool           `json:"timed_out"`
			Signal     string          `json:"signal"`
			Output     *string         `json:"output"`
			OutputHead *string         `json:"output_head"`
			OutputTail *string         `json:"output_tail"`
		}
		var code *int
		if json.Unmarshal(r.Structured, &status) == nil && status.TimedOut != nil &&
			(status.Output != nil || status.OutputHead != nil || status.OutputTail != nil) &&
			json.Unmarshal(status.Returncode, &code) == nil {
			switch {
			case *status.TimedOut:
				return "timed out"
			case status.Signal != "":
				return "terminated by signal"
			case code == nil:
				return "no exit status (killed)"
			case *code != 0:
				return fmt.Sprintf("exit %d", *code)
			}
		}
	}
	if r.Outcome != poo.OutcomeOK && r.Outcome != "" {
		return string(r.Outcome)
	}
	if r.IsError || r.Outcome == "" {
		return "error"
	}
	return ""
}
