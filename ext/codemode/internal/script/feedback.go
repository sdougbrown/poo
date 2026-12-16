package script

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/sdougbrown/poo/core"
)

type Feedback struct {
	Count   int
	Samples []string
}

func (f *Feedback) Record(r core.NestedResult) bool {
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

func failure(r core.NestedResult) string {
	if r.Outcome == core.OutcomeError || (r.Outcome == core.OutcomeOK && (r.IsError || r.Tool == "bash")) {
		var status struct {
			Returncode      json.RawMessage `json:"returncode"`
			TimedOut        *bool           `json:"timed_out"`
			Signal          string          `json:"signal"`
			Output          *string         `json:"output"`
			OutputHead      *string         `json:"output_head"`
			OutputTail      *string         `json:"output_tail"`
			Stderr          *string         `json:"stderr"`
			StderrHead      *string         `json:"stderr_head"`
			StderrTail      *string         `json:"stderr_tail"`
			Elided          *int            `json:"elided_chars"`
			Hint            *string         `json:"hint"`
			Truncated       *bool           `json:"truncated"`
			ShellDir        *string         `json:"shell_dir"`
			ShellGeneration *int            `json:"shell_generation"`
			ShellReset      *bool           `json:"shell_reset"`
		}
		dec := json.NewDecoder(bytes.NewReader(r.Structured))
		dec.DisallowUnknownFields()
		var code *int
		if json.Valid(r.Structured) && dec.Decode(&status) == nil && status.TimedOut != nil &&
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
	if r.Outcome != core.OutcomeOK && r.Outcome != "" {
		return string(r.Outcome)
	}
	if r.IsError || r.Outcome == "" {
		return "error"
	}
	return ""
}
