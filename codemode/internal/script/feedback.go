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
	if r.Tool == "bash" && (r.Outcome == poo.OutcomeOK || r.Outcome == poo.OutcomeError) {
		var status struct {
			ExitCode *int   `json:"returncode"`
			TimedOut bool   `json:"timed_out"`
			Signal   string `json:"signal"`
		}
		if json.Unmarshal(r.Structured, &status) == nil {
			switch {
			case status.TimedOut:
				return "timed out"
			case status.Signal != "":
				return "terminated by " + status.Signal
			case status.ExitCode != nil && *status.ExitCode != 0:
				return fmt.Sprintf("exit %d", *status.ExitCode)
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
